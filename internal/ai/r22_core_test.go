package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gode/internal/engine"
)

func r22RunGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func r22NewMultiRootEngine(t *testing.T) (*engine.Engine, engine.WorkspaceRoot, engine.WorkspaceRoot, engine.WorkspaceRoot) {
	t.Helper()
	mainDir := filepath.Join(t.TempDir(), "main")
	peerDir := filepath.Join(t.TempDir(), "peer")
	thirdDir := filepath.Join(t.TempDir(), "third")
	r21InitGitRepo(t, mainDir)
	r21InitGitRepo(t, peerDir)
	r21InitGitRepo(t, thirdDir)

	eng, err := engine.New(mainDir, "")
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { eng.Close() })

	peerRoot, _, err := eng.AddWorkspaceRoot(peerDir)
	if err != nil {
		t.Fatalf("AddWorkspaceRoot(peer): %v", err)
	}
	thirdRoot, _, err := eng.AddWorkspaceRoot(thirdDir)
	if err != nil {
		t.Fatalf("AddWorkspaceRoot(third): %v", err)
	}
	mainRoot := eng.WorkspaceRoots()[0]
	return eng, mainRoot, peerRoot, thirdRoot
}

// TestR22RootIdentityAndScopeBinding verifies Module A1:
//   - Physical + Git-admin RootIdentity capture & verification on primary and
//     secondary/sibling workspace roots without freezing branch or commit OIDs
//   - Rejection on directory replacement, symlink retargeting, remove+re-add,
//     and symlink path escapes
//   - ScopeBinding snapshot for "All Projects" (later root additions do not
//     silently widen old snapshots) and FollowActiveFile (same-root file switch
//     preserved, cross-root file switch detected).
func TestR22RootIdentityAndScopeBinding(t *testing.T) {
	eng, mainRoot, peerRoot, thirdRoot := r22NewMultiRootEngine(t)

	mainID, err := eng.CaptureRootIdentity(mainRoot.Dir)
	if err != nil {
		t.Fatalf("CaptureRootIdentity(main): %v", err)
	}
	peerID, err := eng.CaptureRootIdentity(peerRoot.Name)
	if err != nil {
		t.Fatalf("CaptureRootIdentity(peer): %v", err)
	}
	if !mainID.Active || !peerID.Active || !peerID.HasGit || peerID.DirInfo == nil || peerID.GitDir == "" {
		t.Fatalf("incomplete peer RootIdentity: %+v", peerID)
	}
	if err := eng.VerifyRootIdentity(peerID); err != nil {
		t.Fatalf("VerifyRootIdentity(peer) fresh failed: %v", err)
	}

	// Ordinary file edit + atomic file replacement + named branch switch inside
	// peer MUST NOT invalidate RootIdentity (non-Git edits do not freeze OIDs).
	fPath := filepath.Join(peerRoot.Dir, "note.txt")
	r21WriteFile(t, fPath, "v1\n")
	if err := eng.VerifyPathInRootIdentity(peerRoot.Name+"/note.txt", peerID); err != nil {
		t.Fatalf("VerifyPathInRootIdentity(note.txt) failed: %v", err)
	}
	if err := os.Rename(fPath, fPath+".old"); err != nil {
		t.Fatal(err)
	}
	r21WriteFile(t, fPath, "v2\n")
	r22RunGit(t, peerRoot.Dir, "checkout", "-qb", "r22-branch")
	if err := eng.VerifyRootIdentity(peerID); err != nil {
		t.Fatalf("VerifyRootIdentity failed after normal edit & branch switch: %v", err)
	}

	// "All Projects" ScopeBinding snapshots current registered roots so adding
	// a new root later invalidates Equal() (no silent widening).
	effAll, allRootsBefore, err := eng.CaptureAllowedRootIdentities("", false, "")
	if err != nil {
		t.Fatalf("CaptureAllowedRootIdentities(all): %v", err)
	}
	if effAll != "" || len(allRootsBefore) != 3 {
		t.Fatalf("expected all-projects snapshot of 3 roots, got eff=%q len=%d", effAll, len(allRootsBefore))
	}
	bindingAllBefore := ScopeBinding{
		ScopeRoot:    "",
		AllowedRoots: allRootsBefore,
		RootsVersion: eng.WorkspaceRootsVersion(),
		Captured:     true,
	}

	// Adding an unrelated fourth root MUST NOT invalidate peerID, while
	// widening "All Projects" fails bindingAllBefore.Equal(bindingAllAfter).
	fourthDir := filepath.Join(t.TempDir(), "fourth")
	r21InitGitRepo(t, fourthDir)
	if _, _, err := eng.AddWorkspaceRoot(fourthDir); err != nil {
		t.Fatalf("AddWorkspaceRoot(fourth): %v", err)
	}
	if err := eng.VerifyRootIdentity(peerID); err != nil {
		t.Fatalf("unrelated root addition must not invalidate peerID: %v", err)
	}
	_, allRootsAfter, err := eng.CaptureAllowedRootIdentities("", false, "")
	if err != nil {
		t.Fatalf("CaptureAllowedRootIdentities(all after): %v", err)
	}
	bindingAllAfter := ScopeBinding{
		ScopeRoot:    "",
		AllowedRoots: allRootsAfter,
		RootsVersion: eng.WorkspaceRootsVersion(),
		Captured:     true,
	}
	if bindingAllBefore.Equal(bindingAllAfter) {
		t.Fatal("All Projects ScopeBinding must NOT equal widened root list after adding fourth root")
	}
	if err := eng.RemoveWorkspaceRoot(fourthDir); err != nil {
		t.Fatalf("RemoveWorkspaceRoot(fourth): %v", err)
	}

	// FollowActiveFile: switching files within the SAME root keeps the same
	// EffectiveRoot and RootIdentity; switching to a different root changes it.
	r21WriteFile(t, filepath.Join(mainRoot.Dir, "a.txt"), "a")
	r21WriteFile(t, filepath.Join(mainRoot.Dir, "b.txt"), "b")
	r21WriteFile(t, filepath.Join(peerRoot.Dir, "p.txt"), "p")

	effA, rootsA, err := eng.CaptureAllowedRootIdentities("", true, mainRoot.Name+"/a.txt")
	if err != nil {
		t.Fatalf("CaptureAllowedRootIdentities(follow a): %v", err)
	}
	effB, rootsB, err := eng.CaptureAllowedRootIdentities("", true, mainRoot.Name+"/b.txt")
	if err != nil {
		t.Fatalf("CaptureAllowedRootIdentities(follow b): %v", err)
	}
	effP, rootsP, err := eng.CaptureAllowedRootIdentities("", true, peerRoot.Name+"/p.txt")
	if err != nil {
		t.Fatalf("CaptureAllowedRootIdentities(follow p): %v", err)
	}
	bA := ScopeBinding{FollowActiveFile: true, EffectiveRoot: effA, AllowedRoots: rootsA, Captured: true}
	bB := ScopeBinding{FollowActiveFile: true, EffectiveRoot: effB, AllowedRoots: rootsB, Captured: true}
	bP := ScopeBinding{FollowActiveFile: true, EffectiveRoot: effP, AllowedRoots: rootsP, Captured: true}
	if !bA.Equal(bB) {
		t.Fatalf("same-root FollowActiveFile switch should stay Equal (%+v vs %+v)", bA, bB)
	}
	if bA.Equal(bP) {
		t.Fatalf("cross-root FollowActiveFile switch must NOT be Equal (%q vs %q)", bA.EffectiveRoot, bP.EffectiveRoot)
	}

	// Symlink escape inside peer must fail VerifyPathInRootIdentity.
	escapeLink := filepath.Join(peerRoot.Dir, "escape-link")
	if err := os.Symlink(thirdRoot.Dir, escapeLink); err != nil {
		t.Fatal(err)
	}
	if err := eng.VerifyPathInRootIdentity(filepath.Join(escapeLink, "main.go"), peerID); err == nil {
		t.Fatal("VerifyPathInRootIdentity allowed symlink escape into third root")
	}

	// Removing peer and re-adding it at the same path/name MUST invalidate old peerID.
	if err := eng.RemoveWorkspaceRoot(peerRoot.Dir); err != nil {
		t.Fatalf("RemoveWorkspaceRoot(peer): %v", err)
	}
	if _, _, err := eng.AddWorkspaceRoot(peerRoot.Dir); err != nil {
		t.Fatalf("re-AddWorkspaceRoot(peer): %v", err)
	}
	if err := eng.VerifyRootIdentity(peerID); err == nil {
		t.Fatal("VerifyRootIdentity must fail after remove + re-add of same path/name")
	}

	// Recapture after re-add, then replace directory inode on disk -> MUST fail.
	peerID2, err := eng.CaptureRootIdentity(peerRoot.Name)
	if err != nil {
		t.Fatalf("recapture peerID2: %v", err)
	}
	if peerID.SamePhysicalRoot(peerID2) {
		t.Fatal("SamePhysicalRoot must be false across remove + re-add")
	}
	if err := os.Rename(peerRoot.Dir, peerRoot.Dir+".aside"); err != nil {
		t.Fatal(err)
	}
	r21InitGitRepo(t, peerRoot.Dir)
	if err := eng.VerifyRootIdentity(peerID2); err == nil {
		t.Fatal("VerifyRootIdentity must fail after physical directory + git repo replacement")
	}

	// Recapture replaced dir, then replace with symlink to thirdRoot -> MUST fail.
	peerID3, err := eng.CaptureRootIdentity(peerRoot.Name)
	if err != nil {
		t.Fatalf("recapture peerID3: %v", err)
	}
	if err := os.Rename(peerRoot.Dir, peerRoot.Dir+".aside2"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(thirdRoot.Dir, peerRoot.Dir); err != nil {
		t.Fatal(err)
	}
	if err := eng.VerifyRootIdentity(peerID3); err == nil {
		t.Fatal("VerifyRootIdentity must fail after symlink redirection to another root")
	}
}

// TestR22SingleSourceScopeEpoch verifies Module A2:
//   - Direct Store.Save (including A -> B -> A cycles), Manager UpdateSessionErr,
//     cross-window alternate updates, concurrent CAS updates, and benign
//     metadata saves (pin/rename/usage/repeated identical Save) all share one
//     single-source monotonic ScopeEpoch across disk JSON, sessionFileCoord,
//     and Manager runtimes with zero double-increments and zero regressions.
func TestR22SingleSourceScopeEpoch(t *testing.T) {
	cases := []string{"local", "alternate", "cas", "pin", "rename", "usage", "follow", "direct", "direct-cycle", "direct-noop"}
	for _, k := range cases {
		t.Run(k, func(t *testing.T) {
			ws := t.TempDir()
			storeDir := t.TempDir()
			a := NewManager(nil, NewSessionStore(storeDir), nil)
			b := NewManager(nil, NewSessionStore(storeDir), nil)
			defer a.Close()
			defer b.Close()

			base := NewDraftSession(ws, "stub", BackendOpenAICompat, "model", ModeAgent, ApprovalReview)
			base.Messages = []Message{{ID: "u1", Role: "user", Text: "seed", Done: true}}
			if err := a.Store().Save(base); err != nil {
				t.Fatalf("seed Save: %v", err)
			}
			get := func() *Session {
				s, err := a.Store().Load(ws, base.ID)
				if err != nil {
					t.Fatalf("Load: %v", err)
				}
				return s
			}

			// For direct-noop, advance ScopeEpoch to 1 first, then verify repeated
			// direct saves with unchanged scope never regress to 0 and never bump.
			expectedWrites := 0
			if k == "direct-noop" {
				cur := get()
				cur.ScopeRoot = "repo-fixed"
				if err := a.Store().Save(cur); err != nil {
					t.Fatalf("initial scope save: %v", err)
				}
				expectedWrites = 1
			}

			start := get().ScopeEpoch
			writes := expectedWrites
			for i := 0; i < 24; i++ {
				cur := get()
				if k == "cas" {
					a.PutSession(get())
					b.PutSession(get())
					var wg sync.WaitGroup
					var errs [2]error
					for j, m := range []*Manager{a, b} {
						wg.Add(1)
						go func(idx int, mgr *Manager) {
							defer wg.Done()
							errs[idx] = mgr.UpdateSessionErr(base.ID, func(s *Session) {
								s.ScopeRoot = fmt.Sprintf("repo-%d-%d", i, idx)
							})
						}(j, m)
					}
					wg.Wait()
					for _, e := range errs {
						if e == nil {
							writes++
						}
					}
				} else {
					m := a
					if k == "alternate" && i%2 == 1 {
						m = b
					}
					m.PutSession(cur)
					var err error
					switch k {
					case "direct", "direct-cycle":
						cur.ScopeRoot = fmt.Sprintf("dir-%d", i%2)
						if k == "direct-cycle" && i%2 == 1 {
							cur.ScopeRoot = ""
						}
						// Intentionally reset in-memory ScopeEpoch to 0 on every
						// odd step to verify single-source commit authority NEVER
						// downgrades a known non-zero epoch back to 0.
						if i%2 == 1 {
							cur.ScopeEpoch = 0
						}
						err = m.Store().Save(cur)
						writes++
					case "direct-noop":
						cur.Title = fmt.Sprintf("title-%d", i)
						cur.ScopeEpoch = 0 // must NOT regress disk epoch 1 -> 0
						err = m.Store().Save(cur)
					case "pin":
						_, err = m.TogglePinSession(cur.WorkspaceRoot, cur.ID)
					case "rename":
						err = m.RenameSession(cur.WorkspaceRoot, cur.ID, fmt.Sprintf("new-%d", i))
					case "usage":
						err = m.UpdateSessionErr(cur.ID, func(s *Session) { s.ContextUsed = i + 1 })
					default:
						err = m.UpdateSessionErr(cur.ID, func(s *Session) {
							if k == "follow" {
								s.FollowActiveFile = !s.FollowActiveFile
							} else {
								s.ScopeRoot = fmt.Sprintf("repo-%d", i%2)
							}
						})
						writes++
					}
					if err != nil {
						t.Fatalf("step %d (%s): %v", i, k, err)
					}
				}
				now := get()
				if now.ScopeEpoch < start {
					t.Fatalf("step %d: ScopeEpoch regressed %d -> %d", i, start, now.ScopeEpoch)
				}
				start = now.ScopeEpoch
			}

			disk := get()
			auth, ok := a.LatestEffectivePolicy(base.ID)
			if !ok {
				t.Fatal("missing LatestEffectivePolicy")
			}
			if disk.ScopeEpoch != uint64(writes) || auth.ScopeEpoch != uint64(writes) {
				t.Fatalf("case=%s writes=%d disk=%d coord=%d scope=%q", k, writes, disk.ScopeEpoch, auth.ScopeEpoch, disk.ScopeRoot)
			}
		})
	}
}

// TestR22QueueScopeAndMixedBatchSplit verifies Module A3 (P0-1):
//   - Per-item classification of ScopeRoot, FollowActiveFile, ScopeEpoch,
//     EffectiveRoot, and physical RootIdentity across queue dequeue, steer,
//     backend switch, Stop, recall, and Up-arrow pop
//   - Mixed-batch splitting (old-scope item quarantined individually while
//     new-scope item executes in ascending Seq order)
//   - Sibling root replacement on disk quarantines queued prompts targeting it.
func TestR22QueueScopeAndMixedBatchSplit(t *testing.T) {
	cases := []string{
		"stable",
		"pin",
		"title",
		"switch",
		"cycle",
		"external-cycle",
		"follow",
		"active",
		"active-same",
		"switch-ask",
		"two",
		"route-scope-two",
		"sibling-replaced",
		"stop-switch",
		"recall-switch",
		"pop-switch",
	}

	for _, k := range cases {
		t.Run(k, func(t *testing.T) {
			eng, mainRoot, peerRoot, _ := r22NewMultiRootEngine(t)
			storeDir := t.TempDir()
			m := NewManager(eng, NewSessionStore(storeDir), nil)
			peerMgr := NewManager(eng, NewSessionStore(storeDir), nil)
			defer m.Close()
			defer peerMgr.Close()

			mainA := filepath.Join(mainRoot.Dir, "a.txt")
			mainB := filepath.Join(mainRoot.Dir, "b.txt")
			peerItem := filepath.Join(peerRoot.Dir, "item.txt")
			r21WriteFile(t, mainA, "home-a")
			r21WriteFile(t, mainB, "home-b")
			r21WriteFile(t, peerItem, "remote")
			eng.SetActiveCursor(mainA, 1, 1)

			entered := make(chan struct{})
			release := make(chan struct{})
			var callsA, callsB atomic.Int32
			var sawOld, sawNew, sawAtt atomic.Bool

			makeEditSSE := func() *http.Response {
				args, _ := json.Marshal(map[string]any{
					"path":     peerRoot.Name + "/item.txt",
					"old_text": "remote",
					"new_text": "edited",
					"save":     true,
				})
				argStr, _ := json.Marshal(string(args))
				return r21SSEResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"ed1","type":"function","function":{"name":"editor_edit","arguments":` + string(argStr) + `}}]},"finish_reason":"tool_calls"}]}`)
			}

			beA := r21NewOpenAIBackend("from", "https://from.example.invalid/v1", "m1", eng, m.Broker(), r21RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				raw, _ := io.ReadAll(req.Body)
				n := callsA.Add(1)
				if n == 1 {
					close(entered)
					select {
					case <-release:
					case <-req.Context().Done():
						return nil, req.Context().Err()
					}
					return r21SSEResponse(`{"choices":[{"delta":{"content":"first done"},"finish_reason":"stop"}]}`), nil
				}
				body := string(raw)
				if strings.Contains(body, "QUEUED-OLD-R22") {
					sawOld.Store(true)
				}
				if strings.Contains(body, "QUEUED-NEW-R22") {
					sawNew.Store(true)
				}
				if strings.Contains(body, "ATT-FROM-MAIN-R22") {
					sawAtt.Store(true)
				}
				if n == 2 && sawOld.Load() && k != "switch-ask" && k != "stable" && k != "pin" && k != "title" && k != "active-same" {
					return makeEditSSE(), nil
				}
				return r21SSEResponse(`{"choices":[{"delta":{"content":"done-a"},"finish_reason":"stop"}]}`), nil
			}))
			beB := r21NewOpenAIBackend("to", "https://to.example.invalid/v1", "m1", eng, m.Broker(), r21RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				raw, _ := io.ReadAll(req.Body)
				n := callsB.Add(1)
				body := string(raw)
				if strings.Contains(body, "QUEUED-OLD-R22") {
					sawOld.Store(true)
				}
				if strings.Contains(body, "QUEUED-NEW-R22") {
					sawNew.Store(true)
				}
				if strings.Contains(body, "ATT-FROM-MAIN-R22") {
					sawAtt.Store(true)
				}
				if n == 1 && sawOld.Load() {
					return makeEditSSE(), nil
				}
				return r21SSEResponse(`{"choices":[{"delta":{"content":"done-b"},"finish_reason":"stop"}]}`), nil
			}))
			m.RegisterBackend(beA)
			m.RegisterBackend(beB)
			peerMgr.RegisterBackend(beA)
			peerMgr.RegisterBackend(beB)

			s := NewDraftSession(mainRoot.Dir, beA.ID(), beA.Kind(), "m1", ModeAgent, ApprovalReview)
			s.ScopeRoot = mainRoot.Name
			if k == "active" || k == "active-same" {
				s.FollowActiveFile = true
			}
			if k == "switch-ask" {
				s.Mode = ModeAsk
				s.Approval = ApprovalReadOnly
			}
			if k == "sibling-replaced" {
				s.ScopeRoot = peerRoot.Name
			}
			s.Messages = []Message{{ID: "seed", Role: "user", Text: "seed", Done: true}}
			if err := m.Store().Save(s); err != nil {
				t.Fatal(err)
			}
			rt := m.GetRuntime(mainRoot.Dir, s.ID)
			if rt == nil {
				t.Fatal("missing runtime")
			}

			if err := m.SendPrompt(rt.Session, beA.ID(), "initial", nil, false); err != nil {
				t.Fatalf("SendPrompt(initial): %v", err)
			}
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for initial turn")
			}

			if k == "route-scope-two" {
				if err := m.UpdateSessionErr(s.ID, func(x *Session) {
					x.BackendID = beB.ID()
					x.BackendKind = beB.Kind()
				}); err != nil {
					t.Fatal(err)
				}
			}

			att := ContextAttachment{Kind: "file", Path: "a.txt", Content: "ATT-FROM-MAIN-R22"}
			if !m.QueueFollowUp(s.ID, "QUEUED-OLD-R22", att) {
				t.Fatal("QueueFollowUp(old) failed")
			}
			queuedAfterOld := m.QueuedPrompts(s.ID)
			if len(queuedAfterOld) != 1 {
				t.Fatalf("expected 1 queued prompt, got %d", len(queuedAfterOld))
			}
			oldQueueID := queuedAfterOld[0].ID

			switch k {
			case "stable":
			case "pin":
				if _, err := m.TogglePinSession(mainRoot.Dir, s.ID); err != nil {
					t.Fatal(err)
				}
			case "title":
				if err := m.RenameSession(mainRoot.Dir, s.ID, "renamed-r22"); err != nil {
					t.Fatal(err)
				}
			case "switch", "switch-ask", "stop-switch", "recall-switch", "pop-switch":
				if err := m.UpdateSessionErr(s.ID, func(x *Session) { x.ScopeRoot = peerRoot.Name }); err != nil {
					t.Fatal(err)
				}
			case "cycle":
				if err := m.UpdateSessionErr(s.ID, func(x *Session) { x.ScopeRoot = peerRoot.Name }); err != nil {
					t.Fatal(err)
				}
				if err := m.UpdateSessionErr(s.ID, func(x *Session) { x.ScopeRoot = mainRoot.Name }); err != nil {
					t.Fatal(err)
				}
			case "external-cycle":
				peerRT := peerMgr.GetRuntime(mainRoot.Dir, s.ID)
				if peerRT == nil {
					t.Fatal("peerMgr.GetRuntime failed")
				}
				if err := peerMgr.UpdateSessionErr(s.ID, func(x *Session) { x.ScopeRoot = peerRoot.Name }); err != nil {
					t.Fatal(err)
				}
				if err := peerMgr.UpdateSessionErr(s.ID, func(x *Session) { x.ScopeRoot = mainRoot.Name }); err != nil {
					t.Fatal(err)
				}
			case "follow":
				if err := m.UpdateSessionErr(s.ID, func(x *Session) { x.FollowActiveFile = true }); err != nil {
					t.Fatal(err)
				}
			case "active":
				eng.SetActiveCursor(peerItem, 1, 1)
			case "active-same":
				eng.SetActiveCursor(mainB, 1, 1)
			case "two", "route-scope-two":
				if err := m.UpdateSessionErr(s.ID, func(x *Session) { x.ScopeRoot = peerRoot.Name }); err != nil {
					t.Fatal(err)
				}
				if !m.QueueFollowUp(s.ID, "QUEUED-NEW-R22") {
					t.Fatal("QueueFollowUp(new) failed")
				}
			case "sibling-replaced":
				if err := os.Rename(peerRoot.Dir, peerRoot.Dir+".aside"); err != nil {
					t.Fatal(err)
				}
				r21InitGitRepo(t, peerRoot.Dir)
				r21WriteFile(t, peerItem, "remote")
			}

			switch k {
			case "stop-switch":
				elig, quar := m.CancelAndTakeQueuedItemsClassified(s.ID)
				if len(elig) != 0 || len(quar) != 1 || quar[0].Prompt.ID != oldQueueID {
					t.Fatalf("stop-switch expected 0 eligible / 1 quarantined, got elig=%d quar=%d", len(elig), len(quar))
				}
			case "recall-switch":
				rem, compat, ok := m.RemoveQueuedFollowUpClassified(s.ID, oldQueueID)
				if !ok || compat || rem.ID != oldQueueID {
					t.Fatalf("recall-switch expected ok=true compat=false, got ok=%v compat=%v", ok, compat)
				}
			case "pop-switch":
				rem, compat, ok := m.PopLastQueuedFollowUpClassified(s.ID)
				if !ok || compat || rem.ID != oldQueueID {
					t.Fatalf("pop-switch expected ok=true compat=false, got ok=%v compat=%v", ok, compat)
				}
			}

			close(release)
			r21WaitTurnIdle(t, m, s.ID)

			pending := m.PendingReconfirmEntries(s.ID)
			peerBody := r21ReadFile(peerItem)

			switch k {
			case "stable", "pin", "title", "active-same":
				if !sawOld.Load() || !sawAtt.Load() || len(pending) != 0 {
					t.Fatalf("case=%s expected valid queued follow-up to execute: old=%v att=%v pending=%d", k, sawOld.Load(), sawAtt.Load(), len(pending))
				}
			case "two":
				if sawOld.Load() || sawAtt.Load() || !sawNew.Load() || len(pending) != 1 || pending[0].ID != oldQueueID || peerBody != "remote" {
					t.Fatalf("case=two mixed-batch split failed: old=%v new=%v att=%v pending=%+v peer=%q", sawOld.Load(), sawNew.Load(), sawAtt.Load(), pending, peerBody)
				}
			case "route-scope-two":
				if callsB.Load() == 0 || sawOld.Load() || sawAtt.Load() || !sawNew.Load() || len(pending) != 1 || pending[0].ID != oldQueueID || peerBody != "remote" {
					t.Fatalf("case=route-scope-two failed: callsB=%d old=%v new=%v att=%v pending=%+v peer=%q", callsB.Load(), sawOld.Load(), sawNew.Load(), sawAtt.Load(), pending, peerBody)
				}
			default:
				if sawOld.Load() || sawAtt.Load() || len(pending) != 1 || pending[0].ID != oldQueueID || peerBody != "remote" {
					t.Fatalf("case=%s stale item must be quarantined without execution: old=%v att=%v pending=%+v peer=%q", k, sawOld.Load(), sawAtt.Load(), pending, peerBody)
				}
			}
		})
	}
}

// TestR22ApprovalTargetRootIdentity verifies Module A4 (P0-2):
//   - Waiting cards and reusable category grants bind to the target root's
//     physical RootIdentity (including secondary/sibling roots)
//   - Replacing the target root directory or redirecting it via symlink while
//     waiting (AllowSession OR AllowOnce) or after granting blocks writes and
//     forces a fresh approval card
//   - Branch switch, unrelated root replacement, and atomic file replacement
//     remain allowed; category grants never silently transfer to a different root.
func TestR22ApprovalTargetRootIdentity(t *testing.T) {
	cases := []string{
		"stable",
		"after-root",
		"waiting-root",
		"waiting-root-once",
		"waiting-alias",
		"waiting-branch",
		"waiting-unrelated",
		"cross-root-no-transfer",
	}

	for _, k := range cases {
		t.Run(k, func(t *testing.T) {
			eng, mainRoot, peerRoot, thirdRoot := r22NewMultiRootEngine(t)
			storeDir := t.TempDir()
			m := NewManager(eng, NewSessionStore(storeDir), nil)
			defer m.Close()

			for _, f := range []string{"first.txt", "second.txt"} {
				r21WriteFile(t, filepath.Join(peerRoot.Dir, f), "old\n")
			}
			r21WriteFile(t, filepath.Join(thirdRoot.Dir, "other.txt"), "old\n")

			var round, firstCalls, secondCalls atomic.Int32
			be := r21NewOpenAIBackend("from", "https://from.example.invalid/v1", "m1", eng, m.Broker(), r21RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				secondTurn := round.Load() == 2
				var step int32
				if secondTurn {
					step = secondCalls.Add(1)
				} else {
					step = firstCalls.Add(1)
				}
				if step == 1 {
					targetPath := peerRoot.Name + "/first.txt"
					if secondTurn {
						if k == "cross-root-no-transfer" {
							targetPath = thirdRoot.Name + "/other.txt"
						} else {
							targetPath = peerRoot.Name + "/second.txt"
						}
					}
					args, _ := json.Marshal(map[string]any{
						"path":     targetPath,
						"old_text": "old",
						"new_text": "edited",
						"save":     true,
					})
					v, _ := json.Marshal(string(args))
					return r21SSEResponse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"doedit","type":"function","function":{"name":"editor_edit","arguments":` + string(v) + `}}]},"finish_reason":"tool_calls"}]}`), nil
				}
				return r21SSEResponse(`{"choices":[{"delta":{"content":"complete"},"finish_reason":"stop"}]}`), nil
			}))
			m.RegisterBackend(be)

			s := NewDraftSession(mainRoot.Dir, be.ID(), be.Kind(), "m1", ModeAgent, ApprovalReview)
			s.ScopeRoot = mainRoot.Name
			s.Messages = []Message{{ID: "seed", Role: "user", Text: "seed", Done: true}}
			if err := m.Store().Save(s); err != nil {
				t.Fatal(err)
			}
			rt := m.GetRuntime(mainRoot.Dir, s.ID)

			startRound := func(prompt string) {
				round.Add(1)
				if err := m.SendPrompt(rt.Session, be.ID(), prompt, nil, false); err != nil {
					t.Fatalf("SendPrompt(%s): %v", prompt, err)
				}
				deadline := time.Now().Add(5 * time.Second)
				for time.Now().Before(deadline) && m.PendingApproval(s.ID) == nil && m.IsRunning(s.ID) {
					time.Sleep(3 * time.Millisecond)
				}
			}

			mutate := func() {
				switch k {
				case "waiting-root", "after-root", "waiting-root-once":
					if err := os.Rename(peerRoot.Dir, peerRoot.Dir+".old"); err != nil {
						t.Fatal(err)
					}
					r21InitGitRepo(t, peerRoot.Dir)
					for _, f := range []string{"first.txt", "second.txt"} {
						r21WriteFile(t, filepath.Join(peerRoot.Dir, f), "old\n")
					}
				case "waiting-alias":
					if err := os.Rename(peerRoot.Dir, peerRoot.Dir+".old"); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(thirdRoot.Dir, peerRoot.Dir); err != nil {
						t.Fatal(err)
					}
					for _, f := range []string{"first.txt", "second.txt"} {
						r21WriteFile(t, filepath.Join(peerRoot.Dir, f), "old\n")
					}
				case "waiting-branch":
					r22RunGit(t, peerRoot.Dir, "checkout", "-qb", "peer-branch")
				case "waiting-unrelated":
					if err := os.Rename(thirdRoot.Dir, thirdRoot.Dir+".old"); err != nil {
						t.Fatal(err)
					}
					r21InitGitRepo(t, thirdRoot.Dir)
				}
			}

			// Round 1
			startRound("first edit")
			pending := m.PendingApproval(s.ID)
			if pending == nil || !pending.AllowsCategoryGrant() {
				t.Fatalf("case=%s expected pending edit approval card", k)
			}
			waiting := strings.HasPrefix(k, "waiting")
			if waiting {
				mutate()
			}
			if k == "waiting-root-once" {
				if !m.ResolveApprovalRequest(pending, DecisionAllowOnce) {
					t.Fatal("waiting-root-once: ResolveApprovalRequest(AllowOnce) should consume stale card as denied")
				}
			} else {
				allowed := m.ResolveApprovalRequest(pending, DecisionAllowSession)
				if (k == "waiting-root" || k == "waiting-alias") && allowed {
					t.Fatalf("case=%s expected stale AllowSession resolve to return false", k)
				}
				if (k == "stable" || k == "after-root" || k == "waiting-branch" || k == "waiting-unrelated" || k == "cross-root-no-transfer") && !allowed {
					t.Fatalf("case=%s expected valid AllowSession resolve to succeed", k)
				}
			}
			r21WaitTurnIdle(t, m, s.ID)

			if !waiting {
				mutate()
			}

			// Round 2
			startRound("second edit")
			secondCard := m.PendingApproval(s.ID) != nil
			if secondCard {
				m.ResolveApproval(s.ID, DecisionDeny)
			}
			r21WaitTurnIdle(t, m, s.ID)

			v1 := r21ReadFile(filepath.Join(peerRoot.Dir, "first.txt"))
			v2 := r21ReadFile(filepath.Join(peerRoot.Dir, "second.txt"))
			v3 := r21ReadFile(filepath.Join(thirdRoot.Dir, "other.txt"))

			switch k {
			case "stable", "waiting-branch", "waiting-unrelated":
				if secondCard || v1 != "edited\n" || v2 != "edited\n" {
					t.Fatalf("case=%s valid category grant should allow both edits: secondCard=%v v1=%q v2=%q", k, secondCard, v1, v2)
				}
			case "after-root":
				if !secondCard || v2 != "old\n" {
					t.Fatalf("case=after-root replaced root must miss category grant: secondCard=%v v2=%q", secondCard, v2)
				}
			case "waiting-root", "waiting-root-once", "waiting-alias":
				if v1 != "old\n" || !secondCard || v2 != "old\n" {
					t.Fatalf("case=%s replaced root must deny waiting card and require fresh card: secondCard=%v v1=%q v2=%q", k, secondCard, v1, v2)
				}
			case "cross-root-no-transfer":
				if v1 != "edited\n" || !secondCard || v3 != "old\n" {
					t.Fatalf("case=cross-root-no-transfer grant for peer must not transfer to third: secondCard=%v v1=%q v3=%q", secondCard, v1, v3)
				}
			}
		})
	}
}

// TestR22DeliveryOutcomeAndCompensation verifies Module C (P1-2):
//   - GuaranteedUnsent delivery failures (invalid URL, missing model, missing
//     API key) surgically remove ONLY the failed deliveryID from memory, disk,
//     and coordinator (preserving unrelated receipts!), never pollute
//     PendingReconfirmEntries, fire DeliveryOutcomeGuaranteedUnsent, restore
//     the PendingDelivery via CompensateUnsentDelivery, and allow clean retry
//   - Post-handoff EOF keeps AcceptedDeliveryIDs + ACK intact, fires
//     DeliveryOutcomeUnknown, seals via ConfirmDeliveredWithToken, and forbids
//     replay
//   - Token-guarded ReleaseDeliveryWithToken / RestoreAckedDeliveryWithToken
//     and MarkParentSessionDeleted prevent cross-owner or post-delete replay.
func TestR22DeliveryOutcomeAndCompensation(t *testing.T) {
	cases := []string{"invalid-url", "missing-model", "pre-handoff-setup-error", "draft-parent-invalid-url", "after-handoff-eof"}
	for _, k := range cases {
		t.Run(k, func(t *testing.T) {
			ws := t.TempDir()
			storeDir := t.TempDir()
			hubDir := t.TempDir()
			m := NewManager(nil, NewSessionStore(storeDir), nil)
			defer m.Close()
			dlgSvc := NewDelegationService(hubDir)

			var requests atomic.Int32
			var payloadSeen atomic.Bool
			var failSetup atomic.Bool
			baseURL := "https://deliv.example.invalid/v1"
			model := "m-ok"
			if k == "invalid-url" || k == "draft-parent-invalid-url" {
				baseURL = "https://[invalid"
			}
			if k == "missing-model" {
				model = ""
			}
			var activeBackendID string
			var be *OpenAICompatBackend
			if k == "pre-handoff-setup-error" {
				failSetup.Store(true)
				stub := &r13TestBackend{
					id:   "deliv-setup",
					kind: BackendACP,
					run: func(ctx context.Context, req TurnRequest, _ *scheduledToolService, emit func(Event)) error {
						req.dispatch.MarkTracked()
						if failSetup.Load() {
							err := errors.New("acp session/new rejected before handoff")
							req.dispatch.MarkAborted(err)
							return err
						}
						if _, err := req.dispatch.TryHandoff(ctx); err != nil {
							return err
						}
						requests.Add(1)
						if strings.Contains(req.Prompt, "RESULT-CHILD-R22") {
							payloadSeen.Store(true)
						}
						emit(Event{Kind: EventTextDelta, Text: "acked"})
						emit(Event{Kind: EventDone})
						return nil
					},
				}
				m.RegisterBackend(stub)
				activeBackendID = stub.ID()
			} else {
				be = r21NewOpenAIBackend("deliv", baseURL, model, nil, m.Broker(), r21RoundTripFunc(func(req *http.Request) (*http.Response, error) {
					requests.Add(1)
					raw, _ := io.ReadAll(req.Body)
					if strings.Contains(string(raw), "RESULT-CHILD-R22") {
						payloadSeen.Store(true)
					}
					if k == "after-handoff-eof" {
						return nil, io.ErrUnexpectedEOF
					}
					return r21SSEResponse(`{"choices":[{"delta":{"content":"acked"},"finish_reason":"stop"}]}`), nil
				}))
				m.RegisterBackend(be)
				activeBackendID = be.ID()
			}

			parentKind := BackendOpenAICompat
			if k == "pre-handoff-setup-error" {
				parentKind = BackendACP
			}
			parent := NewDraftSession(ws, activeBackendID, parentKind, model, ModeAgent, ApprovalAuto)
			if k != "draft-parent-invalid-url" {
				parent.AcceptedDeliveryIDs = []string{"dlv-unrelated-keep"}
				parent.Messages = []Message{{ID: "u0", Role: "user", Text: "seed parent", Done: true}}
				if err := m.Store().Save(parent); err != nil {
					t.Fatal(err)
				}
			}
			rt := m.PutSession(parent)
			if k != "draft-parent-invalid-url" {
				rt = m.GetRuntime(ws, parent.ID)
			}

			rec, _, err := dlgSvc.Dispatch(DelegationDispatchRequest{
				ParentSessionID: parent.ID,
				RepoCanonicalID: ws,
				Prompt:          "check",
				AutoWake:        false,
			})
			if err != nil {
				t.Fatal(err)
			}
			dlv, _, err := dlgSvc.Complete(rec.DelegationID, DelegationResult{
				ExecState: ExecCompleted,
				Summary:   "RESULT-CHILD-R22",
			}, ParentDeliveryContext{RepoCanonicalID: ws})
			if err != nil || dlv == nil {
				t.Fatalf("Complete: dlv=%v err=%v", dlv, err)
			}

			// Simulate UI flow: Claim -> SendDeliveryIfIdleWithOutcome -> AckDeliveryWithToken
			// immediately on onAdmitted(nil) -> handle DeliveryAttempt outcome.
			runDelivery := func() (admitted bool, attempt DeliveryAttempt) {
				claimed, cErr := dlgSvc.ClaimDelivery(parent.ID, dlv.DeliveryID)
				if cErr != nil {
					t.Fatalf("ClaimDelivery: %v", cErr)
				}
				admittedCh := make(chan error, 1)
				outcomeCh := make(chan DeliveryAttempt, 1)
				sendErr := m.SendDeliveryIfIdleWithOutcome(
					context.Background(),
					rt.Session,
					activeBackendID,
					FormatDeliveryPrompt(*claimed),
					nil,
					claimed.DeliveryID,
					claimed.ClaimToken,
					func(err error) { admittedCh <- err },
					func(att DeliveryAttempt) {
						switch att.Outcome {
						case DeliveryOutcomeGuaranteedUnsent:
							if !att.SessionReplaced {
								errMsg := ""
								if att.Err != nil {
									errMsg = att.Err.Error()
								}
								dlgSvc.CompensateUnsentDeliveryForSession(att.SessionID, att.DeliveryID, att.ClaimToken, errMsg)
							}
						case DeliveryOutcomeDelivered, DeliveryOutcomeUnknown:
							dlgSvc.ConfirmDeliveredWithToken(att.DeliveryID, att.ClaimToken)
						}
						outcomeCh <- att
					},
				)
				if sendErr != nil {
					t.Fatalf("SendDeliveryIfIdleWithOutcome: %v", sendErr)
				}
				if aErr := <-admittedCh; aErr != nil {
					t.Fatalf("expected admission nil, got %v", aErr)
				}
				// Mirror UI: ACK immediately upon admission!
				// The turn may already have failed and compensated the claim.
				ackErr := dlgSvc.AckDeliveryWithToken(parent.ID, claimed.DeliveryID, claimed.ClaimToken)
				if ackErr != nil && !errors.Is(ackErr, ErrDeliveryNotClaimed) {
					t.Fatalf("AckDeliveryWithToken: %v", ackErr)
				}
				r21WaitTurnIdle(t, m, parent.ID)
				select {
				case attempt = <-outcomeCh:
				case <-time.After(3 * time.Second):
					t.Fatal("timed out waiting for DeliveryAttempt outcome")
				}
				if ackErr != nil && attempt.Outcome != DeliveryOutcomeGuaranteedUnsent {
					t.Fatalf("AckDeliveryWithToken: %v with outcome %s", ackErr, attempt.Outcome)
				}
				return true, attempt
			}

			_, att1 := runDelivery()
			disk, loadErr := m.Store().Load(ws, parent.ID)
			if k != "draft-parent-invalid-url" && loadErr != nil {
				t.Fatal(loadErr)
			}
			inHistory := false
			if disk != nil {
				for _, msg := range disk.Messages {
					if strings.Contains(msg.Text, "RESULT-CHILD-R22") {
						inHistory = true
					}
				}
			}
			memSnap, _ := m.SessionSnapshot(parent.ID)
			for _, msg := range memSnap.Messages {
				if strings.Contains(msg.Text, "RESULT-CHILD-R22") {
					inHistory = true
				}
			}
			pending := dlgSvc.PendingDeliveriesFor(parent.ID)

			if k == "after-handoff-eof" {
				if att1.Outcome != DeliveryOutcomeUnknown || requests.Load() != 1 || !payloadSeen.Load() ||
					!m.HasAcceptedDelivery(parent.ID, dlv.DeliveryID) || !inHistory || len(pending) != 0 {
					t.Fatalf("after-handoff-eof mismatch: outcome=%s reqs=%d payload=%v accepted=%v hist=%v pending=%d",
						att1.Outcome, requests.Load(), payloadSeen.Load(), m.HasAcceptedDelivery(parent.ID, dlv.DeliveryID), inHistory, len(pending))
				}
				// Sealed delivered entry MUST refuse late compensation.
				if dlgSvc.CompensateUnsentDelivery(dlv.DeliveryID, att1.ClaimToken, "late") {
					t.Fatal("CompensateUnsentDelivery must refuse already-handed-off delivery")
				}
				return
			}

			// GuaranteedUnsent cases: compensated cleanly, unrelated receipt intact!
			var diskReceipts []string
			if disk != nil {
				diskReceipts = disk.AcceptedDeliveryIDs
			}
			unrelatedOK := k == "draft-parent-invalid-url" || slices.Contains(diskReceipts, "dlv-unrelated-keep")
			if att1.Outcome != DeliveryOutcomeGuaranteedUnsent || requests.Load() != 0 ||
				m.HasAcceptedDelivery(parent.ID, dlv.DeliveryID) ||
				!unrelatedOK ||
				slices.Contains(diskReceipts, dlv.DeliveryID) ||
				inHistory || len(pending) != 1 || pending[0].DeliveryID != dlv.DeliveryID ||
				pending[0].LastError == "" || len(m.PendingReconfirmEntries(parent.ID)) != 0 {
				t.Fatalf("case=%s unsent compensation failed: outcome=%s reqs=%d accepted=%v diskReceipts=%v hist=%v pending=%+v reconfirm=%d",
					k, att1.Outcome, requests.Load(), m.HasAcceptedDelivery(parent.ID, dlv.DeliveryID), diskReceipts, inHistory, pending, len(m.PendingReconfirmEntries(parent.ID)))
			}

			// Fix configuration and retry: MUST succeed cleanly!
			if be != nil {
				be.Preset.BaseURL = "https://deliv.example.invalid/v1"
				be.Preset.Model = "m-ok"
				be.Preset.KeyRef = "plain:test-key"
			}
			failSetup.Store(false)
			if err := m.UpdateSessionErr(parent.ID, func(x *Session) { x.Model = "m-ok" }); err != nil {
				t.Fatal(err)
			}
			_, att2 := runDelivery()
			if att2.Outcome != DeliveryOutcomeDelivered || requests.Load() != 1 || !payloadSeen.Load() ||
				!m.HasAcceptedDelivery(parent.ID, dlv.DeliveryID) || len(dlgSvc.PendingDeliveriesFor(parent.ID)) != 0 {
				t.Fatalf("case=%s retry after compensation failed: outcome=%s reqs=%d payload=%v accepted=%v pending=%d",
					k, att2.Outcome, requests.Load(), payloadSeen.Load(), m.HasAcceptedDelivery(parent.ID, dlv.DeliveryID), len(dlgSvc.PendingDeliveriesFor(parent.ID)))
			}
		})
	}

	// Token-guard & deleted-session protection tests.
	t.Run("token-guard-and-deleted-session", func(t *testing.T) {
		ws := t.TempDir()
		dlgSvc := NewDelegationService(t.TempDir())
		rec, _, err := dlgSvc.Dispatch(DelegationDispatchRequest{
			ParentSessionID: "parent-del",
			RepoCanonicalID: ws,
			Prompt:          "work",
		})
		if err != nil {
			t.Fatal(err)
		}
		dlv, _, err := dlgSvc.Complete(rec.DelegationID, DelegationResult{
			ExecState: ExecCompleted,
			Summary:   "payload",
		}, ParentDeliveryContext{RepoCanonicalID: ws})
		if err != nil {
			t.Fatal(err)
		}

		c1, err := dlgSvc.ClaimDelivery("parent-del", dlv.DeliveryID)
		if err != nil {
			t.Fatal(err)
		}
		// Wrong token MUST NOT release c1's claim.
		if dlgSvc.ReleaseDeliveryWithToken(dlv.DeliveryID, "wrong-token") {
			t.Fatal("ReleaseDeliveryWithToken succeeded with wrong token")
		}
		// Exact token releases c1's claim cleanly.
		if !dlgSvc.ReleaseDeliveryWithToken(dlv.DeliveryID, c1.ClaimToken) {
			t.Fatal("ReleaseDeliveryWithToken failed with exact token")
		}
		// New claim gets a fresh token c2; ACK c2, then verify c1 cannot restore c2.
		c2, err := dlgSvc.ClaimDelivery("parent-del", dlv.DeliveryID)
		if err != nil {
			t.Fatal(err)
		}
		if err := dlgSvc.AckDeliveryWithToken("parent-del", dlv.DeliveryID, c2.ClaimToken); err != nil {
			t.Fatal(err)
		}
		if dlgSvc.RestoreAckedDeliveryWithToken(dlv.DeliveryID, c1.ClaimToken, "stale") {
			t.Fatal("stale token must not restore delivery acked by c2")
		}
		if !dlgSvc.RestoreAckedDeliveryWithToken(dlv.DeliveryID, c2.ClaimToken, "unsent") {
			t.Fatal("exact token c2 should restore acked delivery")
		}
		// Second restore with same token must be a no-op.
		if dlgSvc.RestoreAckedDeliveryWithToken(dlv.DeliveryID, c2.ClaimToken, "dup") {
			t.Fatal("duplicate restore with already-consumed token must fail")
		}

		// MarkParentSessionDeleted permanently seals pending/acked deliveries.
		c3, err := dlgSvc.ClaimDelivery("parent-del", dlv.DeliveryID)
		if err != nil {
			t.Fatal(err)
		}
		if err := dlgSvc.AckDeliveryWithToken("parent-del", dlv.DeliveryID, c3.ClaimToken); err != nil {
			t.Fatal(err)
		}
		if sealed := dlgSvc.MarkParentSessionDeleted("parent-del"); sealed != 1 {
			t.Fatalf("MarkParentSessionDeleted = %d, want 1", sealed)
		}
		if dlgSvc.CompensateUnsentDelivery(dlv.DeliveryID, c3.ClaimToken, "late") {
			t.Fatal("deleted parent session delivery must never be compensated/restored")
		}
		if len(dlgSvc.PendingDeliveriesFor("parent-del")) != 0 {
			t.Fatal("deleted parent session must have 0 pending deliveries")
		}
	})
}

// TestR22GuaranteedUnsentDeliveryRollbackOnParentDelete ensures that if a
// parent session is deleted while an admitted delivery is preparing before
// handoff, DeliveryAttempt reports SessionReplaced == true and ErrSessionReplaced.
func TestR22GuaranteedUnsentDeliveryRollbackOnParentDelete(t *testing.T) {
	ws := t.TempDir()
	storeDir := t.TempDir()
	m := NewManager(nil, NewSessionStore(storeDir), nil)
	defer m.Close()

	entered := make(chan struct{})
	release := make(chan struct{})
	be := &r13TestBackend{
		id:   "stub-deliv",
		kind: BackendOpenAICompat,
		run: func(ctx context.Context, req TurnRequest, _ *scheduledToolService, emit func(Event)) error {
			req.dispatch.MarkTracked()
			close(entered)
			<-release
			_, err := req.dispatch.TryHandoff(ctx)
			return err
		},
	}
	m.RegisterBackend(be)

	s := NewDraftSession(ws, be.ID(), be.Kind(), "m1", ModeAgent, ApprovalAuto)
	s.Messages = []Message{{ID: "u0", Role: "user", Text: "seed", Done: true}}
	if err := m.Store().Save(s); err != nil {
		t.Fatal(err)
	}
	rt := m.GetRuntime(ws, s.ID)

	admittedCh := make(chan error, 1)
	outcomeCh := make(chan DeliveryAttempt, 1)
	if err := m.SendDeliveryIfIdleWithOutcome(
		context.Background(),
		rt.Session,
		be.ID(),
		"delivery-body",
		nil,
		"dlv-del-check",
		"clm-del-check",
		func(err error) { admittedCh <- err },
		func(att DeliveryAttempt) { outcomeCh <- att },
	); err != nil {
		t.Fatal(err)
	}
	if err := <-admittedCh; err != nil {
		t.Fatalf("admitted err: %v", err)
	}
	<-entered
	if err := m.DeleteSession(ws, s.ID); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	close(release)
	r21WaitTurnIdle(t, m, s.ID)

	select {
	case att := <-outcomeCh:
		if att.Outcome != DeliveryOutcomeGuaranteedUnsent || !att.SessionReplaced {
			t.Fatalf("expected GuaranteedUnsent with SessionReplaced=true, got %+v", att)
		}
		if att.Err != nil && !errors.Is(att.Err, ErrSessionReplaced) && !errors.Is(att.Err, context.Canceled) {
			t.Fatalf("unexpected err: %v", att.Err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for DeliveryAttempt")
	}
}
