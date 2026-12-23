package engine

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func initR23GitRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v in %s: %v (%s)", args, dir, err, string(out))
		}
	}
	run("init")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("repo "+filepath.Base(dir)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "README.md")
	run("commit", "-m", "init")
}

func swapR23Repo(t *testing.T, repoDir, docFile, replacement string) {
	t.Helper()
	backup := repoDir + ".original"
	if err := os.RemoveAll(backup); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(repoDir, backup); err != nil {
		t.Fatalf("move original repo %s: %v", repoDir, err)
	}
	initR23GitRepo(t, repoDir)
	if err := os.WriteFile(docFile, []byte(replacement), 0o644); err != nil {
		t.Fatalf("write replacement doc: %v", err)
	}
}

func TestR23AtomicRootSnapshotAndVerifyRootInSet(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	peer := filepath.Join(base, "peer")
	third := filepath.Join(base, "third")
	initR23GitRepo(t, home)
	initR23GitRepo(t, peer)
	initR23GitRepo(t, third)

	eng, err := New(home, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	if _, _, err := eng.AddWorkspaceRoot(peer); err != nil {
		t.Fatalf("AddWorkspaceRoot(peer): %v", err)
	}

	snap, snapVer, err := eng.CaptureAllRegisteredRootIdentities()
	if err != nil {
		t.Fatalf("CaptureAllRegisteredRootIdentities: %v", err)
	}
	if len(snap) != 2 {
		t.Fatalf("expected 2 roots in snapshot, got %d", len(snap))
	}
	if snapVer == 0 {
		t.Fatalf("expected non-zero roots version after AddWorkspaceRoot")
	}
	for _, r := range snap {
		if !r.Active || r.RootsVersion != snapVer {
			t.Fatalf("expected consistent active snapshot ver=%d, got %+v", snapVer, r)
		}
		if err := eng.VerifyRootInSet(r, snap); err != nil {
			t.Fatalf("original root %s should verify in set: %v", r.RootID, err)
		}
	}

	// Empty allowed set must never authorize any root.
	if err := eng.VerifyRootInSet(snap[0], nil); err == nil {
		t.Fatalf("empty allowed set must reject root")
	}

	// Late-attached third root must be rejected against the pre-attach snapshot,
	// while pre-existing roots remain valid.
	if _, _, err := eng.AddWorkspaceRoot(third); err != nil {
		t.Fatalf("AddWorkspaceRoot(third): %v", err)
	}
	thirdID, err := eng.CaptureRootIdentity(third)
	if err != nil {
		t.Fatalf("CaptureRootIdentity(third): %v", err)
	}
	if err := eng.VerifyRootInSet(thirdID, snap); err == nil {
		t.Fatalf("late-attached root must be rejected by VerifyRootInSet")
	}
	if _, err := eng.VerifyPathInAllowedRoots(filepath.Join(third, "README.md"), snap, false); err == nil {
		t.Fatalf("VerifyPathInAllowedRoots must reject path inside late-attached root")
	}
	if err := eng.VerifyRootInSet(snap[0], snap); err != nil {
		t.Fatalf("original primary root must remain valid after unrelated attach: %v", err)
	}
	if err := eng.VerifyRootInSet(snap[1], snap); err != nil {
		t.Fatalf("original peer root must remain valid after unrelated attach: %v", err)
	}

	// Same directory registered on a DIFFERENT Engine instance must be rejected.
	eng2, err := New(home, "gui")
	if err != nil {
		t.Fatalf("second engine.New: %v", err)
	}
	defer eng2.Close()
	otherHomeID, err := eng2.CaptureRootIdentity(home)
	if err != nil {
		t.Fatalf("eng2.CaptureRootIdentity: %v", err)
	}
	if err := eng.VerifyRootInSet(otherHomeID, snap); err == nil {
		t.Fatalf("root captured from another Engine instance must be rejected")
	}

	// Unregistered external directory must be rejected.
	outside := t.TempDir()
	unregID, err := eng.CaptureRootIdentity(outside)
	if err != nil {
		t.Fatalf("CaptureRootIdentity(outside): %v", err)
	}
	if err := eng.VerifyRootInSet(unregID, snap); err == nil {
		t.Fatalf("unregistered root must be rejected by VerifyRootInSet")
	}

	// Remove and re-attach peer at the exact same path -> attachSeq changed -> must reject!
	if err := eng.RemoveWorkspaceRoot(peer); err != nil {
		t.Fatalf("RemoveWorkspaceRoot(peer): %v", err)
	}
	if _, _, err := eng.AddWorkspaceRoot(peer); err != nil {
		t.Fatalf("re-AddWorkspaceRoot(peer): %v", err)
	}
	reattachedPeer, err := eng.CaptureRootIdentity(peer)
	if err != nil {
		t.Fatalf("CaptureRootIdentity(reattached peer): %v", err)
	}
	if err := eng.VerifyRootInSet(reattachedPeer, snap); err == nil {
		t.Fatalf("removed and re-attached root must be rejected against old snapshot")
	}
	if err := eng.VerifyRootInSet(snap[1], snap); err == nil {
		t.Fatalf("stale pre-removal peer identity must fail live verification")
	}

	// Physical replacement at the exact same path without Remove/Add -> must reject!
	snapAfter, _, err := eng.CaptureWorkspaceRootsSnapshot()
	if err != nil {
		t.Fatalf("CaptureWorkspaceRootsSnapshot: %v", err)
	}
	var peerBeforeSwap RootIdentity
	for _, r := range snapAfter {
		if r.RootID == "peer" {
			peerBeforeSwap = r
			break
		}
	}
	swapR23Repo(t, peer, filepath.Join(peer, "doc.txt"), "new-repo")
	if err := eng.VerifyRootInSet(peerBeforeSwap, snapAfter); err == nil {
		t.Fatalf("physically swapped root must fail VerifyRootInSet")
	}
}

func TestR23DocumentOriginSwapIsolation(t *testing.T) {
	ctx := context.Background()
	const (
		oldText         = "BASE22 original-from-X-23"
		unsavedText     = "BASE22 unsaved-from-X-23"
		replacementText = "BASE22 replacement-from-Y-23"
	)

	newFixture := func(t *testing.T) (*Engine, string, string, string) {
		t.Helper()
		base := t.TempDir()
		home := filepath.Join(base, "home")
		peer := filepath.Join(base, "peer")
		initR23GitRepo(t, home)
		initR23GitRepo(t, peer)
		file := filepath.Join(peer, "doc.txt")
		if err := os.WriteFile(file, []byte(oldText), 0o644); err != nil {
			t.Fatal(err)
		}
		eng, err := New(home, "gui")
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		t.Cleanup(func() { _ = eng.Close() })
		if _, _, err := eng.AddWorkspaceRoot(peer); err != nil {
			t.Fatalf("AddWorkspaceRoot: %v", err)
		}
		return eng, home, peer, file
	}

	t.Run("opened-read", func(t *testing.T) {
		eng, _, peer, file := newFixture(t)
		docX, err := eng.GetOrOpenDocument(file)
		if err != nil {
			t.Fatal(err)
		}
		origX := docX.Origin()
		if origX.Kind != DocOriginWorkspace || !origX.HasRoot || origX.OpenGeneration == 0 {
			t.Fatalf("expected workspace origin with root and generation, got %+v", origX)
		}

		swapR23Repo(t, peer, file, replacementText)

		res, err := eng.ReadFile(ctx, "peer/doc.txt", 0, 0)
		if err != nil {
			t.Fatalf("ReadFile after swap: %v", err)
		}
		if strings.Contains(res.Content, "from-X-23") || res.Content != replacementText {
			t.Fatalf("expected fresh replacement content %q, got %q", replacementText, res.Content)
		}
		if !docX.IsDetached() {
			t.Fatalf("old docX should be marked detached")
		}
		if len(eng.DetachedDirtyDocuments()) != 0 {
			t.Fatalf("clean evicted doc should not enter DetachedDirtyDocuments")
		}
		origY, ok := eng.DocumentOriginForPath(file)
		if !ok || origY.OpenGeneration <= origX.OpenGeneration || origY.Root.SamePhysicalRoot(origX.Root) {
			t.Fatalf("expected fresh origin for Y, old=%+v new=%+v", origX, origY)
		}
	})

	t.Run("dirty-read", func(t *testing.T) {
		eng, _, peer, file := newFixture(t)
		docX, err := eng.GetOrOpenDocument(file)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := eng.EditFile(ctx, EditRequest{Path: file, OldText: "original-from-X-23", NewText: "unsaved-from-X-23"}); err != nil {
			t.Fatal(err)
		}
		if !docX.Dirty() {
			t.Fatalf("expected docX dirty")
		}

		swapR23Repo(t, peer, file, replacementText)

		res, err := eng.ReadFile(ctx, "peer/doc.txt", 0, 0)
		if err != nil {
			t.Fatalf("ReadFile after swap: %v", err)
		}
		if strings.Contains(res.Content, "from-X-23") || res.Content != replacementText {
			t.Fatalf("dirty old buffer leaked into new repo read: %q", res.Content)
		}
		detached := eng.DetachedDirtyDocuments()
		if len(detached) != 1 || detached[0] != docX {
			t.Fatalf("expected dirty docX preserved in DetachedDirtyDocuments, got %d", len(detached))
		}
		if got := detached[0].Buffer.String(); got != unsavedText {
			t.Fatalf("detached dirty buffer content lost: got %q, want %q", got, unsavedText)
		}
		if !eng.DiscardDetachedDocument(docX.OpenGeneration()) {
			t.Fatalf("DiscardDetachedDocument should succeed")
		}
		if len(eng.DetachedDirtyDocuments()) != 0 {
			t.Fatalf("expected empty detached docs after discard")
		}
	})

	t.Run("opened-edit", func(t *testing.T) {
		eng, _, peer, file := newFixture(t)
		if _, err := eng.GetOrOpenDocument(file); err != nil {
			t.Fatal(err)
		}
		swapR23Repo(t, peer, file, replacementText)

		if _, err := eng.EditFile(ctx, EditRequest{Path: "peer/doc.txt", OldText: "BASE22", NewText: "edited", Save: true}); err != nil {
			t.Fatalf("EditFile on replacement repo: %v", err)
		}
		disk, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if string(disk) != "edited replacement-from-Y-23" {
			t.Fatalf("unexpected Y disk content: %q", string(disk))
		}
	})

	t.Run("dirty-edit", func(t *testing.T) {
		eng, _, peer, file := newFixture(t)
		docX, err := eng.GetOrOpenDocument(file)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := eng.EditFile(ctx, EditRequest{Path: file, OldText: "original-from-X-23", NewText: "unsaved-from-X-23"}); err != nil {
			t.Fatal(err)
		}
		swapR23Repo(t, peer, file, replacementText)

		if _, err := eng.EditFile(ctx, EditRequest{Path: "peer/doc.txt", OldText: "BASE22", NewText: "edited", Save: true}); err != nil {
			t.Fatalf("EditFile on replacement repo: %v", err)
		}
		disk, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(disk), "from-X-23") || string(disk) != "edited replacement-from-Y-23" {
			t.Fatalf("old dirty buffer leaked onto Y disk: %q", string(disk))
		}
		detached := eng.DetachedDirtyDocuments()
		if len(detached) != 1 || detached[0] != docX || detached[0].Buffer.String() != unsavedText {
			t.Fatalf("old dirty buffer must be preserved in DetachedDirtyDocuments")
		}
	})

	t.Run("opened-save", func(t *testing.T) {
		eng, _, peer, file := newFixture(t)
		if _, err := eng.GetOrOpenDocument(file); err != nil {
			t.Fatal(err)
		}
		swapR23Repo(t, peer, file, replacementText)

		if err := eng.SaveFile(ctx, "peer/doc.txt"); err != nil {
			t.Fatalf("SaveFile clean after swap: %v", err)
		}
		disk, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(disk), "from-X-23") || string(disk) != replacementText {
			t.Fatalf("old content written to Y on opened-save: %q", string(disk))
		}
	})

	t.Run("dirty-save", func(t *testing.T) {
		eng, _, peer, file := newFixture(t)
		docX, err := eng.GetOrOpenDocument(file)
		if err != nil {
			t.Fatal(err)
		}
		origX := docX.Origin()
		if _, err := eng.EditFile(ctx, EditRequest{Path: file, OldText: "original-from-X-23", NewText: "unsaved-from-X-23"}); err != nil {
			t.Fatal(err)
		}
		swapR23Repo(t, peer, file, replacementText)

		err = eng.SaveFile(ctx, "peer/doc.txt")
		if !errors.Is(err, ErrDocumentOriginDrifted) {
			t.Fatalf("expected ErrDocumentOriginDrifted on dirty-save across swapped root, got %v", err)
		}
		disk, rErr := os.ReadFile(file)
		if rErr != nil {
			t.Fatal(rErr)
		}
		if string(disk) != replacementText {
			t.Fatalf("Y disk file was modified by stale dirty save: %q", string(disk))
		}
		detached := eng.DetachedDirtyDocuments()
		if len(detached) != 1 || detached[0] != docX || detached[0].Buffer.String() != unsavedText {
			t.Fatalf("dirty docX must be quarantined in DetachedDirtyDocuments")
		}
		// Calling SaveFileWithOrigin with the old origin must also fail even after reopening Y.
		if _, err := eng.GetOrOpenDocument(file); err != nil {
			t.Fatal(err)
		}
		if err := eng.SaveFileWithOrigin(ctx, file, origX); !errors.Is(err, ErrDocumentOriginDrifted) {
			t.Fatalf("SaveFileWithOrigin with stale origin must fail, got %v", err)
		}
	})

	t.Run("verify-open-document-root-and-consumers", func(t *testing.T) {
		eng, _, peer, file := newFixture(t)
		docX, err := eng.GetOrOpenDocument(file)
		if err != nil {
			t.Fatal(err)
		}
		rootX := docX.Origin().Root
		if err := eng.VerifyOpenDocumentRoot(file, rootX); err != nil {
			t.Fatalf("VerifyOpenDocumentRoot on unchanged root: %v", err)
		}
		if _, err := eng.EditFile(ctx, EditRequest{Path: file, OldText: "original-from-X-23", NewText: "UNIQUE_OLD_DIRTY_TOKEN"}); err != nil {
			t.Fatal(err)
		}
		eng.SetActiveCursor(file, 1, 1)

		swapR23Repo(t, peer, file, "UNIQUE_NEW_REPO_TOKEN")
		rootY, err := eng.CaptureRootIdentity(peer)
		if err != nil {
			t.Fatal(err)
		}

		// Search must never return old dirty buffer from X.
		oldHits, err := eng.WorkspaceSearch(ctx, SearchRequest{Query: "UNIQUE_OLD_DIRTY_TOKEN"})
		if err != nil {
			t.Fatal(err)
		}
		if len(oldHits) != 0 {
			t.Fatalf("stale dirty buffer leaked into WorkspaceSearch: %+v", oldHits)
		}
		newHits, err := eng.WorkspaceSearch(ctx, SearchRequest{Query: "UNIQUE_NEW_REPO_TOKEN"})
		if err != nil {
			t.Fatal(err)
		}
		if len(newHits) == 0 {
			t.Fatalf("expected WorkspaceSearch to find replacement repo token")
		}

		// ActiveContext must not expose the evicted/detached doc.
		ac, err := eng.ActiveContext(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if ac.ActiveFile != "" {
			t.Fatalf("evicted doc should not remain ActiveFile, got %q", ac.ActiveFile)
		}

		// DirtyFilesInDir / DirtyBufferContentsInDir / UnsavedFileInDirectory must exclude detached doc.
		if dirty := eng.DirtyFilesInDir(peer); len(dirty) != 0 {
			t.Fatalf("DirtyFilesInDir leaked detached doc: %+v", dirty)
		}
		if contents := eng.DirtyBufferContentsInDir(peer); len(contents) != 0 {
			t.Fatalf("DirtyBufferContentsInDir leaked detached doc: %+v", contents)
		}
		if unsaved := eng.UnsavedFileInDirectory(peer); unsaved != "" {
			t.Fatalf("UnsavedFileInDirectory leaked detached doc: %q", unsaved)
		}

		// VerifyOpenDocumentRoot against Y after docX was evicted succeeds (no stale open doc).
		if err := eng.VerifyOpenDocumentRoot(file, rootY); err != nil {
			t.Fatalf("VerifyOpenDocumentRoot on clean path in Y: %v", err)
		}

		// Re-test VerifyOpenDocumentRoot when stale doc is STILL in cache: must reject and detach!
		docY, err := eng.GetOrOpenDocument(file)
		if err != nil {
			t.Fatal(err)
		}
		genY := docY.OpenGeneration()
		swapR23Repo(t, peer, file, "THIRD_REPO_TOKEN")
		rootZ, err := eng.CaptureRootIdentity(peer)
		if err != nil {
			t.Fatal(err)
		}
		if err := eng.VerifyOpenDocumentRoot(file, rootZ); !errors.Is(err, ErrDocumentOriginDrifted) {
			t.Fatalf("expected ErrDocumentOriginDrifted for stale cached docY against rootZ, got %v", err)
		}
		docZ, err := eng.GetOrOpenDocument(file)
		if err != nil {
			t.Fatal(err)
		}
		// Stale CloseDocumentIfGeneration(genY) must NOT close docZ!
		if eng.CloseDocumentIfGeneration(file, genY) {
			t.Fatalf("CloseDocumentIfGeneration with old genY must not close docZ")
		}
		if !eng.isCurrentDoc(docZ) {
			t.Fatalf("docZ must still be current after stale CloseDocumentIfGeneration")
		}
	})

	t.Run("hot-reload-isolation", func(t *testing.T) {
		eng, _, peer, file := newFixture(t)
		docX, err := eng.GetOrOpenDocument(file)
		if err != nil {
			t.Fatal(err)
		}
		swapR23Repo(t, peer, file, replacementText)

		if reloaded := eng.hotReloadCleanBuffer(file); reloaded != "" {
			t.Fatalf("hotReloadCleanBuffer must not reload new-repo bytes into old doc, got %q", reloaded)
		}
		if !docX.IsDetached() {
			t.Fatalf("old docX should be detached by hotReloadCleanBuffer")
		}
		if docX.Buffer.String() != oldText {
			t.Fatalf("old docX buffer should not have been overwritten with Y content: %q", docX.Buffer.String())
		}
	})

	t.Run("concurrent-open-and-read-race", func(t *testing.T) {
		eng, _, peer, file := newFixture(t)
		if _, err := eng.GetOrOpenDocument(file); err != nil {
			t.Fatal(err)
		}
		swapR23Repo(t, peer, file, replacementText)

		var wg sync.WaitGroup
		var leaked atomic.Bool
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				res, err := eng.ReadFile(ctx, file, 0, 0)
				if err != nil {
					return
				}
				if strings.Contains(res.Content, "from-X-23") {
					leaked.Store(true)
				}
			}()
		}
		wg.Wait()
		if leaked.Load() {
			t.Fatalf("concurrent ReadFile leaked old-root content")
		}
	})

	t.Run("positive-controls", func(t *testing.T) {
		eng, _, peer, file := newFixture(t)
		third := filepath.Join(filepath.Dir(peer), "third")
		initR23GitRepo(t, third)
		if _, _, err := eng.AddWorkspaceRoot(third); err != nil {
			t.Fatal(err)
		}

		// 1. Ordinary atomic file replacement inside the SAME unchanged physical root MUST PASS.
		doc, err := eng.GetOrOpenDocument(file)
		if err != nil {
			t.Fatal(err)
		}
		orig := doc.Origin()
		tmp := file + ".atomic-tmp"
		if err := os.WriteFile(tmp, []byte("BASE22 atomic-updated"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, file); err != nil {
			t.Fatal(err)
		}
		if err := eng.VerifyOpenDocumentRoot(file, orig.Root); err != nil {
			t.Fatalf("same-root atomic file replacement must remain valid: %v", err)
		}
		doc2, err := eng.GetOrOpenDocument(file)
		if err != nil || doc2 != doc {
			t.Fatalf("same-root atomic replacement should keep same Document (err=%v)", err)
		}

		// 2. Unrelated 3rd root swap must NOT invalidate peer's open document.
		swapR23Repo(t, third, filepath.Join(third, "other.txt"), "third-new")
		if _, err := eng.EditFile(ctx, EditRequest{Path: file, OldText: "original-from-X-23", NewText: "same-root-unsaved"}); err != nil {
			t.Fatalf("edit in peer after unrelated 3rd root swap failed: %v", err)
		}
		if err := eng.SaveFileWithOrigin(ctx, file, orig); err != nil {
			t.Fatalf("SaveFileWithOrigin in same root failed: %v", err)
		}
		disk, err := os.ReadFile(file)
		if err != nil || string(disk) != "BASE22 same-root-unsaved" {
			t.Fatalf("unexpected saved disk content: %q (err=%v)", string(disk), err)
		}

		// 3. Explicit RemoveWorkspaceRoot + swap + AddWorkspaceRoot cleanly loads new repo.
		if err := eng.RemoveWorkspaceRoot(peer); err != nil {
			t.Fatal(err)
		}
		swapR23Repo(t, peer, file, replacementText)
		if _, _, err := eng.AddWorkspaceRoot(peer); err != nil {
			t.Fatal(err)
		}
		rd, err := eng.ReadFile(ctx, "peer/doc.txt", 0, 0)
		if err != nil || rd.Content != replacementText {
			t.Fatalf("expected fresh read after remove+add, got %q (err=%v)", rd.Content, err)
		}
	})
}

func TestR23VerifiedFileMutations(t *testing.T) {
	ctx := context.Background()

	newFixture := func(t *testing.T) (*Engine, string, string) {
		t.Helper()
		base := t.TempDir()
		home := filepath.Join(base, "home")
		peer := filepath.Join(base, "peer")
		initR23GitRepo(t, home)
		initR23GitRepo(t, peer)
		eng, err := New(home, "gui")
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		t.Cleanup(func() { _ = eng.Close() })
		if _, _, err := eng.AddWorkspaceRoot(peer); err != nil {
			t.Fatalf("AddWorkspaceRoot: %v", err)
		}
		return eng, home, peer
	}

	t.Run("delete-absent-and-absent-dir", func(t *testing.T) {
		eng, _, peer := newFixture(t)
		missing := filepath.Join(peer, "missing.txt")
		if _, err := eng.CaptureFileSourcePrecondition(missing); !errors.Is(err, ErrFilePreconditionFailed) {
			t.Fatalf("CaptureFileSourcePrecondition on absent file must fail, got %v", err)
		}
		rootPeer, err := eng.CaptureRootIdentity(peer)
		if err != nil {
			t.Fatal(err)
		}
		// Late-created file or dir cannot be deleted with incomplete precondition.
		if err := os.Mkdir(missing, 0o755); err != nil {
			t.Fatal(err)
		}
		userFile := filepath.Join(missing, "user.txt")
		if err := os.WriteFile(userFile, []byte("precious"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := eng.DeletePathVerified(ctx, missing, FileSourcePrecondition{Root: rootPeer, MustExist: true}); !errors.Is(err, ErrFilePreconditionFailed) {
			t.Fatalf("DeletePathVerified without ExpectedInfo must fail, got %v", err)
		}
		data, err := os.ReadFile(userFile)
		if err != nil || string(data) != "precious" {
			t.Fatalf("late user dir was harmed: data=%q err=%v", string(data), err)
		}
	})

	t.Run("delete-swap-same-type-rejected", func(t *testing.T) {
		eng, _, peer := newFixture(t)
		file := filepath.Join(peer, "doc.txt")
		if err := os.WriteFile(file, []byte("original-file"), 0o644); err != nil {
			t.Fatal(err)
		}
		src, err := eng.CaptureFileSourcePrecondition(file)
		if err != nil {
			t.Fatalf("CaptureFileSourcePrecondition: %v", err)
		}
		// Move original aside and write a brand-new regular file at the exact same path!
		if err := os.Rename(file, file+".aside"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("replacement-file"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := eng.DeletePathVerified(ctx, file, src); !errors.Is(err, ErrFilePreconditionFailed) {
			t.Fatalf("swap-delete must be rejected by os.SameFile, got %v", err)
		}
		data, err := os.ReadFile(file)
		if err != nil || string(data) != "replacement-file" {
			t.Fatalf("replacement file must survive swap-delete: data=%q err=%v", string(data), err)
		}
	})

	t.Run("delete-valid-file-and-dangling-symlink", func(t *testing.T) {
		eng, _, peer := newFixture(t)
		file := filepath.Join(peer, "ok.txt")
		if err := os.WriteFile(file, []byte("hello"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := eng.GetOrOpenDocument(file); err != nil {
			t.Fatal(err)
		}
		src, err := eng.CaptureFileSourcePrecondition(file)
		if err != nil {
			t.Fatal(err)
		}
		if err := eng.DeletePathVerified(ctx, file, src); err != nil {
			t.Fatalf("DeletePathVerified(valid file): %v", err)
		}
		if _, err := os.Lstat(file); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected file removed, err=%v", err)
		}
		if _, ok := eng.DocumentOriginForPath(file); ok {
			t.Fatalf("expected open doc closed after verified delete")
		}

		// Valid dangling symlink delete must succeed, while replaced same-target symlink fails.
		link := filepath.Join(peer, "dangling")
		if err := os.Symlink("missing-target", link); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		linkSrc, err := eng.CaptureFileSourcePrecondition(link)
		if err != nil {
			t.Fatalf("CaptureFileSourcePrecondition(dangling link): %v", err)
		}
		// Replace symlink with a brand-new symlink pointing to the SAME target -> must reject!
		// Keep the old link alive so its inode number cannot be reused.
		if err := os.Rename(link, link+".old"); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("missing-target", link); err != nil {
			t.Fatal(err)
		}
		if err := eng.DeletePathVerified(ctx, link, linkSrc); !errors.Is(err, ErrFilePreconditionFailed) {
			t.Fatalf("same-target replaced symlink delete must fail, got %v", err)
		}
		// Re-capture and delete legitimately -> must succeed!
		linkSrc2, err := eng.CaptureFileSourcePrecondition(link)
		if err != nil {
			t.Fatal(err)
		}
		if err := eng.DeletePathVerified(ctx, link, linkSrc2); err != nil {
			t.Fatalf("valid dangling symlink delete failed: %v", err)
		}
		if _, err := os.Lstat(link); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("dangling symlink should be deleted")
		}
	})

	t.Run("rename-absent-atomic-swap-and-dest-occupied", func(t *testing.T) {
		eng, _, peer := newFixture(t)
		file := filepath.Join(peer, "doc.txt")
		dest := filepath.Join(peer, "new.txt")
		if err := os.WriteFile(file, []byte("original-file"), 0o644); err != nil {
			t.Fatal(err)
		}

		// Same-path no-op rename on absent source must fail.
		missing := filepath.Join(peer, "absent.txt")
		rootPeer, err := eng.CaptureRootIdentity(peer)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := eng.RenamePathVerified(ctx, missing, missing,
			FileSourcePrecondition{Root: rootPeer, MustExist: true},
			FileDestPrecondition{Root: rootPeer, MustNotExist: false},
		); !errors.Is(err, ErrFilePreconditionFailed) {
			t.Fatalf("same-path rename of absent source must fail, got %v", err)
		}

		// rename-atomic: replace file with same-type regular file before execution -> must reject!
		src, err := eng.CaptureFileSourcePrecondition(file)
		if err != nil {
			t.Fatal(err)
		}
		dstPre, err := eng.CaptureFileDestPrecondition(dest)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(file, file+".aside"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("replacement-file"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := eng.RenamePathVerified(ctx, file, dest, src, dstPre); !errors.Is(err, ErrFilePreconditionFailed) {
			t.Fatalf("rename-atomic must be rejected, got %v", err)
		}
		if data, err := os.ReadFile(file); err != nil || string(data) != "replacement-file" {
			t.Fatalf("replacement file must remain in place: %q (%v)", string(data), err)
		}
		if _, err := os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("dest must not exist after rejected rename-atomic")
		}

		// dest-occupied by regular file -> must reject!
		src2, err := eng.CaptureFileSourcePrecondition(file)
		if err != nil {
			t.Fatal(err)
		}
		dstPre2, err := eng.CaptureFileDestPrecondition(dest)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dest, []byte("occupied-dest"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := eng.RenamePathVerified(ctx, file, dest, src2, dstPre2); !errors.Is(err, ErrFilePreconditionFailed) {
			t.Fatalf("rename onto occupied dest must fail, got %v", err)
		}
		if data, err := os.ReadFile(dest); err != nil || string(data) != "occupied-dest" {
			t.Fatalf("occupied dest lost: %q (%v)", string(data), err)
		}

		// dest-occupied by dangling symlink -> must reject!
		if err := os.Remove(dest); err != nil {
			t.Fatal(err)
		}
		outsideTarget := filepath.Join(t.TempDir(), "should-not-create")
		if err := os.Symlink(outsideTarget, dest); err == nil {
			if _, err := eng.RenamePathVerified(ctx, file, dest, src2, dstPre2); !errors.Is(err, ErrFilePreconditionFailed) {
				t.Fatalf("rename onto dangling symlink dest must fail, got %v", err)
			}
			if _, err := os.Lstat(outsideTarget); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("outside dangling target must not be touched")
			}
			_ = os.Remove(dest)
		}

		// Valid rename succeeds and migrates open Document origin cleanly.
		docBefore, err := eng.GetOrOpenDocument(file)
		if err != nil {
			t.Fatal(err)
		}
		genBefore := docBefore.OpenGeneration()
		gotNew, err := eng.RenamePathVerified(ctx, file, dest, src2, dstPre2)
		if err != nil {
			t.Fatalf("valid RenamePathVerified failed: %v", err)
		}
		if gotNew != dest {
			t.Fatalf("unexpected renamed path %q", gotNew)
		}
		if _, err := os.Lstat(file); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("old path should be gone after rename")
		}
		if data, err := os.ReadFile(dest); err != nil || string(data) != "replacement-file" {
			t.Fatalf("renamed file content mismatch: %q (%v)", string(data), err)
		}
		origAfter, ok := eng.DocumentOriginForPath(dest)
		if !ok || origAfter.OpenGeneration <= genBefore || origAfter.AbsPath != dest {
			t.Fatalf("expected migrated DocumentOrigin at %s, got ok=%v orig=%+v", dest, ok, origAfter)
		}

		// Valid dangling symlink rename must succeed without following target.
		link := filepath.Join(peer, "dangling-src")
		linkDest := filepath.Join(peer, "dangling-dst")
		if err := os.Symlink("missing", link); err == nil {
			lSrc, err := eng.CaptureFileSourcePrecondition(link)
			if err != nil {
				t.Fatal(err)
			}
			lDst, err := eng.CaptureFileDestPrecondition(linkDest)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := eng.RenamePathVerified(ctx, link, linkDest, lSrc, lDst); err != nil {
				t.Fatalf("valid dangling symlink rename failed: %v", err)
			}
			if target, err := os.Readlink(linkDest); err != nil || target != "missing" {
				t.Fatalf("expected renamed dangling symlink target 'missing', got %q (%v)", target, err)
			}
			if _, err := os.Lstat(link); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("old symlink should be removed")
			}
		}
	})

	t.Run("create-excl-occupied-dangling-and-parent-escape", func(t *testing.T) {
		eng, home, peer := newFixture(t)
		target := filepath.Join(peer, "created.txt")
		dstPre, err := eng.CaptureFileDestPrecondition(target)
		if err != nil {
			t.Fatal(err)
		}
		// Occupied by regular file before execute -> rejected via O_EXCL.
		if err := os.WriteFile(target, []byte("keep-me"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := eng.CreateFileVerified(ctx, target, "overwrite", dstPre); !errors.Is(err, ErrFilePreconditionFailed) {
			t.Fatalf("CreateFileVerified over existing file must fail, got %v", err)
		}
		if data, err := os.ReadFile(target); err != nil || string(data) != "keep-me" {
			t.Fatalf("existing file overwritten: %q (%v)", string(data), err)
		}

		// Occupied by dangling symlink -> rejected via O_EXCL without touching outside target.
		_ = os.Remove(target)
		outside := filepath.Join(t.TempDir(), "planted.txt")
		if err := os.Symlink(outside, target); err == nil {
			if _, err := eng.CreateFileVerified(ctx, target, "evil", dstPre); !errors.Is(err, ErrFilePreconditionFailed) {
				t.Fatalf("CreateFileVerified over dangling symlink must fail, got %v", err)
			}
			if _, err := os.Lstat(outside); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("dangling symlink target was created outside workspace")
			}
			_ = os.Remove(target)
		}

		// Late parent symlink escape: sub -> home.
		nested := filepath.Join(peer, "sub", "doc.txt")
		nestedPre, err := eng.CaptureFileDestPrecondition(nested)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(home, filepath.Join(peer, "sub")); err == nil {
			if _, err := eng.CreateFileVerified(ctx, nested, "escape", nestedPre); err == nil {
				t.Fatalf("CreateFileVerified through late parent symlink to another root must fail")
			}
			if _, err := os.Lstat(filepath.Join(home, "doc.txt")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("escaped file created in home root")
			}
			_ = os.Remove(filepath.Join(peer, "sub"))
		}

		// Valid create with missing parent directory succeeds atomically with exact content.
		created, err := eng.CreateFileVerified(ctx, nested, "hello-world-23", nestedPre)
		if err != nil {
			t.Fatalf("valid CreateFileVerified failed: %v", err)
		}
		if data, err := os.ReadFile(created); err != nil || string(data) != "hello-world-23" {
			t.Fatalf("unexpected created content: %q (%v)", string(data), err)
		}

		// Concurrent CreateFileVerified race on the same path: exactly ONE succeeds!
		racePath := filepath.Join(peer, "race.txt")
		racePre, err := eng.CaptureFileDestPrecondition(racePath)
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var wins atomic.Int32
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := eng.CreateFileVerified(ctx, racePath, "winner", racePre); err == nil {
					wins.Add(1)
				}
			}()
		}
		wg.Wait()
		if wins.Load() != 1 {
			t.Fatalf("expected exactly 1 winner under concurrent O_EXCL create, got %d", wins.Load())
		}
	})

	t.Run("plain-delete-and-rename-absent-errors", func(t *testing.T) {
		eng, _, peer := newFixture(t)
		if err := eng.DeletePath(filepath.Join(peer, "never-existed.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("plain DeletePath on never-existed path should return os.ErrNotExist, got %v", err)
		}
		if _, err := eng.RenamePath(filepath.Join(peer, "never-existed.txt"), filepath.Join(peer, "never-existed.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("plain RenamePath on absent same path should return os.ErrNotExist, got %v", err)
		}
	})
}
