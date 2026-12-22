package workflow

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"gode/internal/ai"
	"gode/internal/engine"
)

// Stage identifies the current phase of a one-click task workflow.
type Stage string

const (
	StagePreparingGit  Stage = "preparing_git"
	StageRunningAI     Stage = "running_ai"
	StageRunningChecks Stage = "running_checks"
	StageAutoFixing    Stage = "auto_fixing"
	StageReviewReady   Stage = "review_ready"
	StageFailed        Stage = "failed"
	StageCanceled      Stage = "canceled"
)

// ProgressEvent reports real-time workflow transitions to the UI progress bar.
type ProgressEvent struct {
	Stage        Stage
	Message      string
	Branch       string
	WorktreePath string
	Attempt      int
	MaxRetries   int
	CheckResult  *CheckResult
	ExecDirPin   *DirIdentityPin
	Err          error
}

// AITurnFunc executes one AI coding/fix turn and returns when the turn finishes.
type AITurnFunc func(ctx context.Context, prompt string, attachments []ai.ContextAttachment, workdir string) error

type execDirPinContextKey struct{}
type gitPrepResultContextKey struct{}

// WithExecDirPin attaches an immutable execution directory physical identity
// pin to ctx so downstream AI turn admission and write guards bind against the
// exact directory prepared by the workflow without re-baselining.
func WithExecDirPin(ctx context.Context, pin DirIdentityPin) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if !pin.Active() {
		return ctx
	}
	return context.WithValue(ctx, execDirPinContextKey{}, pin)
}

// ExecDirPinFromContext extracts the immutable execution directory physical
// identity pin attached to ctx by WithExecDirPin (or workflow.Run).
func ExecDirPinFromContext(ctx context.Context) (DirIdentityPin, bool) {
	if ctx == nil {
		return DirIdentityPin{}, false
	}
	pin, ok := ctx.Value(execDirPinContextKey{}).(DirIdentityPin)
	if !ok || !pin.Active() {
		return DirIdentityPin{}, false
	}
	return pin, true
}

// WithGitPrepResult attaches the prepared Git workspace metadata (mode, branch,
// worktree path) to ctx so downstream AI turn setup can enforce the exact
// prepared branch and worktree identity.
func WithGitPrepResult(ctx context.Context, res GitPrepResult) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, gitPrepResultContextKey{}, res)
}

// GitPrepResultFromContext extracts the prepared Git workspace metadata
// attached to ctx by WithGitPrepResult (or workflow.Run).
func GitPrepResultFromContext(ctx context.Context) (GitPrepResult, bool) {
	if ctx == nil {
		return GitPrepResult{}, false
	}
	res, ok := ctx.Value(gitPrepResultContextKey{}).(GitPrepResult)
	return res, ok
}

// ChangedFilesFunc optionally returns file paths (relative or absolute) edited
// during the AI turn inside workdir so DetermineTestPackages can narrow `go test`.
type ChangedFilesFunc func(workdir string) []string

// RunSpec configures one complete task workflow run.
type RunSpec struct {
	Title         string
	IssueKey      string
	Prompt        string
	Attachments   []ai.ContextAttachment
	Git           GitPrepOptions
	InitialDirPin *DirIdentityPin // optional pre-captured physical directory pin; never re-baselined
	RunVet        bool
	RunTests      bool
	Race          bool
	TestPackage   string
	MaxFixRounds  int // default 2 when RunTests || RunVet
	RunAITurn     AITurnFunc
	ChangedFiles  ChangedFilesFunc
	OnProgress    func(ProgressEvent)
	OnTestLine    func(string)
}

// RunResult summarizes the completed workflow execution.
type RunResult struct {
	Stage       Stage
	Git         GitPrepResult
	Check       CheckResult
	ExecDirPin  *DirIdentityPin
	FixAttempts int
	Duration    time.Duration
	Summary     string
	Err         error
}

// Run executes the end-to-end task pipeline:
// PrepareGitSpace -> AI coding turn -> go vet / go test -> bounded AI auto-fix retries -> ReviewReady.
func Run(ctx context.Context, svc engine.Service, spec RunSpec) RunResult {
	if ctx == nil {
		ctx = context.Background()
	}
	start := time.Now()

	res := RunResult{}
	maxRetries := spec.MaxFixRounds
	if maxRetries < 0 {
		maxRetries = 0
	}

	var (
		gitRes        GitPrepResult
		baseDirPin    DirIdentityPin
		prePrepGitPin DirIdentityPin
		execDirPin    DirIdentityPin
	)

	emit := func(ev ProgressEvent) {
		if ev.ExecDirPin == nil && execDirPin.Active() {
			pinCopy := execDirPin
			ev.ExecDirPin = &pinCopy
		}
		if spec.OnProgress != nil {
			spec.OnProgress(ev)
		}
	}

	cancelWorkflow := func(cancelErr error, attempt int) RunResult {
		if cancelErr == nil {
			cancelErr = ctx.Err()
		}
		if cancelErr == nil {
			cancelErr = context.Canceled
		}
		res.Stage = StageCanceled
		res.Err = cancelErr
		res.Duration = time.Since(start)
		res.Summary = "任务已取消"
		if execDirPin.Active() {
			pinCopy := execDirPin
			res.ExecDirPin = &pinCopy
		}
		emit(ProgressEvent{
			Stage:        StageCanceled,
			Message:      res.Summary,
			Branch:       gitRes.Branch,
			WorktreePath: gitRes.WorktreePath,
			Attempt:      attempt,
			MaxRetries:   maxRetries,
			Err:          cancelErr,
		})
		return res
	}

	verifyDirs := func() error {
		if baseDirPin.Active() {
			if err := baseDirPin.Verify(); err != nil {
				return err
			}
		}
		if execDirPin.Active() && (execDirPin.HasGitIdentityPin() || !baseDirPin.Active() || execDirPin.RawDir() != baseDirPin.RawDir() || execDirPin.CanonPath() != baseDirPin.CanonPath()) {
			if err := execDirPin.Verify(); err != nil {
				return err
			}
		}
		return nil
	}

	failDirDrift := func(driftErr error, check *CheckResult, attempt int) RunResult {
		if driftErr == nil {
			driftErr = ErrWorkdirIdentityDrifted
		} else if !errors.Is(driftErr, ErrWorkdirIdentityDrifted) {
			driftErr = fmt.Errorf("%w: %v", ErrWorkdirIdentityDrifted, driftErr)
		}
		var checkSnap CheckResult
		if check != nil {
			checkSnap = *check
		} else {
			checkSnap = res.Check
		}
		checkSnap.OK = false
		checkSnap.SnapshotIncomplete = true
		checkSnap.DirIdentityDrifted = true
		if strings.TrimSpace(checkSnap.DirIdentityErr) == "" {
			checkSnap.DirIdentityErr = driftErr.Error()
		}
		if strings.TrimSpace(checkSnap.Summary) == "" {
			checkSnap.Summary = fmt.Sprintf("工作区物理目录身份已变更，工作流已立即中止: %v", driftErr)
		}
		if strings.TrimSpace(checkSnap.FailureLog) == "" {
			checkSnap.FailureLog = "### 物理目录身份校验失败\n" + checkSnap.Summary
		}
		if checkSnap.TestReport != nil {
			checkSnap.TestReport.SnapshotIncomplete = true
			if strings.TrimSpace(checkSnap.TestReport.BuildErr) == "" {
				checkSnap.TestReport.BuildErr = checkSnap.DirIdentityErr
			}
		}
		res.Check = checkSnap
		res.Stage = StageFailed
		res.Err = driftErr
		res.Duration = time.Since(start)
		res.Summary = checkSnap.Summary
		evCheck := res.Check
		emit(ProgressEvent{
			Stage:        StageFailed,
			Message:      res.Summary,
			Branch:       gitRes.Branch,
			WorktreePath: gitRes.WorktreePath,
			Attempt:      attempt,
			MaxRetries:   maxRetries,
			CheckResult:  &evCheck,
			Err:          driftErr,
		})
		return res
	}

	// 0. Capture ONE immutable physical directory identity pin at workflow entry
	// AND separately freeze sourceGitPin (source GitDir, worktree instance,
	// branch/detached state, and base commit OID) BEFORE StagePreparingGit so
	// switching the source branch during Git preparation can NEVER stash peer
	// changes or create a new branch / worktree from the wrong HEAD.
	var sourceGitPin DirIdentityPin
	if spec.InitialDirPin != nil && spec.InitialDirPin.Active() {
		baseDirPin = *spec.InitialDirPin
		if driftErr := verifyDirs(); driftErr != nil {
			return failDirDrift(driftErr, nil, 0)
		}
	} else if spec.Git.BaseDirPin != nil && spec.Git.BaseDirPin.Active() {
		baseDirPin = *spec.Git.BaseDirPin
		if driftErr := verifyDirs(); driftErr != nil {
			return failDirDrift(driftErr, nil, 0)
		}
	} else {
		baseDir, basePinRequired := resolveWorkflowInspectDir(svc, "", spec.Git.Root, spec.TestPackage)
		if baseDir != "" {
			pin, pinErr := CaptureDirIdentityPin(baseDir)
			if pinErr != nil {
				if basePinRequired {
					return failDirDrift(fmt.Errorf("%w: verify workspace directory %q: %v", ErrWorkdirIdentityDrifted, baseDir, pinErr), nil, 0)
				}
			} else {
				baseDirPin = pin
			}
		}
	}

	if baseDirPin.Active() && hasGitRepoMetadata(baseDirPin.CanonPath()) {
		if baseDirPin.HasGitIdentityPin() && baseDirPin.HasGitHeadOIDPin() {
			sourceGitPin = baseDirPin
			baseDirPin = baseDirPin.WithoutGitIdentityPin()
		} else if baseDirPin.HasGitIdentityPin() {
			if driftErr := baseDirPin.Verify(); driftErr != nil {
				return failDirDrift(driftErr, nil, 0)
			}
			srcPin, pinErr := baseDirPin.WithoutGitIdentityPin().WithGitBasePin()
			if pinErr != nil {
				return failDirDrift(fmt.Errorf("%w: verify source git branch in %q: %v", ErrWorkdirIdentityDrifted, baseDirPin.RawDir(), pinErr), nil, 0)
			}
			// Preserve explicit branch/detached/OID constraints from pre-captured pin.
			if baseDirPin.ExpectedDetached() {
				if !srcPin.ExpectedDetached() {
					return failDirDrift(fmt.Errorf("%w: git HEAD switched from detached HEAD to branch %q", ErrWorkdirIdentityDrifted, srcPin.ExpectedBranch()), nil, 0)
				}
				if expOID := baseDirPin.ExecutionIdentity().OID(); expOID != "" && srcPin.HeadOID() != expOID {
					return failDirDrift(fmt.Errorf("%w: detached git HEAD commit changed for %q (got %q, want %q)", ErrWorkdirIdentityDrifted, baseDirPin.RawDir(), srcPin.HeadOID(), expOID), nil, 0)
				}
			}
			if exp := baseDirPin.ExpectedBranch(); exp != "" && (srcPin.ExpectedDetached() || srcPin.ExpectedBranch() != exp) {
				return failDirDrift(fmt.Errorf("%w: git branch changed for %q (got %q, want %q)", ErrWorkdirIdentityDrifted, baseDirPin.RawDir(), srcPin.ExpectedBranch(), exp), nil, 0)
			}
			sourceGitPin = srcPin
			baseDirPin = baseDirPin.WithoutGitIdentityPin()
		} else {
			srcPin, pinErr := baseDirPin.WithGitBasePin()
			if pinErr != nil {
				return failDirDrift(fmt.Errorf("%w: verify source git branch in %q: %v", ErrWorkdirIdentityDrifted, baseDirPin.RawDir(), pinErr), nil, 0)
			}
			sourceGitPin = srcPin
		}
		if driftErr := sourceGitPin.Verify(); driftErr != nil {
			return failDirDrift(driftErr, nil, 0)
		}
		prePrepGitPin = sourceGitPin.ForExecution()
	}

	// 1. Prepare Git branch (default) or isolated Worktree.
	emit(ProgressEvent{Stage: StagePreparingGit, Message: "正在准备 Git 分支与执行环境..."})
	// Re-verify immediately AFTER StagePreparingGit progress callback so a swap
	// or source branch switch during UI/progress notification never mutates a
	// replacement repository, stashes peer changes, or branches off the wrong HEAD.
	if driftErr := verifyDirs(); driftErr != nil {
		return failDirDrift(driftErr, nil, 0)
	}
	if sourceGitPin.Active() {
		if driftErr := sourceGitPin.Verify(); driftErr != nil {
			return failDirDrift(driftErr, nil, 0)
		}
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return cancelWorkflow(ctxErr, 0)
	}
	gitOpts := spec.Git
	if sourceGitPin.Active() {
		pinCopy := sourceGitPin
		gitOpts.BaseDirPin = &pinCopy
	} else if baseDirPin.Active() {
		pinCopy := baseDirPin
		gitOpts.BaseDirPin = &pinCopy
	}
	var err error
	gitRes, err = PrepareGitSpace(ctx, svc, gitOpts)
	if err != nil {
		if errors.Is(err, ErrWorkdirIdentityDrifted) {
			return failDirDrift(err, nil, 0)
		}
		if ctx.Err() == nil {
			if driftErr := verifyDirs(); driftErr != nil {
				return failDirDrift(fmt.Errorf("%w: %v (git prep error: %v)", ErrWorkdirIdentityDrifted, driftErr, err), nil, 0)
			}
			if sourceGitPin.Active() {
				if driftErr := sourceGitPin.Verify(); driftErr != nil {
					return failDirDrift(fmt.Errorf("%w: %v (git prep error: %v)", ErrWorkdirIdentityDrifted, driftErr, err), nil, 0)
				}
			}
		}
		if ctxErr := ctx.Err(); ctxErr != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			if ctxErr != nil {
				return cancelWorkflow(ctxErr, 0)
			}
			return cancelWorkflow(err, 0)
		}
		res.Stage = stageFromErr(err)
		res.Err = err
		res.Duration = time.Since(start)
		res.Summary = err.Error()
		emit(ProgressEvent{Stage: res.Stage, Message: err.Error(), Err: err})
		return res
	}
	res.Git = gitRes

	if driftErr := verifyDirs(); driftErr != nil {
		return failDirDrift(driftErr, nil, 0)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return cancelWorkflow(ctxErr, 0)
	}

	workdir := nonEmptyWorkflowPath(gitRes.WorktreePath)
	if (spec.Git.Mode == ModeWorktree || gitRes.Mode == ModeWorktree) && workdir == "" {
		err := fmt.Errorf("worktree mode requested but no isolated worktree directory was prepared")
		res.Stage = StageFailed
		res.Err = err
		res.Duration = time.Since(start)
		res.Summary = err.Error()
		emit(ProgressEvent{Stage: StageFailed, Message: err.Error(), Branch: gitRes.Branch, Err: err})
		return res
	}
	if workdir != "" {
		if sourceGitPin.Active() {
			if driftErr := sourceGitPin.Verify(); driftErr != nil {
				return failDirDrift(driftErr, nil, 0)
			}
		}
		wtPin, pinErr := CaptureWorktreeDirIdentityPin(workdir, gitRes.Branch)
		if pinErr != nil {
			return failDirDrift(fmt.Errorf("%w: verify worktree directory %q: %v", ErrWorkdirIdentityDrifted, workdir, pinErr), nil, 0)
		}
		execDirPin = wtPin
	} else {
		execDirPin = baseDirPin
		if execDirPin.Active() && hasGitRepoMetadata(execDirPin.CanonPath()) {
			if gitRes.Mode == ModeNewBranch {
				branchPin, pinErr := execDirPin.WithGitBranchPin(gitRes.Branch)
				if pinErr != nil {
					return failDirDrift(fmt.Errorf("%w: verify branch %q in %q: %v", ErrWorkdirIdentityDrifted, gitRes.Branch, execDirPin.RawDir(), pinErr), nil, 0)
				}
				execDirPin = branchPin
			} else if prePrepGitPin.Active() {
				if sourceGitPin.Active() {
					if driftErr := sourceGitPin.Verify(); driftErr != nil {
						return failDirDrift(driftErr, nil, 0)
					}
				}
				if driftErr := prePrepGitPin.Verify(); driftErr != nil {
					return failDirDrift(driftErr, nil, 0)
				}
				execDirPin = prePrepGitPin
			} else if !execDirPin.HasGitIdentityPin() {
				expBranch := strings.TrimSpace(gitRes.Branch)
				if expBranch == "(detached)" || strings.HasPrefix(expBranch, "(") {
					expBranch = ""
				}
				branchPin, pinErr := execDirPin.WithGitBranchPin(expBranch)
				if pinErr != nil {
					return failDirDrift(fmt.Errorf("%w: verify branch %q in %q: %v", ErrWorkdirIdentityDrifted, gitRes.Branch, execDirPin.RawDir(), pinErr), nil, 0)
				}
				execDirPin = branchPin
			}
		}
	}
	if execDirPin.Active() {
		pinCopy := execDirPin
		res.ExecDirPin = &pinCopy
	}

	turnCtx := ctx
	if execDirPin.Active() {
		turnCtx = WithExecDirPin(turnCtx, execDirPin)
	}
	turnCtx = WithGitPrepResult(turnCtx, gitRes)

	// Gate 1: Verify physical directory identity right BEFORE initial AI turn.
	if driftErr := verifyDirs(); driftErr != nil {
		return failDirDrift(driftErr, nil, 0)
	}

	// 2. Initial AI implementation turn.
	if spec.RunAITurn != nil {
		emit(ProgressEvent{
			Stage:        StageRunningAI,
			Message:      fmt.Sprintf("AI 正在执行任务（分支 %s）...", gitRes.Branch),
			Branch:       gitRes.Branch,
			WorktreePath: gitRes.WorktreePath,
		})
		// Re-verify immediately AFTER StageRunningAI progress callback so a swap
		// or worktree move during callback delivery halts with 0 AI calls.
		if driftErr := verifyDirs(); driftErr != nil {
			return failDirDrift(driftErr, nil, 0)
		}
		if err := spec.RunAITurn(turnCtx, spec.Prompt, spec.Attachments, workdir); err != nil {
			if errors.Is(err, ErrWorkdirIdentityDrifted) {
				return failDirDrift(err, nil, 0)
			}
			if ctx.Err() == nil {
				if driftErr := verifyDirs(); driftErr != nil {
					return failDirDrift(fmt.Errorf("%w: %v (ai turn error: %v)", ErrWorkdirIdentityDrifted, driftErr, err), nil, 0)
				}
			}
			res.Stage = stageFromErr(err)
			res.Err = err
			res.Duration = time.Since(start)
			res.Summary = err.Error()
			emit(ProgressEvent{Stage: res.Stage, Message: err.Error(), Branch: gitRes.Branch, WorktreePath: gitRes.WorktreePath, Err: err})
			return res
		}
	}

	// Gate 2: Verify physical directory identity right AFTER initial AI turn and
	// BEFORE running checks or transitioning to StageReviewReady.
	if driftErr := verifyDirs(); driftErr != nil {
		return failDirDrift(driftErr, nil, 0)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return cancelWorkflow(ctxErr, 0)
	}

	// 3. Post-edit automated checks (go vet + go test) + bounded auto-fix loop.
	if !spec.RunVet && !spec.RunTests {
		res.Stage = StageReviewReady
		res.Duration = time.Since(start)
		res.Summary = fmt.Sprintf("任务执行完成（分支 %s），请审阅变更", gitRes.Branch)
		emit(ProgressEvent{Stage: StageReviewReady, Message: res.Summary, Branch: gitRes.Branch, WorktreePath: gitRes.WorktreePath})
		return res
	}

	for attempt := 0; ; attempt++ {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return cancelWorkflow(ctxErr, attempt)
		}

		// Gate before ChangedFiles and RunChecks: never inspect or test a replacement repo.
		if driftErr := verifyDirs(); driftErr != nil {
			return failDirDrift(driftErr, nil, attempt)
		}

		var changed []string
		if spec.ChangedFiles != nil {
			changed = spec.ChangedFiles(workdir)
		}
		rootForRel := spec.Git.Root
		if workdir != "" {
			rootForRel = workdir
		}
		targetPkg := DetermineTestPackages(changed, rootForRel, spec.TestPackage)

		if driftErr := verifyDirs(); driftErr != nil {
			return failDirDrift(driftErr, nil, attempt)
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return cancelWorkflow(ctxErr, attempt)
		}

		emit(ProgressEvent{
			Stage:        StageRunningChecks,
			Message:      fmt.Sprintf("正在校验代码与运行测试 (%s)...", targetPkg),
			Branch:       gitRes.Branch,
			WorktreePath: gitRes.WorktreePath,
			Attempt:      attempt,
			MaxRetries:   maxRetries,
		})
		if driftErr := verifyDirs(); driftErr != nil {
			return failDirDrift(driftErr, nil, attempt)
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return cancelWorkflow(ctxErr, attempt)
		}

		var pinArg *DirIdentityPin
		if execDirPin.Active() {
			pinCopy := execDirPin
			pinArg = &pinCopy
		}

		checkRes, err := RunChecks(ctx, svc, CheckRequest{
			RunVet:        spec.RunVet,
			RunTests:      spec.RunTests,
			Race:          spec.Race,
			Package:       targetPkg,
			Root:          spec.Git.Root,
			WorktreeDir:   workdir,
			InitialDirPin: pinArg,
			OnTestLine:    spec.OnTestLine,
		})

		// Gate 3: Immediately halt on physical directory identity drift — NEVER
		// enter the auto-fix retry loop, NEVER invoke AI again, NEVER re-run
		// checks against a replacement repo, and NEVER report StageReviewReady.
		postCheckDriftErr := verifyDirs()
		if checkRes.DirIdentityDrifted || errors.Is(err, ErrWorkdirIdentityDrifted) || postCheckDriftErr != nil {
			var driftErr error
			switch {
			case errors.Is(err, ErrWorkdirIdentityDrifted):
				driftErr = err
			case postCheckDriftErr != nil:
				driftErr = postCheckDriftErr
			case strings.TrimSpace(checkRes.DirIdentityErr) != "":
				driftErr = fmt.Errorf("%w: %s", ErrWorkdirIdentityDrifted, checkRes.DirIdentityErr)
			default:
				driftErr = ErrWorkdirIdentityDrifted
			}
			return failDirDrift(driftErr, &checkRes, attempt)
		}

		// Gate 3b: Always honor context cancellation/deadline BEFORE retrying
		// or transitioning to StageReviewReady (even when MaxFixRounds == 0).
		if ctxErr := ctx.Err(); ctxErr != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			if ctxErr != nil {
				return cancelWorkflow(ctxErr, attempt)
			}
			return cancelWorkflow(err, attempt)
		}

		if err != nil {
			res.Stage = stageFromErr(err)
			res.Err = err
			res.Duration = time.Since(start)
			res.Summary = err.Error()
			emit(ProgressEvent{
				Stage:        res.Stage,
				Message:      err.Error(),
				Branch:       gitRes.Branch,
				WorktreePath: gitRes.WorktreePath,
				Attempt:      attempt,
				MaxRetries:   maxRetries,
				Err:          err,
			})
			return res
		}
		res.Check = checkRes

		if checkRes.OK {
			// Gate 5: Final physical identity and cancellation gate right before StageReviewReady.
			if driftErr := verifyDirs(); driftErr != nil {
				return failDirDrift(driftErr, &checkRes, attempt)
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return cancelWorkflow(ctxErr, attempt)
			}
			res.Stage = StageReviewReady
			res.Duration = time.Since(start)
			res.Summary = fmt.Sprintf("分支 %s · %s", gitRes.Branch, checkRes.Summary)
			evCheck := checkRes
			emit(ProgressEvent{
				Stage:        StageReviewReady,
				Message:      res.Summary,
				Branch:       gitRes.Branch,
				WorktreePath: gitRes.WorktreePath,
				CheckResult:  &evCheck,
			})
			return res
		}

		// Failed checks (stable physical directory): retry via AI if budget remains.
		if attempt >= maxRetries || spec.RunAITurn == nil {
			if driftErr := verifyDirs(); driftErr != nil {
				return failDirDrift(driftErr, &checkRes, attempt)
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return cancelWorkflow(ctxErr, attempt)
			}
			res.Stage = StageReviewReady
			res.Duration = time.Since(start)
			res.Summary = fmt.Sprintf("分支 %s · %s（已达自动修复上限 %d 轮，请人工查看）", gitRes.Branch, checkRes.Summary, maxRetries)
			evCheck := checkRes
			emit(ProgressEvent{
				Stage:        StageReviewReady,
				Message:      res.Summary,
				Branch:       gitRes.Branch,
				WorktreePath: gitRes.WorktreePath,
				Attempt:      attempt,
				MaxRetries:   maxRetries,
				CheckResult:  &evCheck,
			})
			return res
		}

		// Gate 4a: Verify physical directory identity right BEFORE launching an auto-fix retry turn.
		if driftErr := verifyDirs(); driftErr != nil {
			return failDirDrift(driftErr, &checkRes, attempt)
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return cancelWorkflow(ctxErr, attempt)
		}

		evCheck := checkRes
		emit(ProgressEvent{
			Stage:        StageAutoFixing,
			Message:      fmt.Sprintf("%s，正在第 %d/%d 轮交回 AI 自动修复...", checkRes.Summary, attempt+1, maxRetries),
			Branch:       gitRes.Branch,
			WorktreePath: gitRes.WorktreePath,
			Attempt:      attempt + 1,
			MaxRetries:   maxRetries,
			CheckResult:  &evCheck,
		})
		// Re-verify immediately AFTER StageAutoFixing progress callback so a swap
		// during callback delivery halts with 0 retry AI calls.
		if driftErr := verifyDirs(); driftErr != nil {
			return failDirDrift(driftErr, &checkRes, attempt+1)
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return cancelWorkflow(ctxErr, attempt+1)
		}

		res.FixAttempts++
		fixPrompt := buildAutoFixPrompt(spec.IssueKey, checkRes.FailureLog, attempt+1, maxRetries)
		if err := spec.RunAITurn(turnCtx, fixPrompt, nil, workdir); err != nil {
			if errors.Is(err, ErrWorkdirIdentityDrifted) {
				return failDirDrift(err, &checkRes, attempt+1)
			}
			if ctx.Err() == nil {
				if driftErr := verifyDirs(); driftErr != nil {
					return failDirDrift(fmt.Errorf("%w: %v (auto-fix error: %v)", ErrWorkdirIdentityDrifted, driftErr, err), &checkRes, attempt+1)
				}
			}
			if ctxErr := ctx.Err(); ctxErr != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				if ctxErr != nil {
					return cancelWorkflow(ctxErr, attempt+1)
				}
				return cancelWorkflow(err, attempt+1)
			}
			res.Stage = stageFromErr(err)
			res.Err = err
			res.Duration = time.Since(start)
			res.Summary = err.Error()
			emit(ProgressEvent{
				Stage:        res.Stage,
				Message:      err.Error(),
				Branch:       gitRes.Branch,
				WorktreePath: gitRes.WorktreePath,
				Attempt:      attempt + 1,
				MaxRetries:   maxRetries,
				Err:          err,
			})
			return res
		}

		// Gate 4b: Verify physical directory identity right AFTER auto-fix turn and BEFORE next RunChecks.
		if driftErr := verifyDirs(); driftErr != nil {
			return failDirDrift(driftErr, &checkRes, attempt+1)
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return cancelWorkflow(ctxErr, attempt+1)
		}
	}
}

func buildAutoFixPrompt(issueKey, failureLog string, round, maxRounds int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "自动验证未通过（第 %d/%d 轮自动修复）。", round, maxRounds)
	if issueKey != "" {
		fmt.Fprintf(&b, "请在不偏离工单 %s 需求的前提下，精准修复以下报错并确保测试全部通过：\n\n", issueKey)
	} else {
		b.WriteString("请精准修复以下报错并确保测试全部通过：\n\n")
	}
	b.WriteString(failureLog)
	return b.String()
}

func stageFromErr(err error) Stage {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return StageCanceled
	}
	return StageFailed
}
