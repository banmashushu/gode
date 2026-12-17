package mcpconfig

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFrozenPreviewPlanP0Gates(t *testing.T) {
	home := t.TempDir()
	proj := t.TempDir()

	// Pre-populate ~/.claude.json AND <proj>/.mcp.json with same server name "chowbus" (P0-2).
	if err := os.WriteFile(filepath.Join(home, ".claude.json"), []byte(`{
  "mcpServers": {
    "chowbus": { "type": "http", "url": "https://user.chowbus/mcp" }
  }
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj, ".mcp.json"), []byte(`{
  "mcpServers": {
    "chowbus": { "type": "http", "url": "https://project.chowbus/mcp" }
  }
}`), 0o644); err != nil {
		t.Fatal(err)
	}

	managed := map[string]ManagedServer{
		"m-safe": {
			ID:         "m-safe",
			ManagedRev: 3,
			ServerSpec: ServerSpec{
				Name:      "devops",
				Transport: TransportHTTP,
				URL:       "https://devops.example/mcp",
				AuthMode:  AuthEnvRef,
				Headers:   map[string]string{"Authorization": "Bearer ${DEVOPS_TOKEN}"},
			},
		},
		"m-secret": {
			ID:         "m-secret",
			ManagedRev: 1,
			ServerSpec: ServerSpec{
				Name:      "leaky",
				Transport: TransportHTTP,
				URL:       "https://mcp.example/v1?api_key=raw_secret_123",
				AuthMode:  AuthHeader,
				Headers:   map[string]string{"Authorization": "Bearer ${PREFIX}_raw"},
			},
		},
		"m-stdio-proj": {
			ID:         "m-stdio-proj",
			ManagedRev: 7,
			Provenance: &Provenance{
				FromScope:      ScopeProject,
				SourceFile:     filepath.Join(proj, ".mcp.json"),
				ProjectRoot:    proj,
				ExecCwd:        proj,
				ContentVersion: "cfg:abc123",
			},
			ServerSpec: ServerSpec{
				Name:      "local-db",
				Transport: TransportStdio,
				Command:   "node",
				Args:      []string{"./scripts/mcp.js", "--token", "secret_arg_val"},
				Env:       map[string]string{"DATABASE_URL": "postgres://u:secret_pw@localhost/db"},
			},
		},
		"m-collide-a": {
			ID:         "m-collide-a",
			ManagedRev: 1,
			ServerSpec: ServerSpec{Name: "dup", Transport: TransportHTTP, URL: "https://a.example/mcp"},
		},
		"m-collide-b": {
			ID:         "m-collide-b",
			ManagedRev: 1,
			ServerSpec: ServerSpec{Name: "dup", Transport: TransportHTTP, URL: "https://b.example/mcp"},
		},
	}

	// 1. P0-3: Pull + Forward for same ManagedID must block.
	pSplit, err := BuildFrozenPreviewPlan(home, proj, managed, []StagedOp{
		{ID: "pull-1", Action: ActionPull, ManagedID: "m-safe", TargetID: TargetClaudeUser, RawName: "chowbus"},
		{ID: "push-1", Action: ActionUpsert, ManagedID: "m-safe", ManagedRev: 3, TargetID: TargetCursorUser},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !pSplit.Blocked {
		t.Fatalf("expected pull+forward batch to be blocked")
	}

	// 2. P0-3: Physical node collision (two managed servers -> same filePath & rawName) must block.
	pCollide, err := BuildFrozenPreviewPlan(home, proj, managed, []StagedOp{
		{ID: "c1", Action: ActionUpsert, ManagedID: "m-collide-a", TargetID: TargetClaudeUser},
		{ID: "c2", Action: ActionUpsert, ManagedID: "m-collide-b", TargetID: TargetClaudeUser},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !pCollide.Blocked || pCollide.Rows[0].Status != RowBlocked || pCollide.Rows[1].Status != RowBlocked {
		t.Fatalf("expected physical node collision blocked, got %+v", pCollide)
	}

	// 3. P0-3: Missing remove must abort cleanly (RowBlocked), never turn into add.
	pMissing, err := BuildFrozenPreviewPlan(home, proj, managed, []StagedOp{
		{ID: "rm-miss", Action: ActionRemove, TargetID: TargetClaudeUser, RawName: "does-not-exist"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !pMissing.Blocked || pMissing.Rows[0].Status != RowBlocked {
		t.Fatalf("expected missing remove blocked, got %+v", pMissing.Rows[0])
	}

	// 4. P0-4: Project .mcp.json blocks plaintext/mixed credentials AND preview has zero plaintext.
	pCred, err := BuildFrozenPreviewPlan(home, proj, managed, []StagedOp{
		{ID: "cred-1", Action: ActionUpsert, ManagedID: "m-secret", TargetID: TargetClaudeProject},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !pCred.Blocked || len(pCred.Rows[0].CredentialIssues) < 2 {
		t.Fatalf("expected project credential whitelist block, got %+v", pCred.Rows[0])
	}
	if strings.Contains(pCred.Rows[0].AfterSnippet, "raw_secret_123") || strings.Contains(pCred.Rows[0].AfterSnippet, "${PREFIX}_raw") {
		t.Fatalf("preview AfterSnippet leaked plaintext secret:\n%s", pCred.Rows[0].AfterSnippet)
	}

	// 5. P0-6: Project STDIO -> Global target requires promotion confirmation bound to (ManagedRev, TargetID).
	pPromote, err := BuildFrozenPreviewPlan(home, proj, managed, []StagedOp{
		{ID: "prom-1", Action: ActionUpsert, ManagedID: "m-stdio-proj", ManagedRev: 7, TargetID: TargetCodexUser},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !pPromote.Blocked || pPromote.PendingConfirms != 1 || pPromote.Rows[0].Status != RowNeedsConfirm || !pPromote.Rows[0].RequiresPromoteConfirm {
		t.Fatalf("expected P0-6 promotion confirm gate, got plan=%+v row=%+v", pPromote, pPromote.Rows[0])
	}
	// PromoteSummary must mask secrets!
	if strings.Contains(strings.Join(pPromote.Rows[0].PromoteSummary.Args, " "), "secret_arg_val") ||
		strings.Contains(pPromote.Rows[0].PromoteSummary.Env["DATABASE_URL"], "secret_pw") {
		t.Fatalf("PromoteSummary leaked plaintext secret: %+v", pPromote.Rows[0].PromoteSummary)
	}
	// Wrong rev or wrong target must be rejected!
	if err := pPromote.ConfirmPromotion("prom-1", 6, TargetCodexUser); err == nil {
		t.Fatalf("expected stale rev confirmation to fail")
	}
	if err := pPromote.ConfirmPromotion("prom-1", 7, TargetClaudeUser); err == nil {
		t.Fatalf("expected mismatched target confirmation to fail")
	}
	// Exact (ManagedRev=7, TargetID=codex-user) confirmation unblocks the plan!
	if err := pPromote.ConfirmPromotion("prom-1", 7, TargetCodexUser); err != nil {
		t.Fatalf("valid ConfirmPromotion failed: %v", err)
	}
	if pPromote.Blocked || pPromote.PendingConfirms != 0 || pPromote.Rows[0].Status != RowReady {
		t.Fatalf("plan did not unblock after valid promotion confirmation: %+v", pPromote)
	}

	// 6. P0-2: Remove chowbus ONLY from claude-user, leaving claude-project chowbus completely untouched.
	backupDir := filepath.Join(t.TempDir(), "backups")
	pRemoveUser, err := BuildFrozenPreviewPlan(home, proj, managed, []StagedOp{
		{ID: "rm-user-cb", Action: ActionRemove, TargetID: TargetClaudeUser, RawName: "chowbus"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if pRemoveUser.Blocked {
		t.Fatalf("expected unblocked remove plan, got %+v", pRemoveUser.BlockReasons)
	}
	if _, err := ApplyFrozenPlan(pRemoveUser, ApplyOptions{BackupDir: backupDir}); err != nil {
		t.Fatalf("ApplyFrozenPlan remove user chowbus: %v", err)
	}
	userAfter, _ := os.ReadFile(filepath.Join(home, ".claude.json"))
	projAfter, _ := os.ReadFile(filepath.Join(proj, ".mcp.json"))
	if strings.Contains(string(userAfter), `"chowbus"`) {
		t.Fatalf("user chowbus was not removed")
	}
	if !strings.Contains(string(projAfter), "https://project.chowbus/mcp") {
		t.Fatalf("P0-2 violation: project chowbus was disturbed:\n%s", string(projAfter))
	}
}

func TestApplySingleFileMergeFrozenPayloadRetryAndConditionalRollback(t *testing.T) {
	home := t.TempDir()
	proj := t.TempDir()
	backupDir := filepath.Join(t.TempDir(), "backups")

	claudePath := filepath.Join(home, ".claude.json")
	codexPath := filepath.Join(home, ".codex", "config.toml")
	cursorPath := filepath.Join(home, ".cursor", "mcp.json") // does NOT exist yet!

	origClaude := "{\n  \"keep\": 9007199254740993,\n  \"mcpServers\": {\n    \"old\": { \"url\": \"https://old.example/mcp\" }\n  }\n}\n"
	origCodex := "# user codex\n[mcp_servers.existing]\nurl = \"https://existing.example/mcp\"\n"
	if err := os.WriteFile(claudePath, []byte(origClaude), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(codexPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(codexPath, []byte(origCodex), 0o644); err != nil {
		t.Fatal(err)
	}

	managed := map[string]ManagedServer{
		"m1": {
			ID:         "m1",
			ManagedRev: 1,
			ServerSpec: ServerSpec{Name: "svc-a", Transport: TransportHTTP, URL: "https://a.example/mcp"},
		},
		"m2": {
			ID:         "m2",
			ManagedRev: 1,
			ServerSpec: ServerSpec{Name: "svc-b", Transport: TransportHTTP, URL: "https://b.example/mcp"},
		},
	}

	// Stage TWO upserts + ONE remove against ~/.claude.json (must merge into ONE atomic commit),
	// PLUS one upsert to codex, PLUS one upsert creating cursor mcp.json for the first time!
	plan, err := BuildFrozenPreviewPlan(home, proj, managed, []StagedOp{
		{ID: "c-a", Action: ActionUpsert, ManagedID: "m1", TargetID: TargetClaudeUser},
		{ID: "c-b", Action: ActionUpsert, ManagedID: "m2", TargetID: TargetClaudeUser},
		{ID: "c-rm", Action: ActionRemove, TargetID: TargetClaudeUser, RawName: "old"},
		{ID: "x-a", Action: ActionUpsert, ManagedID: "m1", TargetID: TargetCodexUser},
		{ID: "cu-a", Action: ActionUpsert, ManagedID: "m1", TargetID: TargetCursorUser},
	})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Blocked {
		t.Fatalf("unexpected blocked plan: %+v", plan.BlockReasons)
	}

	// Mutate caller's managed map AFTER preview (P0-3: ApplyFrozenPlan must write frozen URL, not mutated URL!).
	mutated := managed["m1"]
	mutated.URL = "https://mutated-after-preview.invalid/mcp"
	managed["m1"] = mutated

	// Simulate external modification of codex config AFTER preview so Attempt 0 fails on codex only!
	externalCodex := origCodex + "\n# external edit before attempt 0\n"
	if err := os.WriteFile(codexPath, []byte(externalCodex), 0o644); err != nil {
		t.Fatal(err)
	}

	batch, applyErr := ApplyFrozenPlan(plan, ApplyOptions{BackupDir: backupDir})
	if applyErr == nil {
		t.Fatalf("expected partial failure due to externally modified codex file")
	}
	if len(batch.Attempts) != 1 {
		t.Fatalf("expected 1 attempt, got %d", len(batch.Attempts))
	}

	// Verify ~/.claude.json merged all 3 ops into ONE FileApplyRecord with frozen payload (not mutated URL!).
	var claudeRec, codexRec, cursorRec *FileApplyRecord
	for i := range batch.Attempts[0].Files {
		f := &batch.Attempts[0].Files[i]
		switch filepath.Base(f.FilePath) {
		case ".claude.json":
			claudeRec = f
		case "config.toml":
			codexRec = f
		case "mcp.json":
			cursorRec = f
		}
	}
	if claudeRec == nil || claudeRec.Status != FileApplySucceeded || len(claudeRec.RowOpIDs) != 3 {
		t.Fatalf("expected single merged claude commit with 3 row ops, got %+v", claudeRec)
	}
	if codexRec == nil || codexRec.Status != FileApplyFailed {
		t.Fatalf("expected codex to fail optimistic lock, got %+v", codexRec)
	}
	if cursorRec == nil || cursorRec.Status != FileApplySucceeded || cursorRec.ExistedBefore {
		t.Fatalf("expected cursor newly created (ExistedBefore=false), got %+v", cursorRec)
	}
	claudeNow, _ := os.ReadFile(claudePath)
	if strings.Contains(string(claudeNow), "mutated-after-preview") || !strings.Contains(string(claudeNow), "https://a.example/mcp") {
		t.Fatalf("frozen payload invariant violated:\n%s", string(claudeNow))
	}

	// Retry only codex with a fresh preview snapshot appended to the SAME batch (P0-5!).
	managedOrig := map[string]ManagedServer{
		"m1": {
			ID:         "m1",
			ManagedRev: 1,
			ServerSpec: ServerSpec{Name: "svc-a", Transport: TransportHTTP, URL: "https://a.example/mcp"},
		},
	}
	retryPlan, err := BuildFrozenPreviewPlan(home, proj, managedOrig, []StagedOp{
		{ID: "x-a-retry", Action: ActionUpsert, ManagedID: "m1", TargetID: TargetCodexUser},
	})
	if err != nil {
		t.Fatal(err)
	}
	batch, retryErr := ApplyFrozenPlan(retryPlan, ApplyOptions{
		BackupDir:     backupDir,
		ExistingBatch: batch,
	})
	if retryErr != nil {
		t.Fatalf("retry ApplyFrozenPlan failed: %v", retryErr)
	}
	if len(batch.Attempts) != 2 {
		t.Fatalf("expected 2 attempts in batch after retry, got %d", len(batch.Attempts))
	}

	// Now externally modify codexPath AFTER retry so RollbackBatch must SKIP codexPath
	// while still restoring ~/.claude.json and deleting newly-created ~/.cursor/mcp.json!
	codexExternalPost := string(mustReadFile(t, codexPath)) + "\n# post-apply user edit\n"
	if err := os.WriteFile(codexPath, []byte(codexExternalPost), 0o644); err != nil {
		t.Fatal(err)
	}

	report, rbErr := RollbackBatch(batch)
	if rbErr != nil {
		t.Fatalf("RollbackBatch failed: %v", rbErr)
	}
	byBase := map[string]RollbackFileResult{}
	for _, r := range report.Files {
		byBase[filepath.Base(r.FilePath)] = r
	}
	if byBase[".claude.json"].Status != RollbackRestored {
		t.Fatalf("expected claude restored, got %+v", byBase[".claude.json"])
	}
	if byBase["mcp.json"].Status != RollbackDeletedNewFile {
		t.Fatalf("expected cursor newly created file deleted, got %+v", byBase["mcp.json"])
	}
	if byBase["config.toml"].Status != RollbackSkippedChanged {
		t.Fatalf("expected externally modified codex skipped, got %+v", byBase["config.toml"])
	}

	// Verify exact disk states after conditional rollback.
	if got := string(mustReadFile(t, claudePath)); got != origClaude {
		t.Fatalf("claude.json not restored verbatim:\ngot:\n%s\nwant:\n%s", got, origClaude)
	}
	if _, err := os.Stat(cursorPath); !os.IsNotExist(err) {
		t.Fatalf("newly created cursor mcp.json should have been deleted on rollback")
	}
	if got := string(mustReadFile(t, codexPath)); got != codexExternalPost {
		t.Fatalf("externally modified codex config.toml was overwritten during rollback!")
	}
}

func mustReadFile(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	return b
}

func TestP0_2SymlinkEscapeRejectedInPreviewApplyAndRollback(t *testing.T) {
	home := t.TempDir()
	proj := t.TempDir()
	outside := t.TempDir()
	backupDir := filepath.Join(t.TempDir(), "backups")

	outsideFile := filepath.Join(outside, "victim.json")
	if err := os.WriteFile(outsideFile, []byte(`{"mcpServers":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	managed := map[string]ManagedServer{
		"m1": {
			ID:         "m1",
			ManagedRev: 1,
			ServerSpec: ServerSpec{Name: "devops", Transport: TransportHTTP, URL: "https://devops.example/mcp"},
		},
	}

	// 1. Project .mcp.json symlink -> outside.json MUST be rejected in preview!
	projMCP := filepath.Join(proj, ".mcp.json")
	if err := os.Symlink(outsideFile, projMCP); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	planPreview, err := BuildFrozenPreviewPlan(home, proj, managed, []StagedOp{
		{ID: "p1", Action: ActionUpsert, ManagedID: "m1", TargetID: TargetClaudeProject},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !planPreview.Blocked || planPreview.Rows[0].Status != RowBlocked {
		t.Fatalf("expected symlink .mcp.json blocked in preview, got %+v", planPreview)
	}
	if !strings.Contains(strings.Join(planPreview.Rows[0].BlockReasons, " "), ErrSymlinkOutOfBounds.Error()) {
		t.Fatalf("expected ErrSymlinkOutOfBounds reason, got %+v", planPreview.Rows[0].BlockReasons)
	}
	_ = os.Remove(projMCP)

	// 2. User target symlink (~/.claude.json -> outside.json) MUST be rejected in preview!
	claudeUserLink := filepath.Join(home, ".claude.json")
	if err := os.Symlink(outsideFile, claudeUserLink); err != nil {
		t.Fatal(err)
	}
	planUser, err := BuildFrozenPreviewPlan(home, proj, managed, []StagedOp{
		{ID: "u1", Action: ActionUpsert, ManagedID: "m1", TargetID: TargetClaudeUser},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !planUser.Blocked || !strings.Contains(strings.Join(planUser.Rows[0].BlockReasons, " "), ErrSymlinkOutOfBounds.Error()) {
		t.Fatalf("expected user symlink escape blocked in preview, got %+v", planUser.Rows[0])
	}
	_ = os.Remove(claudeUserLink)

	// 3. Symlink swapped in BETWEEN preview and apply MUST be rejected in ApplyFrozenPlan!
	planClean, err := BuildFrozenPreviewPlan(home, proj, managed, []StagedOp{
		{ID: "p2", Action: ActionUpsert, ManagedID: "m1", TargetID: TargetClaudeProject},
	})
	if err != nil || planClean.Blocked {
		t.Fatalf("expected clean preview for non-existent .mcp.json, got err=%v plan=%+v", err, planClean)
	}
	if err := os.Symlink(outsideFile, projMCP); err != nil {
		t.Fatal(err)
	}
	if _, applyErr := ApplyFrozenPlan(planClean, ApplyOptions{BackupDir: backupDir}); !errors.Is(applyErr, ErrSymlinkOutOfBounds) {
		t.Fatalf("expected ErrSymlinkOutOfBounds when .mcp.json swapped to symlink before apply, got %v", applyErr)
	}
	if got := string(mustReadFile(t, outsideFile)); got != `{"mcpServers":{}}` {
		t.Fatalf("outside victim file was modified via symlink: %s", got)
	}
	_ = os.Remove(projMCP)

	// 4. Symlink swapped in BETWEEN apply and rollback MUST be rejected in RollbackBatch!
	planGood, err := BuildFrozenPreviewPlan(home, proj, managed, []StagedOp{
		{ID: "p3", Action: ActionUpsert, ManagedID: "m1", TargetID: TargetClaudeProject},
	})
	if err != nil || planGood.Blocked {
		t.Fatalf("clean preview failed: err=%v plan=%+v", err, planGood)
	}
	batch, err := ApplyFrozenPlan(planGood, ApplyOptions{BackupDir: backupDir})
	if err != nil {
		t.Fatalf("ApplyFrozenPlan failed: %v", err)
	}
	appliedBytes := mustReadFile(t, projMCP)
	// Replace <proj>/.mcp.json with symlink to outsideFile containing matching bytes.
	if err := os.WriteFile(outsideFile, appliedBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(projMCP); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, projMCP); err != nil {
		t.Fatal(err)
	}
	rbReport, rbErr := RollbackBatch(batch)
	if !errors.Is(rbErr, ErrSymlinkOutOfBounds) {
		t.Fatalf("expected RollbackBatch to reject symlink with ErrSymlinkOutOfBounds, got report=%+v err=%v", rbReport, rbErr)
	}
	if _, statErr := os.Stat(outsideFile); statErr != nil {
		t.Fatalf("outside victim file was removed/damaged during symlink rollback: %v", statErr)
	}
}

func TestP0_3ConflictDefaultSkipJSONMergeCodexSSEAndRemoveSimulation(t *testing.T) {
	home := t.TempDir()
	proj := t.TempDir()
	backupDir := filepath.Join(t.TempDir(), "backups")

	claudePath := filepath.Join(home, ".claude.json")
	origClaude := `{
  "mcpServers": {
    "demo": {
      "type": "http",
      "url": "https://old.example/mcp",
      "timeout": 30000,
      "disabled": false,
      "alwaysAllow": ["search"]
    }
  }
}`
	if err := os.WriteFile(claudePath, []byte(origClaude), 0o644); err != nil {
		t.Fatal(err)
	}

	managed := map[string]ManagedServer{
		"m-http": {
			ID:         "m-http",
			ManagedRev: 2,
			ServerSpec: ServerSpec{Name: "demo", Transport: TransportHTTP, URL: "https://new.example/mcp"},
		},
		"m-stdio": {
			ID:         "m-stdio",
			ManagedRev: 3,
			ServerSpec: ServerSpec{Name: "demo", Transport: TransportStdio, Command: "npx", Args: []string{"-y", "@demo/mcp"}},
		},
		"m-sse": {
			ID:         "m-sse",
			ManagedRev: 1,
			ServerSpec: ServerSpec{Name: "stream", Transport: TransportSSE, URL: "https://sse.example/sse"},
		},
	}

	// 1. Default AllowOverwrite=false on conflict MUST block with DefaultSkipped=true and NEVER overwrite!
	pDefault, err := BuildFrozenPreviewPlan(home, proj, managed, []StagedOp{
		{ID: "up-1", Action: ActionUpsert, ManagedID: "m-http", TargetID: TargetClaudeUser},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !pDefault.Blocked || len(pDefault.Rows) != 1 {
		t.Fatalf("expected default conflict blocked, got %+v", pDefault)
	}
	r0 := pDefault.Rows[0]
	if r0.Status != RowBlocked || !r0.Conflict || !r0.DefaultSkipped {
		t.Fatalf("expected RowBlocked+Conflict+DefaultSkipped, got %+v", r0)
	}
	if !strings.Contains(strings.Join(r0.BlockReasons, " "), blockReasonConflictDefaultSkip) {
		t.Fatalf("expected conflict default skip reason, got %+v", r0.BlockReasons)
	}
	// Diff snippets MUST preserve unmodeled fields so preview matches actual merge!
	for _, snippet := range []string{r0.BeforeSnippet, r0.AfterSnippet} {
		for _, field := range []string{`"timeout": 30000`, `"disabled": false`, `"alwaysAllow"`} {
			if !strings.Contains(snippet, field) {
				t.Fatalf("preview snippet missing preserved field %q:\n%s", field, snippet)
			}
		}
	}
	if _, applyErr := ApplyFrozenPlan(pDefault, ApplyOptions{BackupDir: backupDir}); applyErr == nil {
		t.Fatalf("ApplyFrozenPlan must refuse default-skipped conflict plan")
	}

	// 2. Explicit AllowOverwrite=true succeeds and preserves timeout/disabled/alwaysAllow while updating URL!
	pOverwrite, err := BuildFrozenPreviewPlan(home, proj, managed, []StagedOp{
		{ID: "up-2", Action: ActionUpsert, ManagedID: "m-http", TargetID: TargetClaudeUser, AllowOverwrite: true},
	})
	if err != nil || pOverwrite.Blocked || pOverwrite.Rows[0].Status != RowReady || !pOverwrite.Rows[0].Conflict || pOverwrite.Rows[0].DefaultSkipped {
		t.Fatalf("expected unblocked overwrite plan, got err=%v plan=%+v row=%+v", err, pOverwrite, pOverwrite.Rows[0])
	}
	if _, err := ApplyFrozenPlan(pOverwrite, ApplyOptions{BackupDir: backupDir}); err != nil {
		t.Fatalf("ApplyFrozenPlan overwrite failed: %v", err)
	}
	diskRoot, err := decodeStrictJSONObject(mustReadFile(t, claudePath))
	if err != nil {
		t.Fatal(err)
	}
	demoDisk := diskRoot["mcpServers"].(map[string]any)["demo"].(map[string]any)
	if demoDisk["url"] != "https://new.example/mcp" || !deepEqualJSON(demoDisk["timeout"], json.Number("30000")) || demoDisk["disabled"] != false {
		t.Fatalf("committed JSON did not preserve unmodeled fields: %+v", demoDisk)
	}

	// 3. Switch HTTP -> STDIO with AllowOverwrite=true drops stale url/type and keeps timeout/disabled!
	pStdio, err := BuildFrozenPreviewPlan(home, proj, managed, []StagedOp{
		{ID: "up-3", Action: ActionUpsert, ManagedID: "m-stdio", TargetID: TargetClaudeUser, AllowOverwrite: true},
	})
	if err != nil || pStdio.Blocked {
		t.Fatalf("expected unblocked HTTP->STDIO overwrite plan, got err=%v plan=%+v", err, pStdio)
	}
	if strings.Contains(pStdio.Rows[0].AfterSnippet, `"url"`) || !strings.Contains(pStdio.Rows[0].AfterSnippet, `"timeout": 30000`) {
		t.Fatalf("HTTP->STDIO AfterSnippet did not reflect merged object:\n%s", pStdio.Rows[0].AfterSnippet)
	}
	if _, err := ApplyFrozenPlan(pStdio, ApplyOptions{BackupDir: backupDir}); err != nil {
		t.Fatalf("ApplyFrozenPlan HTTP->STDIO failed: %v", err)
	}
	diskRoot2, err := decodeStrictJSONObject(mustReadFile(t, claudePath))
	if err != nil {
		t.Fatal(err)
	}
	demoDisk2 := diskRoot2["mcpServers"].(map[string]any)["demo"].(map[string]any)
	if _, hasURL := demoDisk2["url"]; hasURL {
		t.Fatalf("stale url survived HTTP->STDIO: %+v", demoDisk2)
	}
	if _, hasType := demoDisk2["type"]; hasType {
		t.Fatalf("stale type survived HTTP->STDIO: %+v", demoDisk2)
	}
	if demoDisk2["command"] != "npx" || !deepEqualJSON(demoDisk2["timeout"], json.Number("30000")) || demoDisk2["disabled"] != false {
		t.Fatalf("HTTP->STDIO merged entry unexpected: %+v", demoDisk2)
	}

	// 4. Codex SSE MUST be blocked inside BuildFrozenPreviewPlan!
	pSSE, err := BuildFrozenPreviewPlan(home, proj, managed, []StagedOp{
		{ID: "sse-1", Action: ActionUpsert, ManagedID: "m-sse", TargetID: TargetCodexUser},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !pSSE.Blocked || pSSE.Rows[0].Status != RowBlocked || !strings.Contains(strings.Join(pSSE.Rows[0].BlockReasons, " "), blockReasonCodexSSEUnsupported) {
		t.Fatalf("expected Codex SSE blocked in preview, got %+v", pSSE.Rows[0])
	}

	// 5. ActionRemove pre-simulates against actual file bytes and catches unsupported TOML inline table at preview time!
	codexDir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codexDir, "config.toml"), []byte("mcp_servers = { demo = { url = \"https://x.example/mcp\" } }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pRemoveInline, err := BuildFrozenPreviewPlan(home, proj, managed, []StagedOp{
		{ID: "rm-inline", Action: ActionRemove, TargetID: TargetCodexUser, RawName: "demo"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !pRemoveInline.Blocked || pRemoveInline.Rows[0].Status != RowBlocked {
		t.Fatalf("expected ActionRemove on unsupported inline TOML table to block at preview time, got %+v", pRemoveInline.Rows[0])
	}
}

func TestP0_5ClaudeReversePullFreezesUserOnlyAndBlocksMultiSourcePull(t *testing.T) {
	home := t.TempDir()
	proj := t.TempDir()

	// ~/.claude.json has BOTH user-level AND project-local "shared" with DIFFERENT URLs!
	claudeJSON := `{
  "mcpServers": {
    "shared": { "type": "http", "url": "https://user-top.example/mcp", "headers": { "Authorization": "Bearer ${USER_TOP_TOKEN}" } },
    "shared-secret": { "type": "http", "url": "https://user-secret.example/mcp", "headers": { "Authorization": "Bearer TOP_SECRET_999" } }
  },
  "projects": {
    ` + formatTOMLString(proj) + `: {
      "mcpServers": {
        "shared": { "type": "http", "url": "https://local-proj.example/mcp" }
      }
    }
  }
}`
	if err := os.WriteFile(filepath.Join(home, ".claude.json"), []byte(claudeJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj, ".mcp.json"), []byte(`{
  "mcpServers": {
    "shared": { "type": "http", "url": "https://proj-file.example/mcp" }
  }
}`), 0o644); err != nil {
		t.Fatal(err)
	}

	// Verify discovery assigns TargetClaudeLocal to local and TargetClaudeUser exclusively to user.
	nodes, errs := DiscoverLocalConfigs(home, proj)
	if len(errs) != 0 {
		t.Fatalf("DiscoverLocalConfigs errors: %v", errs)
	}
	userTargetHits := 0
	localTargetHits := 0
	for _, n := range nodes {
		if n.RawName != "shared" {
			continue
		}
		if n.TargetID == TargetClaudeUser {
			userTargetHits++
			if n.Scope != ScopeUser || n.URL != "https://user-top.example/mcp" {
				t.Fatalf("TargetClaudeUser matched non-user node: %+v", n)
			}
		}
		if n.TargetID == TargetClaudeLocal {
			localTargetHits++
			if n.Scope != ScopeLocal || n.URL != "https://local-proj.example/mcp" {
				t.Fatalf("TargetClaudeLocal matched non-local node: %+v", n)
			}
		}
	}
	if userTargetHits != 1 || localTargetHits != 1 {
		t.Fatalf("expected 1 user and 1 local target hit, got user=%d local=%d", userTargetHits, localTargetHits)
	}

	managed := map[string]ManagedServer{
		"m-shared": {
			ID:         "m-shared",
			ManagedRev: 4,
			ServerSpec: ServerSpec{
				Name:      "shared",
				Transport: TransportHTTP,
				URL:       "https://managed-current.example/mcp",
			},
		},
	}

	// 1. Pulling from TargetClaudeUser MUST freeze ONLY the top-level user URL (never local!),
	// show current managed in BeforeSnippet and pulled target in AfterSnippet (masked!).
	pPull, err := BuildFrozenPreviewPlan(home, proj, managed, []StagedOp{
		{ID: "pull-user", Action: ActionPull, ManagedID: "m-shared", ManagedRev: 4, TargetID: TargetClaudeUser, RawName: "shared"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if pPull.Blocked || len(pPull.Rows) != 1 {
		t.Fatalf("expected unblocked single pull plan, got %+v", pPull)
	}
	row := pPull.Rows[0]
	if row.PulledSpec == nil || row.PulledSpec.URL != "https://user-top.example/mcp" {
		t.Fatalf("expected PulledSpec URL from top-level user scope, got %+v", row.PulledSpec)
	}
	if row.PulledScope != ScopeUser || row.PulledProvenance == nil || row.PulledProvenance.FromScope != ScopeUser {
		t.Fatalf("expected ScopeUser provenance, got scope=%q prov=%+v", row.PulledScope, row.PulledProvenance)
	}
	if !strings.Contains(row.BeforeSnippet, "https://managed-current.example/mcp") {
		t.Fatalf("BeforeSnippet should show current managed server:\n%s", row.BeforeSnippet)
	}
	if !strings.Contains(row.AfterSnippet, "https://user-top.example/mcp") {
		t.Fatalf("AfterSnippet should show pulled target server:\n%s", row.AfterSnippet)
	}

	// 1b. P2 #1: Pulling a server with raw plaintext credentials MUST be blocked at preview time
	// with CredentialIssues AND still mask all secrets in snippets and JSON output!
	pSecretPull, err := BuildFrozenPreviewPlan(home, proj, managed, []StagedOp{
		{ID: "pull-secret", Action: ActionPull, ManagedID: "m-shared", ManagedRev: 4, TargetID: TargetClaudeUser, RawName: "shared-secret"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !pSecretPull.Blocked || len(pSecretPull.Rows) != 1 {
		t.Fatalf("expected plaintext-credential pull blocked at preview time, got %+v", pSecretPull)
	}
	sRow := pSecretPull.Rows[0]
	if sRow.Status != RowBlocked || len(sRow.CredentialIssues) == 0 {
		t.Fatalf("expected RowBlocked with CredentialIssues for plaintext pull, got %+v", sRow)
	}
	if !strings.Contains(strings.Join(sRow.BlockReasons, " "), blockReasonPullPlaintextCredential) {
		t.Fatalf("expected plaintext pull block reason, got %+v", sRow.BlockReasons)
	}
	if strings.Contains(sRow.AfterSnippet, "TOP_SECRET_999") || strings.Contains(sRow.BeforeSnippet, "TOP_SECRET_999") {
		t.Fatalf("pull snippets leaked plaintext secret!")
	}
	// JSON serialization of plan must never leak PulledSpec plaintext secrets!
	planJSON, err := json.Marshal(pSecretPull)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(planJSON), "TOP_SECRET_999") {
		t.Fatalf("json.Marshal(plan) leaked pulled plaintext secret!")
	}

	// 2. Multiple ActionPull rows targeting the SAME ManagedID MUST block all of them!
	pMultiPull, err := BuildFrozenPreviewPlan(home, proj, managed, []StagedOp{
		{ID: "pull-u", Action: ActionPull, ManagedID: "m-shared", ManagedRev: 4, TargetID: TargetClaudeUser, RawName: "shared"},
		{ID: "pull-p", Action: ActionPull, ManagedID: "m-shared", ManagedRev: 4, TargetID: TargetClaudeProject, RawName: "shared"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !pMultiPull.Blocked || len(pMultiPull.Rows) != 2 {
		t.Fatalf("expected multi-source pull blocked, got %+v", pMultiPull)
	}
	for i, r := range pMultiPull.Rows {
		if r.Status != RowBlocked || !strings.Contains(strings.Join(r.BlockReasons, " "), blockReasonMultiSourcePull) {
			t.Fatalf("row %d expected multi-source pull block, got %+v", i, r)
		}
	}
}

func TestP0_6StrictRetryBindingBatchPreservationAndReplacedUnverified(t *testing.T) {
	home := t.TempDir()
	proj := t.TempDir()
	backupDir := filepath.Join(t.TempDir(), "backups")

	claudePath := filepath.Join(home, ".claude.json")
	codexPath := filepath.Join(home, ".codex", "config.toml")
	if err := os.WriteFile(claudePath, []byte(`{"mcpServers":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(codexPath), 0o755); err != nil {
		t.Fatal(err)
	}
	origCodex := "# orig codex\n[mcp_servers.keep]\nurl = \"https://keep.example/mcp\"\n"
	if err := os.WriteFile(codexPath, []byte(origCodex), 0o644); err != nil {
		t.Fatal(err)
	}

	managed := map[string]ManagedServer{
		"m1": {
			ID:         "m1",
			ManagedRev: 1,
			ServerSpec: ServerSpec{Name: "svc-a", Transport: TransportHTTP, URL: "https://a.example/mcp"},
		},
		"m2": {
			ID:         "m2",
			ManagedRev: 1,
			ServerSpec: ServerSpec{Name: "svc-b", Transport: TransportHTTP, URL: "https://b.example/mcp"},
		},
	}

	// Build plan A targeting Claude + Codex; externally modify Codex before apply so Claude succeeds and Codex fails!
	planA, err := BuildFrozenPreviewPlan(home, proj, managed, []StagedOp{
		{ID: "op-claude", Action: ActionUpsert, ManagedID: "m1", ManagedRev: 1, TargetID: TargetClaudeUser},
		{ID: "op-codex", Action: ActionUpsert, ManagedID: "m1", ManagedRev: 1, TargetID: TargetCodexUser},
	})
	if err != nil || planA.Blocked {
		t.Fatalf("planA failed: err=%v plan=%+v", err, planA)
	}
	if err := os.WriteFile(codexPath, []byte(origCodex+"# concurrent edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	batchA, applyErr := ApplyFrozenPlan(planA, ApplyOptions{BackupDir: backupDir})
	if applyErr == nil || batchA == nil {
		t.Fatalf("expected partial failure batch, got batch=%v err=%v", batchA, applyErr)
	}
	if len(batchA.FailedOpIDs) != 1 || batchA.FailedOpIDs[0] != "op-codex" {
		t.Fatalf("expected FailedOpIDs=[op-codex], got %+v", batchA.FailedOpIDs)
	}
	if len(batchA.AppliedNodes) != 1 || batchA.AppliedNodes[0].TargetID != TargetClaudeUser || batchA.AppliedNodes[0].RawName != "svc-a" {
		t.Fatalf("expected AppliedNodes to record claude svc-a, got %+v", batchA.AppliedNodes)
	}

	// 1. Passing nil or blocked plan with ExistingBatch MUST return (batchA, err) — NEVER (nil, err)!
	gotNil, errNil := ApplyFrozenPlan(nil, ApplyOptions{BackupDir: backupDir, ExistingBatch: batchA})
	if errNil == nil || gotNil != batchA {
		t.Fatalf("nil retry plan lost ExistingBatch: got=%v err=%v", gotNil, errNil)
	}
	blockedPlan, _ := BuildFrozenPreviewPlan(home, proj, managed, []StagedOp{
		{ID: "rm-miss", Action: ActionRemove, TargetID: TargetCodexUser, RawName: "nonexistent"},
	})
	gotBlocked, errBlocked := ApplyFrozenPlan(blockedPlan, ApplyOptions{BackupDir: backupDir, ExistingBatch: batchA})
	if errBlocked == nil || gotBlocked != batchA || len(batchA.Attempts) != 1 {
		t.Fatalf("blocked retry plan corrupted ExistingBatch: got=%v attempts=%d err=%v", gotBlocked, len(batchA.Attempts), errBlocked)
	}

	// 2. Unrelated plan B targeting SAME file (codex/config.toml) but DIFFERENT server (svc-b) MUST be rejected!
	planSameFileDiffSvc, err := BuildFrozenPreviewPlan(home, proj, managed, []StagedOp{
		{ID: "op-b", Action: ActionUpsert, ManagedID: "m2", ManagedRev: 1, TargetID: TargetCodexUser},
	})
	if err != nil || planSameFileDiffSvc.Blocked {
		t.Fatalf("planSameFileDiffSvc failed: %v", err)
	}
	gotSameFile, errSameFile := ApplyFrozenPlan(planSameFileDiffSvc, ApplyOptions{BackupDir: backupDir, ExistingBatch: batchA})
	if errSameFile == nil || gotSameFile != batchA || len(batchA.Attempts) != 1 {
		t.Fatalf("unrelated same-file plan must be rejected and preserve batchA: got=%v attempts=%d err=%v", gotSameFile, len(batchA.Attempts), errSameFile)
	}
	if strings.Contains(string(mustReadFile(t, codexPath)), "svc-b") {
		t.Fatalf("unrelated svc-b was written to codex config!")
	}

	// 3. Unrelated plan targeting DIFFERENT file (cursor) MUST be rejected without empty attempt!
	planDiffFile, err := BuildFrozenPreviewPlan(home, proj, managed, []StagedOp{
		{ID: "op-cur", Action: ActionUpsert, ManagedID: "m1", ManagedRev: 1, TargetID: TargetCursorUser},
	})
	if err != nil || planDiffFile.Blocked {
		t.Fatalf("planDiffFile failed: %v", err)
	}
	gotDiffFile, errDiffFile := ApplyFrozenPlan(planDiffFile, ApplyOptions{BackupDir: backupDir, ExistingBatch: batchA})
	if errDiffFile == nil || gotDiffFile != batchA || len(batchA.Attempts) != 1 {
		t.Fatalf("unrelated diff-file plan must be rejected: got=%v attempts=%d err=%v", gotDiffFile, len(batchA.Attempts), errDiffFile)
	}

	// 4. BuildRetryPlanForBatch builds a fresh frozen plan containing ONLY the exact failed codex op!
	retryPlan, err := BuildRetryPlanForBatch(home, proj, managed, batchA, planA)
	if err != nil {
		t.Fatalf("BuildRetryPlanForBatch failed: %v", err)
	}
	if retryPlan.Blocked || retryPlan.RetryOfBatchID != batchA.BatchID || len(retryPlan.Rows) != 1 {
		t.Fatalf("unexpected retryPlan: %+v", retryPlan)
	}
	if retryPlan.Rows[0].TargetID != TargetCodexUser || retryPlan.Rows[0].RawName != "svc-a" || retryPlan.Rows[0].ManagedID != "m1" {
		t.Fatalf("retryPlan targeted wrong row: %+v", retryPlan.Rows[0])
	}
	batchAfterRetry, retryErr := ApplyFrozenPlan(retryPlan, ApplyOptions{BackupDir: backupDir, ExistingBatch: batchA})
	if retryErr != nil || batchAfterRetry != batchA || len(batchA.Attempts) != 2 {
		t.Fatalf("valid retry failed: err=%v attempts=%d", retryErr, len(batchA.Attempts))
	}
	if len(batchA.FailedOpIDs) != 0 {
		t.Fatalf("expected zero remaining FailedOpIDs after retry, got %+v", batchA.FailedOpIDs)
	}
	// RollbackBatch after retry restores BOTH Claude (Attempt 0) and Codex (Attempt 1)!
	rbRep, rbErr := RollbackBatch(batchA)
	if rbErr != nil || len(rbRep.Files) != 2 {
		t.Fatalf("RollbackBatch after retry failed: rep=%+v err=%v", rbRep, rbErr)
	}
	for _, rf := range rbRep.Files {
		if rf.Status != RollbackRestored {
			t.Fatalf("expected RollbackRestored for %s, got %+v", rf.FilePath, rf)
		}
	}

	// 5. FileApplyReplacedUnverified: simulate post-rename read-back error -> backup preserved,
	// blind replay refused, and conditional rollback recovers original once read-back succeeds!
	unvPlan, err := BuildFrozenPreviewPlan(home, proj, managed, []StagedOp{
		{ID: "unv-1", Action: ActionUpsert, ManagedID: "m2", ManagedRev: 1, TargetID: TargetClaudeUser},
	})
	if err != nil || unvPlan.Blocked {
		t.Fatalf("unvPlan failed: err=%v plan=%+v", err, unvPlan)
	}
	origHook := postReplaceReadVersionHook
	postReplaceReadVersionHook = func(string) (FileVersion, error) {
		return FileVersion{}, errors.New("simulated EIO on read-back")
	}
	unvBatch, unvErr := ApplyFrozenPlan(unvPlan, ApplyOptions{BackupDir: backupDir})
	postReplaceReadVersionHook = origHook

	if unvErr == nil || unvBatch == nil || len(unvBatch.Attempts) != 1 || len(unvBatch.Attempts[0].Files) != 1 {
		t.Fatalf("expected replaced_unverified error and batch record, got batch=%+v err=%v", unvBatch, unvErr)
	}
	rec := unvBatch.Attempts[0].Files[0]
	if rec.Status != FileApplyReplacedUnverified {
		t.Fatalf("expected FileApplyReplacedUnverified, got %q (err=%s)", rec.Status, rec.Error)
	}
	if rec.BackupPath == "" || rec.CandidateSHA256 == "" {
		t.Fatalf("expected intact backup path and CandidateSHA256, got %+v", rec)
	}
	if _, statErr := os.Stat(rec.BackupPath); statErr != nil {
		t.Fatalf("backup file missing for replaced_unverified record: %v", statErr)
	}
	// Blind retry MUST be refused!
	if _, retryBuildErr := BuildRetryPlanForBatch(home, proj, managed, unvBatch, unvPlan); retryBuildErr == nil {
		t.Fatalf("BuildRetryPlanForBatch must refuse replaced_unverified batch")
	}
	// Conditional rollback verifies disk matches CandidateSHA256 and restores original!
	rbUnv, rbUnvErr := RollbackBatch(unvBatch)
	if rbUnvErr != nil || len(rbUnv.Files) != 1 || rbUnv.Files[0].Status != RollbackRestored {
		t.Fatalf("RollbackBatch for replaced_unverified failed: rep=%+v err=%v", rbUnv, rbUnvErr)
	}
	if got := string(mustReadFile(t, claudePath)); got != `{"mcpServers":{}}` {
		t.Fatalf("claude.json not restored from replaced_unverified backup: %s", got)
	}
}

func TestP1_2OAuthServerSyncRediscoverAndRepreviewZeroConflict(t *testing.T) {
	home := t.TempDir()
	proj := t.TempDir()
	backupDir := filepath.Join(t.TempDir(), "backups")

	oauthSrv := ManagedServer{
		ID:         "m-oauth",
		ManagedRev: 1,
		ServerSpec: ServerSpec{
			Name:      "linear",
			Transport: TransportHTTP,
			URL:       "https://mcp.linear.app/mcp",
			AuthMode:  AuthOAuth,
		},
	}
	managed := map[string]ManagedServer{"m-oauth": oauthSrv}
	targets := []TargetID{TargetClaudeUser, TargetCodexUser, TargetCursorUser, TargetAntigravityUser}

	var ops []StagedOp
	for _, tid := range targets {
		ops = append(ops, StagedOp{
			ID:        "sync-" + string(tid),
			Action:    ActionUpsert,
			ManagedID: "m-oauth",
			TargetID:  tid,
		})
	}
	plan, err := BuildFrozenPreviewPlan(home, proj, managed, ops)
	if err != nil || plan.Blocked {
		t.Fatalf("initial OAuth sync preview failed: err=%v plan=%+v", err, plan)
	}
	if _, err := ApplyFrozenPlan(plan, ApplyOptions{BackupDir: backupDir}); err != nil {
		t.Fatalf("initial OAuth sync apply failed: %v", err)
	}

	// Re-discover across all 4 clients and verify ConfigDigest & CredentialDigest match identically!
	nodes, errs := DiscoverLocalConfigs(home, proj)
	if len(errs) != 0 {
		t.Fatalf("DiscoverLocalConfigs errors: %v", errs)
	}
	wantCfgDigest := ComputeConfigDigest(oauthSrv.ServerSpec.Normalized())
	wantCredDigest := ComputeCredentialDigest(oauthSrv.ServerSpec.Normalized())
	if len(nodes) != 4 {
		t.Fatalf("expected 4 discovered nodes across clients, got %d: %+v", len(nodes), nodes)
	}
	for _, n := range nodes {
		if n.ConfigDigest != wantCfgDigest || n.CredentialDigest != wantCredDigest {
			t.Fatalf("OAuth node %s digest mismatch (would cause false conflict!): got (%s, %s), want (%s, %s)",
				n.TargetID, n.ConfigDigest, n.CredentialDigest, wantCfgDigest, wantCredDigest)
		}
	}

	// Re-previewing all 4 targets MUST produce RowNoOp with zero conflicts!
	replan, err := BuildFrozenPreviewPlan(home, proj, managed, ops)
	if err != nil {
		t.Fatal(err)
	}
	if replan.Blocked || replan.HasChanges {
		t.Fatalf("expected zero-diff OAuth re-preview, got blocked=%v hasChanges=%v reasons=%v",
			replan.Blocked, replan.HasChanges, replan.BlockReasons)
	}
	for _, r := range replan.Rows {
		if r.Status != RowNoOp || r.Conflict {
			t.Fatalf("OAuth re-preview row %s expected RowNoOp/no-conflict, got %+v", r.TargetID, r)
		}
	}
}

func TestR1RetryLocksExpectedTargetDigestAndAlreadySatisfiedNoOp(t *testing.T) {
	t.Run("remove revoked when target content changed A->B", func(t *testing.T) {
		home := t.TempDir()
		proj := t.TempDir()
		backupDir := filepath.Join(t.TempDir(), "backups")
		claudePath := filepath.Join(home, ".claude.json")

		origA := `{"mcpServers":{"demo":{"type":"http","url":"https://a.example/mcp"}}}`
		if err := os.WriteFile(claudePath, []byte(origA), 0o644); err != nil {
			t.Fatal(err)
		}
		expectedDigestA := ComputeConfigDigest(ServerSpec{Name: "demo", Transport: TransportHTTP, URL: "https://a.example/mcp"})

		plan, err := BuildFrozenPreviewPlan(home, proj, nil, []StagedOp{
			{ID: "rm-demo", Action: ActionRemove, TargetID: TargetClaudeUser, RawName: "demo"},
		})
		if err != nil || plan.Blocked {
			t.Fatalf("initial remove preview failed: err=%v plan=%+v", err, plan)
		}
		if plan.Rows[0].ExpectedTargetDigest != expectedDigestA {
			t.Fatalf("ExpectedTargetDigest = %q, want %q", plan.Rows[0].ExpectedTargetDigest, expectedDigestA)
		}

		// External edit changes demo URL from A -> B before Attempt 0 runs.
		extB := `{"mcpServers":{"demo":{"type":"http","url":"https://b.example/mcp"}}}`
		if err := os.WriteFile(claudePath, []byte(extB), 0o644); err != nil {
			t.Fatal(err)
		}

		batch, applyErr := ApplyFrozenPlan(plan, ApplyOptions{BackupDir: backupDir})
		if applyErr == nil || batch == nil {
			t.Fatalf("expected optimistic lock failure, got batch=%v err=%v", batch, applyErr)
		}
		if len(batch.Attempts[0].Files[0].AppliedNodes) != 1 || batch.Attempts[0].Files[0].AppliedNodes[0].ExpectedTargetDigest != expectedDigestA {
			t.Fatalf("AppliedNodeRef did not preserve ExpectedTargetDigest: %+v", batch.Attempts[0].Files[0].AppliedNodes)
		}

		// Retry MUST revoke the old remove decision, show B in BeforeSnippet, and block for re-confirmation!
		retryPlan, err := BuildRetryPlanForBatch(home, proj, nil, batch, plan)
		if err != nil {
			t.Fatalf("BuildRetryPlanForBatch failed: %v", err)
		}
		if !retryPlan.Blocked || len(retryPlan.Rows) != 1 {
			t.Fatalf("expected blocked retry plan when target changed A->B, got %+v", retryPlan)
		}
		r0 := retryPlan.Rows[0]
		if r0.Status != RowBlocked || !r0.Conflict {
			t.Fatalf("expected RowBlocked+Conflict, got %+v", r0)
		}
		if !strings.Contains(strings.Join(r0.BlockReasons, " "), blockReasonRetryRemoveTargetChanged) {
			t.Fatalf("expected remove-revoked block reason, got %+v", r0.BlockReasons)
		}
		if !strings.Contains(r0.BeforeSnippet, "https://b.example/mcp") {
			t.Fatalf("retry BeforeSnippet should show updated target B:\n%s", r0.BeforeSnippet)
		}
		gotBatch, retryApplyErr := ApplyFrozenPlan(retryPlan, ApplyOptions{BackupDir: backupDir, ExistingBatch: batch})
		if retryApplyErr == nil || gotBatch != batch || len(batch.Attempts) != 1 {
			t.Fatalf("ApplyFrozenPlan must refuse blocked retry and preserve batch: got=%v attempts=%d err=%v", gotBatch, len(batch.Attempts), retryApplyErr)
		}
		if got := string(mustReadFile(t, claudePath)); !strings.Contains(got, "https://b.example/mcp") {
			t.Fatalf("external edit B was lost:\n%s", got)
		}
	})

	t.Run("explicit overwrite revoked when target content changed A->B", func(t *testing.T) {
		home := t.TempDir()
		proj := t.TempDir()
		backupDir := filepath.Join(t.TempDir(), "backups")
		claudePath := filepath.Join(home, ".claude.json")

		origA := `{"mcpServers":{"demo":{"type":"http","url":"https://a.example/mcp"}}}`
		if err := os.WriteFile(claudePath, []byte(origA), 0o644); err != nil {
			t.Fatal(err)
		}
		managed := map[string]ManagedServer{
			"m1": {
				ID:         "m1",
				ManagedRev: 1,
				ServerSpec: ServerSpec{Name: "demo", Transport: TransportHTTP, URL: "https://managed.example/mcp"},
			},
		}

		plan, err := BuildFrozenPreviewPlan(home, proj, managed, []StagedOp{
			{ID: "ovw-demo", Action: ActionUpsert, ManagedID: "m1", ManagedRev: 1, TargetID: TargetClaudeUser, AllowOverwrite: true},
		})
		if err != nil || plan.Blocked {
			t.Fatalf("initial overwrite preview failed: err=%v plan=%+v", err, plan)
		}

		// External edit changes demo URL from A -> B before Attempt 0 runs.
		extB := `{"mcpServers":{"demo":{"type":"http","url":"https://b.example/mcp"}}}`
		if err := os.WriteFile(claudePath, []byte(extB), 0o644); err != nil {
			t.Fatal(err)
		}
		batch, applyErr := ApplyFrozenPlan(plan, ApplyOptions{BackupDir: backupDir})
		if applyErr == nil || batch == nil {
			t.Fatalf("expected optimistic lock failure, got batch=%v err=%v", batch, applyErr)
		}

		retryPlan, err := BuildRetryPlanForBatch(home, proj, managed, batch, plan)
		if err != nil {
			t.Fatalf("BuildRetryPlanForBatch failed: %v", err)
		}
		if !retryPlan.Blocked || len(retryPlan.Rows) != 1 {
			t.Fatalf("expected blocked retry plan after A->B change, got %+v", retryPlan)
		}
		r0 := retryPlan.Rows[0]
		if r0.Status != RowBlocked || r0.AllowOverwrite || !r0.Conflict || !r0.DefaultSkipped {
			t.Fatalf("expected AllowOverwrite revoked + RowBlocked + Conflict + DefaultSkipped, got %+v", r0)
		}
		if !strings.Contains(strings.Join(r0.BlockReasons, " "), blockReasonRetryOverwriteTargetChanged) {
			t.Fatalf("expected overwrite-revoked block reason, got %+v", r0.BlockReasons)
		}
		if !strings.Contains(r0.BeforeSnippet, "https://b.example/mcp") || !strings.Contains(r0.AfterSnippet, "https://managed.example/mcp") {
			t.Fatalf("unexpected diff snippets: before=%s after=%s", r0.BeforeSnippet, r0.AfterSnippet)
		}
		if got := string(mustReadFile(t, claudePath)); !strings.Contains(got, "https://b.example/mcp") {
			t.Fatalf("external edit B was overwritten:\n%s", got)
		}
	})

	t.Run("explicit overwrite revoked when only target credential changed", func(t *testing.T) {
		home := t.TempDir()
		proj := t.TempDir()
		backupDir := filepath.Join(t.TempDir(), "backups")
		claudePath := filepath.Join(home, ".claude.json")

		orig := `{"mcpServers":{"demo":{"type":"http","url":"https://a.example/mcp","headers":{"Authorization":"Bearer secret-old-111"}}}}`
		if err := os.WriteFile(claudePath, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		managed := map[string]ManagedServer{
			"m1": {
				ID:         "m1",
				ManagedRev: 1,
				ServerSpec: ServerSpec{Name: "demo", Transport: TransportHTTP, URL: "https://managed.example/mcp"},
			},
		}

		plan, err := BuildFrozenPreviewPlan(home, proj, managed, []StagedOp{
			{ID: "ovw-cred", Action: ActionUpsert, ManagedID: "m1", ManagedRev: 1, TargetID: TargetClaudeUser, AllowOverwrite: true},
		})
		if err != nil || plan.Blocked {
			t.Fatalf("initial overwrite preview failed: err=%v plan=%+v", err, plan)
		}

		// External edit changes ONLY the Authorization header secret.
		extCred := `{"mcpServers":{"demo":{"type":"http","url":"https://a.example/mcp","headers":{"Authorization":"Bearer secret-new-222"}}}}`
		if err := os.WriteFile(claudePath, []byte(extCred), 0o644); err != nil {
			t.Fatal(err)
		}
		batch, applyErr := ApplyFrozenPlan(plan, ApplyOptions{BackupDir: backupDir})
		if applyErr == nil || batch == nil {
			t.Fatalf("expected optimistic lock failure")
		}

		retryPlan, err := BuildRetryPlanForBatch(home, proj, managed, batch, plan)
		if err != nil {
			t.Fatalf("BuildRetryPlanForBatch failed: %v", err)
		}
		if !retryPlan.Blocked || retryPlan.Rows[0].AllowOverwrite || !retryPlan.Rows[0].DefaultSkipped {
			t.Fatalf("expected credential-changed overwrite revoked, got %+v", retryPlan.Rows[0])
		}
	})

	t.Run("unrelated sibling or comment change allows retry", func(t *testing.T) {
		home := t.TempDir()
		proj := t.TempDir()
		backupDir := filepath.Join(t.TempDir(), "backups")
		codexPath := filepath.Join(home, ".codex", "config.toml")
		if err := os.MkdirAll(filepath.Dir(codexPath), 0o755); err != nil {
			t.Fatal(err)
		}

		origCodex := "[mcp_servers.demo]\nurl = \"https://a.example/mcp\"\n\n[mcp_servers.remove_me]\nurl = \"https://rm.example/mcp\"\n"
		if err := os.WriteFile(codexPath, []byte(origCodex), 0o644); err != nil {
			t.Fatal(err)
		}
		managed := map[string]ManagedServer{
			"m1": {
				ID:         "m1",
				ManagedRev: 1,
				ServerSpec: ServerSpec{Name: "demo", Transport: TransportHTTP, URL: "https://managed.example/mcp"},
			},
		}

		plan, err := BuildFrozenPreviewPlan(home, proj, managed, []StagedOp{
			{ID: "ovw-codex", Action: ActionUpsert, ManagedID: "m1", ManagedRev: 1, TargetID: TargetCodexUser, AllowOverwrite: true},
			{ID: "rm-codex", Action: ActionRemove, TargetID: TargetCodexUser, RawName: "remove_me"},
		})
		if err != nil || plan.Blocked {
			t.Fatalf("initial preview failed: err=%v plan=%+v", err, plan)
		}

		// External edit adds ONLY a comment and unrelated sibling server.
		extSibling := origCodex + "\n# unrelated comment\n[mcp_servers.other]\nurl = \"https://other.example/mcp\"\n"
		if err := os.WriteFile(codexPath, []byte(extSibling), 0o644); err != nil {
			t.Fatal(err)
		}
		batch, applyErr := ApplyFrozenPlan(plan, ApplyOptions{BackupDir: backupDir})
		if applyErr == nil || batch == nil {
			t.Fatalf("expected optimistic lock failure")
		}

		retryPlan, err := BuildRetryPlanForBatch(home, proj, managed, batch, plan)
		if err != nil {
			t.Fatalf("BuildRetryPlanForBatch failed: %v", err)
		}
		if retryPlan.Blocked || len(retryPlan.Rows) != 2 {
			t.Fatalf("expected unblocked retry when only sibling/comment changed, got %+v", retryPlan)
		}
		for _, r := range retryPlan.Rows {
			if r.Status != RowReady {
				t.Fatalf("expected RowReady for %s, got %+v", r.OpID, r)
			}
		}

		// Mismatched RetryOfBatchID MUST be rejected by validateRetryRowsAgainstBatch!
		badPlan := *retryPlan
		badPlan.RetryOfBatchID = "batch-unrelated-other"
		gotBad, badErr := ApplyFrozenPlan(&badPlan, ApplyOptions{BackupDir: backupDir, ExistingBatch: batch})
		if badErr == nil || gotBad != batch || len(batch.Attempts) != 1 {
			t.Fatalf("expected mismatched RetryOfBatchID rejected while preserving batch, got=%v attempts=%d err=%v", gotBad, len(batch.Attempts), badErr)
		}

		// Valid retry applies cleanly and preserves unrelated sibling/comment!
		updatedBatch, retryErr := ApplyFrozenPlan(retryPlan, ApplyOptions{BackupDir: backupDir, ExistingBatch: batch})
		if retryErr != nil || updatedBatch != batch || len(batch.Attempts) != 2 || len(batch.FailedOpIDs) != 0 {
			t.Fatalf("valid retry failed: err=%v attempts=%d failed=%v", retryErr, len(batch.Attempts), batch.FailedOpIDs)
		}
		afterText := string(mustReadFile(t, codexPath))
		if !strings.Contains(afterText, "https://managed.example/mcp") || strings.Contains(afterText, "remove_me") || !strings.Contains(afterText, "https://other.example/mcp") {
			t.Fatalf("unexpected codex config after retry:\n%s", afterText)
		}
	})

	t.Run("already satisfied remove and upsert close out as RowNoOp without empty-candidate error", func(t *testing.T) {
		home := t.TempDir()
		proj := t.TempDir()
		backupDir := filepath.Join(t.TempDir(), "backups")
		claudePath := filepath.Join(home, ".claude.json")

		orig := `{"mcpServers":{"demo":{"type":"http","url":"https://a.example/mcp"},"gone":{"type":"http","url":"https://gone.example/mcp"}}}`
		if err := os.WriteFile(claudePath, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		managed := map[string]ManagedServer{
			"m1": {
				ID:         "m1",
				ManagedRev: 1,
				ServerSpec: ServerSpec{Name: "demo", Transport: TransportHTTP, URL: "https://managed.example/mcp"},
			},
		}

		plan, err := BuildFrozenPreviewPlan(home, proj, managed, []StagedOp{
			{ID: "up-demo", Action: ActionUpsert, ManagedID: "m1", ManagedRev: 1, TargetID: TargetClaudeUser, AllowOverwrite: true},
			{ID: "rm-gone", Action: ActionRemove, TargetID: TargetClaudeUser, RawName: "gone"},
		})
		if err != nil || plan.Blocked {
			t.Fatalf("initial preview failed: err=%v plan=%+v", err, plan)
		}

		// External edit ALREADY updated demo to managed URL AND ALREADY deleted gone!
		satisfiedDisk := `{"mcpServers":{"demo":{"type":"http","url":"https://managed.example/mcp"}}}`
		if err := os.WriteFile(claudePath, []byte(satisfiedDisk), 0o644); err != nil {
			t.Fatal(err)
		}
		batch, applyErr := ApplyFrozenPlan(plan, ApplyOptions{BackupDir: backupDir})
		if applyErr == nil || batch == nil {
			t.Fatalf("expected optimistic lock failure")
		}

		retryPlan, err := BuildRetryPlanForBatch(home, proj, managed, batch, plan)
		if err != nil {
			t.Fatalf("BuildRetryPlanForBatch failed: %v", err)
		}
		if retryPlan.Blocked || retryPlan.HasChanges || len(retryPlan.Rows) != 2 {
			t.Fatalf("expected unblocked all-NoOp retry plan, got %+v", retryPlan)
		}
		for _, r := range retryPlan.Rows {
			if r.Status != RowNoOp || r.NoOpReason != noopReasonAlreadySatisfied {
				t.Fatalf("expected RowNoOp with %q for %s, got %+v", noopReasonAlreadySatisfied, r.OpID, r)
			}
		}

		// Applying the all-NoOp retry plan MUST NOT fail with empty candidates and MUST clear FailedOpIDs!
		updatedBatch, retryErr := ApplyFrozenPlan(retryPlan, ApplyOptions{BackupDir: backupDir, ExistingBatch: batch})
		if retryErr != nil || updatedBatch != batch {
			t.Fatalf("applying already-satisfied retry plan failed: err=%v", retryErr)
		}
		if len(batch.FailedOpIDs) != 0 {
			t.Fatalf("expected FailedOpIDs cleared after already-satisfied retry, got %+v", batch.FailedOpIDs)
		}
		if len(batch.Attempts) != 2 || len(batch.Attempts[1].Files) != 1 || batch.Attempts[1].Files[0].Status != FileApplyNoOp {
			t.Fatalf("expected FileApplyNoOp recorded on attempt 1, got %+v", batch.Attempts)
		}
		if got := string(mustReadFile(t, claudePath)); got != satisfiedDisk {
			t.Fatalf("already-satisfied retry must not rewrite disk: got %s", got)
		}
	})
}

// TestF1RemoveWholeNodeRawDigestProtectsClientOnlyFields verifies F1 (P0):
//   - Keeping URL/command/args identical while changing only Codex `enabled`, Codex `cwd`,
//     or JSON custom `timeout` (or JSON value type / array order) MUST cause both retry
//     AND manual rebuild of ActionRemove to block and require re-confirmation, leaving
//     disk content and batch history intact while showing the updated masked diff.
//   - Changing only comments or sibling servers keeps RawNodeDigest unchanged so retry succeeds.
//   - DiscoverLocalConfigs computes the exact same RawNodeDigest as BuildFrozenPreviewPlan.
func mustWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestF1RemoveWholeNodeRawDigestProtectsClientOnlyFields(t *testing.T) {
	t.Run("codex_enabled_changed_blocks_retry_and_manual_rebuild", func(t *testing.T) {
		home := t.TempDir()
		proj := t.TempDir()
		backupDir := filepath.Join(t.TempDir(), "backups")
		codexPath := filepath.Join(home, ".codex", "config.toml")
		mustWriteFile(t, codexPath, `[mcp_servers.target]
url = "https://same.example.com/mcp"
enabled = true

[mcp_servers.sibling]
url = "https://sib.example.com/mcp"
`)
		nodes, errs := DiscoverLocalConfigs(home, proj)
		if len(errs) != 0 {
			t.Fatalf("DiscoverLocalConfigs errs=%v", errs)
		}
		var discTarget DiscoveredNode
		for _, n := range nodes {
			if n.RawName == "target" && n.TargetID == TargetCodexUser {
				discTarget = n
				break
			}
		}
		if !strings.HasPrefix(discTarget.RawNodeDigest, "raw:") || len(discTarget.RawNodeDigest) != len("raw:")+64 {
			t.Fatalf("expected DiscoverLocalConfigs to populate full 256-bit SHA-256 RawNodeDigest, got %q", discTarget.RawNodeDigest)
		}

		op := StagedOp{
			ID:                             "rm-codex-enabled",
			Action:                         ActionRemove,
			TargetID:                       TargetCodexUser,
			FilePath:                       codexPath,
			RawName:                        "target",
			ExpectedTargetDigest:           discTarget.ConfigDigest,
			ExpectedTargetCredentialDigest: discTarget.CredentialDigest,
			ExpectedRawNodeDigest:          discTarget.RawNodeDigest,
		}
		plan, err := BuildFrozenPreviewPlan(home, proj, nil, []StagedOp{op})
		if err != nil || plan.Blocked || len(plan.Rows) != 1 {
			t.Fatalf("initial remove preview failed: err=%v plan=%+v", err, plan)
		}
		if plan.Rows[0].ExpectedRawNodeDigest != discTarget.RawNodeDigest {
			t.Fatalf("discovery RawNodeDigest %q != preview RawNodeDigest %q", discTarget.RawNodeDigest, plan.Rows[0].ExpectedRawNodeDigest)
		}

		// Externally flip ONLY enabled=false (URL/command/args unchanged!).
		changedTOML := `[mcp_servers.target]
url = "https://same.example.com/mcp"
enabled = false

[mcp_servers.sibling]
url = "https://sib.example.com/mcp"
`
		mustWriteFile(t, codexPath, changedTOML)

		batch, applyErr := ApplyFrozenPlan(plan, ApplyOptions{BackupDir: backupDir})
		if applyErr == nil || batch == nil {
			t.Fatalf("expected optimistic lock failure on changed codex.toml")
		}

		// Retry MUST block and display updated enabled=false!
		retryPlan, err := BuildRetryPlanForBatch(home, proj, nil, batch, plan)
		if err != nil {
			t.Fatalf("BuildRetryPlanForBatch: %v", err)
		}
		if !retryPlan.Blocked || retryPlan.Rows[0].Status != RowBlocked {
			t.Fatalf("F1 violation: changing enabled=false must block retry remove, got %+v", retryPlan)
		}
		if !strings.Contains(retryPlan.Rows[0].BeforeSnippet, "enabled = false") {
			t.Fatalf("expected retry BeforeSnippet to show updated enabled=false, got:\n%s", retryPlan.Rows[0].BeforeSnippet)
		}
		if got := string(mustReadFile(t, codexPath)); got != changedTOML {
			t.Fatalf("disk modified unexpectedly:\n%s", got)
		}

		// Manual rebuild with original op's ExpectedRawNodeDigest MUST ALSO block!
		manualPlan, err := BuildFrozenPreviewPlan(home, proj, nil, []StagedOp{op})
		if err != nil {
			t.Fatalf("manual rebuild: %v", err)
		}
		if !manualPlan.Blocked || manualPlan.Rows[0].Status != RowBlocked {
			t.Fatalf("F1 violation: changing enabled=false must block manual rebuild remove, got %+v", manualPlan)
		}
	})

	t.Run("codex_cwd_changed_blocks_but_comments_and_sibling_allow_retry", func(t *testing.T) {
		home := t.TempDir()
		proj := t.TempDir()
		backupDir := filepath.Join(t.TempDir(), "backups")
		codexPath := filepath.Join(home, ".codex", "config.toml")
		mustWriteFile(t, codexPath, `[mcp_servers.runner]
command = "node"
args = ["mcp.js"]
cwd = "/workspace/old-dir"

[mcp_servers.sibling]
url = "https://sib-v1.example.com/mcp"
`)
		op := StagedOp{
			ID:       "rm-codex-cwd",
			Action:   ActionRemove,
			TargetID: TargetCodexUser,
			FilePath: codexPath,
			RawName:  "runner",
		}
		plan, err := BuildFrozenPreviewPlan(home, proj, nil, []StagedOp{op})
		if err != nil || plan.Blocked {
			t.Fatalf("initial preview failed: err=%v plan=%+v", err, plan)
		}
		op.ExpectedTargetDigest = plan.Rows[0].ExpectedTargetDigest
		op.ExpectedTargetCredentialDigest = plan.Rows[0].ExpectedTargetCredentialDigest
		op.ExpectedRawNodeDigest = plan.Rows[0].ExpectedRawNodeDigest

		// 1. Change ONLY cwd -> first apply fails, retry & manual rebuild MUST block!
		cwdChanged := `[mcp_servers.runner]
command = "node"
args = ["mcp.js"]
cwd = "/workspace/new-dir"

[mcp_servers.sibling]
url = "https://sib-v1.example.com/mcp"
`
		mustWriteFile(t, codexPath, cwdChanged)
		batch, applyErr := ApplyFrozenPlan(plan, ApplyOptions{BackupDir: backupDir})
		if applyErr == nil || batch == nil {
			t.Fatalf("expected optimistic lock failure")
		}
		retryBlocked, err := BuildRetryPlanForBatch(home, proj, nil, batch, plan)
		if err != nil {
			t.Fatalf("BuildRetryPlanForBatch: %v", err)
		}
		if !retryBlocked.Blocked || !strings.Contains(retryBlocked.Rows[0].BeforeSnippet, "/workspace/new-dir") {
			t.Fatalf("F1 violation: changing cwd must block retry and show new cwd, got %+v", retryBlocked)
		}
		manualBlocked, err := BuildFrozenPreviewPlan(home, proj, nil, []StagedOp{op})
		if err != nil || !manualBlocked.Blocked {
			t.Fatalf("F1 violation: changing cwd must block manual rebuild, err=%v plan=%+v", err, manualBlocked)
		}

		// 2. Restore original runner (exact same cwd), change ONLY comments + sibling server -> retry MUST succeed!
		onlySiblingChanged := `# external comment added
[mcp_servers.runner]
command = "node"
args = ["mcp.js"]
cwd = "/workspace/old-dir"

[mcp_servers.sibling]
url = "https://sib-v2-changed.example.com/mcp"
`
		mustWriteFile(t, codexPath, onlySiblingChanged)
		retryOK, err := BuildRetryPlanForBatch(home, proj, nil, batch, plan)
		if err != nil || retryOK.Blocked || retryOK.Rows[0].Status != RowReady {
			t.Fatalf("comment/sibling-only edit must allow retry: err=%v plan=%+v", err, retryOK)
		}
		if _, err := ApplyFrozenPlan(retryOK, ApplyOptions{BackupDir: backupDir, ExistingBatch: batch}); err != nil {
			t.Fatalf("apply retry after comment/sibling edit failed: %v", err)
		}
		finalDisk := string(mustReadFile(t, codexPath))
		if strings.Contains(finalDisk, "[mcp_servers.runner]") || !strings.Contains(finalDisk, "sib-v2-changed.example.com") {
			t.Fatalf("unexpected final codex.toml after retry:\n%s", finalDisk)
		}
	})

	t.Run("json_custom_timeout_type_and_array_order_block_while_sibling_allows_retry", func(t *testing.T) {
		home := t.TempDir()
		proj := t.TempDir()
		backupDir := filepath.Join(t.TempDir(), "backups")
		claudePath := filepath.Join(home, ".claude.json")
		mustWriteFile(t, claudePath, `{
  "mcpServers": {
    "demo": {
      "type": "http",
      "url": "https://same.example.com/mcp",
      "timeout": 30000,
      "alwaysAllow": ["read", "list"]
    },
    "other": {
      "type": "http",
      "url": "https://other-v1.example.com/mcp"
    }
  }
}`)
		plan, err := BuildFrozenPreviewPlan(home, proj, nil, []StagedOp{{
			ID:       "rm-json-timeout",
			Action:   ActionRemove,
			TargetID: TargetClaudeUser,
			FilePath: claudePath,
			RawName:  "demo",
		}})
		if err != nil || plan.Blocked {
			t.Fatalf("initial json remove preview failed: err=%v plan=%+v", err, plan)
		}
		origOp := StagedOp{
			ID:                             "rm-json-timeout",
			Action:                         ActionRemove,
			TargetID:                       TargetClaudeUser,
			FilePath:                       claudePath,
			RawName:                        "demo",
			ExpectedTargetDigest:           plan.Rows[0].ExpectedTargetDigest,
			ExpectedTargetCredentialDigest: plan.Rows[0].ExpectedTargetCredentialDigest,
			ExpectedRawNodeDigest:          plan.Rows[0].ExpectedRawNodeDigest,
		}

		// 1. Change ONLY custom timeout 30000 -> 90000 -> first apply fails, retry & manual rebuild block!
		timeoutChanged := `{
  "mcpServers": {
    "demo": {
      "type": "http",
      "url": "https://same.example.com/mcp",
      "timeout": 90000,
      "alwaysAllow": ["read", "list"]
    },
    "other": {
      "type": "http",
      "url": "https://other-v1.example.com/mcp"
    }
  }
}`
		mustWriteFile(t, claudePath, timeoutChanged)
		batch, applyErr := ApplyFrozenPlan(plan, ApplyOptions{BackupDir: backupDir})
		if applyErr == nil || batch == nil {
			t.Fatalf("expected optimistic lock failure")
		}
		retryTimeout, err := BuildRetryPlanForBatch(home, proj, nil, batch, plan)
		if err != nil || !retryTimeout.Blocked || !strings.Contains(retryTimeout.Rows[0].BeforeSnippet, "90000") {
			t.Fatalf("F1 violation: timeout change must block retry and show 90000: err=%v plan=%+v", err, retryTimeout)
		}
		if manualTimeout, err := BuildFrozenPreviewPlan(home, proj, nil, []StagedOp{origOp}); err != nil || !manualTimeout.Blocked {
			t.Fatalf("F1 violation: timeout change must block manual rebuild: err=%v plan=%+v", err, manualTimeout)
		}

		// 2. Change ONLY value type (30000 -> "30000") -> MUST block!
		mustWriteFile(t, claudePath, `{
  "mcpServers": {
    "demo": {
      "type": "http",
      "url": "https://same.example.com/mcp",
      "timeout": "30000",
      "alwaysAllow": ["read", "list"]
    }
  }
}`)
		if retryType, err := BuildRetryPlanForBatch(home, proj, nil, batch, plan); err != nil || !retryType.Blocked {
			t.Fatalf("F1 violation: value type change 30000 -> \"30000\" must block retry: err=%v plan=%+v", err, retryType)
		}

		// 3. Change ONLY array order (["read","list"] -> ["list","read"]) -> MUST block!
		mustWriteFile(t, claudePath, `{
  "mcpServers": {
    "demo": {
      "type": "http",
      "url": "https://same.example.com/mcp",
      "timeout": 30000,
      "alwaysAllow": ["list", "read"]
    }
  }
}`)
		if retryOrder, err := BuildRetryPlanForBatch(home, proj, nil, batch, plan); err != nil || !retryOrder.Blocked {
			t.Fatalf("F1 violation: array order change must block retry: err=%v plan=%+v", err, retryOrder)
		}

		// 4. Restore demo exactly (even with reordered JSON object keys) and change ONLY sibling "other" -> MUST succeed!
		mustWriteFile(t, claudePath, `{
  "mcpServers": {
    "demo": {
      "alwaysAllow": ["read", "list"],
      "timeout": 30000,
      "url": "https://same.example.com/mcp",
      "type": "http"
    },
    "other": {
      "type": "http",
      "url": "https://other-v2-changed.example.com/mcp"
    }
  }
}`)
		retryOK, err := BuildRetryPlanForBatch(home, proj, nil, batch, plan)
		if err != nil || retryOK.Blocked || retryOK.Rows[0].Status != RowReady {
			t.Fatalf("sibling-only / key-order-only JSON change must allow retry: err=%v plan=%+v", err, retryOK)
		}
		if _, err := ApplyFrozenPlan(retryOK, ApplyOptions{BackupDir: backupDir, ExistingBatch: batch}); err != nil {
			t.Fatalf("apply json retry after sibling change failed: %v", err)
		}
		finalJSON := string(mustReadFile(t, claudePath))
		if strings.Contains(finalJSON, `"demo"`) || !strings.Contains(finalJSON, "other-v2-changed.example.com") {
			t.Fatalf("unexpected final claude.json:\n%s", finalJSON)
		}
	})
}
