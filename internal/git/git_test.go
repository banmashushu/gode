package git

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGitEngineEndToEndWithRealMergeConflict(t *testing.T) {
	dir := t.TempDir()
	repo := NewRepo(dir)
	ctx := context.Background()

	mustRun := func(args ...string) {
		t.Helper()
		if _, err := repo.run(ctx, args...); err != nil {
			t.Fatalf("git %v failed: %v", args, err)
		}
	}
	write := func(rel, content string) {
		t.Helper()
		p := filepath.Join(dir, rel)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	mustRun("init", "-b", "main")
	mustRun("config", "user.name", "gode-tester")
	mustRun("config", "user.email", "tester@gode.dev")

	// Base commit
	write("stream.go", "package main\n\nfunc Start() string {\n\treturn callBase()\n}\n")
	mustRun("add", "stream.go")
	mustRun("commit", "-m", "init: base stream.go")

	// Create feat/stream branch (tests '/' prefix tree grouping too)
	if err := repo.CreateBranch(ctx, "feat/stream", "main", true); err != nil {
		t.Fatalf("CreateBranch: %v", err)
	}
	write("stream.go", "package main\n\n// trace added on feat\nfunc Start() string {\n\treturn callWithTimeout(15)\n}\n")
	if err := repo.Stage(ctx, "stream.go"); err != nil {
		t.Fatalf("Stage: %v", err)
	}
	if err := repo.Commit(ctx, "feat(stream): timeout 15s", false); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	// Switch to main and make conflicting change on line 4
	if err := repo.Checkout(ctx, "main"); err != nil {
		t.Fatalf("Checkout main: %v", err)
	}
	write("stream.go", "package main\n\nfunc Start() string {\n\treturn callWithRetry(3)\n}\n")
	if err := repo.StageAll(ctx); err != nil {
		t.Fatalf("StageAll: %v", err)
	}
	if err := repo.Commit(ctx, "main: retry 3", false); err != nil {
		t.Fatalf("Commit main: %v", err)
	}

	// Check Branches + PrefixTree + Log + Blame
	local, _, _, _ := repo.Branches(ctx)
	names := make([]string, len(local))
	for i, b := range local {
		names[i] = b.Name
	}
	pt := BuildPrefixTree(names)
	if len(pt.Dirs) != 1 || pt.Dirs[0].Name != "feat" || len(pt.Dirs[0].Leaves) != 1 {
		t.Fatalf("unexpected prefix tree for %v: %+v", names, pt)
	}

	commits := repo.Log(ctx, 10, "ALL", "")
	if len(commits) < 3 {
		t.Fatalf("expected >= 3 commits, got %d", len(commits))
	}
	cFiles := repo.CommitFiles(ctx, commits[0].SHA)
	if len(cFiles) != 1 || cFiles[0].RelPath != "stream.go" {
		t.Fatalf("unexpected CommitFiles: %+v", cFiles)
	}

	blames, err := repo.BlameFile(ctx, "stream.go")
	if err != nil || len(blames) == 0 || blames[0].Author != "gode-tester" {
		t.Fatalf("BlameFile failed: err=%v blames=%+v", err, blames)
	}

	// Trigger a real merge conflict: merge feat/stream into main!
	if err := repo.Merge(ctx, "feat/stream"); err == nil {
		t.Fatalf("expected merge conflict error, got nil")
	}
	st := repo.Status(ctx)
	if len(st.Conflicts) != 1 || st.Conflicts[0].RelPath != "stream.go" {
		t.Fatalf("expected 1 conflict on stream.go, got %+v", st.Conflicts)
	}

	// Load 3-way merge file (should separate non-conflict simple change + real conflict!)
	mf, err := repo.LoadMergeFile(ctx, "stream.go")
	if err != nil {
		t.Fatalf("LoadMergeFile: %v", err)
	}
	if len(mf.Hunks) == 0 {
		t.Fatalf("expected non-empty 3-way merge hunks")
	}
	hasConflict := false
	for i := range mf.Hunks {
		if mf.Hunks[i].IsConflict() {
			hasConflict = true
			// Simulate accepting both Left then Right in sequence!
			mf.Hunks[i].ResultLines = append([]string(nil), mf.Hunks[i].Left...)
			mf.Hunks[i].ResultLines = append(mf.Hunks[i].ResultLines, mf.Hunks[i].Right...)
			mf.Hunks[i].LeftState = SideAccepted
			mf.Hunks[i].RightState = SideAccepted
		} else if mf.Hunks[i].IsSimplePending() {
			if mf.Hunks[i].LeftState == SidePending {
				mf.Hunks[i].ResultLines = append([]string(nil), mf.Hunks[i].Left...)
				mf.Hunks[i].LeftState = SideAccepted
			} else {
				mf.Hunks[i].ResultLines = append([]string(nil), mf.Hunks[i].Right...)
				mf.Hunks[i].RightState = SideAccepted
			}
		}
	}
	if !hasConflict {
		t.Fatalf("expected at least one red conflict hunk in %+v", mf.Hunks)
	}

	merged := mf.RenderResult()
	if !strings.Contains(merged, "callWithTimeout(15)") || !strings.Contains(merged, "callWithRetry(3)") {
		t.Fatalf("unexpected merged output:\n%s", merged)
	}
	if err := repo.SaveResolved(ctx, "stream.go", merged); err != nil {
		t.Fatalf("SaveResolved: %v", err)
	}

	stAfter := repo.Status(ctx)
	if len(stAfter.Conflicts) != 0 {
		t.Fatalf("expected 0 conflicts after SaveResolved, got %+v", stAfter.Conflicts)
	}
}

func TestFastPathNonRepoRepoRootSubdirAndStash(t *testing.T) {
	ctx := context.Background()

	// 1. Plain non-git temp dir: fast-path reports non-repo cleanly without error.
	nonRepoDir := t.TempDir()
	nonRepo := NewRepo(nonRepoDir)
	if nonRepo.IsRepo(ctx) {
		t.Fatalf("expected non-repo dir %q to report IsRepo=false", nonRepoDir)
	}
	if st := nonRepo.Status(ctx); st.IsRepo || len(st.Stashes) != 0 {
		t.Fatalf("unexpected status for non-repo: %+v", st)
	}
	if staged, unstaged, err := nonRepo.NumStat(ctx); err != nil || len(staged) != 0 || len(unstaged) != 0 {
		t.Fatalf("unexpected NumStat for non-repo: staged=%v unstaged=%v err=%v", staged, unstaged, err)
	}

	// 2. Real git repo: root fast-path matches resolved real path, subdir resolves up to root.
	repoDir := t.TempDir()
	initRepo := NewRepo(repoDir)
	for _, args := range [][]string{
		{"init", "-b", "main"},
		{"config", "user.name", "gode-tester"},
		{"config", "user.email", "tester@gode.dev"},
	} {
		if _, err := initRepo.run(ctx, args...); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	subDir := filepath.Join(repoDir, "pkg", "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "a.go"), []byte("package sub\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := initRepo.run(ctx, "add", "."); err != nil {
		t.Fatalf("git add: %v", err)
	}
	if _, err := initRepo.run(ctx, "commit", "-m", "init"); err != nil {
		t.Fatalf("git commit: %v", err)
	}

	rootRepo := NewRepo(repoDir)
	subRepo := NewRepo(subDir)
	if !SamePath(rootRepo.Root(), subRepo.Root()) {
		t.Fatalf("NewRepo root mismatch: root=%q subdir=%q", rootRepo.Root(), subRepo.Root())
	}

	// 3. StashList fast-path returns empty before stash, sees stash after StashSave, empty again after StashDrop.
	if got := rootRepo.StashList(ctx); len(got) != 0 {
		t.Fatalf("expected 0 stashes initially, got %+v", got)
	}
	if err := os.WriteFile(filepath.Join(subDir, "a.go"), []byte("package sub\n// dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := rootRepo.StashSave(ctx, "wip fast-path check"); err != nil {
		t.Fatalf("StashSave: %v", err)
	}
	stashes := rootRepo.StashList(ctx)
	if len(stashes) != 1 || !strings.Contains(stashes[0].Message, "wip fast-path check") {
		t.Fatalf("expected 1 stash after StashSave, got %+v", stashes)
	}
	if err := rootRepo.StashDrop(ctx, stashes[0].ID); err != nil {
		t.Fatalf("StashDrop: %v", err)
	}
	if got := rootRepo.StashList(ctx); len(got) != 0 {
		t.Fatalf("expected 0 stashes after StashDrop, got %+v", got)
	}

	// 4. BranchesWithStatus matches Branches on clean repo, dirty repo, and after adding a tag.
	stClean := rootRepo.Status(ctx)
	l1, r1, t1, w1 := rootRepo.Branches(ctx)
	l2, r2, t2, w2 := rootRepo.BranchesWithStatus(ctx, &stClean)
	if len(l1) != len(l2) || len(r1) != len(r2) || len(t1) != len(t2) || len(w1) != len(w2) {
		t.Fatalf("BranchesWithStatus mismatch on clean repo: (%d,%d,%d,%d) vs (%d,%d,%d,%d)",
			len(l1), len(r1), len(t1), len(w1), len(l2), len(r2), len(t2), len(w2))
	}
	if len(w2) != 1 || !w2[0].Main || w2[0].Branch != "main" || w2[0].DirtyCount != 0 {
		t.Fatalf("unexpected fast-path worktree on clean repo: %+v", w2)
	}
	// Dirty file + tag must both be detected accurately.
	if err := os.WriteFile(filepath.Join(subDir, "a.go"), []byte("package sub\n// edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := rootRepo.run(ctx, "tag", "v0.1.0"); err != nil {
		t.Fatalf("git tag: %v", err)
	}
	stDirty := rootRepo.Status(ctx)
	_, _, tagsAfter, wDirty := rootRepo.BranchesWithStatus(ctx, &stDirty)
	if len(tagsAfter) != 1 || tagsAfter[0] != "v0.1.0" {
		t.Fatalf("expected tag v0.1.0, got %v", tagsAfter)
	}
	if len(wDirty) != 1 || wDirty[0].DirtyCount != 1 {
		t.Fatalf("expected DirtyCount=1 on dirty worktree, got %+v", wDirty)
	}
}
