package ui

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"gode/internal/ai"
	"gode/internal/engine"
	"gode/internal/git"
	"gode/internal/pr"
	"gode/internal/secrets"
)

type mockPRProvider struct {
	mu              sync.Mutex
	prs             []pr.PullRequest
	details         map[int]*pr.PRDetail
	checkLogs       map[string]string
	createdParams   []pr.CreatePRParams
	updatedTitles   []string
	addedComments   []string
	inlineParams    []pr.AddInlineCommentParams
	reviewParams    []pr.SubmitReviewParams
	mergeParams     []pr.MergeParams
	resolvedThreads map[string]bool
	repoLabels      []pr.Label
	setLabelCalls   [][]string
	nextNumber      int
}

func newMockPRProvider() *mockPRProvider {
	now := time.Now().Add(-15 * time.Minute)
	patchShift := strings.Join([]string{
		"@@ -1,5 +1,6 @@",
		" package service",
		" ",
		" func ComputeShift(hours int) int {",
		"-	return hours * 60",
		"+	if hours < 0 {",
		"+		return 0",
		"+	}",
		"+	return hours * 60",
		" }",
	}, "\n")
	patchTest := strings.Join([]string{
		"@@ -1,3 +1,5 @@",
		" package service",
		" ",
		"+func TestComputeShift() {}",
	}, "\n")

	pr412 := pr.PullRequest{
		ID:              "PR_412",
		Number:          412,
		Title:           "fix: guard negative shift duration",
		Body:            "## Summary\nPrevent negative duration in `ComputeShift`.\n\n- Guard negative hours\n- Add regression test",
		State:           pr.StateOpen,
		Author:          pr.User{Login: "zhangchuan"},
		HeadRef:         "feat/pr-ui",
		HeadSHA:         "abcdef1234567890",
		BaseRef:         "main",
		BaseSHA:         "1111111222222222",
		URL:             "https://github.com/banmashushu/gode/pull/412",
		CreatedAt:       now,
		UpdatedAt:       now,
		Additions:       5,
		Deletions:       1,
		ChangedFiles:    2,
		Mergeable:       "MERGEABLE",
		ReviewRequested: true,
		IsMine:          true,
		Labels:          []pr.Label{{Name: "bugfix", Color: "4E86F7"}},
		Reviewers: []pr.Reviewer{
			{User: pr.User{Login: "alex"}, State: pr.ReviewApproved},
		},
		ChecksSummary: pr.ChecksSummary{Pass: 2, Fail: 0, Pending: 0, Total: 2},
		CommentCount:  1,
	}
	pr409 := pr.PullRequest{
		ID:              "PR_409",
		Number:          409,
		Title:           "feat: stream onboarding retry backoff",
		Body:            "Add exponential backoff.",
		State:           pr.StateOpen,
		Author:          pr.User{Login: "wuqi623"},
		HeadRef:         "feat/backoff",
		HeadSHA:         "9999999888888888",
		BaseRef:         "main",
		URL:             "https://github.com/banmashushu/gode/pull/409",
		CreatedAt:       now.Add(-2 * time.Hour),
		UpdatedAt:       now.Add(-time.Hour),
		Additions:       24,
		Deletions:       4,
		ChangedFiles:    1,
		ReviewRequested: true,
		ChecksSummary:   pr.ChecksSummary{Pass: 1, Fail: 1, Total: 2},
	}

	det412 := &pr.PRDetail{
		PR: pr412,
		Commits: []pr.PRCommit{
			{SHA: "abcdef1234567890", ShortSHA: "abcdef1", Message: "fix: guard negative shift duration", Author: "zhangchuan", AuthoredAt: "10m ago", Additions: 5, Deletions: 1},
		},
		Files: []pr.PRFile{
			{Path: "app/service/shift.go", Status: "modified", Additions: 4, Deletions: 1, Patch: patchShift},
			{Path: "app/service/shift_test.go", Status: "added", Additions: 2, Deletions: 0, Patch: patchTest},
		},
		Threads: []pr.ReviewThread{
			{
				ID:   "TH_1",
				Path: "app/service/shift.go",
				Line: 5,
				Side: "RIGHT",
				Comments: []pr.Comment{
					{
						ID:         "CM_1",
						DatabaseID: 101,
						Author:     pr.User{Login: "alex"},
						Body:       "Prefer `<= 0` to short-circuit zero:\n```suggestion\n\tif hours <= 0 {\n```",
						CreatedAt:  now,
					},
				},
			},
		},
		Timeline: []pr.Comment{
			{ID: "IC_1", Author: pr.User{Login: "alex"}, Body: "Looks clean overall!", CreatedAt: now},
		},
		Checks: []pr.CheckRun{
			{ID: "CHK_1", Name: "go-test (unit)", Status: "completed", Conclusion: "success", Duration: "14s", DetailsURL: "https://github.com/banmashushu/gode/actions/runs/1/job/11", JobID: 11},
			{ID: "CHK_2", Name: "go-vet", Status: "completed", Conclusion: "success", Duration: "5s", DetailsURL: "https://github.com/banmashushu/gode/actions/runs/1/job/12", JobID: 12},
		},
	}

	return &mockPRProvider{
		prs: []pr.PullRequest{pr412, pr409},
		details: map[int]*pr.PRDetail{
			412: det412,
		},
		checkLogs: map[string]string{
			"CHK_1": "\x1b[32mPASS\x1b[0m\nok  example.com/app/service 0.042s\n",
			"CHK_2": "0 issues found.\n",
		},
		resolvedThreads: map[string]bool{},
		repoLabels: []pr.Label{
			{Name: "do not merge", Color: "d93f0b", Description: "Hold merge until approved"},
			{Name: "ready", Color: "0e8a16", Description: "Ready to merge"},
			{Name: "backend", Color: "1d76db", Description: "Backend changes"},
		},
		nextNumber: 413,
	}
}

func (m *mockPRProvider) Name() string { return "github" }
func (m *mockPRProvider) Viewer(context.Context) (pr.User, error) {
	return pr.User{Login: "zhangchuan"}, nil
}
func (m *mockPRProvider) AuthStatus(context.Context) pr.AuthStatus {
	return pr.AuthStatus{Authenticated: true, Source: "gh", Host: "github.com", User: pr.User{Login: "zhangchuan"}}
}
func (m *mockPRProvider) ListPRs(_ context.Context, _ pr.RepoRef, opts pr.ListOptions) ([]pr.PullRequest, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]pr.PullRequest, 0, len(m.prs))
	for _, p := range m.prs {
		if opts.State == pr.FilterOpen && p.State != pr.StateOpen && p.State != pr.StateDraft {
			continue
		}
		if opts.State == pr.FilterMerged && p.State != pr.StateMerged {
			continue
		}
		out = append(out, p)
	}
	return out, nil
}
func (m *mockPRProvider) FindBranchPR(_ context.Context, _ pr.RepoRef, headBranch string) (*pr.PullRequest, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.prs {
		if strings.EqualFold(m.prs[i].HeadRef, headBranch) {
			cp := m.prs[i]
			return &cp, nil
		}
	}
	return nil, nil
}
func (m *mockPRProvider) GetPRDetail(_ context.Context, _ pr.RepoRef, number int) (*pr.PRDetail, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if d, ok := m.details[number]; ok {
		cp := *d
		cp.Files = append([]pr.PRFile(nil), d.Files...)
		cp.Threads = append([]pr.ReviewThread(nil), d.Threads...)
		cp.Timeline = append([]pr.Comment(nil), d.Timeline...)
		cp.Checks = append([]pr.CheckRun(nil), d.Checks...)
		cp.Commits = append([]pr.PRCommit(nil), d.Commits...)
		return &cp, nil
	}
	return &pr.PRDetail{PR: pr.PullRequest{Number: number, Title: "Mock PR", State: pr.StateOpen}}, nil
}
func (m *mockPRProvider) GetCheckLog(_ context.Context, _ pr.RepoRef, check pr.CheckRun) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.checkLogs[check.ID], nil
}
func (m *mockPRProvider) UpdatePR(_ context.Context, _ pr.RepoRef, prNumber int, p pr.UpdatePRParams) (*pr.PullRequest, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	title := ""
	if p.Title != nil {
		title = strings.TrimSpace(*p.Title)
		m.updatedTitles = append(m.updatedTitles, title)
	}
	for i := range m.prs {
		if m.prs[i].Number == prNumber && title != "" {
			m.prs[i].Title = title
		}
	}
	if d, ok := m.details[prNumber]; ok && title != "" {
		d.PR.Title = title
		cp := d.PR
		return &cp, nil
	}
	return &pr.PullRequest{Number: prNumber, Title: title}, nil
}
func (m *mockPRProvider) CreatePR(_ context.Context, _ pr.RepoRef, p pr.CreatePRParams) (*pr.PullRequest, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.createdParams = append(m.createdParams, p)
	num := m.nextNumber
	m.nextNumber++
	st := pr.StateOpen
	if p.Draft {
		st = pr.StateDraft
	}
	created := pr.PullRequest{
		ID:      "PR_NEW",
		Number:  num,
		Title:   p.Title,
		Body:    p.Body,
		State:   st,
		IsDraft: p.Draft,
		Author:  pr.User{Login: "zhangchuan"},
		HeadRef: p.Head,
		BaseRef: p.Base,
		IsMine:  true,
	}
	m.prs = append([]pr.PullRequest{created}, m.prs...)
	m.details[num] = &pr.PRDetail{PR: created}
	return &created, nil
}
func (m *mockPRProvider) AddComment(_ context.Context, _ pr.RepoRef, _ int, _, body string) (*pr.Comment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.addedComments = append(m.addedComments, body)
	return &pr.Comment{ID: "CM_NEW", Author: pr.User{Login: "zhangchuan"}, Body: body, CreatedAt: time.Now()}, nil
}
func (m *mockPRProvider) ReplyToThread(_ context.Context, _ pr.RepoRef, _ int, _ string, _ int64, body string) (*pr.Comment, error) {
	return &pr.Comment{ID: "RP_NEW", Author: pr.User{Login: "zhangchuan"}, Body: body, CreatedAt: time.Now()}, nil
}
func (m *mockPRProvider) AddInlineComment(_ context.Context, _ pr.RepoRef, p pr.AddInlineCommentParams) (*pr.ReviewThread, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.inlineParams = append(m.inlineParams, p)
	revID := ""
	if p.AsPending {
		revID = "REV_PENDING_1"
	}
	return &pr.ReviewThread{
		ID:        "TH_INLINE_NEW",
		ReviewID:  revID,
		Path:      p.Path,
		Line:      p.Line,
		Side:      p.Side,
		IsPending: p.AsPending,
		Comments:  []pr.Comment{{ID: "CM_INL", Author: pr.User{Login: "zhangchuan"}, Body: p.Body, IsPending: p.AsPending, CreatedAt: time.Now()}},
	}, nil
}
func (m *mockPRProvider) ResolveThread(_ context.Context, _ pr.RepoRef, threadID string, resolve bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.resolvedThreads[threadID] = resolve
	return nil
}
func (m *mockPRProvider) SubmitReview(_ context.Context, _ pr.RepoRef, p pr.SubmitReviewParams) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reviewParams = append(m.reviewParams, p)
	return nil
}
func (m *mockPRProvider) MergePR(_ context.Context, _ pr.RepoRef, p pr.MergeParams) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.mergeParams = append(m.mergeParams, p)
	for i := range m.prs {
		if m.prs[i].Number == p.PRNumber {
			m.prs[i].State = pr.StateMerged
		}
	}
	if d, ok := m.details[p.PRNumber]; ok {
		d.PR.State = pr.StateMerged
	}
	return nil
}
func (m *mockPRProvider) RequestReviewers(_ context.Context, _ pr.RepoRef, _ int, _ []string) error {
	return nil
}
func (m *mockPRProvider) ListRepoLabels(_ context.Context, _ pr.RepoRef) ([]pr.Label, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]pr.Label(nil), m.repoLabels...), nil
}
func (m *mockPRProvider) SetPRLabels(_ context.Context, _ pr.RepoRef, prNumber int, labels []string) ([]pr.Label, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.setLabelCalls = append(m.setLabelCalls, append([]string(nil), labels...))
	colorByName := make(map[string]pr.Label, len(m.repoLabels))
	for _, lb := range m.repoLabels {
		colorByName[strings.ToLower(lb.Name)] = lb
	}
	out := make([]pr.Label, 0, len(labels))
	for _, name := range labels {
		if existing, ok := colorByName[strings.ToLower(name)]; ok {
			out = append(out, existing)
		} else {
			out = append(out, pr.Label{Name: name, Color: "5319e7"})
		}
	}
	for i := range m.prs {
		if m.prs[i].Number == prNumber {
			m.prs[i].Labels = out
		}
	}
	if d, ok := m.details[prNumber]; ok {
		d.PR.Labels = out
	}
	return out, nil
}

func setupPRTestRepo(t *testing.T) (*App, *mockPRProvider, string) {
	t.Helper()
	ws := writeWorkspace(t, map[string]string{
		"go.mod": "module example.com/prtest\n\ngo 1.22\n",
		"app/service/shift.go": strings.Join([]string{
			"package service",
			"",
			"func ComputeShift(hours int) int {",
			"\tif hours < 0 {",
			"\t\treturn 0",
			"\t}",
			"\treturn hours * 60",
			"}",
			"",
		}, "\n"),
	})

	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = ws
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=tester",
			"GIT_AUTHOR_EMAIL=tester@example.com",
			"GIT_COMMITTER_NAME=tester",
			"GIT_COMMITTER_EMAIL=tester@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-b", "main")
	runGit("add", ".")
	runGit("commit", "-m", "initial commit")
	runGit("checkout", "-b", "feat/pr-ui")

	eng, err := engine.New(ws, "gui")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	app := NewApp(eng, "MCP", filepath.Join(t.TempDir(), "settings.json"))
	cleanupTestApp(t, app)
	prov := newMockPRProvider()
	app.pr.testProvider = prov
	app.pr.testRemoteRef = &pr.RepoRef{
		Provider: "github",
		Host:     "github.com",
		Owner:    "banmashushu",
		Repo:     "gode",
		Remote:   "origin",
	}
	app.refreshGit()
	return app, prov, ws
}

func TestPRSidebarSwitchInboxSpotlightAndTabFlow(t *testing.T) {
	t.Parallel()
	app, prov, _ := setupPRTestRepo(t)
	app.showSidebar = true
	app.sidebarTab = 2

	tt := ui.NewTester(app.view, 1440, 900)
	tt.Frame()

	// Default Git sidebar remains Changes (preserving backward compatibility).
	if app.pr.gitSidebarMode != gitSidebarModeChanges {
		t.Fatalf("expected default gitSidebarMode=Changes, got %d", app.pr.gitSidebarMode)
	}
	if !tt.HasText("PR") {
		t.Fatalf("expected segmented PR toggle inside Git sidebar")
	}

	// Switch to PR Inbox and verify spotlight + PR list render.
	app.openPRSidebar()
	tt.Frame()
	if !tt.HasText("Pull Requests") || !tt.HasText("fix: guard negative shift duration") || !tt.HasText("#412") {
		t.Fatalf("expected PR Inbox with #412 rendered")
	}
	if !tt.HasText("feat: stream onboarding retry backoff") {
		t.Fatalf("expected second PR #409 in inbox")
	}

	// Open PR #412 editor tab and inspect Overview sub-tab.
	app.openPRTab(412, nil)
	pt := app.activePRTab()
	if pt == nil || pt.Detail == nil {
		t.Fatalf("expected active PR #412 tab loaded")
	}
	pt.AIReview = &ai.PRReviewReport{
		Summary: "Negative hours guard looks solid.",
		Bullets: []string{"Consider guarding hours == 0 early"},
		Hotspots: []ai.PRReviewHotspot{
			{FilePath: "app/service/shift.go", Line: 4, Severity: "medium", Note: "Edge case hours == 0"},
		},
	}
	tt.Frame()
	if !tt.HasText("AI Review") || !tt.HasText("Negative hours guard looks solid.") || !tt.HasText("@alex") {
		t.Fatalf("expected Overview AI summary and reviewer")
	}

	// Switch to Files sub-tab: sidebar auto-morphs to directory-grouped PR Files tree.
	app.switchPRSubtab(pt, prSubtabFiles)
	tt.Frame()
	if app.pr.sidebarView != prSidebarViewFiles {
		t.Fatalf("expected sidebar auto-switched to PR Files view")
	}
	if !tt.HasText("app/service") || !tt.HasText("shift.go") || !tt.HasText("0 / 2") {
		t.Fatalf("expected PR Files tree with directory grouping and 0/2 viewed progress")
	}

	// Pressing 'v' marks shift.go viewed and advances to shift_test.go.
	tt.Key(0, ui.KeyV)
	tt.Frame()
	if !pt.ViewedFiles["app/service/shift.go"] || pt.ActiveFileIdx != 1 {
		t.Fatalf("expected 'v' to mark shift.go viewed and advance to index 1, got viewed=%v idx=%d", pt.ViewedFiles, pt.ActiveFileIdx)
	}
	// Pressing 'k' navigates back to shift.go, and Unified mode renders cleanly.
	tt.Key(0, ui.KeyK)
	pt.DiffMode = 1
	tt.Frame()
	if pt.ActiveFileIdx != 0 {
		t.Fatalf("expected 'k' to return to file 0, got %d", pt.ActiveFileIdx)
	}

	// Inline composer submitting a pending suggestion comment updates Pending count.
	pt.Composer = &prInlineComposer{
		FilePath:       "app/service/shift.go",
		Line:           5,
		Side:           "RIGHT",
		OrigLine:       "\tif hours < 0 {",
		Text:           "Use <= 0 here",
		WithSuggestion: true,
		SuggestionCode: "\tif hours <= 0 {",
	}
	tt.Frame()
	app.submitPRInlineComment(pt, true)
	tt.Frame()
	if countPendingPRThreads(pt) != 1 {
		t.Fatalf("expected 1 pending thread after pending inline submit, got %d", countPendingPRThreads(pt))
	}
	if len(prov.inlineParams) != 1 || !prov.inlineParams[0].AsPending {
		t.Fatalf("expected provider AddInlineComment called with AsPending=true")
	}

	// Submit Review modal flushes pending review cleanly.
	app.openPRReviewModal(pt)
	app.pr.reviewModal.Event = pr.ReviewEventApprove
	app.pr.reviewModal.Body = "LGTM!"
	tt.Frame()
	app.submitPRReviewModal()
	tt.Frame()
	if len(prov.reviewParams) != 1 || prov.reviewParams[0].Event != pr.ReviewEventApprove {
		t.Fatalf("expected SubmitReview APPROVE recorded, got %+v", prov.reviewParams)
	}
	if app.pr.reviewModal.Open || countPendingPRThreads(pt) != 0 {
		t.Fatalf("expected review modal closed and pending threads cleared")
	}

	// Commits & Checks sub-tabs render commit list and ANSI-stripped check log.
	app.switchPRSubtab(pt, prSubtabCommits)
	tt.Frame()
	if !tt.HasText("abcdef1") {
		t.Fatalf("expected commit short SHA in Commits sub-tab")
	}
	app.switchPRSubtab(pt, prSubtabChecks)
	tt.Frame()
	if !tt.HasText("go-test (unit)") || !tt.HasText("example.com/app/service") {
		t.Fatalf("expected check run and stripped log output in Checks sub-tab")
	}
}

func TestPRGitLinkagesStatusBarPushBranchPickerGitLogAndSuggestion(t *testing.T) {
	t.Parallel()
	app, prov, ws := setupPRTestRepo(t)
	tt := ui.NewTester(app.view, 1440, 900)
	tt.Frame()

	// 1. Status bar shows matched current-branch PR chip (#412).
	if cur := app.findCachedPRForBranch("feat/pr-ui"); cur == nil || cur.Number != 412 {
		t.Fatalf("expected current branch PR #412 auto-matched, got %+v", cur)
	}
	if !tt.HasText("#412") {
		t.Fatalf("expected #412 PR chip rendered in status bar")
	}

	// 2. Branch Picker shows #412 badge next to feat/pr-ui.
	app.openBranchPickerModal()
	tt.Frame()
	if !tt.HasText("#412") {
		t.Fatalf("expected #412 PR badge in Branch Picker")
	}
	app.branchPickerOpen = false

	// 3. Git Log commit detail renders clickable #412 pill for merge commit subject.
	app.showGitLog = true
	app.gitCommits = []git.Commit{
		{
			SHA:     "deadbee",
			FullSHA: "deadbeef1234567890",
			Subject: "Merge pull request #412 from banmashushu/feat/pr-ui",
			Author:  "zhangchuan",
			TimeAgo: "just now",
		},
	}
	app.gitSelectedSHA = "deadbee"
	tt.Frame()
	if !tt.HasText("#412") {
		t.Fatalf("expected #412 PR pill in Git Log commit detail")
	}
	app.showGitLog = false

	// 4. Apply suggestion mutates local file when on PR head branch (feat/pr-ui).
	app.openPRTab(412, nil)
	pt := app.activePRTab()
	if pt == nil || pt.Detail == nil || len(pt.Detail.Threads) == 0 {
		t.Fatalf("expected PR #412 thread available")
	}
	th := pt.Detail.Threads[0]
	sug, ok := pr.ParseSuggestion(th.Comments[0].Body)
	if !ok {
		t.Fatalf("expected suggestion block parsed from thread comment")
	}
	// Anchor line 4 in workspace file is "\tif hours < 0 {"
	th.Line = 4
	app.applyPRSuggestionLocally(pt, th, sug)
	gotBytes, err := os.ReadFile(filepath.Join(ws, "app/service/shift.go"))
	if err != nil {
		t.Fatalf("read shift.go: %v", err)
	}
	if !strings.Contains(string(gotBytes), "if hours <= 0 {") || !pt.AppliedSuggestions[th.ID] {
		t.Fatalf("expected suggestion applied to shift.go, got:\n%s", string(gotBytes))
	}

	// 5. Post-push prompt appears when pushing a branch with no open PR.
	app.onGitBranchPushedForPR("feat/brand-new")
	app.openPRSidebar()
	tt.Frame()
	if !tt.HasText("feat/brand-new") {
		t.Fatalf("expected post-push Create PR banner for feat/brand-new")
	}

	// 6. Create PR modal submits and opens the newly created PR tab (#413).
	app.openCreatePRModal("feat/brand-new")
	app.pr.createModal.Title = "feat: add brand new feature"
	app.pr.createModal.Body = "Summary of brand new feature"
	tt.Frame()
	app.submitCreatePR()
	tt.Frame()
	if len(prov.createdParams) != 1 || app.activePRTab() == nil || app.activePRTab().Number != 413 {
		t.Fatalf("expected new PR #413 created and opened, created=%d active=%+v", len(prov.createdParams), app.activePRTab())
	}

	// 7. Merging PR #412 transitions state to Merged and surfaces post-merge branch cleanup banner.
	app.openPRTab(412, nil)
	pt412 := app.activePRTab()
	app.mergePRTab(pt412, pr.MergeSquash)
	tt.Frame()
	if pt412.Summary.State != pr.StateMerged || !pt412.PostMergeBanner {
		t.Fatalf("expected PR #412 merged with post-merge cleanup banner, state=%s banner=%v", pt412.Summary.State, pt412.PostMergeBanner)
	}
}

type memPRSecretBackend struct {
	mu   sync.Mutex
	data map[string]string
}

func (m *memPRSecretBackend) Save(service, account, secret string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.data == nil {
		m.data = map[string]string{}
	}
	m.data[service+"\x00"+account] = secret
	return nil
}
func (m *memPRSecretBackend) Load(service, account string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.data[service+"\x00"+account], nil
}
func (m *memPRSecretBackend) Delete(service, account string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.data, service+"\x00"+account)
	return nil
}

func TestSettingsGitPRHostAuthCard(t *testing.T) {
	t.Parallel()
	restore := secrets.SetBackendForTest(&memPRSecretBackend{})
	defer restore()

	app, _, _ := setupPRTestRepo(t)
	app.openSettings("git")
	tt := ui.NewTester(app.view, 1360, 860)
	tt.Frame()

	if !tt.HasText("Pull Requests") {
		t.Fatalf("expected Pull Requests & GitHub Auth card in Git settings page")
	}
}

type prChatMockBackend struct {
	reply string
}

func (b *prChatMockBackend) ID() string           { return "mock_pr_chat" }
func (b *prChatMockBackend) Name() string         { return "Mock PR Chat" }
func (b *prChatMockBackend) Kind() ai.BackendKind { return ai.BackendOpenAICompat }
func (b *prChatMockBackend) Capabilities() ai.BackendCapabilities {
	return ai.BackendCapabilities{}
}
func (b *prChatMockBackend) RunTurn(_ context.Context, _ ai.TurnRequest, emit func(ai.Event)) error {
	emit(ai.Event{Kind: ai.EventTextDelta, Text: b.reply})
	emit(ai.Event{Kind: ai.EventDone, StopReason: "end_turn"})
	return nil
}

func TestPRAIReviewOpensReadOnlyChatAndSyncsHotspotsWithoutPosting(t *testing.T) {
	t.Parallel()
	app, prov, _ := setupPRTestRepo(t)
	app.initAI()
	mockB := &prChatMockBackend{
		reply: "整体风险较低。\n\n- [HIGH] `app/service/shift.go:4` 建议一并处理 hours == 0 的边界情况",
	}
	app.ai.mgr.RegisterBackend(mockB)
	app.cfg.AI.DefaultBackend = mockB.ID()
	app.ai.activeID = ""

	app.openPRTab(412, nil)
	pt := app.activePRTab()
	if pt == nil {
		t.Fatalf("expected PR #412 tab open")
	}

	app.triggerPRAIReview(pt)
	if !app.ai.show || pt.AIReviewSessionID == "" || app.ai.activeID != pt.AIReviewSessionID {
		t.Fatalf("expected AI sidebar opened with dedicated PR review session; show=%v sid=%q active=%q", app.ai.show, pt.AIReviewSessionID, app.ai.activeID)
	}

	// Wait briefly for mock streaming turn to complete.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		app.syncPRAIReviewFromSession(pt)
		if !pt.AIReviewLoading && pt.AIReview != nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	snap, running, _, ok := app.ai.mgr.SnapshotSession(pt.AIReviewSessionID)
	if !ok || running {
		t.Fatalf("expected completed review session, ok=%v running=%v", ok, running)
	}
	if snap.Mode != ai.ModePlan || snap.Approval != ai.ApprovalReview {
		t.Fatalf("expected Plan mode + inherited default ApprovalReview, got mode=%q approval=%q", snap.Mode, snap.Approval)
	}
	if pt.AIReview == nil || len(pt.AIReview.Hotspots) != 1 || pt.AIReview.Hotspots[0].FilePath != "app/service/shift.go" || pt.AIReview.Hotspots[0].Line != 4 {
		t.Fatalf("expected synced hotspot on app/service/shift.go:4, got %+v", pt.AIReview)
	}
	// Guarantee zero automatic GitHub writes.
	if len(prov.addedComments) != 0 || len(prov.inlineParams) != 0 || len(prov.reviewParams) != 0 {
		t.Fatalf("AI review must NEVER auto-post to GitHub")
	}

	// Prefilling inline comment from hotspot opens local composer without posting.
	app.prefillPRInlineCommentFromHotspot(pt, pt.AIReview.Hotspots[0])
	if pt.Subtab != prSubtabFiles || pt.Composer == nil || pt.Composer.Line != 4 || pt.Composer.FilePath != "app/service/shift.go" {
		t.Fatalf("expected local inline composer prefilled at shift.go:4, got subtab=%d comp=%+v", pt.Subtab, pt.Composer)
	}
	if len(prov.inlineParams) != 0 {
		t.Fatalf("prefill must not post inline comment automatically")
	}

	// Queueing AI hotspot to private Pending Review adds a pending draft (not immediately published).
	app.addAllHotspotsAsPendingReview(pt)
	if len(prov.inlineParams) != 1 || !prov.inlineParams[0].AsPending {
		t.Fatalf("expected hotspot queued as AsPending=true, got %+v", prov.inlineParams)
	}
	if !pt.DraftedHotspots["app/service/shift.go:4"] || countPendingPRThreads(pt) != 1 {
		t.Fatalf("expected hotspot marked drafted and 1 pending thread")
	}

	// Prefill Review modal with AI summary requires explicit human Submit click.
	app.openPRReviewModalWithDraft(pt, pt.AIReview.Summary)
	if !app.pr.reviewModal.Open || !strings.Contains(app.pr.reviewModal.Body, "整体风险较低") {
		t.Fatalf("expected review modal opened with AI summary prefilled, got %+v", app.pr.reviewModal)
	}
	app.pr.reviewModal.Open = false

	tt := ui.NewTester(app.view, 1440, 900)
	tt.Frame()
}

func TestPRMCPPermissionModalAlwaysConfirmsAndRendersPreview(t *testing.T) {
	t.Parallel()
	app, _, _ := setupPRTestRepo(t)
	app.eng.SetGUIAttached(true)
	app.eng.SetMCPPolicy("Auto", true)

	errCh := make(chan error, 1)
	go func() {
		errCh <- app.eng.RequestMCPPermission(
			context.Background(),
			"pr_submit_review",
			"pr_review",
			`{"pr_number":412,"event":"APPROVE","body":"Checked edge cases, LGTM."}`,
		)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if app.eng.PendingPermission() != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if app.eng.PendingPermission() == nil {
		t.Fatalf("expected pending pr_review permission in GUI")
	}

	tt := ui.NewTester(app.view, 1440, 900)
	tt.Frame()

	if !tt.HasText("PR 审批与评论") || !tt.HasText("GitHub PR #412 操作预览") || !tt.HasText("APPROVE") || !tt.HasText("确认发送本次 PR 操作") {
		t.Fatalf("expected PR confirmation preview modal elements to render")
	}
	if tt.HasText("允许此类工具") || tt.HasText("全部允许") {
		t.Fatalf("pr_review modal must NOT offer allow_tool or allow_session bypass buttons")
	}

	app.eng.ResolvePermission(app.eng.PendingPermission().ID, "allow_once")
	if err := <-errCh; err != nil {
		t.Fatalf("expected allow_once to approve pr_submit_review, got %v", err)
	}
}

func TestPRWideFullscreenLayoutLabelEditingAndMarkdownComments(t *testing.T) {
	t.Parallel()
	app, prov, _ := setupPRTestRepo(t)
	// Inject a long underscore branch name and a bot review comment with HTML metadata + Markdown.
	det := prov.details[412]
	det.PR.HeadRef = "YAAS-24710_YAAS-24869_7shifts_assignment_diff_update_long_branch_name"
	det.PR.Labels = []pr.Label{{Name: "do not merge", Color: "d93f0b"}}
	det.Threads = append(det.Threads, pr.ReviewThread{
		ID:   "TH_BOT",
		Path: "app/service/shift.go",
		Line: 4,
		Side: "RIGHT",
		Comments: []pr.Comment{
			{
				ID:     "CM_BOT",
				Author: pr.User{Login: "codex-bot"},
				Body: "<!-- codex-ocr-finding:harbor-939 -->\n<!-- codex-ocr-rules:G-15 -->\n" +
					"[Medium] 请检查 `assignment_sync_fail_reason` 逻辑\n\n- 非 JSON 体需要保留原文",
				CreatedAt: time.Now(),
			},
		},
	})

	app.openPRTab(412, nil)
	pt := app.activePRTab()
	if pt == nil {
		t.Fatalf("expected PR #412 tab open")
	}

	// Render at 2560x1440 wide secondary-display fullscreen dimensions.
	tt := ui.NewTester(app.view, 2560, 1440)
	tt.Frame()

	// Verify HTML metadata comments are hidden while clean Markdown body renders.
	if tt.HasText("codex-ocr-finding") || tt.HasText("codex-ocr-rules") {
		t.Fatalf("expected HTML metadata comments stripped from rendered PR thread comment")
	}
	if !tt.HasText("assignment_sync_fail_reason") || !tt.HasText("do not merge") {
		t.Fatalf("expected rendered comment text and existing label in overview")
	}

	// Open Edit Labels modal, toggle existing label off, add "ready" + custom label, and save.
	app.openPRLabelModal(pt)
	tt.Frame()
	if !app.pr.labelModal.Open || len(app.pr.labelModal.Available) != 3 {
		t.Fatalf("expected label modal open with 3 repo labels, got open=%v avail=%d", app.pr.labelModal.Open, len(app.pr.labelModal.Available))
	}
	if !tt.HasText("编辑 PR 标签") || !tt.HasText("Hold merge until approved") {
		t.Fatalf("expected Edit PR Labels modal content rendered")
	}
	app.togglePRModalLabel("do not merge")
	app.togglePRModalLabel("ready")
	app.addCustomPRModalLabel("needs-qa")
	app.submitPRLabelModal()
	tt.Frame()

	if app.pr.labelModal.Open {
		t.Fatalf("expected label modal closed after save")
	}
	if len(prov.setLabelCalls) != 1 || len(pt.Detail.PR.Labels) != 2 {
		t.Fatalf("expected SetPRLabels called once with 2 labels, calls=%+v got=%+v", prov.setLabelCalls, pt.Detail.PR.Labels)
	}
	if !tt.HasText("ready") || !tt.HasText("needs-qa") {
		t.Fatalf("expected updated labels rendered in right rail")
	}

	// Inline PR title editing saves via UpdatePR and syncs across PR tab & cache.
	app.startEditingPRTitle(pt)
	pt.TitleDraft = "feat(pr): renamed PR title"
	tt.Frame()
	app.savePRTitle(pt)
	tt.Frame()
	if pt.EditingTitle || pt.Summary.Title != "feat(pr): renamed PR title" || pt.Detail.PR.Title != "feat(pr): renamed PR title" {
		t.Fatalf("expected PR title updated cleanly, editing=%v summary=%q detail=%q", pt.EditingTitle, pt.Summary.Title, pt.Detail.PR.Title)
	}
	if len(prov.updatedTitles) != 1 || prov.updatedTitles[0] != "feat(pr): renamed PR title" {
		t.Fatalf("expected provider UpdatePR called once, got %+v", prov.updatedTitles)
	}

	// Copy helper strips HTML comments cleanly.
	botThread := pt.Detail.Threads[len(pt.Detail.Threads)-1]
	copied := formatPRThreadForCopy(botThread)
	if strings.Contains(copied, "codex-ocr-finding") || !strings.Contains(copied, "assignment_sync_fail_reason") {
		t.Fatalf("unexpected formatted copy text: %q", copied)
	}

	// Sending a comment thread and the entire PR to AI attaches structured context chips without auto-sending.
	app.initAI()
	app.attachPRThreadToAI(nil, pt, botThread)
	if !app.ai.show || len(app.ai.attachments) != 1 || app.ai.attachments[0].Kind != "pr" || !strings.Contains(app.ai.attachments[0].Content, "assignment_sync_fail_reason") {
		t.Fatalf("expected PR comment attached to AI composer, show=%v atts=%+v", app.ai.show, app.ai.attachments)
	}
	if strings.Contains(app.ai.attachments[0].Content, "codex-ocr-finding") {
		t.Fatalf("attached comment must strip HTML metadata comments")
	}
	app.attachPRToAI(nil, pt)
	if len(app.ai.attachments) != 2 || app.ai.attachments[1].Label != "PR #412" || !strings.Contains(app.ai.attachments[1].Content, "renamed PR title") {
		t.Fatalf("expected full PR attached to AI composer, atts=%+v", app.ai.attachments)
	}
	tt.Frame()
}
