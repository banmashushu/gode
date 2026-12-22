package ai

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func waitForCondition(t *testing.T, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestApprovalBrokerConcurrentQuestionsAndRequestIDValidation(t *testing.T) {
	b := NewApprovalBroker(nil)

	ans1Ch := make(chan string, 1)
	err1Ch := make(chan error, 1)
	go func() {
		ans, err := b.RequestQuestion(context.Background(), PendingQuestion{
			SessionID: "s1",
			Question:  "First question?",
		})
		ans1Ch <- ans
		err1Ch <- err
	}()
	waitForCondition(t, "q1 queued", func() bool { return len(b.AllPendingQuestions()) == 1 })

	ans2Ch := make(chan string, 1)
	err2Ch := make(chan error, 1)
	go func() {
		ans, err := b.RequestQuestion(context.Background(), PendingQuestion{
			SessionID: "s1",
			Question:  "Second question?",
		})
		ans2Ch <- ans
		err2Ch <- err
	}()
	waitForCondition(t, "q2 queued", func() bool { return len(b.AllPendingQuestions()) == 2 })

	all := b.AllPendingQuestions()
	if len(all) != 2 {
		t.Fatalf("expected 2 queued questions, got %d", len(all))
	}
	q1, q2 := all[0], all[1]
	if q1.ID == "" || q2.ID == "" || q1.ID == q2.ID {
		t.Fatalf("expected distinct auto-assigned question IDs, got %q and %q", q1.ID, q2.ID)
	}
	if q1.Question != "First question?" || q2.Question != "Second question?" {
		t.Fatalf("unexpected FIFO order: %+v", all)
	}
	if head := b.PendingQuestion("s1"); head == nil || head.ID != q1.ID {
		t.Fatalf("PendingQuestion head = %+v; want %s", head, q1.ID)
	}

	// Stale or empty requestID must be rejected and leave both questions intact.
	if b.ResolveQuestionRequest("s1", "q-stale-999", "wrong") {
		t.Fatal("ResolveQuestionRequest accepted stale requestID")
	}
	if b.ResolveQuestionRequest("s1", "", "wrong") {
		t.Fatal("ResolveQuestionRequest accepted empty requestID")
	}
	if b.ResolveQuestionRequest("other", q1.ID, "wrong") {
		t.Fatal("ResolveQuestionRequest accepted mismatched sessionID")
	}
	if len(b.AllPendingQuestions()) != 2 {
		t.Fatalf("rejected resolves mutated queue: %+v", b.AllPendingQuestions())
	}

	// Resolve Q1 by ID.
	if !b.ResolveQuestionRequest("s1", q1.ID, "answer-1") {
		t.Fatal("ResolveQuestionRequest failed for q1")
	}
	if err := <-err1Ch; err != nil {
		t.Fatalf("q1 returned error: %v", err)
	}
	if ans := <-ans1Ch; ans != "answer-1" {
		t.Fatalf("q1 answer = %q; want %q", ans, "answer-1")
	}

	// Re-submitting Q1's stale ID must NOT accidentally answer Q2!
	if b.ResolveQuestionRequest("s1", q1.ID, "duplicate-click") {
		t.Fatal("stale Q1 ID resolved Q2 by mistake")
	}
	if head := b.PendingQuestion("s1"); head == nil || head.ID != q2.ID {
		t.Fatalf("expected Q2 to remain pending head, got %+v", head)
	}

	// Backward-compatible ResolveQuestion resolves the current head (Q2).
	if !b.ResolveQuestion("s1", "answer-2") {
		t.Fatal("ResolveQuestion failed for head Q2")
	}
	if err := <-err2Ch; err != nil {
		t.Fatalf("q2 returned error: %v", err)
	}
	if ans := <-ans2Ch; ans != "answer-2" {
		t.Fatalf("q2 answer = %q; want %q", ans, "answer-2")
	}
	if len(b.AllPendingQuestions()) != 0 {
		t.Fatalf("expected no pending questions left, got %+v", b.AllPendingQuestions())
	}
}

func TestApprovalBrokerResolveQuestionRequestTargetedAndCancel(t *testing.T) {
	b := NewApprovalBroker(nil)
	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()

	err1Ch := make(chan error, 1)
	go func() {
		_, err := b.RequestQuestion(ctx1, PendingQuestion{SessionID: "s1", ID: "custom-q1", Question: "Q1"})
		err1Ch <- err
	}()
	waitForCondition(t, "custom-q1 queued", func() bool { return len(b.AllPendingQuestions()) == 1 })

	ans2Ch := make(chan string, 1)
	go func() {
		ans, _ := b.RequestQuestion(context.Background(), PendingQuestion{SessionID: "s1", ID: "custom-q2", Question: "Q2"})
		ans2Ch <- ans
	}()
	waitForCondition(t, "custom-q2 queued", func() bool { return len(b.AllPendingQuestions()) == 2 })

	// Resolve Q2 directly while Q1 remains blocked.
	if !b.ResolveQuestionRequest("s1", "custom-q2", "picked-q2") {
		t.Fatal("targeted ResolveQuestionRequest for Q2 failed")
	}
	if ans := <-ans2Ch; ans != "picked-q2" {
		t.Fatalf("Q2 answer = %q; want picked-q2", ans)
	}
	if head := b.PendingQuestion("s1"); head == nil || head.ID != "custom-q1" {
		t.Fatalf("expected custom-q1 still pending, got %+v", head)
	}

	// Cancelling Q1 withdraws it cleanly.
	cancel1()
	if err := <-err1Ch; err == nil {
		t.Fatal("expected cancelled Q1 to return error")
	}
	waitForCondition(t, "custom-q1 withdrawn", func() bool { return len(b.AllPendingQuestions()) == 0 })
}

func TestApprovalBrokerSnoozeNonHidingApprovalsAndQuestions(t *testing.T) {
	var changes atomic.Int32
	b := NewApprovalBroker(func() { changes.Add(1) })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Start approvals on s1 then s2.
	go func() {
		_ = b.Request(ctx, PendingApproval{SessionID: "s1", ToolName: "go_test_run", Category: "test", Verb: "Test", Target: "pkg1"})
	}()
	waitForCondition(t, "appr s1", func() bool { return b.Pending("s1") != nil })
	time.Sleep(2 * time.Millisecond)
	go func() {
		_ = b.Request(ctx, PendingApproval{SessionID: "s2", ToolName: "go_build", Category: "exec", Verb: "Build", Target: "pkg2"})
	}()
	waitForCondition(t, "appr s2", func() bool { return b.Pending("s2") != nil })

	// Start questions on s1 then s2.
	go func() {
		_, _ = b.RequestQuestion(ctx, PendingQuestion{SessionID: "s1", Question: "Q s1"})
	}()
	waitForCondition(t, "q s1", func() bool { return b.PendingQuestion("s1") != nil })
	time.Sleep(2 * time.Millisecond)
	go func() {
		_, _ = b.RequestQuestion(ctx, PendingQuestion{SessionID: "s2", Question: "Q s2"})
	}()
	waitForCondition(t, "q s2", func() bool { return b.PendingQuestion("s2") != nil })

	allAppr := b.AllPending()
	if len(allAppr) != 2 || allAppr[0].SessionID != "s1" || allAppr[1].SessionID != "s2" {
		t.Fatalf("unexpected AllPending order: %+v", allAppr)
	}
	a1, a2 := allAppr[0], allAppr[1]

	allQ := b.AllPendingQuestions()
	if len(allQ) != 2 || allQ[0].SessionID != "s1" || allQ[1].SessionID != "s2" {
		t.Fatalf("unexpected AllPendingQuestions order: %+v", allQ)
	}
	q1, q2 := allQ[0], allQ[1]

	if any := b.AnyPending(); any == nil || any.ID != a1.ID {
		t.Fatalf("AnyPending = %+v; want %s", any, a1.ID)
	}
	if anyQ := b.AnyPendingQuestion(); anyQ == nil || anyQ.ID != q1.ID {
		t.Fatalf("AnyPendingQuestion = %+v; want %s", anyQ, q1.ID)
	}

	// Snooze s1 approval -> AnyPending skips to s2, but AllPending STILL returns both!
	until := time.Now().Add(10 * time.Minute)
	if !b.SnoozeApproval("s1", a1.ID, until) {
		t.Fatal("SnoozeApproval s1 failed")
	}
	if b.SnoozeApproval("s1", "nonexistent", until) {
		t.Fatal("SnoozeApproval accepted unknown ID")
	}
	if any := b.AnyPending(); any == nil || any.ID != a2.ID {
		t.Fatalf("AnyPending after snoozing a1 = %+v; want %s", any, a2.ID)
	}
	allAppr = b.AllPending()
	if len(allAppr) != 2 || !allAppr[0].Snoozed || allAppr[1].Snoozed {
		t.Fatalf("AllPending must keep both items with accurate Snoozed flags: %+v", allAppr)
	}

	// Snooze s2 approval indefinitely -> AnyPending returns nil, AllPending still has 2!
	if !b.SnoozeApproval("s2", a2.ID, time.Time{}) {
		t.Fatal("SnoozeApproval s2 failed")
	}
	if any := b.AnyPending(); any != nil {
		t.Fatalf("AnyPending when all snoozed = %+v; want nil", any)
	}
	if got := b.AllPending(); len(got) != 2 || !got[0].Snoozed || !got[1].Snoozed {
		t.Fatalf("AllPending lost blocking items when all snoozed: %+v", got)
	}

	// Same non-hiding snooze checks for questions.
	if !b.SnoozeQuestion("s1", q1.ID, until) {
		t.Fatal("SnoozeQuestion s1 failed")
	}
	if anyQ := b.AnyPendingQuestion(); anyQ == nil || anyQ.ID != q2.ID {
		t.Fatalf("AnyPendingQuestion after snoozing q1 = %+v; want %s", anyQ, q2.ID)
	}
	if got := b.AllPendingQuestions(); len(got) != 2 || !got[0].Snoozed || got[1].Snoozed {
		t.Fatalf("AllPendingQuestions snooze flags mismatch: %+v", got)
	}
	if !b.SnoozeQuestion("s2", q2.ID, time.Time{}) {
		t.Fatal("SnoozeQuestion s2 failed")
	}
	if anyQ := b.AnyPendingQuestion(); anyQ != nil {
		t.Fatalf("AnyPendingQuestion when all snoozed = %+v; want nil", anyQ)
	}
	if got := b.AllPendingQuestions(); len(got) != 2 || !got[0].Snoozed || !got[1].Snoozed {
		t.Fatalf("AllPendingQuestions lost items when all snoozed: %+v", got)
	}

	// UnsnoozeSession("s1") clears both approval and question on s1 (returns 2), leaving s2 snoozed.
	if n := b.UnsnoozeSession("s1"); n != 2 {
		t.Fatalf("UnsnoozeSession(s1) = %d; want 2", n)
	}
	if n := b.UnsnoozeSession("s1"); n != 0 {
		t.Fatalf("second UnsnoozeSession(s1) = %d; want 0", n)
	}
	if any := b.AnyPending(); any == nil || any.ID != a1.ID || any.Snoozed {
		t.Fatalf("AnyPending after unsnooze = %+v; want unsnoozed %s", any, a1.ID)
	}
	if anyQ := b.AnyPendingQuestion(); anyQ == nil || anyQ.ID != q1.ID || anyQ.Snoozed {
		t.Fatalf("AnyPendingQuestion after unsnooze = %+v; want unsnoozed %s", anyQ, q1.ID)
	}

	// Expired snooze automatically re-surfaces in AnyPending().
	if !b.SnoozeApproval("s1", a1.ID, time.Now().Add(-time.Millisecond)) {
		t.Fatal("SnoozeApproval with past deadline failed")
	}
	if any := b.AnyPending(); any == nil || any.ID != a1.ID || any.Snoozed {
		t.Fatalf("expired snooze should immediately surface again, got %+v", any)
	}
	if changes.Load() == 0 {
		t.Fatal("expected broker onChange callbacks to fire")
	}
}

func TestManagerApprovalAndQuestionWrapperMethods(t *testing.T) {
	// Nil manager safety.
	var nilMgr *Manager
	if nilMgr.AllPendingApprovals() != nil || nilMgr.AnyPendingQuestion() != nil || nilMgr.AllPendingQuestions() != nil {
		t.Fatal("nil Manager returned non-nil pending results")
	}
	if nilMgr.ResolveQuestionRequest("s", "q", "a") || nilMgr.SnoozeApproval("s", "a", time.Time{}) ||
		nilMgr.SnoozeQuestion("s", "q", time.Time{}) || nilMgr.UnsnoozeSession("s") != 0 {
		t.Fatal("nil Manager wrapper returned unexpected true/non-zero")
	}

	mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
	defer mgr.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		_ = mgr.Broker().Request(ctx, PendingApproval{SessionID: "m1", ToolName: "go_test_run", Category: "test", Verb: "Test", Target: "."})
	}()
	ansCh := make(chan string, 1)
	go func() {
		ans, _ := mgr.Broker().RequestQuestion(ctx, PendingQuestion{SessionID: "m1", Question: "Choose?"})
		ansCh <- ans
	}()

	waitForCondition(t, "manager pending items", func() bool {
		return len(mgr.AllPendingApprovals()) == 1 && len(mgr.AllPendingQuestions()) == 1
	})

	a := mgr.AllPendingApprovals()[0]
	q := mgr.AnyPendingQuestion()
	if q == nil || q.SessionID != "m1" {
		t.Fatalf("AnyPendingQuestion = %+v", q)
	}
	if !mgr.SnoozeApproval("m1", a.ID, time.Now().Add(time.Minute)) {
		t.Fatal("Manager.SnoozeApproval failed")
	}
	if !mgr.SnoozeQuestion("m1", q.ID, time.Now().Add(time.Minute)) {
		t.Fatal("Manager.SnoozeQuestion failed")
	}
	if mgr.AnyPendingApproval() != nil || mgr.AnyPendingQuestion() != nil {
		t.Fatal("expected AnyPending* nil when all snoozed")
	}
	if len(mgr.AllPendingApprovals()) != 1 || len(mgr.AllPendingQuestions()) != 1 {
		t.Fatal("expected AllPending* counts preserved while snoozed")
	}
	if n := mgr.UnsnoozeSession("m1"); n != 2 {
		t.Fatalf("Manager.UnsnoozeSession = %d; want 2", n)
	}
	if mgr.ResolveQuestionRequest("m1", "wrong-id", "bad") {
		t.Fatal("Manager.ResolveQuestionRequest accepted wrong ID")
	}
	if !mgr.ResolveQuestionRequest("m1", q.ID, "good") {
		t.Fatal("Manager.ResolveQuestionRequest failed")
	}
	if ans := <-ansCh; ans != "good" {
		t.Fatalf("question answer = %q; want good", ans)
	}
}

func TestApprovalBrokerCloseDrainsOrphanWaitersAndFreezesNewRequests(t *testing.T) {
	mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)

	const orphanSession = "orphan-never-registered-in-manager"
	apprErrCh := make(chan error, 1)
	qErrCh := make(chan error, 1)

	go func() {
		apprErrCh <- mgr.Broker().Request(context.Background(), PendingApproval{
			SessionID: orphanSession,
			ToolName:  "go_test_run",
			Category:  "test",
			Verb:      "Run tests",
			Target:    "./...",
		})
	}()
	go func() {
		_, err := mgr.Broker().RequestQuestion(context.Background(), PendingQuestion{
			SessionID: orphanSession,
			Question:  "Orphan question?",
		})
		qErrCh <- err
	}()

	waitForCondition(t, "orphan approval and question queued", func() bool {
		return mgr.BlockingCount(orphanSession) == 2
	})

	// Manager.Close() must drain ALL broker waiters including orphan session IDs.
	mgr.Close()

	select {
	case err := <-apprErrCh:
		if err == nil {
			t.Fatal("expected orphan approval waiter to unblock with error on Close()")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("orphan approval waiter remained blocked after Close()")
	}
	select {
	case err := <-qErrCh:
		if err == nil {
			t.Fatal("expected orphan question waiter to unblock with error on Close()")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("orphan question waiter remained blocked after Close()")
	}

	if got := mgr.BlockingCount(orphanSession); got != 0 {
		t.Fatalf("BlockingCount after Close() = %d; want 0", got)
	}
	if len(mgr.AllPendingApprovals()) != 0 || len(mgr.AllPendingQuestions()) != 0 {
		t.Fatalf("expected empty broker queues after Close()")
	}

	// Subsequent requests on a closed broker must immediately fail without blocking or inserting.
	dec, err := mgr.Broker().RequestDecision(context.Background(), PendingApproval{
		SessionID: "post-close",
		ToolName:  "go_build",
		Category:  "exec",
	})
	if dec != DecisionDeny || err == nil {
		t.Fatalf("RequestDecision on closed broker = (%v, %v); want (DecisionDeny, non-nil err)", dec, err)
	}
	ans, err := mgr.Broker().RequestQuestion(context.Background(), PendingQuestion{
		SessionID: "post-close",
		Question:  "After close?",
	})
	if ans != "" || err == nil {
		t.Fatalf("RequestQuestion on closed broker = (%q, %v); want (\"\", non-nil err)", ans, err)
	}
	if mgr.BlockingCount("post-close") != 0 || len(mgr.AllPendingApprovals()) != 0 || len(mgr.AllPendingQuestions()) != 0 {
		t.Fatal("closed broker inserted post-close request into internal maps")
	}
}

func TestApprovalBrokerRejectsDuplicateQuestionIDReplay(t *testing.T) {
	b := NewApprovalBroker(nil)
	defer b.Close()

	// 1. First question with explicit ID "replay-id" receives that ID and is resolved.
	ans1Ch := make(chan string, 1)
	go func() {
		ans, _ := b.RequestQuestion(context.Background(), PendingQuestion{
			SessionID: "s1",
			ID:        "replay-id",
			Question:  "Question 1?",
		})
		ans1Ch <- ans
	}()
	waitForCondition(t, "q1 pending", func() bool { return b.PendingQuestion("s1") != nil })
	q1 := b.PendingQuestion("s1")
	if q1.ID != "replay-id" {
		t.Fatalf("q1.ID = %q; want replay-id", q1.ID)
	}
	if !b.ResolveQuestionRequest("s1", "replay-id", "ans-1") {
		t.Fatal("failed to resolve q1")
	}
	if ans := <-ans1Ch; ans != "ans-1" {
		t.Fatalf("q1 answer = %q; want ans-1", ans)
	}

	// 2. Second question attempts to reuse "replay-id": broker MUST mint a brand-new unique ID.
	ans2Ch := make(chan string, 1)
	go func() {
		ans, _ := b.RequestQuestion(context.Background(), PendingQuestion{
			SessionID: "s1",
			ID:        "replay-id",
			Question:  "Question 2?",
		})
		ans2Ch <- ans
	}()
	waitForCondition(t, "q2 pending", func() bool { return b.PendingQuestion("s1") != nil })
	q2 := b.PendingQuestion("s1")
	if q2.ID == "" || q2.ID == "replay-id" {
		t.Fatalf("broker allowed duplicate question ID replay: got %q", q2.ID)
	}

	// Replaying the old ID "replay-id" MUST NOT resolve q2.
	if b.ResolveQuestionRequest("s1", "replay-id", "replayed") {
		t.Fatal("replayed ID resolved q2")
	}

	// 3. Concurrent duplicate ID while q2 is still pending also gets a distinct ID.
	ans3Ch := make(chan string, 1)
	go func() {
		ans, _ := b.RequestQuestion(context.Background(), PendingQuestion{
			SessionID: "s1",
			ID:        q2.ID,
			Question:  "Question 3?",
		})
		ans3Ch <- ans
	}()
	waitForCondition(t, "q3 pending", func() bool { return len(b.AllPendingQuestions()) == 2 })
	all := b.AllPendingQuestions()
	if all[0].ID == all[1].ID {
		t.Fatalf("concurrent duplicate question IDs collided: %+v", all)
	}

	if !b.ResolveQuestionRequest("s1", q2.ID, "ans-2") {
		t.Fatal("failed to resolve q2 by canonical ID")
	}
	if ans := <-ans2Ch; ans != "ans-2" {
		t.Fatalf("q2 answer = %q; want ans-2", ans)
	}
	q3 := b.PendingQuestion("s1")
	if q3 == nil || q3.ID == q2.ID || q3.ID == "replay-id" {
		t.Fatalf("unexpected q3: %+v", q3)
	}
	if !b.ResolveQuestionRequest("s1", q3.ID, "ans-3") {
		t.Fatal("failed to resolve q3 by canonical ID")
	}
	if ans := <-ans3Ch; ans != "ans-3" {
		t.Fatalf("q3 answer = %q; want ans-3", ans)
	}
}

func TestApprovalBrokerPrefersActiveQuestionOverSnoozedAndCountsSnoozedAsBlocking(t *testing.T) {
	mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
	defer mgr.Close()
	b := mgr.Broker()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Queue Q1 then Q2 on s1.
	ans1Ch := make(chan string, 1)
	ans2Ch := make(chan string, 1)
	go func() {
		ans, _ := b.RequestQuestion(ctx, PendingQuestion{SessionID: "s1", Question: "Q1 snoozed?"})
		ans1Ch <- ans
	}()
	waitForCondition(t, "q1 queued", func() bool { return len(b.AllPendingQuestions()) == 1 })
	time.Sleep(2 * time.Millisecond)
	go func() {
		ans, _ := b.RequestQuestion(ctx, PendingQuestion{SessionID: "s1", Question: "Q2 active?"})
		ans2Ch <- ans
	}()
	waitForCondition(t, "q2 queued", func() bool { return len(b.AllPendingQuestions()) == 2 })

	allQ := b.AllPendingQuestions()
	q1, q2 := allQ[0], allQ[1]

	if got := mgr.BlockingCount("s1"); got != 2 {
		t.Fatalf("BlockingCount before snooze = %d; want 2", got)
	}
	if head := b.PendingQuestion("s1"); head == nil || head.ID != q1.ID {
		t.Fatalf("PendingQuestion before snooze = %+v; want %s", head, q1.ID)
	}

	// Snooze Q1: PendingQuestion("s1") and AnyPendingQuestion() MUST prefer active Q2,
	// while BlockingCount("s1") MUST STILL include snoozed Q1 (= 2).
	if !b.SnoozeQuestion("s1", q1.ID, time.Now().Add(15*time.Minute)) {
		t.Fatal("SnoozeQuestion(q1) failed")
	}
	if head := b.PendingQuestion("s1"); head == nil || head.ID != q2.ID || head.Snoozed {
		t.Fatalf("PendingQuestion after snoozing q1 = %+v; want active %s", head, q2.ID)
	}
	if anyQ := b.AnyPendingQuestion(); anyQ == nil || anyQ.ID != q2.ID {
		t.Fatalf("AnyPendingQuestion after snoozing q1 = %+v; want %s", anyQ, q2.ID)
	}
	if got := mgr.BlockingCount("s1"); got != 2 {
		t.Fatalf("BlockingCount after snoozing q1 = %d; want 2 (snoozed must still count)", got)
	}

	// Queue two visible approvals A1 and A2 on s1, snooze A1: Pending("s1") MUST prefer active A2!
	a1Done := make(chan error, 1)
	a2Done := make(chan error, 1)
	go func() {
		a1Done <- b.Request(ctx, PendingApproval{SessionID: "s1", ToolName: "go_test_run", Category: "test", Verb: "Test1", Target: "p1"})
	}()
	waitForCondition(t, "a1 queued", func() bool { return len(b.AllPending()) == 1 })
	time.Sleep(2 * time.Millisecond)
	go func() {
		a2Done <- b.Request(ctx, PendingApproval{SessionID: "s1", ToolName: "go_build", Category: "exec", Verb: "Build2", Target: "p2"})
	}()
	waitForCondition(t, "a2 queued", func() bool { return len(b.AllPending()) == 2 })

	allA := b.AllPending()
	a1, a2 := allA[0], allA[1]
	if !b.SnoozeApproval("s1", a1.ID, time.Now().Add(15*time.Minute)) {
		t.Fatal("SnoozeApproval(a1) failed")
	}
	if head := b.Pending("s1"); head == nil || head.ID != a2.ID || head.Snoozed {
		t.Fatalf("Pending approval after snoozing a1 = %+v; want active %s", head, a2.ID)
	}
	if anyA := b.AnyPending(); anyA == nil || anyA.ID != a2.ID {
		t.Fatalf("AnyPending approval after snoozing a1 = %+v; want %s", anyA, a2.ID)
	}
	if got := mgr.BlockingCount("s1"); got != 4 {
		t.Fatalf("BlockingCount with 2 approvals + 2 questions (2 snoozed) = %d; want 4", got)
	}

	// Resolving active A2 by ID succeeds and leaves snoozed A1 as fallback.
	if !b.ResolveRequest("s1", a2.ID, DecisionAllowOnce) {
		t.Fatal("ResolveRequest(a2) failed")
	}
	if err := <-a2Done; err != nil {
		t.Fatalf("a2 returned unexpected error: %v", err)
	}
	if head := b.Pending("s1"); head == nil || head.ID != a1.ID || !head.Snoozed {
		t.Fatalf("Pending approval fallback after resolving a2 = %+v; want snoozed %s", head, a1.ID)
	}

	// Resolving active Q2 by ID succeeds and leaves snoozed Q1 as fallback, with BlockingCount == 2.
	if !b.ResolveQuestionRequest("s1", q2.ID, "picked-q2") {
		t.Fatal("ResolveQuestionRequest(q2) failed")
	}
	if ans := <-ans2Ch; ans != "picked-q2" {
		t.Fatalf("q2 answer = %q; want picked-q2", ans)
	}
	if head := b.PendingQuestion("s1"); head == nil || head.ID != q1.ID || !head.Snoozed {
		t.Fatalf("PendingQuestion fallback after resolving q2 = %+v; want snoozed %s", head, q1.ID)
	}
	if b.AnyPending() != nil || b.AnyPendingQuestion() != nil {
		t.Fatal("expected AnyPending* nil when only snoozed items remain")
	}
	if got := mgr.BlockingCount("s1"); got != 2 {
		t.Fatalf("BlockingCount with only snoozed a1+q1 remaining = %d; want 2", got)
	}

	// Resolve remaining snoozed items cleanly.
	if !b.ResolveRequest("s1", a1.ID, DecisionAllowOnce) {
		t.Fatal("ResolveRequest(a1) failed")
	}
	if err := <-a1Done; err != nil {
		t.Fatalf("a1 returned unexpected error: %v", err)
	}
	if !b.ResolveQuestionRequest("s1", q1.ID, "picked-q1") {
		t.Fatal("ResolveQuestionRequest(q1) failed")
	}
	if ans := <-ans1Ch; ans != "picked-q1" {
		t.Fatalf("q1 answer = %q; want picked-q1", ans)
	}
	if got := mgr.BlockingCount("s1"); got != 0 {
		t.Fatalf("BlockingCount after resolving all items = %d; want 0", got)
	}
}

func TestApprovalBrokerSnoozedKindIsolationAndBlockingAccuracy(t *testing.T) {
	mgr := NewManager(nil, NewSessionStore(t.TempDir()), nil)
	defer mgr.Close()
	b := mgr.Broker()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Create 1 approval and 1 question on s1, and 1 approval on s2.
	go func() {
		_ = b.Request(ctx, PendingApproval{SessionID: "s1", ToolName: "go_test_run", Category: "test", Verb: "Test", Target: "./pkg1"})
	}()
	go func() {
		_, _ = b.RequestQuestion(ctx, PendingQuestion{SessionID: "s1", Question: "Which branch?"})
	}()
	go func() {
		_ = b.Request(ctx, PendingApproval{SessionID: "s2", ToolName: "go_build", Category: "exec", Verb: "Build", Target: "./pkg2"})
	}()

	waitForCondition(t, "all 3 requests pending", func() bool {
		return len(b.AllPendingApprovals()) == 2 && len(b.AllPendingQuestions()) == 1
	})

	apprs := mgr.AllPendingApprovals()
	qs := mgr.AllPendingQuestions()
	if len(apprs) != 2 || len(qs) != 1 {
		t.Fatalf("unexpected counts: apprs=%d qs=%d", len(apprs), len(qs))
	}
	var s1Appr PendingApproval
	for _, a := range apprs {
		if a.SessionID == "s1" {
			s1Appr = a
		}
	}
	s1Q := qs[0]

	// Cross-kind snooze calls MUST be rejected so approval/question kinds never collide.
	future := time.Now().Add(15 * time.Minute)
	if mgr.SnoozeApproval("s1", s1Q.ID, future) {
		t.Fatal("SnoozeApproval accepted a question ID")
	}
	if mgr.SnoozeQuestion("s1", s1Appr.ID, future) {
		t.Fatal("SnoozeQuestion accepted an approval ID")
	}

	// Snooze only s1's question; s1's approval stays active.
	if !mgr.SnoozeQuestion("s1", s1Q.ID, future) {
		t.Fatal("SnoozeQuestion failed for s1 question")
	}
	if got := mgr.BlockingCount("s1"); got != 2 {
		t.Fatalf("BlockingCount(s1) with 1 active approval + 1 snoozed question = %d; want 2", got)
	}
	for _, a := range mgr.AllPendingApprovals() {
		if a.Snoozed {
			t.Fatalf("approval unexpectedly marked snoozed: %+v", a)
		}
	}
	gotQ := mgr.AllPendingQuestions()
	if len(gotQ) != 1 || gotQ[0].SessionID != "s1" || gotQ[0].ID != s1Q.ID || !gotQ[0].Snoozed {
		t.Fatalf("AllPendingQuestions did not report accurate snoozed question: %+v", gotQ)
	}

	// Now also snooze s1's approval; s2's approval stays active; BlockingCount(s1) remains 2.
	if !mgr.SnoozeApproval("s1", s1Appr.ID, future) {
		t.Fatal("SnoozeApproval failed for s1 approval")
	}
	if got := mgr.BlockingCount("s1"); got != 2 {
		t.Fatalf("BlockingCount(s1) with 1 snoozed approval + 1 snoozed question = %d; want 2", got)
	}
	if got := mgr.BlockingCount("s2"); got != 1 {
		t.Fatalf("BlockingCount(s2) = %d; want 1", got)
	}
	for _, a := range b.AllPendingApprovals() {
		wantSnoozed := a.SessionID == "s1"
		if a.Snoozed != wantSnoozed {
			t.Fatalf("approval %s (session %s) Snoozed=%v; want %v", a.ID, a.SessionID, a.Snoozed, wantSnoozed)
		}
	}
}

func TestR5RebindClearsSessionCategoryApprovalsAndBumpsBrokerEpoch(t *testing.T) {
	// Part 1: RebindWorktreeInstance MUST revoke sessionApproved category grants
	// (e.g. editor_edit) and bump the broker session epoch so a rebound worktree
	// never inherits category approvals from the previous worktree instance.
	repoDir, wtDir := initTestGitRepoWithWorktree(t)

	store := NewSessionStore(t.TempDir())
	mgr := NewManager(nil, store, nil)
	defer mgr.Close()
	broker := mgr.Broker()

	gitDir, oldInstID, branch, err := StampWorktreeInstanceID(wtDir, repoDir)
	if err != nil {
		t.Fatalf("StampWorktreeInstanceID: %v", err)
	}
	sess := NewDraftSession(repoDir, "openai-test", BackendOpenAICompat, "test", ModeAgent, ApprovalReview)
	sess.BoundWorkdir = wtDir
	sess.BoundRepoRoot = repoDir
	sess.BoundIsWorktree = true
	sess.BoundWorktreeGitDir = gitDir
	sess.BoundWorktreeInstanceID = oldInstID
	sess.BoundWorktreeBranch = branch
	sess.Messages = []Message{
		{ID: "u1", Role: "user", Text: "prior", Done: true},
		{ID: "a1", Role: "assistant", Text: "reply", Done: true},
	}
	if err := store.Save(sess); err != nil {
		t.Fatalf("store.Save: %v", err)
	}
	mgr.PutSession(sess)

	// Grant DecisionAllowSession for editor_edit ("edit" category) on old worktree instance.
	reqEdit := PendingApproval{
		SessionID: sess.ID,
		ToolName:  "editor_edit",
		Category:  "edit",
		Verb:      "Edit file",
		Target:    "app.txt",
	}
	decCh := make(chan ApprovalDecision, 1)
	errCh := make(chan error, 1)
	go func() {
		dec, err := broker.RequestDecision(context.Background(), reqEdit)
		decCh <- dec
		errCh <- err
	}()
	waitForCondition(t, "initial editor_edit pending", func() bool { return broker.Pending(sess.ID) != nil })
	firstPending := broker.Pending(sess.ID)
	if !broker.ResolveRequest(sess.ID, firstPending.ID, DecisionAllowSession) {
		t.Fatal("ResolveRequest(DecisionAllowSession) failed")
	}
	if dec, err := <-decCh, <-errCh; err != nil || dec != DecisionAllowSession {
		t.Fatalf("initial editor_edit = (%v, %v); want (DecisionAllowSession, nil)", dec, err)
	}

	// Sanity check: before rebind, another editor_edit request auto-approves immediately.
	if dec, err := broker.RequestDecision(context.Background(), reqEdit); err != nil || dec != DecisionAllowSession {
		t.Fatalf("auto-approved editor_edit before rebind = (%v, %v); want (DecisionAllowSession, nil)", dec, err)
	}

	epochBefore := broker.SessionEpoch(sess.ID)

	// Swap worktree at exact same path & branch and call RebindWorktreeInstance.
	runTestGit(t, repoDir, "worktree", "remove", "--force", wtDir)
	runTestGit(t, repoDir, "worktree", "add", wtDir, "feature-wt")
	if err := mgr.RebindWorktreeInstance(sess.ID); err != nil {
		t.Fatalf("RebindWorktreeInstance: %v", err)
	}

	epochAfter := broker.SessionEpoch(sess.ID)
	if epochAfter <= epochBefore {
		t.Fatalf("SessionEpoch did not advance on RebindWorktreeInstance: before=%d after=%d", epochBefore, epochAfter)
	}

	// After rebind, requesting editor_edit MUST NOT auto-approve; it must block for fresh approval!
	postCtx, postCancel := context.WithCancel(context.Background())
	defer postCancel()
	postDone := make(chan error, 1)
	go func() {
		postDone <- broker.Request(postCtx, reqEdit)
	}()
	waitForCondition(t, "fresh editor_edit approval required after rebind", func() bool {
		return broker.Pending(sess.ID) != nil
	})
	select {
	case err := <-postDone:
		t.Fatalf("editor_edit after RebindWorktreeInstance completed without fresh approval: %v", err)
	default:
	}
	postPending := broker.Pending(sess.ID)
	if postPending == nil || postPending.ToolName != "editor_edit" {
		t.Fatalf("expected pending editor_edit after rebind, got %+v", postPending)
	}
	if !broker.ResolveRequest(sess.ID, postPending.ID, DecisionDeny) {
		t.Fatal("ResolveRequest(DecisionDeny) failed")
	}
	if err := <-postDone; err == nil {
		t.Fatal("expected denied post-rebind editor_edit to return error")
	}

	// Part 2: Stale pending approval from an older epoch MUST NOT grant
	// DecisionAllowSession into the new epoch after ClearSession.
	b2 := NewApprovalBroker(nil)
	defer b2.Close()

	oldDone := make(chan error, 1)
	go func() {
		oldDone <- b2.Request(context.Background(), PendingApproval{
			SessionID: "s-epoch",
			ToolName:  "editor_edit",
			Category:  "edit",
			Verb:      "Edit",
			Target:    "a.go",
		})
	}()
	waitForCondition(t, "s-epoch old pending", func() bool { return b2.Pending("s-epoch") != nil })
	oldReq := b2.Pending("s-epoch")
	if b2.SessionEpoch("s-epoch") != 0 {
		t.Fatalf("initial SessionEpoch = %d; want 0", b2.SessionEpoch("s-epoch"))
	}

	b2.ClearSession("s-epoch")
	if got := b2.SessionEpoch("s-epoch"); got != 1 {
		t.Fatalf("SessionEpoch after ClearSession = %d; want 1", got)
	}
	if err := <-oldDone; err == nil {
		t.Fatal("expected ClearSession to reject pending approval from old epoch")
	}
	if b2.ResolveRequest("s-epoch", oldReq.ID, DecisionAllowSession) {
		t.Fatal("ResolveRequest accepted stale approval ID from cleared epoch")
	}

	// Directly verify epoch guard in resolve(): even if an approval waiter with a
	// stale epoch somehow reached resolve(), it MUST be denied and NEVER populate
	// b2.sessionApproved for the new epoch.
	staleCh := make(chan ApprovalDecision, 1)
	b2.mu.Lock()
	b2.pendingBySess["s-epoch"] = append(b2.pendingBySess["s-epoch"], &approvalWaiter{
		ctx: context.Background(),
		req: PendingApproval{
			ID:        "appr-stale-epoch",
			SessionID: "s-epoch",
			ToolName:  "editor_edit",
			Category:  "edit",
			Verb:      "Edit",
			Target:    "a.go",
		},
		epoch: 0, // stale: current sessionEpoch["s-epoch"] == 1
		ch:    staleCh,
	})
	b2.mu.Unlock()

	if b2.ResolveRequest("s-epoch", "appr-stale-epoch", DecisionAllowSession) {
		t.Fatal("resolve() accepted stale-epoch waiter for DecisionAllowSession")
	}
	if dec := <-staleCh; dec != DecisionDeny {
		t.Fatalf("stale-epoch waiter received %v; want DecisionDeny", dec)
	}

	// Confirm sessionApproved was NOT polluted by the stale waiter.
	freshCtx, freshCancel := context.WithCancel(context.Background())
	defer freshCancel()
	freshDone := make(chan error, 1)
	go func() {
		freshDone <- b2.Request(freshCtx, PendingApproval{
			SessionID: "s-epoch",
			ToolName:  "editor_edit",
			Category:  "edit",
			Verb:      "Edit",
			Target:    "b.go",
		})
	}()
	waitForCondition(t, "fresh epoch 1 request must block for approval", func() bool {
		return b2.Pending("s-epoch") != nil
	})
	freshCancel()
	if err := <-freshDone; err == nil {
		t.Fatal("expected cancelled fresh request to return error")
	}
}
