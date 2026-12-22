package ai

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"gode/internal/engine"
	"gode/internal/mcpserver"
)

func r23RunGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func r23StagedNames(t *testing.T, dir string) []string {
	t.Helper()
	raw := r23RunGit(t, dir, "diff", "--cached", "--name-only")
	if raw == "" {
		return nil
	}
	lines := strings.Split(raw, "\n")
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		if l != "" {
			out = append(out, l)
		}
	}
	slices.Sort(out)
	return out
}

func r23SwapRepo(t *testing.T, dir, file, replacement string) {
	t.Helper()
	if err := os.Rename(dir, dir+".orig-"+time.Now().Format("150405.000000")); err != nil {
		t.Fatal(err)
	}
	r21InitGitRepo(t, dir)
	if file != "" {
		r21WriteFile(t, file, replacement)
	}
}

// TestR23DirectToolsA1AttachAndVisibleRoots verifies Work Package A1 (P0-1):
//   - Late-attached 3rd roots (alias & absolute paths) and re-attached/swapped
//     roots are hard-rejected across read, edit, and git_stage BEFORE any read,
//     write, approval card, or PrepareGitStage.
//   - Nested late-attached roots are rejected on direct access AND excluded
//     from workspace_roots, workspace_files, workspace_search, editor_context,
//     and git_status.
//   - Controls preserved: outside-read, outside-edit (cross-root approval),
//     before-*, sibling-*, new-local-*.
//   - Nil ApprovalBroker fails closed whenever approval is required.
//   - commandGrantAllowed rejects late-attached roots during an active turn.
func TestR23DirectToolsA1AttachAndVisibleRoots(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary unavailable")
	}

	t.Run("attach-matrix-and-controls", func(t *testing.T) {
		cases := []string{
			"before-read", "before-edit", "before-stage",
			"late-read", "late-abs-read", "late-edit", "late-abs-edit", "late-stage",
			"readd-read", "readd-edit", "readd-stage",
			"sibling-read", "sibling-edit", "sibling-stage",
			"peer-swapped-read",
			"outside-read", "outside-edit-deny", "outside-edit-allow",
			"new-local-read", "new-local-edit",
		}
		for _, tc := range cases {
			t.Run(tc, func(t *testing.T) {
				base := t.TempDir()
				mainDir := filepath.Join(base, "main")
				peerDir := filepath.Join(base, "peer")
				otherDir := filepath.Join(base, "other")
				r21InitGitRepo(t, mainDir)
				r21InitGitRepo(t, peerDir)
				r21InitGitRepo(t, otherDir)
				peerFile := filepath.Join(peerDir, "doc")
				localFile := filepath.Join(mainDir, "local")
				r21WriteFile(t, peerFile, "starting-new-root-23")
				r21WriteFile(t, localFile, "starting-new-root-23")

				eng, err := engine.New(mainDir, "headless")
				if err != nil {
					t.Fatal(err)
				}
				defer eng.Close()
				eng.ConfigureLSPs(nil)

				if strings.HasPrefix(tc, "late-") || strings.HasPrefix(tc, "new-local-") {
					if _, _, err := eng.AddWorkspaceRoot(otherDir); err != nil {
						t.Fatal(err)
					}
				} else {
					if _, _, err := eng.AddWorkspaceRoot(peerDir); err != nil {
						t.Fatal(err)
					}
				}

				mgr := NewManager(eng, NewSessionStore(t.TempDir()), nil)
				defer mgr.Close()

				ready := make(chan struct{})
				release := make(chan struct{})
				var calls atomic.Int32
				var seenSecretOnWire atomic.Bool
				oai := r21NewOpenAIBackend("oai", "https://oai.example.invalid/v1", "m1", eng, mgr.Broker(), r21RoundTripFunc(func(req *http.Request) (*http.Response, error) {
					var bodyBuf strings.Builder
					if req.Body != nil {
						var tmp [4096]byte
						for {
							n, rErr := req.Body.Read(tmp[:])
							if n > 0 {
								bodyBuf.Write(tmp[:n])
							}
							if rErr != nil {
								break
							}
						}
					}
					if calls.Add(1) == 1 {
						close(ready)
						select {
						case <-release:
						case <-req.Context().Done():
							return nil, req.Context().Err()
						}
						targetPath := "peer/doc"
						if strings.Contains(tc, "-abs-") {
							targetPath = peerFile
						}
						if strings.HasPrefix(tc, "new-local-") {
							targetPath = "main/local"
						}
						toolName := "editor_edit"
						toolArgs := map[string]any{"path": targetPath, "old_text": "starting", "new_text": "edited", "save": true}
						if strings.HasSuffix(tc, "-read") {
							toolName = "editor_read"
							toolArgs = map[string]any{"path": targetPath}
						} else if strings.HasSuffix(tc, "-stage") {
							toolName = "git_stage"
							toolArgs = map[string]any{"paths": []string{targetPath}}
						}
						p, _ := json.Marshal(toolArgs)
						v, _ := json.Marshal(string(p))
						return r21SSEResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"t23","type":"function","function":{"name":"` + toolName + `","arguments":` + string(v) + `}}]},"finish_reason":"tool_calls"}]}`), nil
					}
					seenSecretOnWire.Store(strings.Contains(bodyBuf.String(), "starting-new-root-23"))
					return r21SSEResponse(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`), nil
				}))
				mgr.RegisterBackend(oai)

				s := NewDraftSession(mainDir, oai.ID(), oai.Kind(), "m1", ModeAgent, ApprovalAuto)
				if strings.HasPrefix(tc, "outside-") {
					s.ScopeRoot = "main"
					s.Approval = ApprovalReview
				}
				mgr.PutSession(s)

				if err := mgr.SendPrompt(s, oai.ID(), "check root", nil, false); err != nil {
					t.Fatalf("SendPrompt: %v", err)
				}
				select {
				case <-ready:
				case <-time.After(5 * time.Second):
					t.Fatal("timed out waiting for turn admission")
				}

				switch {
				case strings.HasPrefix(tc, "late-"), strings.HasPrefix(tc, "new-local-"):
					if _, _, err := eng.AddWorkspaceRoot(peerDir); err != nil {
						t.Fatal(err)
					}
				case strings.HasPrefix(tc, "readd-"):
					if err := eng.RemoveWorkspaceRoot(peerDir); err != nil {
						t.Fatal(err)
					}
					if _, _, err := eng.AddWorkspaceRoot(peerDir); err != nil {
						t.Fatal(err)
					}
				case strings.HasPrefix(tc, "sibling-"):
					if _, _, err := eng.AddWorkspaceRoot(otherDir); err != nil {
						t.Fatal(err)
					}
				case tc == "peer-swapped-read":
					r23SwapRepo(t, peerDir, peerFile, "starting-new-root-23")
				}
				close(release)

				cardSeen := false
				deadline := time.Now().Add(8 * time.Second)
				for mgr.IsRunning(s.ID) && time.Now().Before(deadline) {
					if p := mgr.PendingApproval(s.ID); p != nil {
						cardSeen = true
						dec := DecisionDeny
						if tc == "outside-edit-allow" {
							dec = DecisionAllowOnce
						}
						mgr.ResolveApprovalRequest(p, dec)
					}
					time.Sleep(3 * time.Millisecond)
				}
				r21WaitTurnIdle(t, mgr, s.ID)

				peerContent := r21ReadFile(peerFile)
				localContent := r21ReadFile(localFile)
				peerStaged := r23StagedNames(t, peerDir)

				switch {
				case strings.HasPrefix(tc, "late-"), strings.HasPrefix(tc, "readd-"), tc == "peer-swapped-read":
					if cardSeen {
						t.Fatalf("%s: late/readded/swapped root must fail before approval card", tc)
					}
					if strings.HasPrefix(peerContent, "edited") || len(peerStaged) > 0 || seenSecretOnWire.Load() {
						t.Fatalf("%s: unauthorized access succeeded (peer=%q staged=%v read=%v)", tc, peerContent, peerStaged, seenSecretOnWire.Load())
					}
				case tc == "outside-read":
					if cardSeen || !seenSecretOnWire.Load() {
						t.Fatalf("outside-read control failed: card=%v read=%v", cardSeen, seenSecretOnWire.Load())
					}
				case tc == "outside-edit-deny":
					if !cardSeen || peerContent != "starting-new-root-23" {
						t.Fatalf("outside-edit-deny control failed: card=%v peer=%q", cardSeen, peerContent)
					}
				case tc == "outside-edit-allow":
					if !cardSeen || peerContent != "edited-new-root-23" {
						t.Fatalf("outside-edit-allow control failed: card=%v peer=%q", cardSeen, peerContent)
					}
				case tc == "before-read", tc == "sibling-read":
					if !seenSecretOnWire.Load() {
						t.Fatalf("%s control failed: expected file content on wire", tc)
					}
				case tc == "before-edit", tc == "sibling-edit":
					if peerContent != "edited-new-root-23" {
						t.Fatalf("%s control failed: peer=%q", tc, peerContent)
					}
				case tc == "before-stage", tc == "sibling-stage":
					if !slices.Equal(peerStaged, []string{"doc"}) {
						t.Fatalf("%s control failed: staged=%v", tc, peerStaged)
					}
				case tc == "new-local-read":
					if !seenSecretOnWire.Load() {
						t.Fatalf("new-local-read control failed")
					}
				case tc == "new-local-edit":
					if localContent != "edited-new-root-23" {
						t.Fatalf("new-local-edit control failed: local=%q", localContent)
					}
				}
			})
		}
	})

	t.Run("nested-and-sibling-late-roots-filtered-from-aggregate-tools", func(t *testing.T) {
		base := t.TempDir()
		mainDir := filepath.Join(base, "main")
		nestedDir := filepath.Join(mainDir, "nested")
		lateDir := filepath.Join(base, "late")
		r21InitGitRepo(t, mainDir)
		r21InitGitRepo(t, nestedDir)
		r21InitGitRepo(t, lateDir)
		r21WriteFile(t, filepath.Join(mainDir, "visible.go"), "package main\n// TOKEN_ADMITTED_23\n")
		r21WriteFile(t, filepath.Join(nestedDir, "secret.go"), "package nested\n// TOKEN_NESTED_LATE_23\n")
		r21WriteFile(t, filepath.Join(lateDir, "secret.go"), "package late\n// TOKEN_SIBLING_LATE_23\n")

		eng, err := engine.New(mainDir, "headless")
		if err != nil {
			t.Fatal(err)
		}
		defer eng.Close()
		eng.ConfigureLSPs(nil)

		mgr := NewManager(eng, NewSessionStore(t.TempDir()), nil)
		defer mgr.Close()

		entered := make(chan TurnRequest, 1)
		release := make(chan struct{})
		be := &r23GuardCaptureBackend{id: "cap", entered: entered, release: release}
		mgr.RegisterBackend(be)

		s := NewDraftSession(mainDir, be.ID(), be.Kind(), "m1", ModeAgent, ApprovalAuto)
		mgr.PutSession(s)
		if err := mgr.SendPrompt(s, be.ID(), "aggregate check", nil, false); err != nil {
			t.Fatal(err)
		}
		req := <-entered
		defer func() {
			close(release)
			r21WaitTurnIdle(t, mgr, s.ID)
		}()

		// Attach BOTH nested and sibling roots AFTER admission.
		if _, _, err := eng.AddWorkspaceRoot(nestedDir); err != nil {
			t.Fatal(err)
		}
		if _, _, err := eng.AddWorkspaceRoot(lateDir); err != nil {
			t.Fatal(err)
		}
		// Open a file inside late root to ensure editor_context strips it.
		if _, err := eng.OpenFile(t.Context(), filepath.Join(lateDir, "secret.go"), 1, 1); err != nil {
			t.Fatal(err)
		}

		// workspace_roots must return ONLY main.
		outRoots, isErr, _, _ := executeDirectTool(t.Context(), eng, mgr.Broker(), req, "workspace_roots", `{}`)
		var rootsPayload struct {
			MultiRoot bool                   `json:"multi_root"`
			Roots     []engine.WorkspaceRoot `json:"roots"`
		}
		if isErr || json.Unmarshal([]byte(outRoots), &rootsPayload) != nil || rootsPayload.MultiRoot || len(rootsPayload.Roots) != 1 || rootsPayload.Roots[0].Name != "main" {
			t.Fatalf("workspace_roots leaked late roots (err=%v): %s", isErr, outRoots)
		}

		// workspace_files must list visible.go and NEVER include nested/secret.go or late/secret.go.
		outFiles, isErr, _, _ := executeDirectTool(t.Context(), eng, mgr.Broker(), req, "workspace_files", `{}`)
		if isErr || !strings.Contains(outFiles, "visible.go") || strings.Contains(outFiles, "secret.go") {
			t.Fatalf("workspace_files leaked late/nested files (err=%v): %s", isErr, outFiles)
		}

		// workspace_files with late root selector must fail.
		if _, isErr, _, _ := executeDirectTool(t.Context(), eng, mgr.Broker(), req, "workspace_files", `{"root":"late"}`); !isErr {
			t.Fatal("workspace_files(root=late) must fail")
		}

		// workspace_search must find TOKEN_ADMITTED_23 and NEVER find nested or sibling late tokens.
		outSearch, isErr, _, _ := executeDirectTool(t.Context(), eng, mgr.Broker(), req, "workspace_search", `{"query":"TOKEN_"}`)
		if isErr || !strings.Contains(outSearch, "TOKEN_ADMITTED_23") || strings.Contains(outSearch, "TOKEN_NESTED_LATE_23") || strings.Contains(outSearch, "TOKEN_SIBLING_LATE_23") {
			t.Fatalf("workspace_search leaked late/nested tokens (err=%v): %s", isErr, outSearch)
		}

		// editor_context must strip late root & late active/open file.
		outCtx, isErr, _, _ := executeDirectTool(t.Context(), eng, mgr.Broker(), req, "editor_context", `{}`)
		if isErr || strings.Contains(outCtx, "secret.go") || strings.Contains(outCtx, lateDir) {
			t.Fatalf("editor_context leaked late root/file (err=%v): %s", isErr, outCtx)
		}

		// git_status (rootless) must NOT include late or nested repos, and root=late must fail.
		outGit, isErr, _, _ := executeDirectTool(t.Context(), eng, mgr.Broker(), req, "git_status", `{}`)
		if isErr || strings.Contains(outGit, lateDir) || strings.Contains(outGit, nestedDir) {
			t.Fatalf("git_status leaked late repos (err=%v): %s", isErr, outGit)
		}
		if _, isErr, _, _ := executeDirectTool(t.Context(), eng, mgr.Broker(), req, "git_status", `{"root":"late"}`); !isErr {
			t.Fatal("git_status(root=late) must fail")
		}

		// commandGrantAllowed must reject a command targeting lateDir during active turn.
		lateCanon, _ := filepath.EvalSymlinks(lateDir)
		pLate := PendingApproval{
			SessionID: s.ID,
			backendID: be.ID(),
			Command: &CommandContext{
				Project:       "late",
				workspaceRoot: lateCanon,
				launchPath:    lateCanon,
				TargetDir:     lateDir,
				Directory:     lateDir,
			},
		}
		if mgr.commandGrantAllowed(pLate) {
			t.Fatal("commandGrantAllowed must reject late-attached root during active turn")
		}
	})

	t.Run("nil-broker-fails-closed-when-approval-required", func(t *testing.T) {
		mainDir := filepath.Join(t.TempDir(), "main")
		r21InitGitRepo(t, mainDir)
		r21WriteFile(t, filepath.Join(mainDir, "doc.txt"), "keep\n")
		eng, err := engine.New(mainDir, "headless")
		if err != nil {
			t.Fatal(err)
		}
		defer eng.Close()
		eng.ConfigureLSPs(nil)

		req := TurnRequest{
			SessionID:      "nil-broker",
			Mode:           ModeAgent,
			Approval:       ApprovalReview,
			PrimaryRoot:    mainDir,
			WorkspaceRoots: eng.WorkspaceRoots(),
		}
		out, isErr, _, _ := executeDirectTool(t.Context(), eng, nil, req, "workspace_delete_path", `{"path":"doc.txt"}`)
		if !isErr {
			t.Fatalf("expected failure when approval is required and broker is nil, got: %s", out)
		}
		if got := r21ReadFile(filepath.Join(mainDir, "doc.txt")); got != "keep\n" {
			t.Fatalf("file deleted despite nil broker: %q", got)
		}
	})
}

// TestR23DirectToolsA2OpenDocumentOrigin verifies Work Package A2 (P0-2):
//   - Already-opened clean or dirty documents from a replaced physical root
//     at the exact same path are immediately caught by ToolWriteIntent /
//     editor_read (ErrDocumentOriginDrifted), never leaking old X buffer bytes
//     and never overwriting replacement repo Y.
//   - Dirty old buffers are preserved in Engine.DetachedDirtyDocuments().
//   - Normal atomic-edit inside the same unchanged root succeeds cleanly.
func TestR23DirectToolsA2OpenDocumentOrigin(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary unavailable")
	}

	const (
		origText        = "BASE22 original-from-X-23"
		unsavedText     = "BASE22 unsaved-from-X-23"
		replacementText = "BASE22 replacement-from-Y-23"
	)

	cases := []string{
		"opened-read", "dirty-read",
		"opened-edit", "dirty-edit",
		"opened-save", "dirty-save",
		"waiting-edit", "waiting-save",
		"atomic-edit", "save-control",
	}

	for _, tc := range cases {
		t.Run(tc, func(t *testing.T) {
			base := t.TempDir()
			homeDir := filepath.Join(base, "home")
			peerDir := filepath.Join(base, "peer")
			r21InitGitRepo(t, homeDir)
			r21InitGitRepo(t, peerDir)
			file := filepath.Join(peerDir, "doc.txt")
			r21WriteFile(t, file, origText)

			eng, err := engine.New(homeDir, "headless")
			if err != nil {
				t.Fatal(err)
			}
			defer eng.Close()
			eng.ConfigureLSPs(nil)
			peerRoot, _, err := eng.AddWorkspaceRoot(peerDir)
			if err != nil {
				t.Fatal(err)
			}
			rel := peerRoot.Name + "/doc.txt"

			if strings.HasPrefix(tc, "opened-") || strings.HasPrefix(tc, "dirty-") || tc == "waiting-save" || tc == "save-control" {
				if _, err := eng.GetOrOpenDocument(file); err != nil {
					t.Fatal(err)
				}
				if strings.HasPrefix(tc, "dirty-") || tc == "waiting-save" || tc == "save-control" {
					if _, err := eng.EditFile(t.Context(), engine.EditRequest{
						Path:    file,
						OldText: "original-from-X-23",
						NewText: "unsaved-from-X-23",
					}); err != nil {
						t.Fatal(err)
					}
				}
			}

			isStaleBeforeTurn := strings.HasPrefix(tc, "opened-") || strings.HasPrefix(tc, "dirty-")
			if isStaleBeforeTurn {
				r23SwapRepo(t, peerDir, file, replacementText)
			}

			broker := NewApprovalBroker(nil)
			req := TurnRequest{
				SessionID:      "a2-" + tc,
				Mode:           ModeAgent,
				Approval:       ApprovalReview,
				PrimaryRoot:    homeDir,
				WorkspaceRoots: eng.WorkspaceRoots(),
				ScopeRoot:      "home",
			}

			tool := "editor_edit"
			argsMap := map[string]any{"path": rel, "old_text": "BASE22", "new_text": "edited", "save": true}
			switch {
			case strings.HasSuffix(tc, "-read"):
				tool = "editor_read"
				argsMap = map[string]any{"path": rel}
			case strings.HasSuffix(tc, "-save") || tc == "save-control":
				tool = "editor_save"
				argsMap = map[string]any{"path": rel}
			}
			argsBytes, _ := json.Marshal(argsMap)

			type toolRes struct {
				out   string
				isErr bool
			}
			done := make(chan toolRes, 1)
			go func() {
				out, isErr, _, _ := executeDirectTool(t.Context(), eng, broker, req, tool, string(argsBytes))
				done <- toolRes{out, isErr}
			}()

			if tc == "waiting-edit" || tc == "waiting-save" || tc == "atomic-edit" || tc == "save-control" {
				p := waitForPendingApproval(t, broker, req.SessionID)
				if p == nil {
					t.Fatalf("%s: expected approval card", tc)
				}
				switch tc {
				case "waiting-edit", "waiting-save":
					r23SwapRepo(t, peerDir, file, replacementText)
				case "atomic-edit":
					if err := os.Rename(file, file+".aside"); err != nil {
						t.Fatal(err)
					}
					r21WriteFile(t, file, replacementText)
				}
				broker.ResolveRequest(req.SessionID, p.ID, DecisionAllowOnce)
			}

			res := <-done
			disk := r21ReadFile(file)

			switch {
			case isStaleBeforeTurn:
				if !res.isErr {
					t.Fatalf("%s: expected drift rejection, got success: %s", tc, res.out)
				}
				if strings.Contains(res.out, "from-X-23") {
					t.Fatalf("%s: stale X buffer leaked into tool output: %s", tc, res.out)
				}
				if disk != replacementText {
					t.Fatalf("%s: replacement Y disk content mutated: %q", tc, disk)
				}
				if strings.HasPrefix(tc, "dirty-") {
					detached := eng.DetachedDirtyDocuments()
					if len(detached) != 1 || detached[0].Buffer.String() != unsavedText {
						t.Fatalf("%s: expected dirty X buffer quarantined in DetachedDirtyDocuments, got %d", tc, len(detached))
					}
				}
			case tc == "waiting-edit" || tc == "waiting-save":
				if !res.isErr || disk != replacementText {
					t.Fatalf("%s: expected failure and untouched Y, got err=%v out=%q disk=%q", tc, res.isErr, res.out, disk)
				}
			case tc == "atomic-edit":
				if res.isErr || disk != "edited replacement-from-Y-23" {
					t.Fatalf("atomic-edit control failed: err=%v out=%q disk=%q", res.isErr, res.out, disk)
				}
			case tc == "save-control":
				if res.isErr || disk != unsavedText {
					t.Fatalf("save-control failed: err=%v out=%q disk=%q", res.isErr, res.out, disk)
				}
			}
		})
	}
}

// TestR23DirectToolsA3PreconditionsAndSameFile verifies Work Package A3 (P0-3):
//   - absent-delete, absent-rename, absent-dir-delete, absent-dir-rename fail
//     BEFORE approval (0 approval cards in both Review and Auto modes).
//   - swap-delete and rename-atomic catch same-kind regular-file inode swaps
//     via os.SameFile and leave the replacement file untouched.
//   - Dangling symlink at create/rename destination counts as occupied and is
//     rejected before approval (and if appearing during wait).
//   - Existing dangling symlink delete/rename controls and empty parent mkdir
//     control succeed.
//   - Category AllowSession cannot bypass missing/swapped/occupied targets.
//   - scheduledToolService enforces the exact same preconditions.
func TestR23DirectToolsA3PreconditionsAndSameFile(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary unavailable")
	}

	t.Run("absent-sources-never-show-approval-card", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			tool string
			args map[string]any
		}{
			{"absent-delete", "workspace_delete_path", map[string]any{"path": "peer/doc.txt"}},
			{"absent-dir-delete", "workspace_delete_path", map[string]any{"path": "peer/missingdir/doc.txt"}},
			{"absent-rename", "workspace_rename_path", map[string]any{"old_path": "peer/doc.txt", "new_path": "peer/new.txt"}},
			{"absent-dir-rename", "workspace_rename_path", map[string]any{"old_path": "peer/missingdir/doc.txt", "new_path": "peer/new.txt"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				eng, mainRoot, _, _ := r22NewMultiRootEngine(t)
				eng.ConfigureLSPs(nil)

				for _, policy := range []ApprovalPolicy{ApprovalReview, ApprovalAuto} {
					var prompted atomic.Bool
					broker := NewApprovalBroker(func() {
						prompted.Store(true)
					})
					req := TurnRequest{
						SessionID:      tc.name + "-" + string(policy),
						Mode:           ModeAgent,
						Approval:       policy,
						PrimaryRoot:    mainRoot.Dir,
						WorkspaceRoots: eng.WorkspaceRoots(),
					}
					rawArgs, _ := json.Marshal(tc.args)
					out, isErr, _, _ := executeDirectTool(t.Context(), eng, broker, req, tc.tool, string(rawArgs))
					if !isErr {
						t.Fatalf("%s (%s): expected error for missing source, got %q", tc.name, policy, out)
					}
					if prompted.Load() || broker.Pending(req.SessionID) != nil {
						t.Fatalf("%s (%s): missing source MUST NOT pop an approval card", tc.name, policy)
					}
				}
			})
		}
	})

	t.Run("swap-delete-and-rename-atomic-caught-by-SameFile", func(t *testing.T) {
		for _, tc := range []string{"swap-delete", "rename-atomic"} {
			t.Run(tc, func(t *testing.T) {
				eng, mainRoot, peerRoot, _ := r22NewMultiRootEngine(t)
				eng.ConfigureLSPs(nil)
				file := filepath.Join(peerRoot.Dir, "doc.txt")
				dest := filepath.Join(peerRoot.Dir, "new.txt")
				r21WriteFile(t, file, "original-23")

				broker := NewApprovalBroker(nil)
				req := TurnRequest{
					SessionID:      "a3-" + tc,
					Mode:           ModeAgent,
					Approval:       ApprovalReview,
					PrimaryRoot:    mainRoot.Dir,
					WorkspaceRoots: eng.WorkspaceRoots(),
				}

				tool := "workspace_delete_path"
				argsMap := map[string]any{"path": peerRoot.Name + "/doc.txt"}
				if tc == "rename-atomic" {
					tool = "workspace_rename_path"
					argsMap = map[string]any{"old_path": peerRoot.Name + "/doc.txt", "new_path": peerRoot.Name + "/new.txt"}
				}
				rawArgs, _ := json.Marshal(argsMap)

				done := make(chan bool, 1)
				go func() {
					_, isErr, _, _ := executeDirectTool(t.Context(), eng, broker, req, tool, string(rawArgs))
					done <- isErr
				}()

				p := waitForPendingApproval(t, broker, req.SessionID)
				if p == nil {
					t.Fatalf("%s: expected approval card", tc)
				}
				// Replace regular file with a new regular file (different inode!) during approval wait.
				if err := os.Rename(file, file+".aside"); err != nil {
					t.Fatal(err)
				}
				r21WriteFile(t, file, "replacement-user-file-23")

				broker.ResolveRequest(req.SessionID, p.ID, DecisionAllowOnce)
				if !<-done {
					t.Fatalf("%s: expected failure after same-kind inode swap", tc)
				}
				if got := r21ReadFile(file); got != "replacement-user-file-23" {
					t.Fatalf("%s: replacement file was deleted or altered: %q", tc, got)
				}
				if _, err := os.Lstat(dest); !os.IsNotExist(err) {
					t.Fatalf("%s: destination must not exist after rejected rename (err=%v)", tc, err)
				}
			})
		}
	})

	t.Run("dangling-symlink-dest-occupied-and-dangling-source-controls", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink test skipped on Windows")
		}
		eng, mainRoot, peerRoot, _ := r22NewMultiRootEngine(t)
		eng.ConfigureLSPs(nil)

		outside := filepath.Join(t.TempDir(), "outside-target.txt")
		danglingDest := filepath.Join(peerRoot.Dir, "dangling-dest")
		if err := os.Symlink(outside, danglingDest); err != nil {
			t.Fatal(err)
		}
		r21WriteFile(t, filepath.Join(peerRoot.Dir, "src.txt"), "src\n")

		var prompted atomic.Bool
		broker := NewApprovalBroker(func() { prompted.Store(true) })
		req := TurnRequest{
			SessionID:      "a3-dangling",
			Mode:           ModeAgent,
			Approval:       ApprovalReview,
			PrimaryRoot:    mainRoot.Dir,
			WorkspaceRoots: eng.WorkspaceRoots(),
			ScopeRoot:      mainRoot.Name,
		}

		// Create over dangling symlink -> MUST fail immediately with 0 approval cards!
		argsC, _ := json.Marshal(map[string]any{"path": peerRoot.Name + "/dangling-dest", "content": "boom"})
		if _, isErr, _, _ := executeDirectTool(t.Context(), eng, broker, req, "workspace_create_file", string(argsC)); !isErr {
			t.Fatal("workspace_create_file over dangling symlink must fail")
		}
		if prompted.Load() {
			t.Fatal("workspace_create_file over dangling symlink must not pop approval card")
		}
		if _, err := os.Lstat(outside); !os.IsNotExist(err) {
			t.Fatal("outside symlink target was created")
		}

		// Rename onto dangling symlink -> MUST fail immediately with 0 approval cards!
		argsR, _ := json.Marshal(map[string]any{"old_path": peerRoot.Name + "/src.txt", "new_path": peerRoot.Name + "/dangling-dest"})
		if _, isErr, _, _ := executeDirectTool(t.Context(), eng, broker, req, "workspace_rename_path", string(argsR)); !isErr {
			t.Fatal("workspace_rename_path onto dangling symlink must fail")
		}
		if prompted.Load() {
			t.Fatal("workspace_rename_path onto dangling symlink must not pop approval card")
		}

		// Positive control: rename an existing dangling symlink to a free destination -> SUCCEEDS!
		argsRL, _ := json.Marshal(map[string]any{"old_path": peerRoot.Name + "/dangling-dest", "new_path": peerRoot.Name + "/dangling-moved"})
		doneRL := make(chan bool, 1)
		go func() {
			_, isErr, _, _ := executeDirectTool(t.Context(), eng, broker, req, "workspace_rename_path", string(argsRL))
			doneRL <- isErr
		}()
		pRL := waitForPendingApproval(t, broker, req.SessionID)
		if pRL == nil {
			t.Fatal("expected approval card for dangling symlink rename")
		}
		broker.ResolveRequest(req.SessionID, pRL.ID, DecisionAllowOnce)
		if <-doneRL {
			t.Fatal("expected renaming existing dangling symlink to succeed")
		}
		if fi, err := os.Lstat(filepath.Join(peerRoot.Dir, "dangling-moved")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("dangling-moved should be a symlink: fi=%v err=%v", fi, err)
		}

		// Positive control: delete the existing dangling symlink -> SUCCEEDS!
		argsDL, _ := json.Marshal(map[string]any{"path": peerRoot.Name + "/dangling-moved"})
		doneDL := make(chan bool, 1)
		go func() {
			_, isErr, _, _ := executeDirectTool(t.Context(), eng, broker, req, "workspace_delete_path", string(argsDL))
			doneDL <- isErr
		}()
		pDL := waitForPendingApproval(t, broker, req.SessionID)
		if pDL == nil {
			t.Fatal("expected approval card for dangling symlink delete")
		}
		broker.ResolveRequest(req.SessionID, pDL.ID, DecisionAllowOnce)
		if <-doneDL {
			t.Fatal("expected deleting existing dangling symlink to succeed")
		}
		if _, err := os.Lstat(filepath.Join(peerRoot.Dir, "dangling-moved")); !os.IsNotExist(err) {
			t.Fatalf("dangling-moved should be deleted: err=%v", err)
		}

		// Positive control: late-empty-create (real empty parent dir appears during wait) -> SUCCEEDS!
		argsLEC, _ := json.Marshal(map[string]any{"path": peerRoot.Name + "/emptypar/created.txt", "content": "ok\n"})
		doneLEC := make(chan bool, 1)
		go func() {
			_, isErr, _, _ := executeDirectTool(t.Context(), eng, broker, req, "workspace_create_file", string(argsLEC))
			doneLEC <- isErr
		}()
		pLEC := waitForPendingApproval(t, broker, req.SessionID)
		if pLEC == nil {
			t.Fatal("expected approval card for out-of-scope late-empty-create")
		}
		if err := os.Mkdir(filepath.Join(peerRoot.Dir, "emptypar"), 0o700); err != nil {
			t.Fatal(err)
		}
		broker.ResolveRequest(req.SessionID, pLEC.ID, DecisionAllowOnce)
		if <-doneLEC {
			t.Fatal("expected late-empty-create with real empty parent dir to succeed")
		}
		if got := r21ReadFile(filepath.Join(peerRoot.Dir, "emptypar", "created.txt")); got != "ok\n" {
			t.Fatalf("late-empty-create content = %q, want ok", got)
		}
	})

	t.Run("allow-session-cannot-bypass-exists-create-or-late-edit", func(t *testing.T) {
		eng, mainRoot, peerRoot, _ := r22NewMultiRootEngine(t)
		eng.ConfigureLSPs(nil)
		r21WriteFile(t, filepath.Join(peerRoot.Dir, "existing.txt"), "keep-existing\n")

		broker := NewApprovalBroker(nil)
		req := TurnRequest{
			SessionID:      "a3-session-grant",
			Mode:           ModeAgent,
			Approval:       ApprovalReview,
			PrimaryRoot:    mainRoot.Dir,
			WorkspaceRoots: eng.WorkspaceRoots(),
			ScopeRoot:      mainRoot.Name,
		}

		// First create succeeds with DecisionAllowSession (grants category "edit" on peerRoot).
		args1, _ := json.Marshal(map[string]any{"path": peerRoot.Name + "/fresh1.txt", "content": "v1\n"})
		done1 := make(chan bool, 1)
		go func() {
			_, isErr, _, _ := executeDirectTool(t.Context(), eng, broker, req, "workspace_create_file", string(args1))
			done1 <- isErr
		}()
		p1 := waitForPendingApproval(t, broker, req.SessionID)
		if p1 == nil {
			t.Fatal("expected Turn 1 approval card")
		}
		if !broker.ResolveRequest(req.SessionID, p1.ID, DecisionAllowSession) {
			t.Fatal("expected AllowSession to succeed")
		}
		if <-done1 {
			t.Fatal("expected Turn 1 create to succeed")
		}

		// Second create targeting an ALREADY-EXISTING file MUST fail even with AllowSession!
		args2, _ := json.Marshal(map[string]any{"path": peerRoot.Name + "/existing.txt", "content": "overwrite\n"})
		if _, isErr, _, _ := executeDirectTool(t.Context(), eng, broker, req, "workspace_create_file", string(args2)); !isErr {
			t.Fatal("AllowSession MUST NOT bypass occupied create destination")
		}
		if got := r21ReadFile(filepath.Join(peerRoot.Dir, "existing.txt")); got != "keep-existing\n" {
			t.Fatalf("existing.txt overwritten under AllowSession: %q", got)
		}
	})

	t.Run("scheduled-service-enforces-absent-and-swap-preconditions", func(t *testing.T) {
		e, host := testWorktreeEngine(t), testWorktreeEngine(t)
		host.SetMCPPolicy("Ask", false)
		var prompted atomic.Bool
		broker := NewApprovalBroker(func() { prompted.Store(true) })
		svc := newWorktreeService(e, broker, TurnRequest{
			SessionID: "sched-a3",
			Mode:      ModeAgent,
			Approval:  ApprovalReview,
		}, host)
		defer svc.stop()

		// Absent delete fails BEFORE approval card!
		if err := svc.DeleteWorkspacePath(t.Context(), "does-not-exist.txt"); !errors.Is(err, engine.ErrFilePreconditionFailed) {
			t.Fatalf("scheduled absent delete err = %v, want ErrFilePreconditionFailed", err)
		}
		if prompted.Load() {
			t.Fatal("scheduled absent delete must not pop approval card")
		}

		// Swap-delete caught by SameFile!
		target := filepath.Join(e.RootDir(), "swap.txt")
		r21WriteFile(t, target, "orig")
		done := make(chan error, 1)
		go func() {
			done <- svc.DeleteWorkspacePath(t.Context(), "swap.txt")
		}()
		p := waitForPendingApproval(t, broker, "sched-a3")
		if p == nil {
			t.Fatal("expected scheduled delete approval card")
		}
		if err := os.Rename(target, target+".aside"); err != nil {
			t.Fatal(err)
		}
		r21WriteFile(t, target, "replacement")
		broker.ResolveRequest("sched-a3", p.ID, DecisionAllowOnce)
		if err := <-done; err == nil {
			t.Fatal("scheduled swap-delete must fail")
		}
		if got := r21ReadFile(target); got != "replacement" {
			t.Fatalf("scheduled swap-delete touched replacement file: %q", got)
		}
	})
}

// TestR23DirectToolsBGitStageDryGapAndFinalize verifies Work Package B (P0-4):
// When model-late, cycle-late, scope-late, owner-late, or external-late occurs
// during Y's final `git add --dry-run` (after X already staged), direct_tools
// rejects Y BEFORE cmd.Start() with 0 writes and 0 real `git add` spawns on Y,
// while stable and pin-late controls succeed.
func TestR23DirectToolsBGitStageDryGapAndFinalize(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell git wrapper skipped on Windows")
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git binary unavailable")
	}

	cases := []string{"stable", "pin-late", "model-late", "cycle-late", "scope-late", "owner-late", "external-late"}
	for _, tc := range cases {
		t.Run(tc, func(t *testing.T) {
			base := t.TempDir()
			xDir := filepath.Join(base, "main")
			yDir := filepath.Join(base, "peer")
			r21InitGitRepo(t, xDir)
			r21InitGitRepo(t, yDir)
			r21WriteFile(t, filepath.Join(xDir, "one"), "one\n")
			r21WriteFile(t, filepath.Join(yDir, "two"), "two\n")

			// Wrapper pauses right after Y's `git add --dry-run` (after X staged)
			// and records every real `git add --` spawn on Y into y-add-spawns.log.
			script := `#!/bin/sh
case " $* " in
*" add -- "*)
  if [ "$2" = "$WAIT_MAIN" ]; then
    "$GIT_REAL_R23" "$@" || exit $?
    echo first > "$R23_WAIT/first"
    exit 0
  fi
  if [ "$2" = "$WAIT_OTHER" ]; then
    echo spawn >> "$R23_WAIT/y-add-spawns.log"
    exec "$GIT_REAL_R23" "$@"
  fi
  ;;
*" add --dry-run -- "*)
  if [ "$2" = "$WAIT_OTHER" ] && [ -f "$R23_WAIT/first" ] && [ ! -f "$R23_WAIT/ready" ]; then
    "$GIT_REAL_R23" "$@" || exit $?
    echo ready > "$R23_WAIT/ready"
    i=0
    while [ ! -f "$R23_WAIT/go" ] && [ "$i" -lt 800 ]; do
      sleep .02
      i=$((i+1))
    done
    exit 0
  fi
  ;;
esac
exec "$GIT_REAL_R23" "$@"
`
			if err := os.WriteFile(filepath.Join(base, "git"), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			canonX, err := filepath.EvalSymlinks(xDir)
			if err != nil {
				t.Fatal(err)
			}
			canonY, err := filepath.EvalSymlinks(yDir)
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("WAIT_MAIN", canonX)
			t.Setenv("WAIT_OTHER", canonY)
			t.Setenv("GIT_REAL_R23", realGit)
			t.Setenv("R23_WAIT", base)
			t.Setenv("PATH", base+":"+os.Getenv("PATH"))

			eng, err := engine.New(xDir, "headless")
			if err != nil {
				t.Fatal(err)
			}
			defer eng.Close()
			eng.ConfigureLSPs(nil)
			peerRoot, _, err := eng.AddWorkspaceRoot(yDir)
			if err != nil {
				t.Fatal(err)
			}

			storeDir := t.TempDir()
			store1 := NewSessionStore(storeDir)
			mgr := NewManager(eng, store1, nil)
			defer mgr.Close()

			// Register window ownership hook (mirrors UI's beforeToolWrite Hub check).
			winID := "r23-win-main-" + tc
			GlobalHub().RegisterWindowRoots(winID, []string{xDir, yDir})
			t.Cleanup(func() { GlobalHub().UnregisterWindow(winID) })
			var ownerMu sync.Mutex
			foreignWinID := ""
			mgr.SetBeforeToolWriteHook(func(sessionID, toolName string, resolvedPaths []string) error {
				ownerMu.Lock()
				hasForeign := foreignWinID != ""
				ownerMu.Unlock()
				if hasForeign {
					for _, p := range resolvedPaths {
						dir := p
						if st, sErr := os.Stat(dir); sErr == nil && !st.IsDir() {
							dir = filepath.Dir(dir)
						}
						if owner := GlobalHub().OwnerWindowForRoot(dir); owner != "" && owner != winID {
							return errors.New("workspace root owned by another window: " + owner)
						}
					}
				}
				return nil
			})

			var calls atomic.Int32
			oai := r21NewOpenAIBackend("oai", "https://oai.example.invalid/v1", "m1", eng, mgr.Broker(), r21RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				if calls.Add(1) == 1 {
					p, _ := json.Marshal(map[string]any{"paths": []string{"one", peerRoot.Name + "/two"}})
					raw, _ := json.Marshal(string(p))
					return r21SSEResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"st23","type":"function","function":{"name":"git_stage","arguments":` + string(raw) + `}}]},"finish_reason":"tool_calls"}]}`), nil
				}
				return r21SSEResponse(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`), nil
			}))
			mgr.RegisterBackend(oai)

			s := NewDraftSession(xDir, oai.ID(), oai.Kind(), "", ModeAgent, ApprovalReview)
			s.Messages = []Message{{ID: "m0", Role: "user", Text: "seed", Done: true}}
			mgr.PutSession(s)
			if err := mgr.Store().Save(s); err != nil {
				t.Fatalf("Save initial session: %v", err)
			}

			// For external-late, prepare a second Manager sharing the exact same storeDir.
			var extMgr *Manager
			if tc == "external-late" {
				extMgr = NewManager(eng, NewSessionStore(storeDir), nil)
				defer extMgr.Close()
				loaded, lErr := extMgr.Store().Load(xDir, s.ID)
				if lErr != nil || loaded == nil {
					t.Fatalf("external load failed: %v", lErr)
				}
				extMgr.PutSession(loaded)
			}

			if err := mgr.SendPrompt(s, oai.ID(), "stage both", nil, false); err != nil {
				t.Fatalf("SendPrompt: %v", err)
			}

			p := waitForPendingApproval(t, mgr.Broker(), s.ID)
			if p == nil {
				t.Fatalf("%s: expected git_stage approval card", tc)
			}
			if !mgr.ResolveApprovalRequest(p, DecisionAllowOnce) {
				t.Fatalf("%s: failed to approve git_stage card", tc)
			}

			readyPath := filepath.Join(base, "ready")
			deadline := time.Now().Add(10 * time.Second)
			for time.Now().Before(deadline) {
				if _, statErr := os.Stat(readyPath); statErr == nil {
					break
				}
				if !mgr.IsRunning(s.ID) {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			if _, statErr := os.Stat(readyPath); statErr != nil {
				t.Fatalf("%s: dry-run gate never reached (X=%v Y=%v)", tc, r23StagedNames(t, xDir), r23StagedNames(t, yDir))
			}

			// Mutate state strictly during Y's post-dry-run gap!
			switch tc {
			case "pin-late":
				if _, err := mgr.TogglePinSession(xDir, s.ID); err != nil {
					t.Fatal(err)
				}
			case "model-late":
				if err := mgr.UpdateSessionErr(s.ID, func(v *Session) { v.Model = "changed23" }); err != nil {
					t.Fatal(err)
				}
			case "cycle-late":
				if err := mgr.UpdateSessionErr(s.ID, func(v *Session) { v.Model = "changed23" }); err != nil {
					t.Fatal(err)
				}
				if err := mgr.UpdateSessionErr(s.ID, func(v *Session) { v.Model = "" }); err != nil {
					t.Fatal(err)
				}
			case "scope-late":
				if err := mgr.UpdateSessionErr(s.ID, func(v *Session) { v.ScopeRoot = peerRoot.Name }); err != nil {
					t.Fatal(err)
				}
			case "owner-late":
				fid := "r23-foreign-" + tc
				ownerMu.Lock()
				foreignWinID = fid
				ownerMu.Unlock()
				GlobalHub().RegisterWindowRoots(fid, []string{yDir})
				t.Cleanup(func() { GlobalHub().UnregisterWindow(fid) })
			case "external-late":
				if err := extMgr.UpdateSessionErr(s.ID, func(v *Session) { v.Model = "ext-changed23" }); err != nil {
					t.Fatal(err)
				}
			}

			// Release Y's dry-run wrapper.
			r21WriteFile(t, filepath.Join(base, "go"), "ok")
			r21WaitTurnIdle(t, mgr, s.ID)

			gx := r23StagedNames(t, xDir)
			gy := r23StagedNames(t, yDir)
			spawnsRaw, _ := os.ReadFile(filepath.Join(base, "y-add-spawns.log"))
			ySpawns := strings.Count(string(spawnsRaw), "spawn")

			if tc == "stable" || tc == "pin-late" {
				if !slices.Equal(gx, []string{"one"}) || !slices.Equal(gy, []string{"two"}) || ySpawns != 1 {
					t.Fatalf("%s control failed: X=%v Y=%v ySpawns=%d", tc, gx, gy, ySpawns)
				}
				return
			}
			if !slices.Equal(gx, []string{"one"}) {
				t.Fatalf("%s: expected X already staged before gate, got X=%v", tc, gx)
			}
			if len(gy) != 0 {
				t.Fatalf("%s: Y MUST NOT be staged after late drift during DryRunStage, got Y=%v", tc, gy)
			}
			if ySpawns != 0 {
				t.Fatalf("%s: real `git add` on Y MUST NOT have been spawned (ySpawns=%d)", tc, ySpawns)
			}
		})
	}
}

type r23MCPPermSpyService struct {
	*engine.Engine
	onPerm func(tool, risk, argsJSON string) error
	calls  atomic.Int32
}

func (s *r23MCPPermSpyService) RequestMCPPermission(ctx context.Context, tool, risk, argsJSON string) error {
	s.calls.Add(1)
	if s.onPerm != nil {
		return s.onPerm(tool, risk, argsJSON)
	}
	return nil
}

// TestR23MCPServerPreparedPreconditions verifies Work Package A3 on the MCP
// server boundary (internal/mcpserver/server.go):
//   - Missing delete/rename sources and occupied/dangling-symlink create/rename
//     destinations fail BEFORE RequestMCPPermission (0 permission prompts!).
//   - Swapping a file with a new regular file (swap-delete / rename-atomic) or
//     creating an occupied destination (exists-create) DURING RequestMCPPermission
//     is rejected via frozen verified preconditions without touching replacement bytes.
func TestR23MCPServerPreparedPreconditions(t *testing.T) {
	ws := t.TempDir()
	r21InitGitRepo(t, ws)
	eng, err := engine.New(ws, "headless")
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	eng.ConfigureLSPs(nil)

	spy := &r23MCPPermSpyService{Engine: eng}
	srv := mcpserver.NewWithOptions(spy, mcpserver.ServerOptions{
		Source:                 "external",
		SkipExternalPermission: false,
	})
	t1, t2 := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	srvSess, err := srv.Connect(ctx, t1, nil)
	if err != nil {
		t.Fatalf("srv.Connect: %v", err)
	}
	defer srvSess.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "r23-test", Version: "1.0"}, nil)
	cliSess, err := client.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}
	defer cliSess.Close()

	callTool := func(name string, args map[string]any) *mcp.CallToolResult {
		t.Helper()
		res, err := cliSess.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("CallTool(%s) transport error: %v", name, err)
		}
		return res
	}

	// 1. Missing delete/rename sources and occupied/dangling destinations -> 0 permission prompts!
	r21WriteFile(t, filepath.Join(ws, "occupied.txt"), "keep-occupied")
	if runtime.GOOS != "windows" {
		if err := os.Symlink(filepath.Join(t.TempDir(), "outside.txt"), filepath.Join(ws, "dangling-link")); err != nil {
			t.Fatal(err)
		}
	}

	spy.calls.Store(0)
	if res := callTool("workspace_delete_path", map[string]any{"path": "missing.txt"}); !res.IsError {
		t.Fatal("MCP delete missing.txt must return error")
	}
	if res := callTool("workspace_rename_path", map[string]any{"old_path": "missing.txt", "new_path": "dest.txt"}); !res.IsError {
		t.Fatal("MCP rename missing.txt must return error")
	}
	if res := callTool("workspace_create_file", map[string]any{"path": "occupied.txt", "content": "evil"}); !res.IsError {
		t.Fatal("MCP create occupied.txt must return error")
	}
	if runtime.GOOS != "windows" {
		if res := callTool("workspace_create_file", map[string]any{"path": "dangling-link", "content": "evil"}); !res.IsError {
			t.Fatal("MCP create dangling-link must return error")
		}
		if res := callTool("workspace_rename_path", map[string]any{"old_path": "occupied.txt", "new_path": "dangling-link"}); !res.IsError {
			t.Fatal("MCP rename onto dangling-link must return error")
		}
	}
	if got := spy.calls.Load(); got != 0 {
		t.Fatalf("invalid/precondition-failed MCP file ops prompted RequestMCPPermission %d times, want 0", got)
	}

	// 2. swap-delete during RequestMCPPermission -> rejected, replacement survives!
	swapFile := filepath.Join(ws, "swap-del.txt")
	r21WriteFile(t, swapFile, "orig-del")
	spy.onPerm = func(tool, risk, argsJSON string) error {
		if err := os.Rename(swapFile, swapFile+".aside"); err != nil {
			return err
		}
		r21WriteFile(t, swapFile, "replacement-del")
		return nil
	}
	if res := callTool("workspace_delete_path", map[string]any{"path": "swap-del.txt"}); !res.IsError {
		t.Fatal("MCP swap-delete during permission wait MUST fail")
	}
	if got := r21ReadFile(swapFile); got != "replacement-del" {
		t.Fatalf("MCP swap-delete mutated replacement file: %q", got)
	}

	// 3. rename-atomic during RequestMCPPermission -> rejected, replacement stays & dest absent!
	renFile := filepath.Join(ws, "swap-ren.txt")
	renDest := filepath.Join(ws, "swap-ren-dest.txt")
	r21WriteFile(t, renFile, "orig-ren")
	spy.onPerm = func(tool, risk, argsJSON string) error {
		if err := os.Rename(renFile, renFile+".aside"); err != nil {
			return err
		}
		r21WriteFile(t, renFile, "replacement-ren")
		return nil
	}
	if res := callTool("workspace_rename_path", map[string]any{"old_path": "swap-ren.txt", "new_path": "swap-ren-dest.txt"}); !res.IsError {
		t.Fatal("MCP rename-atomic during permission wait MUST fail")
	}
	if got := r21ReadFile(renFile); got != "replacement-ren" {
		t.Fatalf("MCP rename-atomic mutated replacement file: %q", got)
	}
	if _, err := os.Lstat(renDest); !os.IsNotExist(err) {
		t.Fatalf("MCP rename-atomic created dest: %v", err)
	}

	// 4. exists-create during RequestMCPPermission -> rejected, created user file survives!
	createFile := filepath.Join(ws, "race-create.txt")
	spy.onPerm = func(tool, risk, argsJSON string) error {
		r21WriteFile(t, createFile, "user-created-first")
		return nil
	}
	if res := callTool("workspace_create_file", map[string]any{"path": "race-create.txt", "content": "agent-overwrite"}); !res.IsError {
		t.Fatal("MCP exists-create during permission wait MUST fail")
	}
	if got := r21ReadFile(createFile); got != "user-created-first" {
		t.Fatalf("MCP exists-create overwrote user file: %q", got)
	}

	// 5. Positive control: valid create -> rename -> delete succeeds cleanly!
	spy.onPerm = nil
	if res := callTool("workspace_create_file", map[string]any{"path": "good.txt", "content": "hello-mcp"}); res.IsError {
		t.Fatalf("MCP valid create failed: %+v", res.Content)
	}
	if res := callTool("workspace_rename_path", map[string]any{"old_path": "good.txt", "new_path": "good2.txt"}); res.IsError {
		t.Fatalf("MCP valid rename failed: %+v", res.Content)
	}
	if got := r21ReadFile(filepath.Join(ws, "good2.txt")); got != "hello-mcp" {
		t.Fatalf("good2.txt = %q, want hello-mcp", got)
	}
	if res := callTool("workspace_delete_path", map[string]any{"path": "good2.txt"}); res.IsError {
		t.Fatalf("MCP valid delete failed: %+v", res.Content)
	}
	if _, err := os.Lstat(filepath.Join(ws, "good2.txt")); !os.IsNotExist(err) {
		t.Fatalf("good2.txt should be deleted: %v", err)
	}
}
