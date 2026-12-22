// Package workflow orchestrates one-click ticket/task execution pipelines in
// Gode: creating a feature branch (default) or isolated Git worktree, injecting
// Jira/Confluence context into AI execution, and running go vet + go test with
// bounded auto-fix retries.
package workflow

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gode/internal/engine"
	"gode/internal/git"
	"gode/internal/gitidentity"
)

// ExecutionMode selects where the task executes.
type ExecutionMode string

const (
	// ModeNewBranch creates and checks out a new branch in the active workspace (default).
	ModeNewBranch ExecutionMode = "branch"
	// ModeWorktree creates an isolated linked Git worktree without touching the active workspace.
	ModeWorktree ExecutionMode = "worktree"
	// ModeCurrentBranch executes directly on the active workspace's current branch.
	ModeCurrentBranch ExecutionMode = "current_branch"
)

// DirtyTreePolicy decides what to do when ModeNewBranch encounters uncommitted changes.
type DirtyTreePolicy string

const (
	DirtyPolicyFail           DirtyTreePolicy = ""               // abort and ask user
	DirtyPolicyUseWorktree    DirtyTreePolicy = "worktree"       // transparently switch to isolated worktree
	DirtyPolicyKeepCurrent    DirtyTreePolicy = "current_branch" // stay on current branch without switching
	DirtyPolicyStashAndBranch DirtyTreePolicy = "stash"          // stash uncommitted changes then create new branch
)

var nonSlugCharsRe = regexp.MustCompile(`[^a-zA-Z0-9]+`)

// SuggestBranchName builds a concise Git branch name like "feat/PROJ-123-refund-idempotency".
func SuggestBranchName(issueKey, title string) string {
	key := strings.TrimSpace(issueKey)
	key = strings.Trim(nonSlugCharsRe.ReplaceAllString(key, "-"), "-")
	slug := strings.ToLower(strings.TrimSpace(title))
	if key != "" {
		slug = strings.TrimPrefix(slug, strings.ToLower(key))
	}
	slug = strings.Trim(nonSlugCharsRe.ReplaceAllString(slug, "-"), "-")
	if len(slug) > 36 {
		slug = strings.TrimRight(slug[:36], "-")
	}
	switch {
	case key != "" && slug != "":
		return "feat/" + key + "-" + slug
	case key != "":
		return "feat/" + key
	case slug != "":
		return "feat/" + slug
	default:
		return "feat/gode-task"
	}
}

// GitPrepOptions configures branch/worktree preparation for a task workflow.
type GitPrepOptions struct {
	Mode        ExecutionMode
	BranchName  string
	BaseRef     string
	WorktreeDir string
	DirtyPolicy DirtyTreePolicy
	Root        string
	BaseDirPin  *DirIdentityPin // optional pre-captured physical directory pin; verified before every Git side effect
}

// GitPrepResult describes the prepared branch or worktree directory.
type GitPrepResult struct {
	Mode         ExecutionMode
	Branch       string
	WorktreePath string
	Stashed      bool
}

// PrepareGitSpace prepares the target branch or isolated worktree according to opts.
// Defaults to ModeNewBranch (creating a branch directly in the active workspace).
func PrepareGitSpace(ctx context.Context, svc engine.Service, opts GitPrepOptions) (GitPrepResult, error) {
	var physicalBasePin DirIdentityPin
	if opts.BaseDirPin != nil && opts.BaseDirPin.Active() {
		physicalBasePin = opts.BaseDirPin.WithoutGitIdentityPin()
	}
	effectiveBaseRef := strings.TrimSpace(opts.BaseRef)
	expectedUnborn := false
	if effectiveBaseRef == "" && opts.BaseDirPin != nil && opts.BaseDirPin.HasGitHeadOIDPin() {
		if opts.BaseDirPin.ExpectedUnborn() {
			expectedUnborn = true
		} else {
			effectiveBaseRef = opts.BaseDirPin.HeadOID()
		}
	} else if effectiveBaseRef != "" && !isGitHexOID(effectiveBaseRef) && opts.BaseDirPin != nil && opts.BaseDirPin.Active() {
		if resolvedOID, rErr := gitidentity.ResolveCommitOID(opts.BaseDirPin.CanonPath(), effectiveBaseRef); rErr == nil && resolvedOID != "" {
			effectiveBaseRef = resolvedOID
		}
	}
	verifyBaseDir := func() error {
		if opts.BaseDirPin == nil || !opts.BaseDirPin.Active() {
			return nil
		}
		if err := opts.BaseDirPin.Verify(); err != nil {
			return err
		}
		if targetDir, _ := resolveWorkflowInspectDir(svc, "", opts.Root, ""); targetDir != "" {
			if err := opts.BaseDirPin.verifyTargetDir(targetDir); err != nil {
				return err
			}
		}
		return nil
	}
	verifyPostNewBranch := func(createdBranch string) error {
		if physicalBasePin.Active() {
			if err := physicalBasePin.Verify(); err != nil {
				return err
			}
			if targetDir, _ := resolveWorkflowInspectDir(svc, "", opts.Root, ""); targetDir != "" {
				if err := physicalBasePin.verifyTargetDir(targetDir); err != nil {
					return err
				}
			}
		}
		if opts.BaseDirPin != nil && opts.BaseDirPin.Active() && opts.BaseDirPin.HasGitIdentityPin() {
			if err := verifyGitDirBranchAtBase(
				opts.BaseDirPin.CanonPath(),
				createdBranch,
				effectiveBaseRef,
				expectedUnborn,
				opts.BaseDirPin.GitDir(),
				opts.BaseDirPin.WorktreeInstanceID(),
			); err != nil {
				return err
			}
		}
		return nil
	}

	if err := verifyBaseDir(); err != nil {
		return GitPrepResult{}, err
	}

	mode := opts.Mode
	if mode == "" {
		mode = ModeNewBranch
	}
	if mode == ModeCurrentBranch {
		st, err := svc.GitStatus(ctx, opts.Root)
		if driftErr := verifyBaseDir(); driftErr != nil {
			if err != nil {
				return GitPrepResult{}, fmt.Errorf("%w (git status error: %v)", driftErr, err)
			}
			return GitPrepResult{}, driftErr
		}
		if err == nil && st != nil {
			return GitPrepResult{Mode: ModeCurrentBranch, Branch: st.Branch}, nil
		}
		return GitPrepResult{Mode: ModeCurrentBranch}, nil
	}

	ctrl, ok := svc.(engine.GitBranchController)
	if !ok {
		return GitPrepResult{}, fmt.Errorf("workspace engine does not support git branch/worktree operations")
	}

	branchName := strings.TrimSpace(opts.BranchName)
	if branchName == "" {
		branchName = "feat/gode-task"
	}

	// Check dirty status when staying in the active workspace.
	if mode == ModeNewBranch {
		if err := verifyBaseDir(); err != nil {
			return GitPrepResult{}, err
		}
		st, err := svc.GitStatus(ctx, opts.Root)
		if err != nil {
			if driftErr := verifyBaseDir(); driftErr != nil {
				return GitPrepResult{}, fmt.Errorf("%w (git status error: %v)", driftErr, err)
			}
			return GitPrepResult{}, fmt.Errorf("检查 Git 工作区状态失败: %w", err)
		}
		if err := verifyBaseDir(); err != nil {
			return GitPrepResult{}, err
		}
		if st != nil && st.IsRepo {
			dirtyCount := len(st.Staged) + len(st.Unstaged) + len(st.Conflicts)
			if dirtyCount > 0 {
				switch opts.DirtyPolicy {
				case DirtyPolicyUseWorktree:
					mode = ModeWorktree
				case DirtyPolicyKeepCurrent:
					if err := verifyBaseDir(); err != nil {
						return GitPrepResult{}, err
					}
					return GitPrepResult{Mode: ModeCurrentBranch, Branch: st.Branch}, nil
				case DirtyPolicyStashAndBranch:
					if err := verifyBaseDir(); err != nil {
						return GitPrepResult{}, err
					}
					if err := ctrl.GitStashSave(ctx, "gode-workflow: before "+branchName, true, opts.Root); err != nil {
						if driftErr := verifyBaseDir(); driftErr != nil {
							return GitPrepResult{}, fmt.Errorf("%w (git stash error: %v)", driftErr, err)
						}
						return GitPrepResult{}, fmt.Errorf("stash uncommitted changes: %w", err)
					}
					if err := verifyBaseDir(); err != nil {
						return GitPrepResult{}, err
					}
					if err := ctrl.GitCreateBranch(ctx, branchName, effectiveBaseRef, true, opts.Root); err != nil {
						if driftErr := verifyBaseDir(); driftErr != nil {
							return GitPrepResult{}, fmt.Errorf("%w (create branch %s error: %v)", driftErr, branchName, err)
						}
						return GitPrepResult{}, fmt.Errorf("create branch %s: %w", branchName, err)
					}
					if err := verifyPostNewBranch(branchName); err != nil {
						return GitPrepResult{}, err
					}
					return GitPrepResult{Mode: ModeNewBranch, Branch: branchName, Stashed: true}, nil
				default:
					return GitPrepResult{}, fmt.Errorf("当前工作区存在 %d 处未提交改动，请选择改用独立 Worktree、在当前分支执行或先 Stash", dirtyCount)
				}
			}
		}
	}

	if mode == ModeNewBranch {
		if err := verifyBaseDir(); err != nil {
			return GitPrepResult{}, err
		}
		if err := ctrl.GitCreateBranch(ctx, branchName, effectiveBaseRef, true, opts.Root); err != nil {
			if driftErr := verifyBaseDir(); driftErr != nil {
				return GitPrepResult{}, fmt.Errorf("%w (create branch %s error: %v)", driftErr, branchName, err)
			}
			return GitPrepResult{}, fmt.Errorf("create branch %s: %w", branchName, err)
		}
		if err := verifyPostNewBranch(branchName); err != nil {
			return GitPrepResult{}, err
		}
		return GitPrepResult{Mode: ModeNewBranch, Branch: branchName}, nil
	}

	// ModeWorktree: create an isolated linked worktree on branchName.
	if err := verifyBaseDir(); err != nil {
		return GitPrepResult{}, err
	}
	wtDir := nonEmptyWorkflowPath(opts.WorktreeDir)
	if wtDir == "" {
		baseDir, _ := resolveWorkflowInspectDir(svc, "", opts.Root, "")
		if baseDir == "" {
			baseDir = nonEmptyWorkflowPath(opts.Root)
		}
		if baseDir == "" {
			roots, err := svc.ListWorkspaceRoots(ctx)
			if err != nil || len(roots) == 0 {
				return GitPrepResult{}, fmt.Errorf("cannot determine workspace root for worktree")
			}
			baseDir = nonEmptyWorkflowPath(roots[0].Dir)
		}
		if baseDir == "" {
			return GitPrepResult{}, fmt.Errorf("cannot determine workspace root for worktree")
		}
		if opts.BaseDirPin != nil && opts.BaseDirPin.Active() {
			if err := opts.BaseDirPin.verifyTargetDir(baseDir); err != nil {
				return GitPrepResult{}, err
			}
		}
		// Derive the default worktree directory from the verified canonical real
		// root so trailing-space directories like ".../app " stay distinct from
		// siblings like ".../app" and symlinks resolve consistently.
		worktreeBase := filepath.Clean(baseDir)
		if opts.BaseDirPin != nil && opts.BaseDirPin.Active() && nonEmptyWorkflowPath(opts.BaseDirPin.CanonPath()) != "" {
			worktreeBase = opts.BaseDirPin.CanonPath()
		} else if resolved, err := filepath.EvalSymlinks(baseDir); err == nil && nonEmptyWorkflowPath(resolved) != "" {
			worktreeBase = filepath.Clean(resolved)
		}
		safeSlug := strings.Trim(nonSlugCharsRe.ReplaceAllString(branchName, "-"), "-")
		candidate := filepath.Join(filepath.Dir(worktreeBase), filepath.Base(worktreeBase)+"-wt-"+safeSlug)
		for i := 2; i <= 20; i++ {
			if _, err := os.Stat(candidate); os.IsNotExist(err) {
				break
			}
			candidate = filepath.Join(filepath.Dir(worktreeBase), fmt.Sprintf("%s-wt-%s-%d", filepath.Base(worktreeBase), safeSlug, i))
		}
		wtDir = candidate
	}
	if err := verifyBaseDir(); err != nil {
		return GitPrepResult{}, err
	}
	createdPath, err := ctrl.GitCreateWorktree(ctx, git.CreateWorktreeOptions{
		DirPath: wtDir,
		Branch:  branchName,
		Base:    effectiveBaseRef,
	}, opts.Root)
	if err != nil {
		if driftErr := verifyBaseDir(); driftErr != nil {
			return GitPrepResult{}, fmt.Errorf("%w (create worktree %s error: %v)", driftErr, wtDir, err)
		}
		return GitPrepResult{}, fmt.Errorf("create worktree %s: %w", wtDir, err)
	}
	if err := verifyBaseDir(); err != nil {
		return GitPrepResult{}, err
	}
	if nonEmptyWorkflowPath(createdPath) == "" {
		return GitPrepResult{}, fmt.Errorf("create worktree %s returned empty worktree path", wtDir)
	}
	if opts.BaseDirPin != nil && opts.BaseDirPin.Active() && opts.BaseDirPin.HasGitIdentityPin() {
		if err := verifyGitDirBranchAtBase(createdPath, branchName, effectiveBaseRef, expectedUnborn, "", ""); err != nil {
			return GitPrepResult{}, err
		}
	}
	return GitPrepResult{
		Mode:         ModeWorktree,
		Branch:       branchName,
		WorktreePath: createdPath,
	}, nil
}
