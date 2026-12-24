package ai

import (
	"context"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func TestIdleClaudeAgentsAreClosed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &ClaudeCLIBackend{procs: map[string]*claudeSessionProc{}}
		all := map[string]*claudeSessionProc{}
		for _, id := range []string{"a", "b", "c", "d", "busy", "asked", "unnamed"} {
			p := &claudeSessionProc{
				stdin: backgroundTestInput{io.Discard}, cliSessID: "cli-" + id,
				doneCh: make(chan struct{}), stopCh: make(chan struct{}),
			}
			p.touch()
			b.procs[id], all[id] = p, p
			time.Sleep(time.Second)
		}
		all["busy"].setTurnActive(true)
		all["asked"].pendingCtrl = map[string]chan claudeControlResp{"1": nil}
		all["unnamed"].cliSessID = "" // nothing to resume it by
		b.mu.Lock()
		b.scheduleIdleCheckLocked()
		b.mu.Unlock()

		start := time.Now()
		openAt := func(at time.Duration, want ...string) {
			t.Helper()
			time.Sleep(time.Until(start.Add(at)))
			synctest.Wait()
			b.mu.Lock()
			got := slices.Sorted(maps.Keys(b.procs))
			b.mu.Unlock()
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Fatalf("after %v: %v are open, want %v", at, got, want)
			}
			for id, p := range all {
				if p.isStopped() == slices.Contains(want, id) {
					t.Fatalf("after %v: %s stopped = %v", at, id, p.isStopped())
				}
			}
		}
		openAt(30*time.Second, "a", "b", "c", "d", "busy", "asked", "unnamed")
		openAt(90*time.Second, "b", "c", "d", "busy", "asked", "unnamed") // one more than may idle
		openAt(4*time.Minute, "b", "c", "d", "busy", "asked", "unnamed")
		all["b"].touch()
		openAt(12*time.Minute, "b", "busy", "asked", "unnamed")
		all["busy"].setTurnActive(false)
		openAt(16*time.Minute, "busy", "asked", "unnamed")
		openAt(24*time.Minute, "asked", "unnamed")
	})
}

func TestIdleACPAgentsAreClosed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		shared := &acpSessionProc{canLoadSession: true, usedTurn: true}
		busy := &acpSessionProc{canLoadSession: true, usedTurn: true}
		b := &ACPBackend{
			warmProc: &acpSessionProc{},
			procs: map[string]*acpSessionProc{
				"one": shared, "two": shared, "busy": busy,
				"unloadable": {usedTurn: true},
			},
		}
		b.warmProc.touch()
		for _, p := range b.procs {
			p.touch()
		}
		done, err := busy.acquireTurnOp(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		b.mu.Lock()
		b.scheduleIdleCheckLocked()
		b.mu.Unlock()

		start := time.Now()
		openAt := func(at time.Duration, warm bool, want ...string) {
			t.Helper()
			time.Sleep(time.Until(start.Add(at)))
			synctest.Wait()
			b.mu.Lock()
			defer b.mu.Unlock()
			if got := slices.Sorted(maps.Keys(b.procs)); !slices.Equal(got, want) || (b.warmProc != nil) != warm {
				t.Fatalf("after %v: %v are open and warm = %v, want %v and %v", at, got, b.warmProc != nil, want, warm)
			}
		}
		openAt(9*time.Minute, true, "busy", "one", "two", "unloadable")
		openAt(12*time.Minute, false, "busy", "unloadable")
		busy.releaseTurnOp(done, nil)
		openAt(20*time.Minute, false, "busy", "unloadable")
		openAt(24*time.Minute, false, "unloadable")
	})
}

// The next message of a conversation whose agent was closed resumes it.
func TestIdleACPAgentResumes(t *testing.T) {
	b := &ACPBackend{Info: DiscoveredACP{
		ID: "acp:fixture", Name: "Fixture", Path: os.Args[0], Args: []string{"-test.run=^TestHelperScheduledACPPermission$"},
		Env: map[string]string{"GODE_TEST_SCHEDULE_ACP_TRACE": filepath.Join(t.TempDir(), "acp.jsonl")},
	}}
	defer b.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	req := TurnRequest{SessionID: "s", PrimaryRoot: t.TempDir()}
	first, _, err := b.ensureSessionProc(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	first.markUsedTurn()
	b.closeIdleProcs()
	if first.client.isClosed() {
		t.Fatal("closed right after use")
	}
	first.mu.Lock()
	first.lastUsed = time.Now().Add(-agentIdleTimeout)
	first.mu.Unlock()
	b.closeIdleProcs()
	if !first.client.isClosed() || b.SessionProcID("s") != "" {
		t.Fatal("the idle agent is still open")
	}
	req.CLISessionID = first.acpSessionID
	next, resumed, err := b.ensureSessionProc(ctx, req)
	if err != nil || !resumed || next == first {
		t.Fatalf("not resumed: %v", err)
	}
}
