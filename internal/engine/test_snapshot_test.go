package engine

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"gode/internal/gotools"
)

func TestDirtyBufferDetectionAndTempSnapshotVerification(t *testing.T) {
	dir := t.TempDir()

	initialAdd := `package mathx

func Add(a, b int) int {
	return a + b
}
`
	initialTest := `package mathx

import "testing"

func TestAdd(t *testing.T) {
	if got := Add(2, 3); got != 5 {
		t.Fatalf("Add(2, 3) = %d, want 5", got)
	}
}
`
	files := map[string]string{
		"go.mod":             "module example.com/snaptest\n\ngo 1.22\n",
		"mathx/add.go":       initialAdd,
		"mathx/add_test.go":  initialTest,
		".git/objects/dummy": "ignore-git-dir",
	}
	for rel, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	eng, err := New(dir, "headless")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	ctx := context.Background()

	// Open both files: leave add_test.go clean, modify add.go in memory without saving.
	if _, err := eng.OpenFile(ctx, "mathx/add_test.go", 1, 1); err != nil {
		t.Fatalf("OpenFile add_test.go: %v", err)
	}
	editRes, err := eng.EditFile(ctx, EditRequest{
		Path:    "mathx/add.go",
		OldText: "return a + b",
		NewText: "return a - b",
		Save:    false,
	})
	if err != nil {
		t.Fatalf("EditFile mathx/add.go: %v", err)
	}
	if !editRes.Modified || editRes.Saved {
		t.Fatalf("expected unsaved dirty buffer, got %+v", editRes)
	}

	// 1. DirtyFilesInDir detects only the dirty file with its exact version.
	dirty := eng.DirtyFilesInDir(dir)
	if len(dirty) != 1 {
		t.Fatalf("expected 1 dirty file, got %+v", dirty)
	}
	if dirty[0].RelPath != "mathx/add.go" || dirty[0].Version != editRes.Version {
		t.Fatalf("unexpected DirtyBufferInfo: %+v (want rel=mathx/add.go ver=%d)", dirty[0], editRes.Version)
	}

	// BufferVersionsInDir tracks open buffers under dir.
	versions := eng.BufferVersionsInDir(dir)
	if versions["mathx/add.go"] != editRes.Version {
		t.Fatalf("expected BufferVersionsInDir[mathx/add.go] = %d, got %v", editRes.Version, versions)
	}
	if _, ok := versions["mathx/add_test.go"]; !ok {
		t.Fatalf("expected clean open file mathx/add_test.go in BufferVersionsInDir, got %v", versions)
	}

	// DirtyBufferContentsInDir returns only dirty file's in-memory text.
	contents := eng.DirtyBufferContentsInDir(dir)
	if len(contents) != 1 || !strings.Contains(string(contents["mathx/add.go"]), "return a - b") {
		t.Fatalf("unexpected DirtyBufferContentsInDir: %v", contents)
	}

	// 2. RunTestsInRoot runs against disk (passes), tags VerifyMode="disk", DirtyBuffers, and BufferVersions.
	diskRep, err := eng.RunTestsInRoot(ctx, dir, gotools.TestRequest{Package: "./..."})
	if err != nil {
		t.Fatalf("RunTestsInRoot: %v", err)
	}
	if diskRep.HasFailure() || diskRep.Passed != 1 {
		t.Fatalf("expected disk tests to pass against unmodified disk file, got %+v", diskRep)
	}
	if diskRep.VerifyMode != "disk" {
		t.Fatalf("expected diskRep.VerifyMode == disk, got %q", diskRep.VerifyMode)
	}
	if len(diskRep.DirtyBuffers) != 1 || diskRep.DirtyBuffers[0] != "mathx/add.go" {
		t.Fatalf("expected diskRep.DirtyBuffers == [mathx/add.go], got %v", diskRep.DirtyBuffers)
	}
	if diskRep.BufferVersions["mathx/add.go"] != editRes.Version {
		t.Fatalf("expected diskRep.BufferVersions[mathx/add.go] == %d, got %v", editRes.Version, diskRep.BufferVersions)
	}

	// 3. RunTestsWithTempSnapshot tests the dirty in-memory buffer and fails WITHOUT touching disk.
	snapRep, err := eng.RunTestsWithTempSnapshot(ctx, dir, gotools.TestRequest{Package: "./..."})
	if err != nil {
		t.Fatalf("RunTestsWithTempSnapshot: %v", err)
	}
	if !snapRep.HasFailure() || snapRep.Failed != 1 {
		t.Fatalf("expected temp snapshot tests to fail on dirty buffer, got %+v", snapRep)
	}
	if snapRep.VerifyMode != "temp_snapshot" {
		t.Fatalf("expected snapRep.VerifyMode == temp_snapshot, got %q", snapRep.VerifyMode)
	}
	if len(snapRep.DirtyBuffers) != 1 || snapRep.DirtyBuffers[0] != "mathx/add.go" {
		t.Fatalf("expected snapRep.DirtyBuffers == [mathx/add.go], got %v", snapRep.DirtyBuffers)
	}
	if snapRep.BufferVersions["mathx/add.go"] != editRes.Version {
		t.Fatalf("expected snapRep.BufferVersions[mathx/add.go] == %d, got %v", editRes.Version, snapRep.BufferVersions)
	}

	// Verify real disk file was NEVER modified.
	diskBytes, err := os.ReadFile(filepath.Join(dir, "mathx", "add.go"))
	if err != nil {
		t.Fatalf("ReadFile real mathx/add.go: %v", err)
	}
	if string(diskBytes) != initialAdd {
		t.Fatalf("RunTestsWithTempSnapshot mutated real disk file!\ngot:\n%s\nwant:\n%s", string(diskBytes), initialAdd)
	}

	// 4. Introduce a syntax error in the dirty buffer -> temp snapshot catches compile error without touching disk.
	editRes2, err := eng.EditFile(ctx, EditRequest{
		Path:    "mathx/add.go",
		OldText: "return a - b",
		NewText: "return a - ???",
		Save:    false,
	})
	if err != nil {
		t.Fatalf("EditFile syntax error: %v", err)
	}
	snapCompileRep, err := eng.RunTestsWithTempSnapshot(ctx, dir, gotools.TestRequest{Package: "./..."})
	if err != nil {
		t.Fatalf("RunTestsWithTempSnapshot compile err: %v", err)
	}
	if !snapCompileRep.HasFailure() || snapCompileRep.BuildErr == "" {
		t.Fatalf("expected compile error caught in temp snapshot, got %+v", snapCompileRep)
	}
	if snapCompileRep.VerifyMode != "temp_snapshot" || snapCompileRep.BufferVersions["mathx/add.go"] != editRes2.Version {
		t.Fatalf("unexpected temp snapshot metadata: %+v", snapCompileRep)
	}
	diskBytes2, err := os.ReadFile(filepath.Join(dir, "mathx", "add.go"))
	if err != nil {
		t.Fatalf("ReadFile real mathx/add.go after compile test: %v", err)
	}
	if string(diskBytes2) != initialAdd {
		t.Fatalf("real disk file changed after compile-error temp snapshot test")
	}

	// 5. Fix dirty buffer in memory (still unsaved) -> temp snapshot passes while disk remains original.
	if _, err := eng.EditFile(ctx, EditRequest{
		Path:    "mathx/add.go",
		OldText: "return a - ???",
		NewText: "return a + b // unsaved comment",
		Save:    false,
	}); err != nil {
		t.Fatalf("EditFile fix: %v", err)
	}
	snapPassRep, err := eng.RunTestsWithTempSnapshot(ctx, dir, gotools.TestRequest{Package: "./..."})
	if err != nil {
		t.Fatalf("RunTestsWithTempSnapshot pass: %v", err)
	}
	if snapPassRep.HasFailure() || snapPassRep.Passed != 1 || snapPassRep.VerifyMode != "temp_snapshot" {
		t.Fatalf("expected passing temp snapshot report, got %+v", snapPassRep)
	}
	diskBytes3, err := os.ReadFile(filepath.Join(dir, "mathx", "add.go"))
	if err != nil {
		t.Fatalf("ReadFile real mathx/add.go after passing snapshot test: %v", err)
	}
	if string(diskBytes3) != initialAdd {
		t.Fatalf("real disk file changed after passing temp snapshot test")
	}
}

func writeSnapshotTestModule(t *testing.T, dir string, extra map[string]string) {
	t.Helper()
	files := map[string]string{
		"go.mod": "module example.com/snapreg\n\ngo 1.22\n",
		"mathx/add.go": `package mathx

func Add(a, b int) int {
	return a + b
}
`,
		"mathx/add_test.go": `package mathx

import "testing"

func TestAdd(t *testing.T) {
	t.Log("running TestAdd")
	if got := Add(2, 3); got != 5 {
		t.Fatalf("Add(2, 3) = %d, want 5", got)
	}
}
`,
	}
	for k, v := range extra {
		files[k] = v
	}
	for rel, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
}

func TestTempSnapshotMarksIncompleteWhenLargeFileOmitted(t *testing.T) {
	dir := t.TempDir()
	writeSnapshotTestModule(t, dir, nil)

	largePath := filepath.Join(dir, "testdata", "large.bin")
	if err := os.MkdirAll(filepath.Dir(largePath), 0o755); err != nil {
		t.Fatalf("mkdir testdata: %v", err)
	}
	f, err := os.Create(largePath)
	if err != nil {
		t.Fatalf("create sparse file: %v", err)
	}
	if err := f.Truncate(33 << 20); err != nil {
		_ = f.Close()
		t.Fatalf("truncate sparse file to 33 MiB: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close sparse file: %v", err)
	}

	eng, err := New(dir, "headless")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	rep, err := eng.RunTestsWithTempSnapshot(context.Background(), dir, gotools.TestRequest{Package: "./..."})
	if err != nil {
		t.Fatalf("RunTestsWithTempSnapshot unexpected error: %v", err)
	}
	if rep == nil {
		t.Fatalf("expected non-nil TestReport")
	}
	if rep.HasFailure() {
		t.Fatalf("expected HasFailure() == false when tests passed, got %+v", rep)
	}
	if !rep.SnapshotIncomplete {
		t.Fatalf("expected SnapshotIncomplete == true when 33 MiB file was omitted, got %+v", rep)
	}
	if len(rep.SnapshotWarnings) == 0 || !strings.Contains(strings.Join(rep.SnapshotWarnings, "\n"), "testdata/large.bin") {
		t.Fatalf("expected SnapshotWarnings to mention omitted file testdata/large.bin, got %v", rep.SnapshotWarnings)
	}
	if rep.PassedVerificationGate() {
		t.Fatalf("expected PassedVerificationGate() == false when SnapshotIncomplete == true")
	}
}

func TestTempSnapshotSymlinkedRootCopiesGoMod(t *testing.T) {
	base := t.TempDir()
	realDir := filepath.Join(base, "real-repo")
	linkDir := filepath.Join(base, "link-repo")
	writeSnapshotTestModule(t, realDir, nil)

	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Skipf("symlink creation unsupported: %v", err)
	}

	eng, err := New(linkDir, "headless")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	ctx := context.Background()
	// Open and edit via symlink path; verify dirty detection & temp snapshot overlay work through symlinked root.
	editRes, err := eng.EditFile(ctx, EditRequest{
		Path:    "mathx/add.go",
		OldText: "return a + b",
		NewText: "return a + b // dirty via symlink root",
		Save:    false,
	})
	if err != nil {
		t.Fatalf("EditFile: %v", err)
	}

	dirtyFromLink := eng.DirtyFilesInDir(linkDir)
	dirtyFromReal := eng.DirtyFilesInDir(realDir)
	if len(dirtyFromLink) != 1 || dirtyFromLink[0].RelPath != "mathx/add.go" {
		t.Fatalf("DirtyFilesInDir(linkDir) = %+v, want [mathx/add.go]", dirtyFromLink)
	}
	if len(dirtyFromReal) != 1 || dirtyFromReal[0].RelPath != "mathx/add.go" {
		t.Fatalf("DirtyFilesInDir(realDir) = %+v, want [mathx/add.go]", dirtyFromReal)
	}

	rep, err := eng.RunTestsWithTempSnapshot(ctx, linkDir, gotools.TestRequest{Package: "./..."})
	if err != nil {
		t.Fatalf("RunTestsWithTempSnapshot(linkDir) failed: %v", err)
	}
	if !rep.PassedVerificationGate() || rep.Passed != 1 || rep.SnapshotIncomplete {
		t.Fatalf("expected symlinked root temp snapshot to copy go.mod and pass verification gate, got %+v", rep)
	}
	if rep.BufferVersions["mathx/add.go"] != editRes.Version {
		t.Fatalf("expected rep.BufferVersions[mathx/add.go] == %d, got %v", editRes.Version, rep.BufferVersions)
	}
}

func TestTempSnapshotDetectsMidRunBufferMutation(t *testing.T) {
	dir := t.TempDir()
	writeSnapshotTestModule(t, dir, nil)

	eng, err := New(dir, "headless")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	ctx := context.Background()
	if _, err := eng.OpenFile(ctx, "mathx/add.go", 1, 1); err != nil {
		t.Fatalf("OpenFile mathx/add.go: %v", err)
	}

	var editOnce sync.Once
	var editErr error
	rep, err := eng.RunTestsWithTempSnapshot(ctx, dir, gotools.TestRequest{
		Package: "./...",
		OnLine: func(_ string) {
			editOnce.Do(func() {
				_, editErr = eng.EditFile(ctx, EditRequest{
					Path:    "mathx/add.go",
					OldText: "return a + b",
					NewText: "return a + b + 0 // mid-run edit",
					Save:    false,
				})
			})
		},
	})
	if err != nil {
		t.Fatalf("RunTestsWithTempSnapshot unexpected error: %v", err)
	}
	if editErr != nil {
		t.Fatalf("mid-run EditFile failed: %v", editErr)
	}
	if rep == nil {
		t.Fatalf("expected non-nil TestReport")
	}
	if !rep.SnapshotIncomplete {
		t.Fatalf("expected SnapshotIncomplete == true after mid-run buffer mutation, got %+v", rep)
	}
	if !strings.Contains(strings.Join(rep.SnapshotWarnings, "\n"), "缓冲区在临时快照验证期间发生了变更") {
		t.Fatalf("expected mid-run mutation warning in SnapshotWarnings, got %v", rep.SnapshotWarnings)
	}
	if rep.PassedVerificationGate() {
		t.Fatalf("expected PassedVerificationGate() == false after mid-run buffer mutation")
	}
}

func TestTempSnapshotMarksIncompleteOnInnerSymlink(t *testing.T) {
	dir := t.TempDir()
	writeSnapshotTestModule(t, dir, nil)

	targetFile := filepath.Join(dir, "mathx", "add.go")
	innerLink := filepath.Join(dir, "testdata", "link_add.go")
	if err := os.MkdirAll(filepath.Dir(innerLink), 0o755); err != nil {
		t.Fatalf("mkdir testdata: %v", err)
	}
	if err := os.Symlink(targetFile, innerLink); err != nil {
		t.Skipf("symlink creation unsupported: %v", err)
	}

	eng, err := New(dir, "headless")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	rep, err := eng.RunTestsWithTempSnapshot(context.Background(), dir, gotools.TestRequest{Package: "./..."})
	if err != nil {
		t.Fatalf("RunTestsWithTempSnapshot unexpected error: %v", err)
	}
	if !rep.SnapshotIncomplete || rep.PassedVerificationGate() {
		t.Fatalf("expected inner symlink to mark SnapshotIncomplete=true and fail gate, got %+v", rep)
	}
	if !strings.Contains(strings.Join(rep.SnapshotWarnings, "\n"), "testdata/link_add.go") {
		t.Fatalf("expected warning mentioning testdata/link_add.go, got %v", rep.SnapshotWarnings)
	}
}

func TestTempSnapshotIncludesDirtyOverlayInBudgetCaps(t *testing.T) {
	dir := t.TempDir()
	writeSnapshotTestModule(t, dir, nil)

	eng, err := New(dir, "headless")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	ctx := context.Background()
	bigComment := "// " + strings.Repeat("x", 4096) + "\n"
	if _, err := eng.EditFile(ctx, EditRequest{
		Path:    "mathx/add.go",
		OldText: "return a + b",
		NewText: bigComment + "\treturn a + b",
		Save:    false,
	}); err != nil {
		t.Fatalf("EditFile: %v", err)
	}

	origTotal := maxTestSnapshotTotal
	maxTestSnapshotTotal = 2048
	t.Cleanup(func() { maxTestSnapshotTotal = origTotal })

	rep, err := eng.RunTestsWithTempSnapshot(ctx, dir, gotools.TestRequest{Package: "./..."})
	if err == nil {
		t.Fatalf("expected total size cap error when dirty buffer overlay exceeds budget, got rep=%+v", rep)
	}
	if rep == nil || !rep.SnapshotIncomplete || rep.PassedVerificationGate() {
		t.Fatalf("expected incomplete error report when dirty buffer overlay exceeds budget, got %+v", rep)
	}
}

func TestRunTestsPackagesCustomArgsAndValidation(t *testing.T) {
	dir := t.TempDir()
	writeSnapshotTestModule(t, dir, map[string]string{
		"other/other_test.go": `package other

import "testing"

func TestOtherFail(t *testing.T) {
	t.Fatal("other package should not run when targeting ./mathx")
}
`,
	})

	eng, err := New(dir, "headless")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	ctx := context.Background()
	diskRep, err := eng.RunTestsInRootPackages(ctx, dir, []string{"./mathx"}, false)
	if err != nil {
		t.Fatalf("RunTestsInRootPackages: %v", err)
	}
	if !diskRep.PassedVerificationGate() || diskRep.Passed != 1 {
		t.Fatalf("expected ./mathx to pass in RunTestsInRootPackages, got %+v", diskRep)
	}
	if !strings.HasSuffix(diskRep.EffectiveCommand, " ./mathx") {
		t.Fatalf("expected EffectiveCommand to target ./mathx, got %q", diskRep.EffectiveCommand)
	}

	snapRep, err := eng.RunTestsWithTempSnapshotPackages(ctx, dir, []string{"./mathx"}, false)
	if err != nil {
		t.Fatalf("RunTestsWithTempSnapshotPackages: %v", err)
	}
	if !snapRep.PassedVerificationGate() || snapRep.Passed != 1 {
		t.Fatalf("expected ./mathx to pass in RunTestsWithTempSnapshotPackages, got %+v", snapRep)
	}
	if !strings.HasSuffix(snapRep.EffectiveCommand, " ./mathx") {
		t.Fatalf("expected EffectiveCommand to target ./mathx, got %q", snapRep.EffectiveCommand)
	}

	if _, err := eng.RunTestsWithTempSnapshotPackages(ctx, dir, []string{"./mathx; rm -rf /"}, false); err == nil {
		t.Fatalf("expected RunTestsWithTempSnapshotPackages to reject shell metacharacters")
	}
	if _, err := eng.RunTestsInRootPackages(ctx, dir, []string{""}, false); err == nil {
		t.Fatalf("expected RunTestsInRootPackages to reject empty package arg")
	}
}

func TestOpenReadOnlyPreviewDocumentRaceFreeAndNonMutating(t *testing.T) {
	dir := t.TempDir()
	writeSnapshotTestModule(t, dir, nil)
	binPath := filepath.Join(dir, "sample.bin")
	if err := os.WriteFile(binPath, []byte{0x00, 0x01, 0x02, 0xff, 0x00}, 0o644); err != nil {
		t.Fatalf("write sample.bin: %v", err)
	}

	eng, err := New(dir, "headless")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	ctx := context.Background()
	addAbs := filepath.Clean(filepath.Join(dir, "mathx", "add.go"))
	if _, err := eng.OpenFile(ctx, addAbs, 1, 1); err != nil {
		t.Fatalf("OpenFile add.go: %v", err)
	}
	if _, err := eng.EditFile(ctx, EditRequest{
		Path:    addAbs,
		OldText: "return a + b",
		NewText: "return a + b // live unsaved",
		Save:    false,
	}); err != nil {
		t.Fatalf("EditFile add.go: %v", err)
	}

	openDoc, err := eng.GetOrOpenDocument(addAbs)
	if err != nil {
		t.Fatalf("GetOrOpenDocument: %v", err)
	}
	if openDoc.ExternalReadOnly {
		t.Fatalf("expected workspace doc ExternalReadOnly == false initially")
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 64)
	for g := 0; g < 8; g++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				previewDoc, pErr := eng.OpenReadOnlyPreviewDocument(addAbs)
				if pErr != nil {
					errCh <- pErr
					return
				}
				if !previewDoc.ExternalReadOnly {
					errCh <- os.ErrInvalid
					return
				}
				if previewDoc.VirtualURI != "review-ro://"+addAbs {
					errCh <- os.ErrInvalid
					return
				}
				if previewDoc == openDoc {
					errCh <- os.ErrInvalid
					return
				}
				// Preview must read disk content without seeing unsaved live edits.
				if strings.Contains(previewDoc.Buffer.String(), "live unsaved") {
					errCh <- os.ErrInvalid
					return
				}
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				vers := eng.BufferVersionsInDir(dir)
				dirty := eng.DirtyFilesInDir(dir)
				if len(vers) == 0 || len(dirty) != 1 || dirty[0].RelPath != "mathx/add.go" {
					errCh <- os.ErrInvalid
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatalf("concurrent preview/buffer inspection failed: %v", e)
	}

	// Existing open workspace doc MUST remain editable and untouched.
	if openDoc.ExternalReadOnly {
		t.Fatalf("OpenReadOnlyPreviewDocument mutated existing open workspace doc ExternalReadOnly to true")
	}
	if openDoc.VirtualURI != "" {
		t.Fatalf("OpenReadOnlyPreviewDocument mutated existing open workspace doc VirtualURI to %q", openDoc.VirtualURI)
	}
	if !strings.Contains(openDoc.Buffer.String(), "live unsaved") {
		t.Fatalf("OpenReadOnlyPreviewDocument altered existing open workspace doc buffer")
	}

	// Binary metadata handling matches OpenFile.
	binPreview, err := eng.OpenReadOnlyPreviewDocument(binPath)
	if err != nil {
		t.Fatalf("OpenReadOnlyPreviewDocument(sample.bin): %v", err)
	}
	if !binPreview.BinaryFile || !binPreview.ExternalReadOnly || binPreview.VirtualURI != "review-ro://"+binPath {
		t.Fatalf("unexpected binary preview doc metadata: %+v", binPreview)
	}
}

func TestRunTestsInRootDetectsDirtyBufferCreatedDuringTestRun(t *testing.T) {
	dir := t.TempDir()
	writeSnapshotTestModule(t, dir, nil)

	eng, err := New(dir, "headless")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	ctx := context.Background()
	if _, err := eng.OpenFile(ctx, "mathx/add.go", 1, 1); err != nil {
		t.Fatalf("OpenFile mathx/add.go: %v", err)
	}
	if dirty := eng.DirtyFilesInDir(dir); len(dirty) != 0 {
		t.Fatalf("expected clean buffer before test run, got %+v", dirty)
	}

	var (
		editOnce sync.Once
		editRes  *EditResult
		editErr  error
	)
	rep, err := eng.RunTestsInRoot(ctx, dir, gotools.TestRequest{
		Package: "./...",
		OnLine: func(_ string) {
			editOnce.Do(func() {
				editRes, editErr = eng.EditFile(ctx, EditRequest{
					Path:    "mathx/add.go",
					OldText: "return a + b",
					NewText: "return a - b",
					Save:    false,
				})
			})
		},
	})
	if err != nil {
		t.Fatalf("RunTestsInRoot unexpected error: %v", err)
	}
	if editErr != nil {
		t.Fatalf("mid-run EditFile failed: %v", editErr)
	}
	if editRes == nil || !editRes.Modified || editRes.Saved {
		t.Fatalf("expected mid-run EditFile to create an unsaved dirty buffer, got %+v", editRes)
	}
	if rep == nil {
		t.Fatalf("expected non-nil TestReport")
	}
	if rep.VerifyMode != "disk" {
		t.Fatalf("expected VerifyMode=disk, got %q", rep.VerifyMode)
	}
	if len(rep.DirtyBuffers) != 1 || rep.DirtyBuffers[0] != "mathx/add.go" {
		t.Fatalf("expected post-run dirty buffer mathx/add.go merged into DirtyBuffers, got %v", rep.DirtyBuffers)
	}
	if rep.BufferVersions["mathx/add.go"] != editRes.Version {
		t.Fatalf("expected post-run BufferVersions[mathx/add.go]=%d, got %v", editRes.Version, rep.BufferVersions)
	}
	if !rep.SnapshotIncomplete {
		t.Fatalf("expected SnapshotIncomplete == true when live buffer changed during RunTestsInRoot, got %+v", rep)
	}
	if !strings.Contains(strings.Join(rep.SnapshotWarnings, "\n"), "测试执行期间 Live 缓冲区发生了未保存修改，结果已失效") {
		t.Fatalf("expected mid-run live dirty warning in SnapshotWarnings, got %v", rep.SnapshotWarnings)
	}
	if rep.PassedVerificationGate() {
		t.Fatalf("expected PassedVerificationGate() == false when live buffer mutated mid-run")
	}
}

func TestTempSnapshotIncludesValidGoSubpackageNamedVenv(t *testing.T) {
	t.Run("failing Go subpackage named venv is tested and fails gate", func(t *testing.T) {
		dir := t.TempDir()
		writeSnapshotTestModule(t, dir, map[string]string{
			"root.go": `package snapreg

func RootOK() bool {
	return true
}
`,
			"root_test.go": `package snapreg

import "testing"

func TestRootOK(t *testing.T) {
	if !RootOK() {
		t.Fatal("root failed")
	}
}
`,
			"venv/bad_test.go": `package venv

import "testing"

func TestVenvSubpackageMustRun(t *testing.T) {
	t.Fatal("venv package failure must never be silently skipped")
}
`,
			"node_modules/pkg/index.js": "module.exports = 42;\n",
		})

		eng, err := New(dir, "headless")
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer eng.Close()

		ctx := context.Background()
		// Make an unsaved edit in the root package so temp snapshot verification runs.
		if _, err := eng.EditFile(ctx, EditRequest{
			Path:    "root.go",
			OldText: "return true",
			NewText: "return true // unsaved live edit",
			Save:    false,
		}); err != nil {
			t.Fatalf("EditFile root.go: %v", err)
		}

		rep, err := eng.RunTestsWithTempSnapshot(ctx, dir, gotools.TestRequest{Package: "./..."})
		if err != nil {
			t.Fatalf("RunTestsWithTempSnapshot unexpected error: %v", err)
		}
		if rep == nil {
			t.Fatalf("expected non-nil TestReport")
		}
		if rep.VerifyMode != "temp_snapshot" {
			t.Fatalf("expected VerifyMode=temp_snapshot, got %q", rep.VerifyMode)
		}
		if !rep.HasFailure() || rep.Failed < 1 {
			t.Fatalf("expected venv Go subpackage failure to be caught by temp snapshot, got %+v", rep)
		}
		if rep.PassedVerificationGate() {
			t.Fatalf("temp snapshot MUST NOT report PassedVerificationGate()==true when venv Go subpackage fails: %+v", rep)
		}
		foundVenvFail := false
		for _, tc := range rep.Cases {
			if tc.Name == "TestVenvSubpackageMustRun" && tc.Status == "fail" {
				foundVenvFail = true
				break
			}
		}
		if !foundVenvFail {
			t.Fatalf("expected failing TestVenvSubpackageMustRun in rep.Cases, got %+v", rep.Cases)
		}
	})

	t.Run("passing Go subpackage named venv runs cleanly alongside non-Go node_modules", func(t *testing.T) {
		dir := t.TempDir()
		writeSnapshotTestModule(t, dir, map[string]string{
			"venv/good_test.go": `package venv

import "testing"

func TestVenvPass(t *testing.T) {}
`,
			"node_modules/pkg/index.js": "module.exports = 42;\n",
		})

		eng, err := New(dir, "headless")
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer eng.Close()

		rep, err := eng.RunTestsWithTempSnapshot(context.Background(), dir, gotools.TestRequest{Package: "./..."})
		if err != nil {
			t.Fatalf("RunTestsWithTempSnapshot unexpected error: %v", err)
		}
		if !rep.PassedVerificationGate() || rep.SnapshotIncomplete || rep.Passed != 2 {
			t.Fatalf("expected root mathx + venv Go subpackage to pass cleanly (Passed=2), got %+v", rep)
		}
	})

	t.Run("unreadable subdir inside node_modules marks SnapshotIncomplete", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("chmod 000 readability check requires non-root POSIX environment")
		}
		dir := t.TempDir()
		writeSnapshotTestModule(t, dir, map[string]string{
			"node_modules/locked/readme.txt": "hidden\n",
		})
		lockedDir := filepath.Join(dir, "node_modules", "locked")
		if err := os.Chmod(lockedDir, 0o000); err != nil {
			t.Fatalf("chmod 000: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(lockedDir, 0o755) })

		eng, err := New(dir, "headless")
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer eng.Close()

		rep, err := eng.RunTestsWithTempSnapshot(context.Background(), dir, gotools.TestRequest{Package: "./..."})
		if err != nil {
			t.Fatalf("RunTestsWithTempSnapshot unexpected error: %v", err)
		}
		if !rep.SnapshotIncomplete || rep.PassedVerificationGate() {
			t.Fatalf("expected unreadable skipped dir to mark SnapshotIncomplete=true and fail gate, got %+v", rep)
		}
		if !strings.Contains(strings.Join(rep.SnapshotWarnings, "\n"), "node_modules") {
			t.Fatalf("expected SnapshotWarnings to mention node_modules, got %v", rep.SnapshotWarnings)
		}
	})
}

func TestRunTestsCommandPreservesModReadonlyAndRejectsUnsupportedFlag(t *testing.T) {
	dir := t.TempDir()
	writeSnapshotTestModule(t, dir, map[string]string{
		"root.go": `package snapreg

func Val() int {
	return 7
}
`,
		"root_test.go": `package snapreg

import "testing"

func TestRootShort(t *testing.T) {
	if !testing.Short() {
		t.Fatal("expected -short flag preserved")
	}
	if Val() != 7 {
		t.Fatalf("unexpected Val=%d", Val())
	}
}
`,
	})

	eng, err := New(dir, "headless")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	ctx := context.Background()

	// 1. Disk command preserves -mod=readonly, -v, -short and package `.` in EffectiveCommand.
	diskRep, err := eng.RunTestsInRootCommand(ctx, dir, "go test -mod=readonly -v -short .", false)
	if err != nil {
		t.Fatalf("RunTestsInRootCommand unexpected error: %v", err)
	}
	if !diskRep.PassedVerificationGate() || diskRep.Passed != 1 {
		t.Fatalf("expected RunTestsInRootCommand to pass with preserved flags, got %+v", diskRep)
	}
	wantCmd := "go test -json -mod=readonly -v -short -count=1 ."
	if diskRep.EffectiveCommand != wantCmd {
		t.Fatalf("disk EffectiveCommand = %q, want %q", diskRep.EffectiveCommand, wantCmd)
	}

	// 2. Temp snapshot command preserves flags and tests unsaved dirty buffer without modifying disk.
	if _, err := eng.EditFile(ctx, EditRequest{
		Path:    "root.go",
		OldText: "return 7",
		NewText: "return 7 // dirty unsaved",
		Save:    false,
	}); err != nil {
		t.Fatalf("EditFile root.go: %v", err)
	}
	snapRep, err := eng.RunTestsWithTempSnapshotCommand(ctx, dir, "go test -mod=readonly -v -short .", false)
	if err != nil {
		t.Fatalf("RunTestsWithTempSnapshotCommand unexpected error: %v", err)
	}
	if snapRep.VerifyMode != "temp_snapshot" || !snapRep.PassedVerificationGate() || snapRep.Passed != 1 {
		t.Fatalf("expected temp snapshot command pass, got %+v", snapRep)
	}
	if snapRep.EffectiveCommand != wantCmd {
		t.Fatalf("temp snapshot EffectiveCommand = %q, want %q", snapRep.EffectiveCommand, wantCmd)
	}

	// 3. Unsupported flags & shell metacharacters must be explicitly rejected by both runners.
	for _, badCmd := range []string{
		"go test -exec=sh .",
		"go test -o /tmp/out .",
		"go test -bench=. .",
		"go test . && echo pwn",
	} {
		if _, err := eng.RunTestsInRootCommand(ctx, dir, badCmd, false); err == nil {
			t.Fatalf("expected RunTestsInRootCommand to reject %q", badCmd)
		}
		if _, err := eng.RunTestsWithTempSnapshotCommand(ctx, dir, badCmd, false); err == nil {
			t.Fatalf("expected RunTestsWithTempSnapshotCommand to reject %q", badCmd)
		}
	}
}

func TestTempSnapshotPreservesNonGoFixtureUnderTestdataVenvAndNestedVenv(t *testing.T) {
	dir := t.TempDir()

	initialRoot := `package fixturetest

func RootOK() bool {
	return true
}
`
	rootTest := `package fixturetest

import (
	"errors"
	"os"
	"strings"
	"testing"
)

func TestRootPass(t *testing.T) {
	if !RootOK() {
		t.Fatal("root failed")
	}
}

func TestThirdNonGoFixture(t *testing.T) {
	data, err := os.ReadFile("testdata/venv/input.txt")
	if errors.Is(err, os.ErrNotExist) {
		t.Skip("testdata/venv/input.txt missing")
	}
	if err != nil {
		t.Fatalf("read testdata/venv/input.txt: %v", err)
	}
	if strings.TrimSpace(string(data)) == "fail-fixture" {
		t.Fatalf("expected failure when testdata/venv/input.txt is present: %s", strings.TrimSpace(string(data)))
	}
}

func TestNestedFixturesVenvData(t *testing.T) {
	data, err := os.ReadFile("fixtures/venv/data.txt")
	if errors.Is(err, os.ErrNotExist) {
		t.Skip("fixtures/venv/data.txt missing")
	}
	if err != nil {
		t.Fatalf("read fixtures/venv/data.txt: %v", err)
	}
	if strings.TrimSpace(string(data)) == "fail-nested-fixture" {
		t.Fatalf("expected failure when fixtures/venv/data.txt is present: %s", strings.TrimSpace(string(data)))
	}
}

func TestTestdataGitFixturePreserved(t *testing.T) {
	data, err := os.ReadFile("testdata/repo/.git/HEAD")
	if err != nil {
		t.Fatalf("expected testdata/repo/.git/HEAD to be copied into snapshot: %v", err)
	}
	if got := strings.TrimSpace(string(data)); got != "ref: refs/heads/main" {
		t.Fatalf("unexpected testdata/repo/.git/HEAD = %q", got)
	}
}
`
	files := map[string]string{
		"go.mod":                  "module example.com/fixturetest\n\ngo 1.22\n",
		"root.go":                 initialRoot,
		"root_test.go":            rootTest,
		"testdata/venv/input.txt": "fail-fixture\n",
		"fixtures/venv/data.txt":  "fail-nested-fixture\n",
		"testdata/repo/.git/HEAD": "ref: refs/heads/main\n",
		".git/objects/dummy":      "vcs-metadata-skipped\n",
	}
	for rel, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	eng, err := New(dir, "headless")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	ctx := context.Background()

	// Baseline real-disk execution: fails on both non-Go venv fixtures (0 skipped).
	diskRep, err := eng.RunTestsInRoot(ctx, dir, gotools.TestRequest{Package: "./..."})
	if err != nil {
		t.Fatalf("RunTestsInRoot: %v", err)
	}
	if !diskRep.HasFailure() || diskRep.PassedVerificationGate() || diskRep.Failed != 2 || diskRep.Passed != 2 || diskRep.Skipped != 0 {
		t.Fatalf("unexpected disk report: %+v", diskRep)
	}

	// Make an unsaved Live edit in the root package without modifying disk.
	if _, err := eng.EditFile(ctx, EditRequest{
		Path:    "root.go",
		OldText: "return true",
		NewText: "return true // unsaved live edit",
		Save:    false,
	}); err != nil {
		t.Fatalf("EditFile root.go: %v", err)
	}

	// Temp snapshot must copy testdata/venv, fixtures/venv, and testdata/repo/.git
	// completely (while skipping top-level VCS .git cleanly) and reproduce the exact
	// failing disk result.
	snapRep, err := eng.RunTestsWithTempSnapshot(ctx, dir, gotools.TestRequest{Package: "./..."})
	if err != nil {
		t.Fatalf("RunTestsWithTempSnapshot: %v", err)
	}
	if snapRep == nil {
		t.Fatalf("expected non-nil TestReport")
	}
	if snapRep.VerifyMode != "temp_snapshot" {
		t.Fatalf("expected VerifyMode=temp_snapshot, got %q", snapRep.VerifyMode)
	}
	if snapRep.SnapshotIncomplete {
		t.Fatalf("expected SnapshotIncomplete=false for small non-Go fixtures, got warnings=%v", snapRep.SnapshotWarnings)
	}
	if !snapRep.HasFailure() {
		t.Fatalf("expected HasFailure()==true matching real disk behavior, got %+v", snapRep)
	}
	if snapRep.PassedVerificationGate() {
		t.Fatalf("expected PassedVerificationGate()==false when non-Go fixture tests fail, got %+v", snapRep)
	}
	if snapRep.BuildErr != "" {
		t.Fatalf("expected clean build without BuildErr, got %q", snapRep.BuildErr)
	}
	if snapRep.Passed != 2 || snapRep.Failed != 2 || snapRep.Skipped != 0 {
		t.Fatalf("expected Passed=2 Failed=2 Skipped=0 matching disk, got %+v", snapRep)
	}

	caseStatus := make(map[string]string, len(snapRep.Cases))
	for _, tc := range snapRep.Cases {
		caseStatus[tc.Name] = tc.Status
	}
	wantStatuses := map[string]string{
		"TestRootPass":                    "pass",
		"TestThirdNonGoFixture":           "fail",
		"TestNestedFixturesVenvData":      "fail",
		"TestTestdataGitFixturePreserved": "pass",
	}
	for name, want := range wantStatuses {
		if got := caseStatus[name]; got != want {
			t.Fatalf("case %s status = %q, want %q (all cases: %+v)", name, got, want, snapRep.Cases)
		}
	}

	// Real disk root.go must remain untouched.
	diskBytes, err := os.ReadFile(filepath.Join(dir, "root.go"))
	if err != nil {
		t.Fatalf("ReadFile root.go: %v", err)
	}
	if string(diskBytes) != initialRoot {
		t.Fatalf("RunTestsWithTempSnapshot mutated real disk file root.go")
	}
}
