package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"gode/internal/git"
	"gode/internal/gotools"
	"gode/internal/lsp"
)

// CreateWorkspaceFile creates a new file inside the workspace with optional initial content.
func (e *Engine) CreateWorkspaceFile(ctx context.Context, relPath, content string) (string, error) {
	dest, err := e.CaptureFileDestPrecondition(relPath)
	if err != nil {
		return "", err
	}
	return e.CreateWorkspaceFileVerified(ctx, relPath, content, dest)
}

// CreateWorkspaceFileVerified creates a new file with initial content in a
// single exclusive write under Engine's file mutation guard after proving dest
// still satisfies its captured workspace root and non-existence preconditions
// (treating dangling symlinks as occupied).
func (e *Engine) CreateWorkspaceFileVerified(ctx context.Context, relPath, content string, dest FileDestPrecondition) (string, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return "", err
		}
	}
	targetAbs, _, err := e.ensureWithinRoot(relPath)
	if err != nil {
		return "", err
	}
	if err := e.verifyFileDestPrecondition(targetAbs, dest, true); err != nil {
		return "", err
	}
	if e.EditorFileOwned(targetAbs) {
		return "", ErrEditorFileOwned
	}
	release, err := e.reserveSourceWrite(targetAbs)
	if err != nil {
		return "", err
	}
	defer release()
	cp, err := e.captureAgentEdits(ctx, targetAbs)
	if err != nil {
		return "", err
	}
	abs, err := e.CreateFileVerified(ctx, targetAbs, content, dest)
	if err != nil {
		return "", err
	}
	e.recordCheckpointSave(cp, abs, []byte(content))
	e.markTurnEdit(abs, cp)
	e.notifyChange()
	return e.VirtualRelPath(abs), nil
}

// RenameWorkspacePath renames a file or directory inside the workspace safely.
func (e *Engine) RenameWorkspacePath(ctx context.Context, oldRel, newRel string) (string, error) {
	oldAbs, _, err := e.ensureWithinRoot(oldRel)
	if err != nil {
		return "", err
	}
	newAbs, _, err := e.ensureWithinRoot(newRel)
	if err != nil {
		return "", err
	}
	src, err := e.CaptureFileSourcePrecondition(oldAbs)
	if err != nil {
		return "", err
	}
	var dest FileDestPrecondition
	if oldAbs == newAbs {
		dest = FileDestPrecondition{
			Root:         src.Root,
			MustNotExist: false,
		}
	} else {
		dest, err = e.CaptureFileDestPrecondition(newAbs)
		if err != nil {
			return "", err
		}
	}
	return e.RenameWorkspacePathVerified(ctx, oldAbs, newAbs, src, dest)
}

// RenameWorkspacePathVerified renames a file or directory inside the workspace
// under Engine's file mutation guard after proving src still matches the exact
// pre-approved source entry via os.Lstat + os.SameFile (+ Readlink for symlinks)
// and dest does not exist (treating dangling symlinks as occupied).
func (e *Engine) RenameWorkspacePathVerified(ctx context.Context, oldRel, newRel string, src FileSourcePrecondition, dest FileDestPrecondition) (string, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return "", err
		}
	}
	oldAbs, _, err := e.ensureWithinRoot(oldRel)
	if err != nil {
		return "", err
	}
	newAbs, _, err := e.ensureWithinRoot(newRel)
	if err != nil {
		return "", err
	}
	if _, err := e.verifyFileSourcePrecondition(oldAbs, src); err != nil {
		return "", err
	}
	if oldAbs != newAbs {
		if err := e.verifyFileDestPrecondition(newAbs, dest, true); err != nil {
			return "", err
		}
	} else {
		if err := e.verifyFileDestPrecondition(newAbs, dest, false); err != nil {
			return "", err
		}
	}
	if e.EditorFileOwned(oldAbs) || e.EditorFileOwned(newAbs) {
		return "", ErrEditorFileOwned
	}
	if _, err := e.captureAgentEdits(ctx, oldAbs, newAbs); err != nil {
		return "", err
	}
	abs, err := e.RenamePathVerified(ctx, oldAbs, newAbs, src, dest)
	if err != nil {
		return "", err
	}
	e.notifyChange()
	return e.VirtualRelPath(abs), nil
}

// DeleteWorkspacePath deletes a file or directory inside the workspace safely.
func (e *Engine) DeleteWorkspacePath(ctx context.Context, relPath string) error {
	abs, rel, err := e.ensureWithinRoot(relPath)
	if err != nil {
		return err
	}
	src, err := e.CaptureFileSourcePrecondition(abs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("路径不存在: %s (%w)", rel, err)
		}
		return err
	}
	return e.DeleteWorkspacePathVerified(ctx, abs, src)
}

// DeleteWorkspacePathVerified deletes a file or directory inside the workspace
// under Engine's file mutation guard after proving src still matches the exact
// pre-approved source entry via os.Lstat + os.SameFile (+ Readlink for symlinks),
// without following leaf symlinks.
func (e *Engine) DeleteWorkspacePathVerified(ctx context.Context, relPath string, src FileSourcePrecondition) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	abs, _, err := e.ensureWithinRoot(relPath)
	if err != nil {
		return err
	}
	if _, err := e.verifyFileSourcePrecondition(abs, src); err != nil {
		return err
	}
	if e.EditorFileOwned(abs) {
		return ErrEditorFileOwned
	}
	if _, err := e.captureAgentEdits(ctx, abs); err != nil {
		return err
	}
	if err := e.DeletePathVerified(ctx, abs, src); err != nil {
		return err
	}
	e.notifyChange()
	return nil
}

// RenameSymbol performs compiler-safe cross-file Go symbol rename at 1-based line:col.
func (e *Engine) RenameSymbol(ctx context.Context, path string, line, col int, newName string) ([]string, error) {
	doc, err := e.GetOrOpenDocument(path)
	if err != nil {
		return nil, err
	}
	off := lspPosToOffset(doc.Buffer, lsp.Position{Line: max(0, line-1), Character: max(0, col-1)})
	files, err := e.RenameAtOffset(ctx, doc, off, newName)
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		if abs, _, rErr := e.ResolvePath(f); rErr == nil {
			e.MarkAgentEditedContext(ctx, abs)
		}
	}
	return files, nil
}

// CodeActions lists LSP Quick Fixes and refactors at 1-based line:col..endLine:endCol.
func (e *Engine) CodeActions(ctx context.Context, path string, line, col, endLine, endCol int) ([]CodeActionInfo, error) {
	doc, err := e.GetOrOpenDocument(path)
	if err != nil {
		return nil, err
	}
	startOff := lspPosToOffset(doc.Buffer, lsp.Position{Line: max(0, line-1), Character: max(0, col-1)})
	endOff := startOff
	if endLine > 0 {
		endOff = lspPosToOffset(doc.Buffer, lsp.Position{Line: max(0, endLine-1), Character: max(0, endCol-1)})
	}
	return e.CodeActionsForRange(ctx, doc, startOff, endOff)
}

// TypeDefinition returns the type definition location(s) of the symbol at 1-based line:col.
func (e *Engine) TypeDefinition(ctx context.Context, path string, line, col int) ([]LocationInfo, error) {
	doc, err := e.GetOrOpenDocument(path)
	if err != nil {
		return nil, err
	}
	off := lspPosToOffset(doc.Buffer, lsp.Position{Line: max(0, line-1), Character: max(0, col-1)})
	return e.TypeDefinitionAtOffset(ctx, doc, off)
}

// GitLog returns recent commits from the selected workspace Git repository.
func (e *Engine) GitLog(ctx context.Context, limit int, query, root string) ([]git.Commit, error) {
	target, err := e.ResolveWorkspaceRoot(root)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 30
	}
	return git.NewRepo(target.Dir).Log(ctx, limit, "", query), nil
}

// GitBlame returns line-by-line git blame metadata for relPath.
func (e *Engine) GitBlame(ctx context.Context, relPath, root string) ([]git.BlameLine, error) {
	relPath = strings.TrimSpace(relPath)
	if relPath == "" {
		return nil, errors.New("path is required for git_blame")
	}
	target, localRel, err := e.ResolveGitTarget(root, relPath)
	if err != nil {
		return nil, err
	}
	return git.NewRepo(target.Dir).BlameFile(ctx, localRel)
}

// GitStage stages one or more workspace file paths into their owning Git index
// (automatically grouping across attached repositories when root is omitted).
// When called directly without an existing pre-approved plan, it runs
// PrepareGitStage + ExecuteGitStagePlan once so all validation, pre-flight
// checks, and identity locks share the exact same pipeline.
func (e *Engine) GitStage(ctx context.Context, paths []string, root string) error {
	if err := VerifyGitStagePreExec(ctx); err != nil {
		return err
	}
	plan, err := e.PrepareGitStage(ctx, root, paths)
	if err != nil {
		return err
	}
	return e.ExecuteGitStagePlan(ctx, plan)
}

// GitCommit commits staged changes in the selected workspace repository.
func (e *Engine) GitCommit(ctx context.Context, message, root string) error {
	message = strings.TrimSpace(message)
	if message == "" {
		return errors.New("commit message must not be empty")
	}
	target, err := e.ResolveWorkspaceRoot(root)
	if err != nil {
		return err
	}
	err = git.NewRepo(target.Dir).Commit(ctx, message, false)
	if err == nil {
		e.notifyChange()
	}
	return err
}

// GitCreateBranch creates (and optionally checks out) a new Git branch in root.
func (e *Engine) GitCreateBranch(ctx context.Context, name, base string, checkout bool, root string) error {
	target, err := e.ResolveWorkspaceRoot(root)
	if err != nil {
		return err
	}
	err = git.NewRepo(target.Dir).CreateBranch(ctx, name, base, checkout)
	if err == nil {
		e.notifyChange()
	}
	return err
}

// GitCreateWorktree creates a linked Git worktree for isolated task execution.
func (e *Engine) GitCreateWorktree(ctx context.Context, opts git.CreateWorktreeOptions, root string) (string, error) {
	target, err := e.ResolveWorkspaceRoot(root)
	if err != nil {
		return "", err
	}
	p, err := git.NewRepo(target.Dir).CreateWorktreeWithOptions(ctx, opts)
	if err == nil {
		e.notifyChange()
	}
	return p, err
}

// GitPushBranch pushes a local branch to its remote tracking branch.
func (e *Engine) GitPushBranch(ctx context.Context, branch, root string) error {
	target, err := e.ResolveWorkspaceRoot(root)
	if err != nil {
		return err
	}
	err = git.NewRepo(target.Dir).PushBranch(ctx, branch)
	if err == nil {
		e.notifyChange()
	}
	return err
}

// GitStashSave stashes uncommitted working tree changes before switching branches.
func (e *Engine) GitStashSave(ctx context.Context, message string, includeUntracked bool, root string) error {
	target, err := e.ResolveWorkspaceRoot(root)
	if err != nil {
		return err
	}
	err = git.NewRepo(target.Dir).StashSaveWithOptions(ctx, git.StashSaveOptions{
		Message:          message,
		IncludeUntracked: includeUntracked,
	})
	if err == nil {
		e.notifyChange()
	}
	return err
}

// RunGoCheck runs `go build` or `go vet` inside the selected workspace root
// (automatically applying `-mod=readonly` when inconsistent vendor/ was detected)
// inside an isolated OS process group guarded by physical directory & Git
// identity pins and OS kernel directory/HEAD event watching. Context
// cancellation, timeout, directory/Git drift, and process-group cleanup
// failures are returned as non-nil errors rather than being masked as ordinary
// check failures.
func (e *Engine) RunGoCheck(ctx context.Context, kind, pkg, root string) (*GoCheckResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	kind = strings.ToLower(strings.TrimSpace(kind))
	if kind != "vet" {
		kind = "build"
	}
	target, localPkg, err := e.ResolveRootAndPackage(root, pkg)
	if err != nil {
		return nil, err
	}
	if localPkg == "" {
		localPkg = "./..."
	}
	if strings.HasPrefix(localPkg, "-") {
		return nil, fmt.Errorf("invalid go package pattern %q", localPkg)
	}

	resRoot := ""
	if e.IsMultiRoot() || strings.TrimSpace(root) != "" {
		resRoot = target.Name
	}

	normDir, resolvedDir, hasResolved := e.normalizeTargetDir(target.Dir)
	execDir := normDir
	if hasResolved && resolvedDir != "" {
		execDir = resolvedDir
	}

	var dirPin engineDirIdentityPin
	if ctxPin, hasPin := testDirPinFromContext(ctx); hasPin {
		if err := ctxPin.verifyTarget(target.Dir, execDir); err != nil {
			return &GoCheckResult{
				Root:    resRoot,
				Kind:    kind,
				Package: localPkg,
				OK:      false,
				Output:  err.Error(),
			}, fmt.Errorf("verify check root %q: %w", target.Dir, err)
		}
		dirPin = ctxPin
		if isEmptyEnginePath(dirPin.rawDir) && !isEmptyEnginePath(target.Dir) {
			if reqInfo, statErr := os.Stat(target.Dir); statErr == nil && reqInfo.IsDir() && os.SameFile(dirPin.startCanonInfo, reqInfo) {
				dirPin.rawDir = target.Dir
				dirPin.startRawInfo = reqInfo
			}
		}
		if !dirPin.checkGitIdentity && hasEngineGitRepoMetadata(dirPin.startCanonPath) {
			if gitPin, gitErr := dirPin.withGitIdentity("", "", false, "", false); gitErr == nil {
				dirPin = gitPin
			}
		}
	} else {
		var pinErr error
		dirPin, pinErr = captureEngineExecutionPin(target.Dir, execDir)
		if pinErr != nil {
			return nil, fmt.Errorf("verify check root %q: %w", target.Dir, pinErr)
		}
	}
	if preErr := dirPin.verify(); preErr != nil {
		return &GoCheckResult{
			Root:    resRoot,
			Kind:    kind,
			Package: localPkg,
			OK:      false,
			Output:  preErr.Error(),
		}, preErr
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return &GoCheckResult{
			Root:    resRoot,
			Kind:    kind,
			Package: localPkg,
			OK:      false,
			Output:  ctxErr.Error(),
		}, ctxErr
	}

	args := []string{kind}
	if e.usesModReadonlyInDir(execDir) {
		args = append(args, "-mod=readonly")
	}
	args = append(args, localPkg)

	start := time.Now()
	runCtx := gotools.WithTestDirIdentityGuard(ctx, dirPin.verify)
	runCtx = dirPin.attachWatchTargets(runCtx)

	out, runErr := gotools.RunCommandInDirWithGuard(runCtx, execDir, "go", args...)
	postDirErr := dirPin.verify()

	res := &GoCheckResult{
		Root:       resRoot,
		Kind:       kind,
		Package:    localPkg,
		OK:         runErr == nil && postDirErr == nil && ctx.Err() == nil,
		Output:     strings.TrimSpace(string(out)),
		DurationMs: time.Since(start).Milliseconds(),
	}

	if errors.Is(runErr, gotools.ErrDirIdentityDrifted) {
		res.OK = false
		return res, runErr
	}
	if postDirErr != nil {
		res.OK = false
		return res, postDirErr
	}
	if errors.Is(runErr, gotools.ErrProcessGroupCleanupFailed) {
		res.OK = false
		return res, runErr
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		res.OK = false
		return res, ctxErr
	}
	if errors.Is(runErr, context.Canceled) || errors.Is(runErr, context.DeadlineExceeded) {
		res.OK = false
		return res, runErr
	}
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			res.OK = false
			return res, nil
		}
		res.OK = false
		return res, runErr
	}
	return res, nil
}
