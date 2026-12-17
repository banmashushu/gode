package mcpconfig

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"
)

// OpAction identifies the kind of staged configuration change.
type OpAction string

const (
	ActionUpsert OpAction = "upsert"
	ActionRemove OpAction = "remove"
	ActionPull   OpAction = "pull"
)

// RowStatus represents the validation/readiness state of one row in a FrozenPreviewPlan.
type RowStatus string

const (
	RowReady        RowStatus = "ready"
	RowNoOp         RowStatus = "noop"
	RowBlocked      RowStatus = "blocked"
	RowNeedsConfirm RowStatus = "needs_confirm"
)

// StagedOp describes a user-staged operation against a specific physical target node.
type StagedOp struct {
	ID                             string   `json:"id"`
	Action                         OpAction `json:"action"`
	ManagedID                      string   `json:"managed_id"`
	ManagedRev                     int64    `json:"managed_rev"`
	TargetID                       TargetID `json:"target_id"`
	FilePath                       string   `json:"file_path,omitempty"`       // exact physical config file path (P0-2)
	RawName                        string   `json:"raw_name,omitempty"`        // exact server key in that file (P0-2)
	SourceNodeUID                  string   `json:"source_node_uid,omitempty"` // optional discovered node UID
	AllowOverwrite                 bool     `json:"allow_overwrite,omitempty"` // explicit conflict overwrite confirmation (P0-3; default false)
	ExpectedTargetDigest           string   `json:"expected_target_digest,omitempty"`
	ExpectedTargetCredentialDigest string   `json:"expected_target_credential_digest,omitempty"`
	ExpectedRawNodeDigest          string   `json:"expected_raw_node_digest,omitempty"`
	PromoteConfirmed               bool     `json:"promote_confirmed,omitempty"`
	PromoteConfirmRev              int64    `json:"promote_confirm_rev,omitempty"`
	PromoteConfirmTgt              TargetID `json:"promote_confirm_target,omitempty"`
}

// SerializedTargetPayload holds the canonical target-specific payload produced by
// the shared serializer for both preview (masked=true) and apply (masked=false).
type SerializedTargetPayload struct {
	Format     string         `json:"format"`                // "json" or "toml"
	JSONEntry  map[string]any `json:"json_entry,omitempty"`  // for JSON targets
	DeleteKeys []string       `json:"delete_keys,omitempty"` // explicit JSON keys to remove on field-preserving merge
	TOMLSpec   *ServerSpec    `json:"toml_spec,omitempty"`   // for Codex TOML target
	Rendered   string         `json:"rendered"`              // formatted snippet for preview display
}

// PromoteConfirmDetail carries masked provenance details required for the P0-6
// secondary confirmation dialog when promoting a project/local STDIO server to a global target.
type PromoteConfirmDetail struct {
	ManagedID      string            `json:"managed_id"`
	ManagedRev     int64             `json:"managed_rev"`
	TargetID       TargetID          `json:"target_id"`
	SourceFile     string            `json:"source_file"`
	ProjectRoot    string            `json:"project_root,omitempty"`
	ExecCwd        string            `json:"exec_cwd,omitempty"`
	Command        string            `json:"command"`
	Args           []string          `json:"args,omitempty"` // masked
	Env            map[string]string `json:"env,omitempty"`  // masked
	ContentVersion string            `json:"content_version,omitempty"`
}

// PreviewRow represents one immutable, validated operation in a FrozenPreviewPlan.
type PreviewRow struct {
	OpID                           string                `json:"op_id"`
	Action                         OpAction              `json:"action"`
	ManagedID                      string                `json:"managed_id"`
	ManagedRev                     int64                 `json:"managed_rev"`
	TargetID                       TargetID              `json:"target_id"`
	ClientID                       string                `json:"client_id,omitempty"`
	Scope                          Scope                 `json:"scope,omitempty"`
	Format                         string                `json:"format"`
	FilePath                       string                `json:"file_path"`
	AllowedRoots                   []string              `json:"allowed_roots,omitempty"`
	RejectSymlink                  bool                  `json:"reject_symlink,omitempty"`
	RawName                        string                `json:"raw_name"`
	AllowOverwrite                 bool                  `json:"allow_overwrite,omitempty"`
	ExpectedTargetDigest           string                `json:"expected_target_digest,omitempty"`
	ExpectedTargetCredentialDigest string                `json:"expected_target_credential_digest,omitempty"`
	ExpectedRawNodeDigest          string                `json:"expected_raw_node_digest,omitempty"`
	Conflict                       bool                  `json:"conflict,omitempty"`
	DefaultSkipped                 bool                  `json:"default_skipped,omitempty"`
	Status                         RowStatus             `json:"status"`
	NoOpReason                     string                `json:"noop_reason,omitempty"`
	BlockReasons                   []string              `json:"block_reasons,omitempty"`
	CredentialIssues               []CredentialIssue     `json:"credential_issues,omitempty"`
	RequiresPromoteConfirm         bool                  `json:"requires_promote_confirm"`
	PromoteConfirmed               bool                  `json:"promote_confirmed"`
	PromoteSummary                 *PromoteConfirmDetail `json:"promote_summary,omitempty"`
	BeforeSnippet                  string                `json:"before_snippet,omitempty"` // ALWAYS masked
	AfterSnippet                   string                `json:"after_snippet,omitempty"`  // ALWAYS masked
	TargetFileVersion              FileVersion           `json:"target_file_version"`

	// Frozen reverse-pull snapshot populated for ActionPull during BuildFrozenPreviewPlan (P0-5).
	// PulledSpec uses json:"-" so JSON marshaling / logs never serialize plaintext secrets.
	PulledSpec       *ServerSpec `json:"-"`
	PulledProvenance *Provenance `json:"pulled_provenance,omitempty"`
	PulledScope      Scope       `json:"pulled_scope,omitempty"`

	// Frozen unmasked payload consumed exclusively by ApplyFrozenPlan.
	// Unexported so JSON marshaling / UI / logs never serialize plaintext secrets.
	frozenPayload *SerializedTargetPayload
}

// FrozenPreviewPlan is an immutable snapshot of staged operations, target file versions,
// masked diffs, validation gates, and frozen apply payloads.
type FrozenPreviewPlan struct {
	PlanID           string                 `json:"plan_id"`
	RetryOfBatchID   string                 `json:"retry_of_batch_id,omitempty"`
	CreatedAt        time.Time              `json:"created_at"`
	HomeDir          string                 `json:"home_dir"`
	ProjectRoot      string                 `json:"project_root,omitempty"`
	Rows             []PreviewRow           `json:"rows"`
	FileSnapshots    map[string]FileVersion `json:"file_snapshots"`
	FileAllowedRoots map[string][]string    `json:"file_allowed_roots,omitempty"`
	Blocked          bool                   `json:"blocked"`
	BlockReasons     []string               `json:"block_reasons,omitempty"`
	PendingConfirms  int                    `json:"pending_confirms"`
	HasChanges       bool                   `json:"has_changes"`
}

const (
	blockReasonConflictDefaultSkip         = "目标存在同名不同配置，默认跳过（请显式选择覆盖或拉回）"
	blockReasonCodexSSEUnsupported         = "Codex ACP 不支持 SSE，请改用 Streamable HTTP"
	blockReasonMultiSourcePull             = "同一托管条目不能同时从多个来源拉回，请只保留一个来源"
	blockReasonPullPlaintextCredential     = "源配置含明文凭据，无法直接拉回托管库（settings.json 禁止明文凭据）"
	blockReasonRetryOverwriteTargetChanged = "目标条目内容在确认后已被外部修改，已撤销旧覆盖决定，请重新查看差异并确认"
	blockReasonRetryRemoveTargetChanged    = "目标条目内容在确认后已被外部修改，已撤销旧移除决定，请重新预览并确认"
	noopReasonAlreadySatisfied             = "目标已满足期望状态，无需重试"
)

var managedJSONServerKeys = []string{"args", "command", "env", "headers", "serverUrl", "type", "url"}

// SerializeServerForTarget converts spec into the target client's exact config
// representation. Both Diff preview (masked=true) and actual apply (masked=false)
// MUST share this serializer so preview and write never diverge (P0-4).
func SerializeServerForTarget(spec ServerSpec, targetID TargetID, masked bool) (SerializedTargetPayload, error) {
	norm := spec.Normalized()
	if err := ValidateServerSpec(norm); err != nil {
		return SerializedTargetPayload{}, err
	}
	if !TargetSupportsTransport(targetID, norm.Transport) {
		return SerializedTargetPayload{}, fmt.Errorf("%w: %s", ErrUnsupportedTOMLSyntax, blockReasonCodexSSEUnsupported)
	}
	if masked {
		norm = MaskSpecForDisplay(norm)
	}

	switch targetID {
	case TargetClaudeUser, TargetClaudeProject, TargetCursorUser, TargetAntigravityUser:
		entry, deleteKeys := buildJSONTargetEntryAndDeletes(norm, targetID)
		rendered, err := renderJSONEntrySnippet(norm.Name, entry)
		if err != nil {
			return SerializedTargetPayload{}, err
		}
		return SerializedTargetPayload{
			Format:     "json",
			JSONEntry:  entry,
			DeleteKeys: deleteKeys,
			Rendered:   rendered,
		}, nil
	case TargetCodexUser:
		specCopy := norm.Clone()
		rendered, err := renderCodexTOMLSnippet(specCopy)
		if err != nil {
			return SerializedTargetPayload{}, err
		}
		return SerializedTargetPayload{
			Format:   "toml",
			TOMLSpec: &specCopy,
			Rendered: rendered,
		}, nil
	default:
		return SerializedTargetPayload{}, fmt.Errorf("unsupported target %q", targetID)
	}
}

func buildJSONTargetEntryAndDeletes(spec ServerSpec, targetID TargetID) (map[string]any, []string) {
	entry := buildJSONTargetEntry(spec, targetID)
	var deleteKeys []string
	for _, k := range managedJSONServerKeys {
		if _, present := entry[k]; !present {
			deleteKeys = append(deleteKeys, k)
		}
	}
	return entry, deleteKeys
}

func buildJSONTargetEntry(spec ServerSpec, targetID TargetID) map[string]any {
	entry := map[string]any{}
	switch spec.Transport {
	case TransportHTTP, TransportSSE:
		if targetID == TargetClaudeUser || targetID == TargetClaudeProject || spec.Transport == TransportSSE {
			entry["type"] = string(spec.Transport)
		}
		entry["url"] = spec.URL
		if len(spec.Headers) > 0 {
			hdrs := make(map[string]any, len(spec.Headers))
			for _, k := range sortedMapKeys(spec.Headers) {
				hdrs[k] = spec.Headers[k]
			}
			entry["headers"] = hdrs
		}
	case TransportStdio:
		entry["command"] = spec.Command
		if len(spec.Args) > 0 {
			argsAny := make([]any, len(spec.Args))
			for i, a := range spec.Args {
				argsAny[i] = a
			}
			entry["args"] = argsAny
		}
		if len(spec.Env) > 0 {
			envAny := make(map[string]any, len(spec.Env))
			for _, k := range sortedMapKeys(spec.Env) {
				envAny[k] = spec.Env[k]
			}
			entry["env"] = envAny
		}
	}
	return entry
}

func renderJSONEntrySnippet(name string, entry map[string]any) (string, error) {
	wrapper := map[string]any{
		name: entry,
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(wrapper); err != nil {
		return "", err
	}
	return strings.TrimRight(buf.String(), "\n"), nil
}

func renderCodexTOMLSnippet(spec ServerSpec) (string, error) {
	out, _, err := ComputePatchedCodexTOML(nil, []TOMLServerOp{{
		Name: spec.Name,
		Spec: &spec,
	}})
	if err != nil {
		return "", err
	}
	return strings.TrimRight(string(out), "\r\n"), nil
}

// BuildFrozenPreviewPlan validates staged operations against all v3 P0 invariants
// (P0-2 physical targeting & gode quarantine, P0-3 pull-vs-forward split, physical
// node deduplication, missing remove abort, P0-4 credential whitelist & masked preview,
// P0-6 project STDIO -> global elevation gate) and freezes both source payloads and
// target file versions into an immutable plan.
func BuildFrozenPreviewPlan(
	homeDir string,
	projectRoot string,
	managed map[string]ManagedServer,
	ops []StagedOp,
) (*FrozenPreviewPlan, error) {
	return buildFrozenPreviewPlan(homeDir, projectRoot, managed, ops, false)
}

func buildFrozenPreviewPlan(
	homeDir string,
	projectRoot string,
	managed map[string]ManagedServer,
	ops []StagedOp,
	isRetry bool,
) (*FrozenPreviewPlan, error) {
	home := resolveHomeDir(homeDir)
	proj := cleanOrEmpty(projectRoot)

	plan := &FrozenPreviewPlan{
		PlanID:           newPlanID("plan"),
		CreatedAt:        time.Now().UTC(),
		HomeDir:          home,
		ProjectRoot:      proj,
		Rows:             make([]PreviewRow, 0, len(ops)),
		FileSnapshots:    map[string]FileVersion{},
		FileAllowedRoots: map[string][]string{},
	}

	if len(ops) == 0 {
		return plan, nil
	}

	// Pre-scan P0-3 & P0-5: detect pull + forward combination and multi-source pulls for the same ManagedID.
	hasPull := map[string]bool{}
	hasForward := map[string]bool{}
	pullCount := map[string]int{}
	for _, op := range ops {
		mid := strings.TrimSpace(op.ManagedID)
		if mid == "" {
			continue
		}
		if op.Action == ActionPull {
			hasPull[mid] = true
			pullCount[mid]++
		} else {
			hasForward[mid] = true
		}
	}
	pullForwardConflict := map[string]bool{}
	multiPullConflict := map[string]bool{}
	for mid := range hasPull {
		if hasForward[mid] {
			pullForwardConflict[mid] = true
		}
		if pullCount[mid] > 1 {
			multiPullConflict[mid] = true
		}
	}

	// Cache raw file contents per resolved path so all rows in the plan see a single
	// consistent snapshot of every physical file (P1-10: single open+read per file).
	fileBytesCache := map[string][]byte{}
	fileReadErrCache := map[string]error{}

	snapshotFile := func(resolvedPath string) (FileVersion, []byte, error) {
		if ver, ok := plan.FileSnapshots[resolvedPath]; ok {
			return ver, fileBytesCache[resolvedPath], fileReadErrCache[resolvedPath]
		}
		ver, data, rerr := readFileVersionAndBytes(resolvedPath)
		plan.FileSnapshots[resolvedPath] = ver
		if rerr != nil {
			fileReadErrCache[resolvedPath] = rerr
			return ver, nil, rerr
		}
		fileBytesCache[resolvedPath] = data
		return ver, data, nil
	}

	// Track physical node collisions: (resolvedFilePath, rawName) -> row indices.
	type physKey struct {
		filePath string
		rawName  string
	}
	physClaims := map[physKey][]int{}

	for idx, op := range ops {
		opID := strings.TrimSpace(op.ID)
		if opID == "" {
			opID = fmt.Sprintf("op-%d", idx+1)
		}
		row := PreviewRow{
			OpID:           opID,
			Action:         op.Action,
			ManagedID:      op.ManagedID,
			ManagedRev:     op.ManagedRev,
			TargetID:       op.TargetID,
			RawName:        op.RawName,
			AllowOverwrite: op.AllowOverwrite,
			Status:         RowReady,
		}

		// Resolve target metadata & exact physical file path (P0-2).
		meta, ok := LookupTarget(op.TargetID, home, proj)
		if !ok {
			addRowBlock(&row, fmt.Sprintf("unknown target %q", op.TargetID))
			plan.Rows = append(plan.Rows, row)
			continue
		}
		row.ClientID = meta.ClientID
		row.Scope = meta.Scope
		row.Format = meta.Format
		row.AllowedRoots = append([]string(nil), meta.AllowedRoots...)
		row.RejectSymlink = meta.ID == TargetClaudeProject
		if !meta.Available {
			addRowBlock(&row, fmt.Sprintf("target %q is not available (missing home or project root)", op.TargetID))
			plan.Rows = append(plan.Rows, row)
			continue
		}

		resolvedFile, ferr := resolveOpFilePath(op, meta)
		if ferr != nil {
			addRowBlock(&row, ferr.Error())
			plan.Rows = append(plan.Rows, row)
			continue
		}
		row.FilePath = resolvedFile
		plan.FileAllowedRoots[resolvedFile] = append([]string(nil), meta.AllowedRoots...)

		// Freeze target file snapshot (single read).
		fileVer, fileBytes, snapErr := snapshotFile(resolvedFile)
		row.TargetFileVersion = fileVer
		if snapErr != nil {
			addRowBlock(&row, fmt.Sprintf("cannot read target file %s: %v", resolvedFile, snapErr))
			plan.Rows = append(plan.Rows, row)
			continue
		}

		// P0-3: pull-vs-forward split blocking.
		if pullForwardConflict[op.ManagedID] {
			addRowBlock(&row, fmt.Sprintf("cannot combine reverse pull and forward distribution for managed server %q in one preview batch; apply pull first and re-preview", op.ManagedID))
		}

		switch op.Action {
		case ActionPull:
			if multiPullConflict[op.ManagedID] {
				addRowBlock(&row, blockReasonMultiSourcePull)
			}
			// Render BeforeSnippet from the current managed server (masked).
			if mid := strings.TrimSpace(op.ManagedID); mid != "" {
				srv, found := managed[mid]
				if !found {
					addRowBlock(&row, fmt.Sprintf("managed server %q not found", mid))
				} else {
					if op.ManagedRev > 0 && srv.ManagedRev != op.ManagedRev {
						addRowBlock(&row, fmt.Sprintf("managed server %q version mismatch (staged rev %d, current rev %d); re-preview required", mid, op.ManagedRev, srv.ManagedRev))
					}
					row.ManagedRev = srv.ManagedRev
					row.BeforeSnippet = renderManagedSpecForDisplay(srv.ServerSpec, op.TargetID)
				}
			}

			// Pull reads ONLY from the exact target scope/file snapshot (for TargetClaudeUser,
			// strictly top-level mcpServers, never projects[...].mcpServers).
			rawName := strings.TrimSpace(op.RawName)
			if rawName == "" {
				addRowBlock(&row, "pull operation requires an explicit raw server name")
			} else if strings.EqualFold(rawName, "gode") {
				addRowBlock(&row, `reserved name "gode" cannot be pulled into external managed servers`)
			} else {
				existingSpec, existingRaw, execCwd, exists, parseErr := inspectTargetNode(fileBytes, meta.Format, rawName)
				if parseErr != nil {
					addRowBlock(&row, fmt.Sprintf("cannot parse target file %s: %v", resolvedFile, parseErr))
				} else if !exists {
					addRowBlock(&row, fmt.Sprintf("source server %q does not exist in %s", rawName, resolvedFile))
				} else {
					pulledCopy := existingSpec.Normalized()
					if leaks := IsInternalGatewayLeak(existingSpec); len(leaks) > 0 {
						row.CredentialIssues = append(row.CredentialIssues, leaks...)
						addRowBlock(&row, "cannot pull Gode internal gateway endpoint or internal token")
					}
					if issues := AuditCredentials(pulledCopy); len(issues) > 0 {
						row.CredentialIssues = append(row.CredentialIssues, issues...)
						addRowBlock(&row, blockReasonPullPlaintextCredential)
					}
					row.PulledSpec = &pulledCopy
					row.PulledScope = meta.Scope
					provProj := ""
					provCwd := execCwd
					if meta.ProjectScoped {
						provProj = proj
						if provCwd == "" {
							provCwd = proj
						}
					}
					row.PulledProvenance = &Provenance{
						FromScope:      meta.Scope,
						SourceFile:     resolvedFile,
						ProjectRoot:    provProj,
						ExecCwd:        provCwd,
						ContentVersion: ComputeConfigDigest(pulledCopy),
					}
					row.AfterSnippet = renderTargetNodeForDisplay(pulledCopy, existingRaw, op.TargetID, meta.Format)
					if row.Status != RowBlocked {
						row.Status = RowReady
					}
				}
			}

		case ActionRemove:
			if !isRetry {
				if mid := strings.TrimSpace(op.ManagedID); mid != "" {
					srv, found := managed[mid]
					if !found {
						addRowBlock(&row, fmt.Sprintf("managed server %q not found", mid))
					} else {
						if op.ManagedRev > 0 && srv.ManagedRev != op.ManagedRev {
							addRowBlock(&row, fmt.Sprintf("managed server %q version mismatch (staged rev %d, current rev %d); re-preview required", mid, op.ManagedRev, srv.ManagedRev))
						}
						row.ManagedRev = srv.ManagedRev
					}
				}
			}
			rawName := strings.TrimSpace(op.RawName)
			if rawName == "" {
				if srv, found := managed[op.ManagedID]; found {
					rawName = strings.TrimSpace(srv.Name)
				}
			}
			row.RawName = rawName
			if rawName == "" {
				addRowBlock(&row, "remove operation requires an explicit raw server name")
				plan.Rows = append(plan.Rows, row)
				continue
			}
			if strings.EqualFold(rawName, "gode") {
				addRowBlock(&row, `reserved name "gode" cannot be removed via external MCP distribution`)
				plan.Rows = append(plan.Rows, row)
				continue
			}
			// P0-3: verify physical node actually exists AND pre-simulate removal against actual file bytes!
			existingSpec, existingRaw, _, exists, parseErr := inspectTargetNode(fileBytes, meta.Format, rawName)
			if parseErr != nil {
				addRowBlock(&row, fmt.Sprintf("cannot parse target file %s: %v", resolvedFile, parseErr))
			} else if !exists {
				if isRetry {
					if row.Status != RowBlocked {
						row.Status = RowNoOp
						row.NoOpReason = noopReasonAlreadySatisfied
					}
					row.BeforeSnippet = ""
					row.AfterSnippet = ""
				} else {
					addRowBlock(&row, fmt.Sprintf("target server %q no longer exists in %s; remove aborted", rawName, resolvedFile))
				}
			} else {
				existingNorm := existingSpec.Normalized()
				currentDigest := ComputeConfigDigest(existingNorm)
				currentCredDigest := ComputeCredentialDigest(existingNorm)
				currentRawDigest, rawDigestErr := ComputeRawNodeDigest(existingRaw)
				row.ExpectedTargetDigest = currentDigest
				row.ExpectedTargetCredentialDigest = currentCredDigest
				row.ExpectedRawNodeDigest = currentRawDigest
				row.BeforeSnippet = renderTargetNodeForDisplay(existingSpec, existingRaw, op.TargetID, meta.Format)
				row.AfterSnippet = ""
				if rawDigestErr != nil {
					row.Conflict = true
					addRowBlock(&row, fmt.Sprintf("%s（无法可靠计算目标节点摘要：%v）", blockReasonRetryRemoveTargetChanged, rawDigestErr))
				} else if expRaw := strings.TrimSpace(op.ExpectedRawNodeDigest); expRaw != "" {
					if expRaw != currentRawDigest {
						row.Conflict = true
						addRowBlock(&row, blockReasonRetryRemoveTargetChanged)
					}
				} else if isRetry {
					// F1: On retry, never delete an entry when the confirmed full raw-node digest
					// is unavailable (cannot prove client-only fields like enabled/cwd/timeout were untouched).
					row.Conflict = true
					addRowBlock(&row, blockReasonRetryRemoveTargetChanged)
				} else if targetNodeContentChanged(op.ExpectedTargetDigest, op.ExpectedTargetCredentialDigest, currentDigest, currentCredDigest) {
					row.Conflict = true
					addRowBlock(&row, blockReasonRetryRemoveTargetChanged)
				}
				if _, simErr := previewRemoveFile(fileBytes, meta.Format, rawName); simErr != nil {
					addRowBlock(&row, fmt.Sprintf("target file %s cannot be safely patched: %v", resolvedFile, simErr))
				}
			}
			physClaims[physKey{filePath: resolvedFile, rawName: rawName}] = append(physClaims[physKey{filePath: resolvedFile, rawName: rawName}], len(plan.Rows))

		case ActionUpsert:
			srv, found := managed[op.ManagedID]
			if !found {
				addRowBlock(&row, fmt.Sprintf("managed server %q not found", op.ManagedID))
				plan.Rows = append(plan.Rows, row)
				continue
			}
			if op.ManagedRev > 0 && srv.ManagedRev != op.ManagedRev {
				addRowBlock(&row, fmt.Sprintf("managed server %q version mismatch (staged rev %d, current rev %d); re-preview required", op.ManagedID, op.ManagedRev, srv.ManagedRev))
			}
			row.ManagedRev = srv.ManagedRev

			spec := srv.ServerSpec.Normalized()
			if strings.TrimSpace(op.RawName) != "" {
				spec.Name = strings.TrimSpace(op.RawName)
			}
			row.RawName = spec.Name

			// P0-2 quarantine: external managed distribution never overwrites built-in "gode".
			if strings.EqualFold(spec.Name, "gode") {
				addRowBlock(&row, `reserved name "gode" cannot be distributed as an external MCP server`)
				plan.Rows = append(plan.Rows, row)
				continue
			}

			if verr := ValidateServerSpec(spec); verr != nil {
				addRowBlock(&row, verr.Error())
				plan.Rows = append(plan.Rows, row)
				continue
			}

			// P0-4: always block internal Gode gateway leaks on ALL targets.
			if leaks := IsInternalGatewayLeak(spec); len(leaks) > 0 {
				row.CredentialIssues = append(row.CredentialIssues, leaks...)
				addRowBlock(&row, "cannot distribute Gode internal gateway endpoint or internal token")
			}

			// P0-4: project .mcp.json strict credential whitelist blocking.
			if meta.ProjectScoped {
				if issues := AuditCredentials(spec); len(issues) > 0 {
					row.CredentialIssues = append(row.CredentialIssues, issues...)
					addRowBlock(&row, fmt.Sprintf("project config %s blocks %d non-variable credential(s)", filepath.Base(resolvedFile), len(issues)))
				}
			}

			// P0-3 / P1-5: reject unsupported target transports (e.g. Codex SSE) inside engine!
			if !TargetSupportsTransport(op.TargetID, spec.Transport) {
				addRowBlock(&row, blockReasonCodexSSEUnsupported)
				if existingSpec, existingRaw, _, exists, parseErr := inspectTargetNode(fileBytes, meta.Format, spec.Name); parseErr == nil && exists {
					row.BeforeSnippet = renderTargetNodeForDisplay(existingSpec, existingRaw, op.TargetID, meta.Format)
				}
				physClaims[physKey{filePath: resolvedFile, rawName: spec.Name}] = append(physClaims[physKey{filePath: resolvedFile, rawName: spec.Name}], len(plan.Rows))
				plan.Rows = append(plan.Rows, row)
				continue
			}

			// Shared serializer for masked preview & frozen unmasked apply payload.
			unmaskedPayload, uerr := SerializeServerForTarget(spec, op.TargetID, false)
			if uerr != nil {
				addRowBlock(&row, fmt.Sprintf("serialize for %s: %v", op.TargetID, uerr))
				plan.Rows = append(plan.Rows, row)
				continue
			}
			maskedPayload, merr := SerializeServerForTarget(spec, op.TargetID, true)
			if merr != nil {
				addRowBlock(&row, fmt.Sprintf("serialize masked preview for %s: %v", op.TargetID, merr))
				plan.Rows = append(plan.Rows, row)
				continue
			}
			row.frozenPayload = &unmaskedPayload
			row.AfterSnippet = maskedPayload.Rendered

			// Inspect existing entry in frozen file snapshot (also checks file syntax validity!).
			existingSpec, existingRaw, _, exists, parseErr := inspectTargetNode(fileBytes, meta.Format, spec.Name)
			if parseErr != nil {
				addRowBlock(&row, fmt.Sprintf("target file %s has syntax error: %v", resolvedFile, parseErr))
			} else {
				var (
					currentDigest     string
					currentCredDigest string
				)
				if exists {
					existingNorm := existingSpec.Normalized()
					currentDigest = ComputeConfigDigest(existingNorm)
					currentCredDigest = ComputeCredentialDigest(existingNorm)
					row.ExpectedTargetDigest = currentDigest
					row.ExpectedTargetCredentialDigest = currentCredDigest
					row.BeforeSnippet = renderTargetNodeForDisplay(existingSpec, existingRaw, op.TargetID, meta.Format)
					// For JSON targets, compute AfterSnippet from the ACTUAL merged object (masked!)
					// so Diff preview and actual commit are 100% identical (P0-3).
					if meta.Format == "json" && existingRaw != nil && unmaskedPayload.JSONEntry != nil {
						mergedUnmasked := mergeJSONServerMap(existingRaw, unmaskedPayload.JSONEntry, unmaskedPayload.DeleteKeys)
						if rendered, rerr := renderJSONEntrySnippet(spec.Name, maskJSONEntryForDisplay(mergedUnmasked)); rerr == nil {
							row.AfterSnippet = rendered
						}
					}
				} else {
					row.AllowOverwrite = false
				}
				// Check whether applying this single op would be a semantic zero-diff.
				changed, diffErr := previewOpChangesFile(fileBytes, meta.Format, spec.Name, unmaskedPayload)
				if diffErr != nil {
					addRowBlock(&row, fmt.Sprintf("target file %s cannot be safely patched: %v", resolvedFile, diffErr))
				} else if exists {
					sameSpec := currentDigest == ComputeConfigDigest(spec) &&
						currentCredDigest == ComputeCredentialDigest(spec)
					if (!changed || (isRetry && sameSpec)) && row.Status != RowBlocked {
						row.Status = RowNoOp
						if isRetry {
							row.NoOpReason = noopReasonAlreadySatisfied
						}
					} else if !sameSpec {
						if targetNodeContentChanged(op.ExpectedTargetDigest, op.ExpectedTargetCredentialDigest, currentDigest, currentCredDigest) {
							row.AllowOverwrite = false
							row.Conflict = true
							row.DefaultSkipped = true
							addRowBlock(&row, blockReasonRetryOverwriteTargetChanged)
						} else {
							row.Conflict = true
							if !op.AllowOverwrite {
								row.DefaultSkipped = true
								addRowBlock(&row, blockReasonConflictDefaultSkip)
							}
						}
					}
				} else if !changed && row.Status != RowBlocked {
					row.Status = RowNoOp
					if isRetry {
						row.NoOpReason = noopReasonAlreadySatisfied
					}
				}
			}

			// P0-6: project/local STDIO -> global target elevation confirmation gate.
			if spec.Transport == TransportStdio &&
				meta.GlobalTarget &&
				srv.Provenance != nil &&
				(srv.Provenance.FromScope == ScopeProject || srv.Provenance.FromScope == ScopeLocal) {
				maskedSpec := MaskSpecForDisplay(spec)
				row.RequiresPromoteConfirm = true
				row.PromoteSummary = &PromoteConfirmDetail{
					ManagedID:      srv.ID,
					ManagedRev:     srv.ManagedRev,
					TargetID:       op.TargetID,
					SourceFile:     srv.Provenance.SourceFile,
					ProjectRoot:    srv.Provenance.ProjectRoot,
					ExecCwd:        srv.Provenance.ExecCwd,
					Command:        maskedSpec.Command,
					Args:           maskedSpec.Args,
					Env:            maskedSpec.Env,
					ContentVersion: srv.Provenance.ContentVersion,
				}
				confirmed := op.PromoteConfirmed &&
					op.PromoteConfirmRev == srv.ManagedRev &&
					op.PromoteConfirmTgt == op.TargetID
				row.PromoteConfirmed = confirmed
				if !confirmed && row.Status == RowReady {
					row.Status = RowNeedsConfirm
				}
			}

			physClaims[physKey{filePath: resolvedFile, rawName: spec.Name}] = append(physClaims[physKey{filePath: resolvedFile, rawName: spec.Name}], len(plan.Rows))

		default:
			addRowBlock(&row, fmt.Sprintf("unsupported operation action %q", op.Action))
		}

		plan.Rows = append(plan.Rows, row)
	}

	// P0-3: physical node deduplication blocking (multiple ops targeting same (filePath, rawName)).
	for pk, rowIdxs := range physClaims {
		if len(rowIdxs) <= 1 {
			continue
		}
		var names []string
		for _, i := range rowIdxs {
			id := plan.Rows[i].ManagedID
			if id == "" {
				id = plan.Rows[i].OpID
			}
			names = append(names, id)
		}
		sort.Strings(names)
		reason := fmt.Sprintf("multiple staged operations target the same physical node %s [%s] (%s); disambiguate before applying",
			pk.filePath, pk.rawName, strings.Join(names, ", "))
		for _, i := range rowIdxs {
			addRowBlock(&plan.Rows[i], reason)
		}
	}

	// P1-9: simulate combined per-file write/remove batch against actual frozen bytes
	// so multi-op interactions on the same file are validated at preview time.
	simulateCombinedFiles(plan, fileBytesCache)

	recomputePlanSummary(plan)
	return plan, nil
}

// ConfirmPromotion records the user's P0-6 secondary confirmation for a specific
// preview row bound strictly to (managedRev, targetID). If managedRev or targetID
// does not match the frozen row, confirmation is rejected.
func (p *FrozenPreviewPlan) ConfirmPromotion(opID string, managedRev int64, targetID TargetID) error {
	if p == nil {
		return fmt.Errorf("preview plan is nil")
	}
	for i := range p.Rows {
		row := &p.Rows[i]
		if row.OpID != opID {
			continue
		}
		if !row.RequiresPromoteConfirm {
			return nil
		}
		if row.ManagedRev != managedRev || row.TargetID != targetID {
			return fmt.Errorf("promotion confirmation binding mismatch for %s (expected rev=%d target=%s, got rev=%d target=%s)",
				opID, row.ManagedRev, row.TargetID, managedRev, targetID)
		}
		row.PromoteConfirmed = true
		if row.Status == RowNeedsConfirm && len(row.BlockReasons) == 0 {
			row.Status = RowReady
		}
		recomputePlanSummary(p)
		return nil
	}
	return fmt.Errorf("preview row %q not found", opID)
}

func recomputePlanSummary(plan *FrozenPreviewPlan) {
	plan.Blocked = false
	plan.BlockReasons = nil
	plan.PendingConfirms = 0
	plan.HasChanges = false
	seenReasons := map[string]bool{}

	for _, row := range plan.Rows {
		switch row.Status {
		case RowBlocked:
			plan.Blocked = true
			for _, r := range row.BlockReasons {
				if !seenReasons[r] {
					seenReasons[r] = true
					plan.BlockReasons = append(plan.BlockReasons, r)
				}
			}
		case RowNeedsConfirm:
			plan.PendingConfirms++
			plan.Blocked = true
			reason := fmt.Sprintf("row %s requires project STDIO -> global promotion confirmation", row.OpID)
			if !seenReasons[reason] {
				seenReasons[reason] = true
				plan.BlockReasons = append(plan.BlockReasons, reason)
			}
		case RowReady:
			plan.HasChanges = true
		}
	}
}

func addRowBlock(row *PreviewRow, reason string) {
	row.Status = RowBlocked
	for _, existing := range row.BlockReasons {
		if existing == reason {
			return
		}
	}
	row.BlockReasons = append(row.BlockReasons, reason)
}

func targetNodeContentChanged(expectedDigest, expectedCredDigest, currentDigest, currentCredDigest string) bool {
	if strings.TrimSpace(expectedDigest) == "" {
		return false
	}
	if currentDigest != strings.TrimSpace(expectedDigest) {
		return true
	}
	if strings.TrimSpace(expectedCredDigest) != "" && currentCredDigest != strings.TrimSpace(expectedCredDigest) {
		return true
	}
	return false
}

func resolveOpFilePath(op StagedOp, meta TargetMeta) (string, error) {
	// P0-2: Project .mcp.json must NEVER be a symlink (checked via os.Lstat).
	if meta.ID == TargetClaudeProject {
		if err := rejectIfSymlink(meta.ConfigPath); err != nil {
			return "", err
		}
		if strings.TrimSpace(op.FilePath) != "" {
			if err := rejectIfSymlink(op.FilePath); err != nil {
				return "", err
			}
		}
	}

	primaryResolved, err := ValidateConfigPath(meta.ConfigPath, meta.AllowedRoots...)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(op.FilePath) == "" {
		return primaryResolved, nil
	}
	requestedResolved, err := ValidateConfigPath(filepath.Clean(op.FilePath), meta.AllowedRoots...)
	if err != nil {
		return "", err
	}
	if requestedResolved == primaryResolved {
		return requestedResolved, nil
	}
	if meta.LegacyConfigPath != "" {
		legacyResolved, lerr := ValidateConfigPath(meta.LegacyConfigPath, meta.AllowedRoots...)
		if lerr == nil && requestedResolved == legacyResolved {
			return requestedResolved, nil
		}
	}
	return "", fmt.Errorf("file path %s does not match target %s (%s)", op.FilePath, meta.ID, primaryResolved)
}

func inspectTargetNode(fileBytes []byte, format, rawName string) (ServerSpec, map[string]any, string, bool, error) {
	if len(bytes.TrimSpace(fileBytes)) == 0 {
		return ServerSpec{}, nil, "", false, nil
	}
	switch format {
	case "json":
		root, err := decodeStrictJSONObject(fileBytes)
		if err != nil {
			return ServerSpec{}, nil, "", false, err
		}
		servers, ok := root["mcpServers"].(map[string]any)
		if !ok {
			return ServerSpec{}, nil, "", false, nil
		}
		rawEntry, exists := servers[rawName]
		if !exists {
			return ServerSpec{}, nil, "", false, nil
		}
		entry, ok := rawEntry.(map[string]any)
		if !ok {
			return ServerSpec{}, nil, "", false, fmt.Errorf("%w: mcpServers.%s must be a JSON object", ErrMalformedJSON, rawName)
		}
		return parseJSONServerSpec(rawName, entry), deepCloneJSONMap(entry), "", true, nil
	case "toml":
		var doc map[string]any
		if err := toml.Unmarshal(fileBytes, &doc); err != nil {
			return ServerSpec{}, nil, "", false, err
		}
		servers, ok := doc["mcp_servers"].(map[string]any)
		if !ok {
			return ServerSpec{}, nil, "", false, nil
		}
		entry, ok := servers[rawName].(map[string]any)
		if !ok {
			return ServerSpec{}, nil, "", false, nil
		}
		spec, _, cwd := parseCodexTOMLServerSpec(rawName, entry)
		return spec, entry, cwd, true, nil
	default:
		return ServerSpec{}, nil, "", false, fmt.Errorf("unsupported format %q", format)
	}
}

func previewOpChangesFile(fileBytes []byte, format, rawName string, payload SerializedTargetPayload) (bool, error) {
	switch format {
	case "json":
		_, changed, err := ComputePatchedJSON(fileBytes, []JSONServerOp{{
			Name:          rawName,
			Entry:         payload.JSONEntry,
			MergeExisting: true,
			DeleteKeys:    payload.DeleteKeys,
		}})
		return changed, err
	case "toml":
		_, changed, err := ComputePatchedCodexTOML(fileBytes, []TOMLServerOp{{
			Name: rawName,
			Spec: payload.TOMLSpec,
		}})
		return changed, err
	default:
		return false, fmt.Errorf("unsupported format %q", format)
	}
}

func previewRemoveFile(fileBytes []byte, format, rawName string) (bool, error) {
	switch format {
	case "json":
		_, changed, err := ComputePatchedJSON(fileBytes, []JSONServerOp{{
			Name:   rawName,
			Remove: true,
		}})
		return changed, err
	case "toml":
		_, changed, err := ComputePatchedCodexTOML(fileBytes, []TOMLServerOp{{
			Name:   rawName,
			Remove: true,
		}})
		return changed, err
	default:
		return false, fmt.Errorf("unsupported format %q", format)
	}
}

func simulateCombinedFiles(plan *FrozenPreviewPlan, fileBytesCache map[string][]byte) {
	type fileBatch struct {
		format  string
		rowIdxs []int
	}
	byFile := map[string]*fileBatch{}
	var order []string
	for i := range plan.Rows {
		r := &plan.Rows[i]
		if r.Action == ActionPull || r.Status == RowBlocked || r.Status == RowNoOp {
			continue
		}
		fb, ok := byFile[r.FilePath]
		if !ok {
			fb = &fileBatch{format: r.Format}
			byFile[r.FilePath] = fb
			order = append(order, r.FilePath)
		}
		fb.rowIdxs = append(fb.rowIdxs, i)
	}
	sort.Strings(order)
	for _, fp := range order {
		fb := byFile[fp]
		if len(fb.rowIdxs) <= 1 {
			continue // single-row simulation already ran
		}
		fileBytes := fileBytesCache[fp]
		var simErr error
		switch fb.format {
		case "json":
			ops := make([]JSONServerOp, 0, len(fb.rowIdxs))
			for _, idx := range fb.rowIdxs {
				r := &plan.Rows[idx]
				if r.Action == ActionRemove {
					ops = append(ops, JSONServerOp{Name: r.RawName, Remove: true})
				} else if r.frozenPayload != nil && r.frozenPayload.JSONEntry != nil {
					ops = append(ops, JSONServerOp{
						Name:          r.RawName,
						Entry:         r.frozenPayload.JSONEntry,
						MergeExisting: true,
						DeleteKeys:    r.frozenPayload.DeleteKeys,
					})
				}
			}
			_, _, simErr = ComputePatchedJSON(fileBytes, ops)
		case "toml":
			ops := make([]TOMLServerOp, 0, len(fb.rowIdxs))
			for _, idx := range fb.rowIdxs {
				r := &plan.Rows[idx]
				if r.Action == ActionRemove {
					ops = append(ops, TOMLServerOp{Name: r.RawName, Remove: true})
				} else if r.frozenPayload != nil && r.frozenPayload.TOMLSpec != nil {
					specCopy := r.frozenPayload.TOMLSpec.Clone()
					ops = append(ops, TOMLServerOp{Name: r.RawName, Spec: &specCopy})
				}
			}
			_, _, simErr = ComputePatchedCodexTOML(fileBytes, ops)
		}
		if simErr != nil {
			reason := fmt.Sprintf("target file %s cannot be safely patched: %v", fp, simErr)
			for _, idx := range fb.rowIdxs {
				addRowBlock(&plan.Rows[idx], reason)
			}
		}
	}
}

func renderManagedSpecForDisplay(spec ServerSpec, targetID TargetID) string {
	norm := spec.Normalized()
	if maskedPayload, err := SerializeServerForTarget(norm, targetID, true); err == nil {
		return maskedPayload.Rendered
	}
	// Fallback (e.g. managed server is SSE while target is Codex): render masked JSON snippet.
	masked := MaskSpecForDisplay(norm)
	entry := buildJSONTargetEntry(masked, TargetClaudeUser)
	if rendered, err := renderJSONEntrySnippet(masked.Name, entry); err == nil {
		return rendered
	}
	return ""
}

func renderTargetNodeForDisplay(spec ServerSpec, rawEntry map[string]any, targetID TargetID, format string) string {
	if format == "json" && rawEntry != nil {
		if rendered, err := renderJSONEntrySnippet(spec.Name, maskJSONEntryForDisplay(rawEntry)); err == nil {
			return rendered
		}
	}
	if format == "toml" {
		if rawEntry != nil {
			if rendered, err := renderTOMLEntrySnippet(spec.Name, maskTOMLEntryForDisplay(rawEntry)); err == nil && rendered != "" {
				return rendered
			}
		}
		if maskedPayload, err := SerializeServerForTarget(spec, targetID, true); err == nil {
			return maskedPayload.Rendered
		}
		return renderLegacyCodexSSESnippet(spec)
	}
	if maskedPayload, err := SerializeServerForTarget(spec, targetID, true); err == nil {
		return maskedPayload.Rendered
	}
	return ""
}

func renderLegacyCodexSSESnippet(spec ServerSpec) string {
	masked := MaskSpecForDisplay(spec.Normalized())
	var b strings.Builder
	b.WriteString("[mcp_servers.")
	b.WriteString(formatTOMLKey(masked.Name))
	b.WriteString("]\n")
	if masked.Transport != "" {
		b.WriteString("type = ")
		b.WriteString(formatTOMLString(string(masked.Transport)))
		b.WriteString("\n")
	}
	if masked.URL != "" {
		b.WriteString("url = ")
		b.WriteString(formatTOMLString(masked.URL))
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// maskJSONEntryForDisplay returns a deep-cloned JSON server entry with all
// plaintext credentials masked while preserving unmodeled client-specific keys
// (e.g. timeout, disabled, alwaysAllow) verbatim for accurate Diff previews.
func maskJSONEntryForDisplay(entry map[string]any) map[string]any {
	if entry == nil {
		return nil
	}
	out := deepCloneJSONMap(entry)
	for _, urlKey := range []string{"url", "serverUrl"} {
		if s, ok := out[urlKey].(string); ok && s != "" {
			out[urlKey] = MaskURL(s)
		}
	}
	if rawHdrs, ok := out["headers"].(map[string]any); ok {
		maskedHdrs := make(map[string]any, len(rawHdrs))
		for hk, hv := range rawHdrs {
			if strings.EqualFold(strings.TrimSpace(hk), "X-Gode-Internal-Token") {
				maskedHdrs[hk] = "***"
				continue
			}
			if hs, ok := hv.(string); ok {
				maskedHdrs[hk] = MaskHeaderValue(hs)
			} else {
				maskedHdrs[hk] = hv
			}
		}
		out["headers"] = maskedHdrs
	}
	if rawArgs, ok := out["args"].([]any); ok {
		strIdx := make([]int, 0, len(rawArgs))
		strVals := make([]string, 0, len(rawArgs))
		for i, item := range rawArgs {
			if s, ok := item.(string); ok {
				strIdx = append(strIdx, i)
				strVals = append(strVals, s)
			}
		}
		maskedVals := MaskArgs(strVals)
		for j, idx := range strIdx {
			rawArgs[idx] = maskedVals[j]
		}
		out["args"] = rawArgs
	} else if rawStrArgs, ok := out["args"].([]string); ok {
		maskedVals := MaskArgs(rawStrArgs)
		anyArgs := make([]any, len(maskedVals))
		for i, v := range maskedVals {
			anyArgs[i] = v
		}
		out["args"] = anyArgs
	}
	if rawEnv, ok := out["env"].(map[string]any); ok {
		strEnv := make(map[string]string, len(rawEnv))
		for ek, ev := range rawEnv {
			if es, ok := ev.(string); ok {
				strEnv[ek] = es
			}
		}
		maskedEnv := MaskEnv(strEnv)
		for ek, mv := range maskedEnv {
			rawEnv[ek] = mv
		}
		out["env"] = rawEnv
	}
	// Mask any unmodeled string key whose name is sensitive or whose value looks secret.
	for k, v := range out {
		switch k {
		case "type", "url", "serverUrl", "headers", "command", "args", "env":
			continue
		}
		if s, ok := v.(string); ok {
			if IsSensitiveEnvKey(k) {
				if !IsPureEnvVar(s) {
					out[k] = "***"
				}
			} else if valueLooksSecret(s) {
				masked := reEmbeddedURI.ReplaceAllStringFunc(s, func(match string) string {
					if uriHasCredentials(match) {
						return MaskURL(match)
					}
					return match
				})
				if masked != s {
					out[k] = masked
				} else {
					out[k] = "***"
				}
			}
		}
	}
	return out
}

func maskTOMLEntryForDisplay(entry map[string]any) map[string]any {
	if entry == nil {
		return nil
	}
	out := maskJSONEntryForDisplay(entry)
	if rawHdrs, ok := out["http_headers"].(map[string]any); ok {
		maskedHdrs := make(map[string]any, len(rawHdrs))
		for hk, hv := range rawHdrs {
			if strings.EqualFold(strings.TrimSpace(hk), "X-Gode-Internal-Token") {
				maskedHdrs[hk] = "***"
				continue
			}
			if hs, ok := hv.(string); ok {
				maskedHdrs[hk] = MaskHeaderValue(hs)
			} else {
				maskedHdrs[hk] = hv
			}
		}
		out["http_headers"] = maskedHdrs
	}
	return out
}

func renderTOMLEntrySnippet(name string, masked map[string]any) (string, error) {
	if masked == nil {
		return "", nil
	}
	raw, err := toml.Marshal(map[string]any{
		"mcp_servers": map[string]any{
			name: masked,
		},
	})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(raw)), nil
}

func newPlanID(prefix string) string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%s-%s-%s", prefix, time.Now().UTC().Format("20060102T150405"), hex.EncodeToString(b))
}
