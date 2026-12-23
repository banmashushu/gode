package ai

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gode/internal/config"
	"gode/internal/engine"
	"gode/internal/git"
	"gode/internal/gotools"
	"gode/internal/lsp"
)

func testWorktreeEngine(t *testing.T) *engine.Engine {
	t.Helper()
	e, err := engine.New(t.TempDir(), "headless")
	if err != nil {
		t.Fatal(err)
	}
	e.ConfigureLSPs(nil)
	t.Cleanup(func() { _ = e.Close() })
	return e
}

func TestScheduledWorktreeWritesStayInCheckout(t *testing.T) {
	e, host := testWorktreeEngine(t), testWorktreeEngine(t)
	host.SetMCPPolicy("Auto", false)
	s := newWorktreeService(e, nil, TurnRequest{Mode: ModeAgent, Approval: ApprovalAuto, SessionID: "scheduled"}, host)
	ctx := context.Background()
	for _, root := range []string{s.RootDir(), host.RootDir()} {
		if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package demo\nfunc f()int{return 1}\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	res, err := s.EditFile(ctx, engine.EditRequest{Path: "main.go", OldText: "return 1", NewText: "return 2"})
	if err != nil || !res.Saved {
		t.Fatalf("edit: %+v, %v", res, err)
	}
	s.SetFormatterConfig(engine.FormatterConfig{Formatters: map[string]string{"go": "gofmt"}})
	res, err = s.FormatFile(ctx, "main.go")
	if err != nil || !res.Saved {
		t.Fatalf("format: %+v, %v", res, err)
	}
	path := filepath.Join(s.RootDir(), "main.go")
	pre, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(pre), "func f() int { return 2 }") {
		t.Fatalf("worktree file: %s; %v", pre, err)
	}
	action := engine.CodeActionInfo{Title: "Rename declaration", Edit: &lsp.WorkspaceEdit{
		Changes: map[string][]lsp.TextEdit{lsp.PathToURI(path): {{Range: lsp.Range{Start: lsp.Position{Line: 2, Character: 5}, End: lsp.Position{Line: 2, Character: 6}}, NewText: "g"}}},
	}}
	if _, err = s.ApplyCodeAction(ctx, action); err != nil {
		t.Fatal(err)
	}
	updated, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(updated), "func g() int") {
		t.Fatalf("refactor not saved: %s %v", updated, err)
	}
	outside := filepath.Join(host.RootDir(), "main.go")
	if err := os.Symlink(outside, filepath.Join(e.RootDir(), "link.go")); err == nil {
		if _, err := s.EditFile(ctx, engine.EditRequest{Path: "link.go", FullFile: true, NewText: "outside"}); err == nil {
			t.Fatal("modified file outside checkout through symbolic link")
		}
	}
	data, err := os.ReadFile(outside)
	if err != nil || string(data) != "package demo\nfunc f()int{return 1}\n" {
		t.Fatalf("original checkout changed: %s %v", data, err)
	}
}

func TestScheduledWorktreeRequiresSessionApproval(t *testing.T) {
	e, host := testWorktreeEngine(t), testWorktreeEngine(t)
	changed := make(chan struct{}, 4)
	broker := NewApprovalBroker(func() {
		select {
		case changed <- struct{}{}:
		default:
		}
	})
	run := TurnRequest{SessionID: "scheduled-run", Mode: ModeAgent, Approval: ApprovalAuto}
	s := newWorktreeService(e, broker, run, host)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := s.CreateWorkspaceFile(ctx, "notes.txt", "draft"); done <- err }()
	select {
	case <-changed:
	case <-ctx.Done():
		t.Fatal("host Ask policy did not create an approval card")
	}
	pending := broker.Pending(run.SessionID)
	if pending == nil || pending.ToolName != "workspace_create_file" {
		t.Fatalf("wrong approval: %+v", pending)
	}
	if _, err := os.Stat(filepath.Join(e.RootDir(), "notes.txt")); !os.IsNotExist(err) {
		t.Fatalf("write before approval: %v", err)
	}
	if !broker.Resolve(run.SessionID, DecisionAllowOnce) {
		t.Fatal("could not approve scheduled operation")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	host.SetMCPPolicy("Auto", false)
	s.req.Approval = ApprovalReview
	if test := newWorktreeService(e, nil, s.req, host); test.DeleteWorkspacePath(ctx, "notes.txt") == nil {
		t.Fatal("review policy with unavailable broker must fail closed")
	}
}

func TestScheduledWorktreeReadOnlyCannotPersistOrExecute(t *testing.T) {
	e, host := testWorktreeEngine(t), testWorktreeEngine(t)
	host.SetMCPPolicy("Auto", true)
	name := filepath.Join(e.RootDir(), "hello.txt")
	if err := os.WriteFile(name, []byte("initial"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, req := range []TurnRequest{{Mode: ModePlan, Approval: ApprovalBypass}, {Mode: ModeAsk, Approval: ApprovalAuto}, {Mode: ModeAgent, Approval: ApprovalReadOnly}} {
		s := newWorktreeService(e, nil, req, host)
		if err := s.RequestMCPPermission(ctx, "editor_edit", "write", ""); err == nil {
			t.Fatal("MCP preflight accepted a read-only write")
		}
		if _, err := s.EditFile(ctx, engine.EditRequest{Path: name, OldText: "initial", NewText: "overwritten", Save: false}); err == nil {
			t.Fatal("direct call wrote despite read-only permission")
		}
		if err := s.SaveFile(ctx, name); err == nil {
			t.Fatal("save was accepted")
		}
		if _, err := s.RunTests(ctx, gotools.TestRequest{}); err == nil || !strings.Contains(err.Error(), "read-only") {
			t.Fatalf("executed test process under read-only mode: %v", err)
		}
		if err := s.GitStage(ctx, []string{"hello.txt"}, ""); err == nil {
			t.Fatal("staged a file under read-only mode")
		}
		got, err := s.ReadFile(ctx, name, 0, 0)
		if err != nil || got.Content != "initial" {
			t.Fatalf("read-only context lost: %+v %v", got, err)
		}
	}
}

func TestScheduledWorktreeStopClearsPendingApproval(t *testing.T) {
	e, host := testWorktreeEngine(t), testWorktreeEngine(t)
	changed := make(chan struct{}, 4)
	broker := NewApprovalBroker(func() {
		select {
		case changed <- struct{}{}:
		default:
		}
	})
	s := newWorktreeService(e, broker, TurnRequest{SessionID: "run", Mode: ModeAgent, Approval: ApprovalReview}, host)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := s.CreateWorkspaceFile(ctx, "unapproved", "draft"); done <- err }()
	select {
	case <-changed:
	case <-ctx.Done():
		t.Fatal("approval was never shown")
	}
	s.stop()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("wrote after run closed")
		}
	case <-ctx.Done():
		t.Fatal("pending card survived run closure")
	}
	if broker.Pending("run") != nil {
		t.Fatal("stale approval still visible")
	}
	host.SetMCPPolicy("Auto", true)
	s.req.Approval = ApprovalAuto
	if _, err := s.CreateWorkspaceFile(context.Background(), "after", ""); err == nil {
		t.Fatal("accepted a new write after closing")
	}
}

func TestBackgroundOpenAndReadLifetime(t *testing.T) {
	e := testWorktreeEngine(t)
	if err := os.WriteFile(filepath.Join(e.RootDir(), "background.txt"), []byte("background"), 0600); err != nil {
		t.Fatal(err)
	}
	e.SetActiveCursor(filepath.Join(e.RootDir(), "foreground.txt"), 7, 3)
	navigated := false
	e.SetHooks(nil, func(string, int, int) { navigated = true })
	s := newWorkspaceTaskService(e, nil, TurnRequest{schedulePermission: ScheduleReadOnly})
	ctx := context.Background()
	doc, err := s.OpenFile(ctx, "background.txt", 3, 2)
	if err != nil || doc.Content != "background" || navigated {
		t.Fatalf("background open navigated: %+v %v", doc, err)
	}
	ac, err := e.ActiveContext(ctx)
	if err != nil || ac.ActiveFile != "foreground.txt" || ac.CursorLine != 7 || ac.CursorCol != 3 {
		t.Fatalf("foreground context changed: %+v %v", ac, err)
	}
	s.stop()
	for _, op := range []func() error{
		func() error { _, err := s.ReadFile(ctx, "background.txt", 0, 0); return err },
		func() error { _, err := s.ListWorkspaceRoots(ctx); return err },
		func() error { _, err := s.GitStatusAll(ctx); return err },
		func() error { _, err := s.Diagnostics(ctx, "background.txt"); return err },
		func() error { _, err := s.DebugState(ctx); return err },
		func() error { _, err := s.WorkspaceSearch(ctx, engine.SearchRequest{}); return err },
	} {
		if err := op(); err != context.Canceled {
			t.Fatalf("expired service returned %v", err)
		}
	}
}

func TestScheduledOpaqueCodeActionRequiresApproval(t *testing.T) {
	e := testWorktreeEngine(t)
	e.SetMCPPolicy("Auto", true)
	broker := NewApprovalBroker(nil)
	s := newWorkspaceTaskService(e, broker, TurnRequest{schedulePermission: ScheduleAutomatic, SessionID: "action", Mode: ModeAgent, Approval: ApprovalAuto})
	defer s.stop()
	var previous string
	for _, cmd := range []string{"test.command.1", "test.command.2", "test.command.with-edits"} {
		action := engine.CodeActionInfo{Command: &lsp.Command{Command: cmd}}
		first, last := filepath.Join(e.RootDir(), "a"), filepath.Join(e.RootDir(), "z")
		if cmd == "test.command.with-edits" {
			action.Edit = &lsp.WorkspaceEdit{Changes: map[string][]lsp.TextEdit{
				lsp.PathToURI(last):  {{NewText: "z"}},
				lsp.PathToURI(first): {{NewText: "a"}},
			}}
		}
		done := make(chan error, 1)
		go func() {
			_, err := s.ApplyCodeAction(context.Background(), action)
			done <- err
		}()
		deadline := time.Now().Add(2 * time.Second)
		for broker.Pending("action") == nil && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		pending := broker.Pending("action")
		if pending == nil || !strings.Contains(pending.Category, ":scope:") || pending.Category == previous {
			t.Fatalf("unknown command target was automatically authorized: %+v", pending)
		}
		if action.Edit != nil && !strings.Contains(pending.Category, first+"\n"+last) {
			t.Fatalf("approval targets were not sorted: %s", pending.Category)
		}
		previous = pending.Category
		broker.Resolve("action", DecisionDeny)
		if err := <-done; err == nil {
			t.Fatal("denied opaque command executed")
		}
	}
}

func TestR10RawWorktreeGitCanonicalPathAndSamePath(t *testing.T) {
	if got := git.CanonicalPath(""); got != "" {
		t.Fatalf("CanonicalPath(\"\") = %q, want empty", got)
	}
	if got := git.CanonicalPath("   "); got != "" {
		t.Fatalf("CanonicalPath(\"   \") = %q, want empty", got)
	}
	if git.SamePath("  ", "  ") {
		t.Fatal("SamePath on non-existent whitespace-only paths must be false")
	}

	tmp := t.TempDir()
	sep := string(filepath.Separator)

	// 1. Trailing-space directory ("host " vs "host") must never be trimmed.
	if runtime.GOOS != "windows" {
		hostDir := filepath.Join(tmp, "host")
		hostSpaceDir := filepath.Join(tmp, "host ")
		if err := os.MkdirAll(hostDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(hostSpaceDir, 0o755); err != nil {
			t.Fatal(err)
		}
		infoHost, err := os.Stat(hostDir)
		if err != nil {
			t.Fatal(err)
		}
		infoSpace, err := os.Stat(hostSpaceDir)
		if err != nil {
			t.Fatal(err)
		}
		if os.SameFile(infoHost, infoSpace) {
			t.Skip("filesystem does not distinguish trailing-space directory names")
		}

		cHost := git.CanonicalPath(hostDir)
		cSpace := git.CanonicalPath(hostSpaceDir)
		if cHost == cSpace {
			t.Fatalf("git.CanonicalPath collapsed trailing space: host=%q hostSpace=%q", cHost, cSpace)
		}
		if !strings.HasSuffix(cSpace, sep+"host ") {
			t.Fatalf("git.CanonicalPath(%q) = %q, expected trailing space preserved", hostSpaceDir, cSpace)
		}
		if git.SamePath(hostDir, hostSpaceDir) {
			t.Fatalf("git.SamePath(%q, %q) = true, want false", hostDir, hostSpaceDir)
		}
		if !git.SamePath(hostSpaceDir, hostSpaceDir) {
			t.Fatalf("git.SamePath(%q, %q) = false, want true", hostSpaceDir, hostSpaceDir)
		}

		// Non-existent child under "host " must remain local to "host " and distinct from "host".
		futureSpace := filepath.Join(hostSpaceDir, "nested", "value.txt")
		futureHost := filepath.Join(hostDir, "nested", "value.txt")
		cFutureSpace := git.CanonicalPath(futureSpace)
		cFutureHost := git.CanonicalPath(futureHost)
		if cFutureSpace == cFutureHost {
			t.Fatalf("non-existent children collapsed across trailing space: %q vs %q", cFutureSpace, cFutureHost)
		}
		if git.SamePath(futureSpace, futureHost) {
			t.Fatalf("git.SamePath(%q, %q) = true, want false", futureSpace, futureHost)
		}
		rel, err := filepath.Rel(cSpace, cFutureSpace)
		if err != nil || !filepath.IsLocal(rel) {
			t.Fatalf("filepath.Rel(%q, %q) = %q, %v (want local)", cSpace, cFutureSpace, rel, err)
		}
	}

	// 2. "<symlink>/.." traversal ("alias/../host") must resolve alias before "..".
	if runtime.GOOS == "windows" {
		t.Skip("Windows strips trailing spaces and folds <symlink>\\.. before the filesystem sees them")
	}
	baseDir := filepath.Join(tmp, "base")
	baseHost := filepath.Join(baseDir, "host")
	otherDir := filepath.Join(tmp, "other")
	otherSub := filepath.Join(otherDir, "sub")
	otherHost := filepath.Join(otherDir, "host")
	for _, d := range []string{baseHost, otherSub, otherHost} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	aliasLink := filepath.Join(baseDir, "alias")
	if err := os.Symlink(otherSub, aliasLink); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	rawAliasHost := baseDir + sep + "alias" + sep + ".." + sep + "host"
	cAliasHost := git.CanonicalPath(rawAliasHost)
	cOtherHost := git.CanonicalPath(otherHost)
	cBaseHost := git.CanonicalPath(baseHost)
	if cAliasHost != cOtherHost {
		t.Fatalf("git.CanonicalPath(%q) = %q, want %q (not %q)", rawAliasHost, cAliasHost, cOtherHost, cBaseHost)
	}
	if !git.SamePath(rawAliasHost, otherHost) {
		t.Fatalf("git.SamePath(%q, %q) = false, want true", rawAliasHost, otherHost)
	}
	if git.SamePath(rawAliasHost, baseHost) {
		t.Fatalf("git.SamePath(%q, %q) = true, want false", rawAliasHost, baseHost)
	}

	// Non-existent nested leaf under "<symlink>/.." must still resolve symlink before "..".
	rawAliasFuture := rawAliasHost + sep + "future" + sep + "value.txt"
	otherFuture := filepath.Join(otherHost, "future", "value.txt")
	baseFuture := filepath.Join(baseHost, "future", "value.txt")
	if got, want := git.CanonicalPath(rawAliasFuture), git.CanonicalPath(otherFuture); got != want {
		t.Fatalf("git.CanonicalPath(%q) = %q, want %q", rawAliasFuture, got, want)
	}
	if !git.SamePath(rawAliasFuture, otherFuture) {
		t.Fatalf("git.SamePath(%q, %q) = false, want true", rawAliasFuture, otherFuture)
	}
	if git.SamePath(rawAliasFuture, baseFuture) {
		t.Fatalf("git.SamePath(%q, %q) = true, want false", rawAliasFuture, baseFuture)
	}

	// Relative "alias/../host" from baseDir must resolve identically.
	t.Chdir(baseDir)
	relAliasHost := "alias" + sep + ".." + sep + "host"
	if got := git.CanonicalPath(relAliasHost); got != cOtherHost {
		t.Fatalf("relative git.CanonicalPath(%q) = %q, want %q", relAliasHost, got, cOtherHost)
	}
	if !git.SamePath(relAliasHost, otherHost) || git.SamePath(relAliasHost, baseHost) {
		t.Fatalf("relative git.SamePath(%q) mismatch: vs other=%v vs base=%v",
			relAliasHost, git.SamePath(relAliasHost, otherHost), git.SamePath(relAliasHost, baseHost))
	}

	// ENOTDIR / ErrNotExist inequality must be preserved by git.SamePath.
	plainFile := filepath.Join(baseDir, "plain.txt")
	if err := os.WriteFile(plainFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if git.SamePath(plainFile+sep+"..", baseDir) {
		t.Fatalf("git.SamePath(%q, %q) = true, want false (ENOTDIR)", plainFile+sep+"..", baseDir)
	}
	if git.SamePath(filepath.Join(baseDir, "does-not-exist")+sep+"..", baseDir) {
		t.Fatalf("git.SamePath on missing/.. = true, want false (ErrNotExist)")
	}
}

func TestR10RawWorktreeServiceTrailingSpaceAndAutoEdit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not support trailing-space directory names")
	}

	tmp := t.TempDir()
	hostDir := filepath.Join(tmp, "host")
	wtDir := filepath.Join(tmp, "host ")
	if err := os.MkdirAll(hostDir, 0o755); err != nil {
		t.Fatal(err)
	}

	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = gitCleanEnv()
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %q failed: %v\n%s", args, dir, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	runGit(hostDir, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(hostDir, "value.txt"), []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(hostDir, "add", "value.txt")
	runGit(hostDir, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-qm", "init")
	runGit(hostDir, "worktree", "add", "-b", "wt-space", wtDir, "HEAD")

	hostInfo, err := os.Stat(hostDir)
	if err != nil {
		t.Fatal(err)
	}
	wtInfo, err := os.Stat(wtDir)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(hostInfo, wtInfo) {
		t.Skip("filesystem does not distinguish trailing-space directory names")
	}

	resolvedGitDir, err := VerifyWorktreeIdentity(wtDir, hostDir, "")
	if err != nil {
		t.Fatalf("VerifyWorktreeIdentity(%q): %v", wtDir, err)
	}
	instanceID := "inst-r10-space-001"
	if err := writeWorktreeInstanceMarker(resolvedGitDir, instanceID); err != nil {
		t.Fatalf("writeWorktreeInstanceMarker: %v", err)
	}

	hostEng, err := engine.New(hostDir, "headless")
	if err != nil {
		t.Fatal(err)
	}
	hostEng.ConfigureLSPs(nil)
	t.Cleanup(func() { _ = hostEng.Close() })
	hostEng.SetMCPPolicy("Auto", false)

	wtEng, err := engine.New(wtDir, "headless")
	if err != nil {
		t.Fatal(err)
	}
	wtEng.ConfigureLSPs(nil)
	t.Cleanup(func() { _ = wtEng.Close() })

	var approvalPrompts atomic.Int32
	broker := NewApprovalBroker(func() {
		approvalPrompts.Add(1)
	})

	req := TurnRequest{
		SessionID:          "r10-trailing-space",
		PrimaryRoot:        wtEng.RootDir(),
		WorkspaceRoots:     wtEng.WorkspaceRoots(),
		Mode:               ModeAgent,
		Approval:           ApprovalAuto,
		schedulePermission: ScheduleAutomatic,
		Prompt:             "update value.txt",
	}
	svc := newWorktreeService(wtEng, broker, req, hostEng)
	defer svc.stop()
	svc.interactiveAuto = true
	svc.bindWorktreeIdentityFull(wtDir, hostDir, resolvedGitDir, instanceID, "wt-space", false)

	if !strings.HasSuffix(svc.boundWorktreeDir, "host ") {
		t.Fatalf("boundWorktreeDir stripped trailing space: %q", svc.boundWorktreeDir)
	}
	if err := svc.verifyWorktreeBinding(); err != nil {
		t.Fatalf("verifyWorktreeBinding on %q failed: %v", wtDir, err)
	}
	if !svc.targetsInScope([]string{"value.txt"}) {
		t.Fatalf("targetsInScope([\"value.txt\"]) = false for %q, want true", wtDir)
	}
	if !svc.targetsInScope([]string{filepath.Join(wtDir, "value.txt")}) {
		t.Fatalf("targetsInScope([abs value.txt]) = false for %q, want true", wtDir)
	}
	if !svc.targetsInScope([]string{wtDir}) {
		t.Fatalf("targetsInScope([wtDir]) = false for %q, want true", wtDir)
	}
	if svc.targetsInScope([]string{filepath.Join(hostDir, "value.txt")}) {
		t.Fatalf("targetsInScope([host/value.txt]) = true, want false (outside worktree)")
	}

	var calls atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			return sseResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","id":"call_edit_space","function":{"name":"editor_edit","arguments":"{\"path\":\"value.txt\",\"old_text\":\"old\",\"new_text\":\"edit\",\"save\":false}"}}]},"finish_reason":"tool_calls"}]}`), nil
		}
		return sseResponse(`{"choices":[{"delta":{"content":"Updated value.txt in worktree."},"finish_reason":"stop"}]}`), nil
	})}
	baseBackend := &OpenAICompatBackend{
		Preset:     config.AIProviderPreset{ID: "r10-space", BaseURL: "http://example.invalid", Model: "test"},
		Service:    hostEng,
		Broker:     broker,
		HTTPClient: client,
	}
	scopedBackend := baseBackend.withScheduledTools(svc)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := scopedBackend.RunTurn(ctx, req, func(Event) {}); err != nil {
		t.Fatalf("OpenAICompatBackend.RunTurn on trailing-space worktree failed: %v", err)
	}
	if approvalPrompts.Load() != 0 || broker.Pending(req.SessionID) != nil {
		t.Fatalf("unexpected approval prompt under ApprovalAuto: prompts=%d pending=%+v",
			approvalPrompts.Load(), broker.Pending(req.SessionID))
	}

	wtBytes, err := os.ReadFile(filepath.Join(wtDir, "value.txt"))
	if err != nil || string(wtBytes) != "edit\n" {
		t.Fatalf("worktree value.txt = %q (err=%v), want %q", wtBytes, err, "edit\n")
	}
	hostBytes, err := os.ReadFile(filepath.Join(hostDir, "value.txt"))
	if err != nil || string(hostBytes) != "old\n" {
		t.Fatalf("main repo value.txt was modified: %q (err=%v), want %q", hostBytes, err, "old\n")
	}

	// Also verify "<symlink>/.." worktree binding & scope resolution.
	otherDir := filepath.Join(tmp, "other")
	otherSub := filepath.Join(otherDir, "sub")
	otherWT := filepath.Join(otherDir, "host")
	if err := os.MkdirAll(otherSub, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(hostDir, "worktree", "add", "-b", "wt-alias", otherWT, "HEAD")
	aliasLink := filepath.Join(tmp, "alias")
	if err := os.Symlink(otherSub, aliasLink); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	sep := string(filepath.Separator)
	rawAliasWT := tmp + sep + "alias" + sep + ".." + sep + "host"
	aliasGitDir, err := VerifyWorktreeIdentity(rawAliasWT, hostDir, "")
	if err != nil {
		t.Fatalf("VerifyWorktreeIdentity(%q): %v", rawAliasWT, err)
	}
	aliasInst := "inst-r10-alias-002"
	if err := writeWorktreeInstanceMarker(aliasGitDir, aliasInst); err != nil {
		t.Fatalf("writeWorktreeInstanceMarker alias: %v", err)
	}
	aliasEng, err := engine.New(otherWT, "headless")
	if err != nil {
		t.Fatal(err)
	}
	aliasEng.ConfigureLSPs(nil)
	t.Cleanup(func() { _ = aliasEng.Close() })
	aliasSvc := newWorktreeService(aliasEng, broker, TurnRequest{
		SessionID:          "r10-alias",
		PrimaryRoot:        aliasEng.RootDir(),
		WorkspaceRoots:     aliasEng.WorkspaceRoots(),
		Mode:               ModeAgent,
		Approval:           ApprovalAuto,
		schedulePermission: ScheduleAutomatic,
	}, hostEng)
	defer aliasSvc.stop()
	aliasSvc.interactiveAuto = true
	aliasSvc.bindWorktreeIdentityFull(rawAliasWT, hostDir, aliasGitDir, aliasInst, "wt-alias", false)
	if err := aliasSvc.verifyWorktreeBinding(); err != nil {
		t.Fatalf("verifyWorktreeBinding on %q failed: %v", rawAliasWT, err)
	}
	if !aliasSvc.targetsInScope([]string{"value.txt"}) {
		t.Fatalf("aliasSvc.targetsInScope([\"value.txt\"]) = false, want true")
	}
	if !aliasSvc.targetsInScope([]string{rawAliasWT + sep + "value.txt"}) {
		t.Fatalf("aliasSvc.targetsInScope([%q]) = false, want true", rawAliasWT+sep+"value.txt")
	}
	if aliasSvc.targetsInScope([]string{filepath.Join(hostDir, "value.txt")}) {
		t.Fatalf("aliasSvc.targetsInScope([host/value.txt]) = true, want false")
	}
}
