package ui

import (
	"net"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/egoist/mygo/plugins/terminal"
	"github.com/egoist/mygo/ui"
)

// Use the real terminal and its redraw callback without starting a login shell.
func terminalRefreshApp(t *testing.T) (*App, *ui.Tester) {
	t.Helper()
	if err := terminal.Load(); err != nil {
		t.Skipf("terminal library unavailable: %v", err)
	}
	a := chatTestApp(t)
	a.ai.show = false
	a.openTerminalPanel()
	a.cfg.TerminalCursorBlink = false
	t.Cleanup(a.closeAllTerminals)
	for id := 1; id <= 2; id++ {
		conn, peer := net.Pipe()
		t.Cleanup(func() { _ = peer.Close() })
		term, err := terminal.New(terminal.Options{Conn: conn, NoBlink: true})
		if err != nil {
			t.Fatal(err)
		}
		a.termSessions = append(a.termSessions, &termSession{id: id, name: "session", term: term})
	}
	a.nextTermSeq = 2
	a.activeTermID = 2
	tt := ui.NewTester(a.view, 1280, 850)
	a.activeTermID = 1
	tt.Frame()
	tt.Advance(time.Second)
	if tt.FramePending() || !tt.HasText("Terminal") {
		t.Fatal("terminal did not settle")
	}
	return a, tt
}

func TestTerminalHiddenOutputStaysBuffered(t *testing.T) {
	a, tt := terminalRefreshApp(t)
	hidden := a.termSessions[1].term
	for range 100 {
		hidden.Feed([]byte("background output\r\n"))
	}
	if tt.FramePending() {
		t.Fatal("a hidden tab woke the window")
	}
	a.activeTermID = 2
	tt.Frame()
	tt.Advance(time.Second)
	if got := strings.Count(hidden.Text(), "background output"); got != 100 {
		t.Fatalf("expected complete scrollback after switching tabs, got %d lines", got)
	}
	hidden.Feed([]byte("visible again"))
	if !tt.FramePending() {
		t.Fatal("newly visible tab did not request a frame")
	}
}

func TestTerminalCoveredPaneDoesNotWakeWindow(t *testing.T) {
	for _, mode := range []string{"collapsed", "other panel", "occluded"} {
		t.Run(mode, func(t *testing.T) {
			a, tt := terminalRefreshApp(t)
			switch mode {
			case "collapsed":
				a.showBottom = false
			case "other panel":
				a.openBottomDock(bottomLogs)
			case "occluded":
				tt.SetWindowHidden(true)
			}
			tt.Frame()
			tt.Advance(time.Second)
			term := a.termSessions[0].term
			term.Feed([]byte("while not visible"))
			if tt.FramePending() {
				t.Fatal("invisible terminal requested a redraw")
			}
			a.openTerminalPanel()
			tt.SetWindowHidden(false)
			tt.Frame()
			tt.Advance(time.Second)
			if !strings.Contains(term.Text(), "while not visible") {
				t.Fatal("output was lost when the panel returned")
			}
			term.Feed([]byte("new prompt"))
			if !tt.FramePending() {
				t.Fatal("restored terminal no longer requests frames")
			}
		})
	}
}

func TestTerminalSplitVisibilityFollowsRenderedPanes(t *testing.T) {
	a, tt := terminalRefreshApp(t)
	a.termSplitID = 2
	a.toggleTerminalSplit()
	tt.Frame()
	tt.Advance(time.Second)
	secondary := a.termSessions[1].term
	secondary.Feed([]byte("visible in split"))
	if !tt.FramePending() {
		t.Fatal("second pane did not request a frame")
	}
	a.toggleTerminalSplit()
	tt.Frame()
	tt.Advance(time.Second)
	secondary.Feed([]byte("hidden again"))
	if tt.FramePending() {
		t.Fatal("closing the split left a redraw subscription")
	}
}

func TestTerminalOutputDuringPaneChanges(t *testing.T) {
	a, tt := terminalRefreshApp(t)
	var writers sync.WaitGroup
	for _, s := range a.termSessions {
		writers.Go(func() {
			for range 500 {
				s.term.Feed([]byte("stream\r\n"))
			}
		})
	}
	for i := range 10 {
		a.activeTermID = 1 + i%2
		a.termSplitOpen = i%3 == 0
		a.termSplitID = 3 - a.activeTermID
		tt.Frame()
	}
	writers.Wait()
	a.termSplitOpen = false
	a.activeTermID = 1
	tt.Frame()
	tt.Advance(time.Second)
	for _, s := range a.termSessions {
		if n := strings.Count(s.term.Text(), "stream"); n != 500 {
			t.Fatalf("session %d kept %d lines", s.id, n)
		}
	}
	a.termSessions[1].term.Feed([]byte("invisible"))
	if tt.FramePending() {
		t.Fatal("hidden pane still waking the window after a stream")
	}
	a.termSessions[0].term.Feed([]byte("visible"))
	if !tt.FramePending() {
		t.Fatal("active pane lost the redraw callback while switching")
	}
}

func TestTerminalInactiveWindowCoalescesOutput(t *testing.T) {
	a, tt := terminalRefreshApp(t)
	tt.SetWindowActive(false)
	tt.Advance(time.Second)
	s := a.termSessions[0]
	s.term.Feed([]byte("first"))
	if !tt.FramePending() {
		t.Fatal("first output in a visible window should appear promptly")
	}
	tt.Advance(17 * time.Millisecond)
	s.term.Feed([]byte("burst"))
	if tt.FramePending() {
		t.Fatal("background output bypassed the refresh limit")
	}
	tt.SetWindowActive(true)
	tt.Advance(time.Second)
	s.term.Feed([]byte("foreground"))
	if !tt.FramePending() {
		t.Fatal("reactivating the window did not restore immediate updates")
	}
}

func TestTerminalRefreshKeepsLastFrameOfBurst(t *testing.T) {
	t.Parallel()
	for _, active := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			var calls atomic.Int32
			r := terminalRefresh{invalidate: func() { calls.Add(1) }}
			r.frame(active, false)
			var writers sync.WaitGroup
			for range 2 {
				writers.Go(func() {
					for range 500 {
						r.request()
					}
				})
			}
			writers.Wait()
			if calls.Load() != 1 {
				t.Fatalf("expected one outstanding request, got %d", calls.Load())
			}
			r.frame(active, false)
			for range 500 {
				r.request()
			}
			if active {
				if calls.Load() != 2 {
					t.Fatal("the next display frame should not wait for another foreground timer")
				}
			} else {
				time.Sleep(100*time.Millisecond - time.Nanosecond)
				synctest.Wait()
				if calls.Load() != 1 {
					t.Fatal("extra wake before interval elapsed")
				}
				time.Sleep(time.Nanosecond)
				synctest.Wait()
			}
			if calls.Load() != 2 {
				t.Fatal("last chunk of burst would be hidden until the next output")
			}
			r.Close()
			time.Sleep(time.Second)
			synctest.Wait()
			if calls.Load() != 2 {
				t.Fatal("closing the panel left a redraw timer behind")
			}
		})
	}
}

func TestTerminalRefreshCancelsPendingTimers(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		r := terminalRefresh{invalidate: func() { calls.Add(1) }}
		r.frame(false, false)
		r.request()
		r.frame(false, false)
		r.request()
		r.frame(true, false)
		r.request()
		if calls.Load() != 2 {
			t.Fatal("window activation did not resume immediate updates")
		}
		r.frame(false, false)
		r.request()
		r.frame(false, false)
		r.request()
		r.Close()
		time.Sleep(time.Second)
		synctest.Wait()
		if calls.Load() != 3 {
			t.Fatalf("stale delayed redraw after activation or closure: %d", calls.Load())
		}
	})
}

func TestTerminalRefreshSurvivesRemount(t *testing.T) {
	a, tt := terminalRefreshApp(t)
	for i := range 4 {
		a.cfg.PanelDockRight = !a.cfg.PanelDockRight
		tt.Frame()
		tt.Advance(time.Second)
		a.termSessions[0].term.Feed([]byte("remounted"))
		if !tt.FramePending() {
			t.Fatalf("old view disconnected the new terminal on remount %d", i)
		}
	}
}

func TestTerminalTitlePublishedBeforeFirstDraw(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not installed")
	}
	if err := terminal.Load(); err != nil {
		t.Skipf("terminal library unavailable: %v", err)
	}
	a := chatTestApp(t)
	t.Cleanup(a.closeAllTerminals)
	s := a.spawnTerminalSessionOpts("shell", "", terminalLaunch{
		shellPath: "sh",
		script:    `printf '\033]2;  build output  \007'`,
	})
	if s.term == nil {
		t.Fatal(s.err)
	}
	select {
	case <-s.term.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("test terminal did not exit")
	}
	if got := s.liveTitle.Load(); got != "build output" {
		t.Fatalf("title was not published by the reader: %v", got)
	}
	a.openTerminalPanel()
	tt := ui.NewTester(a.view, 1280, 850)
	if !tt.HasText("build output") {
		t.Fatal("the terminal tab did not expose the updated title")
	}
	s.term.Feed([]byte("\x1b]2;\x07"))
	tt.Frame()
	if tt.HasText("build output") {
		t.Fatal("stale title remained after an empty OSC title")
	}
}
