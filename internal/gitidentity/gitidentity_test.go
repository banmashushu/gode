package gitidentity

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func initTestRepo(t *testing.T, dir, refFormat, objFormat string) (oidA, oidB string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	args := []string{"init", "-q", "-b", "main", "--ref-format=" + refFormat}
	if objFormat != "" {
		args = append(args, "--object-format="+objFormat)
	}
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("git %v unsupported in this environment: %v (%s)", args, err, string(out))
	}
	runGit(t, dir, "config", "user.name", "Test")
	runGit(t, dir, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-qm", "c1")
	oidA = runGit(t, dir, "rev-parse", "HEAD")

	runGit(t, dir, "checkout", "-qb", "peer")
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-qm", "c2")
	oidB = runGit(t, dir, "rev-parse", "HEAD")
	runGit(t, dir, "checkout", "-q", "main")
	return oidA, oidB
}

func TestR21GitExecutionIdentityStageTransitions(t *testing.T) {
	t.Run("no-repo-and-no-degrade-on-corrupt-git", func(t *testing.T) {
		plain := filepath.Join(t.TempDir(), "plain")
		if err := os.MkdirAll(plain, 0o755); err != nil {
			t.Fatal(err)
		}
		id, err := CaptureExecutionIdentity(plain, StagePrep, false)
		if err != nil {
			t.Fatalf("CaptureExecutionIdentity(plain): %v", err)
		}
		if !id.Active() || id.HasGit() || id.HeadState() != HeadNoRepo {
			t.Fatalf("unexpected non-repo identity: active=%v hasGit=%v state=%v", id.Active(), id.HasGit(), id.HeadState())
		}
		if err := id.Verify(); err != nil {
			t.Fatalf("Verify(plain): %v", err)
		}
		if err := id.ForExecution().Verify(); err != nil {
			t.Fatalf("ForExecution.Verify(plain): %v", err)
		}

		// Once recognized as a Git repo, corrupting .git must NEVER degrade to HeadNoRepo.
		repo := filepath.Join(t.TempDir(), "repo")
		initTestRepo(t, repo, "files", "")
		gitID, err := CaptureExecutionIdentity(repo, StagePrep, false)
		if err != nil {
			t.Fatalf("CaptureExecutionIdentity(repo): %v", err)
		}
		if err := os.RemoveAll(filepath.Join(repo, ".git")); err != nil {
			t.Fatal(err)
		}
		if err := gitID.Verify(); !errors.Is(err, ErrIdentityDrifted) {
			t.Fatalf("expected ErrIdentityDrifted after removing .git, got %v", err)
		}
		if err := gitID.ForExecution().Verify(); !errors.Is(err, ErrIdentityDrifted) {
			t.Fatalf("expected ErrIdentityDrifted in StageExecution after removing .git, got %v", err)
		}
	})

	for _, refFmt := range []string{"files", "reftable"} {
		t.Run(refFmt+"/detached-freezes-oid-in-both-stages", func(t *testing.T) {
			repo := filepath.Join(t.TempDir(), "repo")
			oidA, oidB := initTestRepo(t, repo, refFmt, "")
			runGit(t, repo, "checkout", "-q", "--detach", oidA)

			prepID, err := CaptureExecutionIdentity(repo, StagePrep, false)
			if err != nil {
				t.Fatalf("CaptureExecutionIdentity: %v", err)
			}
			if !prepID.IsDetached() || prepID.OID() != oidA || !prepID.EnforcesHeadOID() || prepID.FrozenOID() != oidA {
				t.Fatalf("unexpected prep detached identity: detached=%v oid=%q enforces=%v frozen=%q",
					prepID.IsDetached(), prepID.OID(), prepID.EnforcesHeadOID(), prepID.FrozenOID())
			}
			execID := prepID.ForExecution()
			if !execID.IsDetached() || execID.OID() != oidA || !execID.EnforcesHeadOID() || execID.FrozenOID() != oidA {
				t.Fatalf("ForExecution dropped detached OID freeze: detached=%v oid=%q enforces=%v frozen=%q",
					execID.IsDetached(), execID.OID(), execID.EnforcesHeadOID(), execID.FrozenOID())
			}
			if err := prepID.Verify(); err != nil {
				t.Fatalf("prepID.Verify on A: %v", err)
			}
			if err := execID.Verify(); err != nil {
				t.Fatalf("execID.Verify on A: %v", err)
			}

			// Switch detached A -> detached B: BOTH StagePrep and StageExecution MUST reject!
			runGit(t, repo, "checkout", "-q", "--detach", oidB)
			if err := prepID.Verify(); !errors.Is(err, ErrIdentityDrifted) {
				t.Fatalf("prepID.Verify must reject detached A->B, got %v", err)
			}
			if err := execID.Verify(); !errors.Is(err, ErrIdentityDrifted) {
				t.Fatalf("execID.Verify must reject detached A->B, got %v", err)
			}

			// Explicit authorized AdvanceDetachedOID rejects wrong oldOID and accepts exact oldOID -> oidB.
			if _, err := execID.AdvanceDetachedOID(oidB, oidB, ""); !errors.Is(err, ErrIdentityDrifted) {
				t.Fatalf("expected AdvanceDetachedOID to reject mismatched oldOID, got %v", err)
			}
			advanced, err := execID.AdvanceDetachedOID(oidA, oidB, "")
			if err != nil {
				t.Fatalf("AdvanceDetachedOID(A->B): %v", err)
			}
			if advanced.OID() != oidB || advanced.Verify() != nil {
				t.Fatalf("advanced detached identity invalid: oid=%q err=%v", advanced.OID(), advanced.Verify())
			}
		})

		t.Run(refFmt+"/branch-freezes-oid-in-prep-allows-commit-in-exec", func(t *testing.T) {
			repo := filepath.Join(t.TempDir(), "repo")
			oidA, _ := initTestRepo(t, repo, refFmt, "")

			prepID, err := CaptureExecutionIdentity(repo, StagePrep, false)
			if err != nil {
				t.Fatalf("CaptureExecutionIdentity: %v", err)
			}
			if prepID.HeadState() != HeadBranch || prepID.Branch() != "main" || prepID.OID() != oidA || !prepID.EnforcesHeadOID() {
				t.Fatalf("unexpected branch prep identity: state=%v branch=%q oid=%q", prepID.HeadState(), prepID.Branch(), prepID.OID())
			}
			execID := prepID.ForExecution()
			if execID.EnforcesHeadOID() {
				t.Fatalf("StageExecution for named branch must not freeze commit OID")
			}

			// Commit on same branch "main": StagePrep MUST fail, StageExecution MUST pass!
			if err := os.WriteFile(filepath.Join(repo, "next.txt"), []byte("3\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			runGit(t, repo, "add", ".")
			runGit(t, repo, "commit", "-qm", "c3")

			if err := prepID.Verify(); !errors.Is(err, ErrIdentityDrifted) {
				t.Fatalf("StagePrep must reject commit on main, got %v", err)
			}
			if err := execID.Verify(); err != nil {
				t.Fatalf("StageExecution must allow commit advancing same branch main, got %v", err)
			}

			// Switching to another branch MUST fail in StageExecution too.
			runGit(t, repo, "checkout", "-q", "peer")
			if err := execID.Verify(); !errors.Is(err, ErrIdentityDrifted) {
				t.Fatalf("StageExecution must reject branch switch main->peer, got %v", err)
			}
		})

		t.Run(refFmt+"/unborn-freezes-in-prep-allows-first-commit-on-same-ref-in-exec", func(t *testing.T) {
			repo := filepath.Join(t.TempDir(), "repo")
			initTestRepo(t, repo, refFmt, "")
			runGit(t, repo, "symbolic-ref", "HEAD", "refs/heads/unborn")

			prepID, err := CaptureExecutionIdentity(repo, StagePrep, false)
			if err != nil {
				t.Fatalf("CaptureExecutionIdentity(unborn): %v", err)
			}
			if !prepID.IsUnborn() || !prepID.EnforcesUnborn() || prepID.SymbolicRef() != "refs/heads/unborn" {
				t.Fatalf("unexpected unborn identity: unborn=%v enforces=%v sym=%q", prepID.IsUnborn(), prepID.EnforcesUnborn(), prepID.SymbolicRef())
			}
			execID := prepID.ForExecution()
			if execID.EnforcesUnborn() {
				t.Fatalf("ForExecution should allow first commit on same unborn ref")
			}

			// Switching to a DIFFERENT unborn branch MUST still fail in BOTH stages.
			runGit(t, repo, "symbolic-ref", "HEAD", "refs/heads/other-unborn")
			if err := execID.Verify(); !errors.Is(err, ErrIdentityDrifted) {
				t.Fatalf("StageExecution must reject unborn branch switch, got %v", err)
			}

			// Return to original unborn branch and make first commit:
			// StagePrep MUST reject, StageExecution MUST allow!
			runGit(t, repo, "symbolic-ref", "HEAD", "refs/heads/unborn")
			runGit(t, repo, "commit", "--allow-empty", "-qm", "first")
			if err := prepID.Verify(); !errors.Is(err, ErrIdentityDrifted) {
				t.Fatalf("StagePrep must reject premature first commit on unborn branch, got %v", err)
			}
			if err := execID.Verify(); err != nil {
				t.Fatalf("StageExecution must allow legitimate first commit on same unborn ref, got %v", err)
			}
		})
	}
}

func TestR21ReftableBinaryProofEngine(t *testing.T) {
	for _, objFmt := range []string{"sha1", "sha256"} {
		t.Run("linked-worktree-"+objFmt, func(t *testing.T) {
			base := t.TempDir()
			root := filepath.Join(base, "repo")
			oidA, oidB := initTestRepo(t, root, "reftable", objFmt)

			wt := filepath.Join(base, "linked")
			runGit(t, root, "worktree", "add", "-qb", "attached", wt, oidA)

			id, err := CaptureExecutionIdentity(wt, StageExecution, true)
			if err != nil {
				t.Fatalf("CaptureExecutionIdentity(linked): %v", err)
			}
			if !id.IsLinkedWorktree() {
				t.Fatalf("expected linked worktree")
			}
			if id.CriticalHeadWatchPath() != id.TablesListPath() {
				t.Fatalf("CriticalHeadWatchPath = %q, want private %q", id.CriticalHeadWatchPath(), id.TablesListPath())
			}
			if id.SharedReftablePath() != id.CommonTablesListPath() || id.SharedReftablePath() == "" {
				t.Fatalf("SharedReftablePath = %q, want common %q", id.SharedReftablePath(), id.CommonTablesListPath())
			}

			verifier := id.NewSharedReftableVerifier()
			if verifier == nil {
				t.Fatal("expected non-nil shared reftable verifier")
			}

			// Unrelated branch creations (including crossing auto-compaction boundaries!) MUST succeed.
			for i := 0; i < 6; i++ {
				runGit(t, root, "branch", fmt.Sprintf("unrelated-%d", i), "HEAD")
				if err := verifier(); err != nil {
					t.Fatalf("unrelated branch %d falsely rejected: %v", i, err)
				}
			}

			// Multi-block stress: create 250 unrelated refs + full pack-refs compaction.
			var sb strings.Builder
			for i := 0; i < 250; i++ {
				fmt.Fprintf(&sb, "create refs/heads/bulk-%04d %s\n", i, oidB)
			}
			bulkCmd := exec.Command("git", "-C", root, "update-ref", "--stdin")
			bulkCmd.Stdin = strings.NewReader(sb.String())
			if out, err := bulkCmd.CombinedOutput(); err != nil {
				t.Fatalf("bulk update-ref: %v\n%s", err, string(out))
			}
			runGit(t, root, "pack-refs", "--all")
			if err := verifier(); err != nil {
				t.Fatalf("multi-block compacted unrelated refs falsely rejected: %v", err)
			}

			// Ref bounce on refs/heads/attached (even with reflogs disabled + compacted!) MUST fail closed!
			runGit(t, root, "config", "core.logAllRefUpdates", "false")
			runGit(t, root, "update-ref", "refs/heads/attached", oidB)
			runGit(t, root, "update-ref", "refs/heads/attached", oidA)
			runGit(t, root, "pack-refs", "--all")
			if err := verifier(); !errors.Is(err, ErrIdentityDrifted) {
				t.Fatalf("update-ref bounce on refs/heads/attached MUST fail closed, got %v", err)
			}
		})
	}

	t.Run("main-worktree-unrelated-vs-head-bounce", func(t *testing.T) {
		base := t.TempDir()
		root := filepath.Join(base, "repo")
		oidA, oidB := initTestRepo(t, root, "reftable", "")
		wt := filepath.Join(base, "linked")
		runGit(t, root, "worktree", "add", "-qb", "peer-wt", wt, oidB)

		id, err := CaptureExecutionIdentity(root, StageExecution, true)
		if err != nil {
			t.Fatalf("CaptureExecutionIdentity(main): %v", err)
		}
		if id.IsLinkedWorktree() {
			t.Fatal("expected main worktree")
		}
		if id.SharedReftablePath() != id.TablesListPath() {
			t.Fatalf("main worktree SharedReftablePath = %q, want %q", id.SharedReftablePath(), id.TablesListPath())
		}
		verifier := id.NewSharedReftableVerifier()
		if verifier == nil {
			t.Fatal("expected non-nil shared reftable verifier for main worktree")
		}

		// Linked worktree creates an unrelated branch -> main worktree MUST allow!
		runGit(t, wt, "branch", "other-unrelated", oidA)
		runGit(t, wt, "pack-refs", "--all")
		if err := verifier(); err != nil {
			t.Fatalf("unrelated branch from linked worktree falsely rejected main verifier: %v", err)
		}

		// Main worktree bounces HEAD (checkout peer && checkout main) -> MUST fail closed!
		runGit(t, root, "checkout", "-q", "peer")
		runGit(t, root, "checkout", "-q", "main")
		if err := verifier(); !errors.Is(err, ErrIdentityDrifted) {
			t.Fatalf("main worktree switch-and-restore MUST fail closed, got %v", err)
		}
	})

	t.Run("corrupted-reftable-fails-closed", func(t *testing.T) {
		if _, err := parseReftableBytes([]byte("NOT_REFTABLE"), nil); err == nil {
			t.Fatal("expected error parsing garbage reftable bytes")
		} else if !errors.Is(err, ErrReftableParse) {
			t.Fatalf("expected ErrReftableParse, got %v", err)
		}
	})
}

func runBulkUpdateRef(t *testing.T, root string, gitArgs []string, updateRefArgs []string, stdin string) {
	t.Helper()
	args := append([]string{"-C", root}, gitArgs...)
	args = append(args, "update-ref")
	args = append(args, updateRefArgs...)
	args = append(args, "--stdin")
	cmd := exec.Command("git", args...)
	cmd.Stdin = strings.NewReader(stdin)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
}

func recomputeReftableCRC(t *testing.T, buf []byte) {
	t.Helper()
	if len(buf) < 24+68 {
		t.Fatalf("reftable too short: %d", len(buf))
	}
	ftrLen := 68
	if buf[4] == 2 {
		ftrLen = 72
	}
	ftr := buf[len(buf)-ftrLen:]
	crc := crc32.ChecksumIEEE(ftr[:ftrLen-4])
	binary.BigEndian.PutUint32(ftr[ftrLen-4:], crc)
}

func readLargestReftable(t *testing.T, tablesListPath string) []byte {
	t.Helper()
	raw, err := os.ReadFile(tablesListPath)
	if err != nil {
		t.Fatal(err)
	}
	names, err := parseTablesListBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(tablesListPath)
	var best []byte
	for _, name := range names {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if len(data) > len(best) {
			best = data
		}
	}
	if len(best) == 0 {
		t.Fatal("no reftable data found")
	}
	return best
}

func TestR22ReftableMultiLevelLogIndexDefaultBlockSize(t *testing.T) {
	cases := []struct {
		name      string
		objFmt    string
		linked    bool
		detached  bool
		noLog     bool
		blockSize string
		shortMsg  bool
		wantMulti bool
	}{
		{name: "default-sha1-main", objFmt: "sha1", wantMulti: true},
		{name: "default-sha256-main", objFmt: "sha256", wantMulti: true},
		{name: "default-sha1-linked", objFmt: "sha1", linked: true, wantMulti: true},
		{name: "default-sha256-linked", objFmt: "sha256", linked: true, wantMulti: true},
		{name: "default-sha1-detached", objFmt: "sha1", detached: true, wantMulti: true},
		{name: "default-sha256-detached", objFmt: "sha256", detached: true, wantMulti: true},
		{name: "short-log-msg", objFmt: "sha1", shortMsg: true},
		{name: "large-block-16k", objFmt: "sha1", blockSize: "16384"},
		{name: "no-log", objFmt: "sha1", noLog: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			root := filepath.Join(base, "root")
			oidA, _ := initTestRepo(t, root, "reftable", tc.objFmt)
			wt := root
			if tc.linked {
				wt = filepath.Join(base, "wt")
				runGit(t, root, "worktree", "add", "-qb", "attached", wt, oidA)
			}
			if tc.detached {
				runGit(t, wt, "checkout", "--detach", "-q", oidA)
			}
			if tc.noLog {
				runGit(t, root, "config", "core.logAllRefUpdates", "false")
			}
			if tc.blockSize != "" {
				runGit(t, root, "config", "reftable.blockSize", tc.blockSize)
			}

			id, err := CaptureExecutionIdentity(wt, StageExecution, true)
			if err != nil {
				t.Fatalf("CaptureExecutionIdentity(initial): %v", err)
			}
			verify := id.NewSharedReftableVerifier()
			if verify == nil {
				t.Fatal("expected non-nil shared reftable verifier")
			}

			var sb strings.Builder
			for i := 0; i < 1800; i++ {
				fmt.Fprintf(&sb, "update refs/heads/side%06d %s\n", i, oidA)
			}
			msg := strings.Repeat("valid update message ", 64) // 1344 bytes
			if tc.shortMsg {
				msg = "update"
			}
			cmd := exec.Command("git", "-C", root, "update-ref", "-m", msg, "--stdin")
			cmd.Stdin = strings.NewReader(sb.String())
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("bulk update-ref failed: %v\n%s", err, string(out))
			}

			runGit(t, wt, "fsck", "--no-progress")
			if got := runGit(t, wt, "rev-parse", "HEAD"); got != oidA {
				t.Fatalf("HEAD changed unexpectedly: got %s want %s", got, oidA)
			}

			if err := verify(); err != nil {
				t.Fatalf("shared reftable verifier rejected valid unrelated updates: %v", err)
			}
			if err := verify(); err != nil {
				t.Fatalf("repeated shared reftable verify failed: %v", err)
			}
			if _, err := CaptureExecutionIdentity(wt, StagePrep, true); err != nil {
				t.Fatalf("fresh CaptureExecutionIdentity(StagePrep) failed: %v", err)
			}

			if tc.wantMulti {
				raw := readLargestReftable(t, id.SharedReftablePath())
				layout, _, err := parseReftableLayoutAndRecords(raw, nil)
				if err != nil {
					t.Fatalf("parseReftableLayoutAndRecords: %v", err)
				}
				if !layout.logs.present || len(layout.logs.indexBlocks) < 2 || layout.logs.indexRoot <= layout.logs.indexBlocks[0].pos {
					t.Fatalf("expected multi-level log index in Git-generated reftable, got present=%v idxBlocks=%d root=%d firstIdx=%d",
						layout.logs.present, len(layout.logs.indexBlocks), layout.logs.indexRoot,
						func() int {
							if len(layout.logs.indexBlocks) > 0 {
								return layout.logs.indexBlocks[0].pos
							}
							return -1
						}())
				}
			}
		})
	}
}

func TestR22ReftableSmallBlockCompactionAndNegativeControls(t *testing.T) {
	for _, objFmt := range []string{"sha1", "sha256"} {
		t.Run(objFmt, func(t *testing.T) {
			for _, tc := range []struct {
				name           string
				linked         bool
				detached       bool
				expectPass     bool
				expectParseErr bool
			}{
				{name: "main-unrelated-640", expectPass: true},
				{name: "main-packed-640", expectPass: true},
				{name: "linked-unrelated-640", linked: true, expectPass: true},
				{name: "linked-compaction-640", linked: true, expectPass: true},
				{name: "detached-unrelated-640", detached: true, expectPass: true},
				{name: "linked-detached-compaction-640", linked: true, detached: true, expectPass: true},
				{name: "private-head-bounce", linked: true, expectPass: false},
				{name: "main-head-bounce", expectPass: false},
				{name: "shared-ref-bounce", linked: true, expectPass: false},
				{name: "no-log-shared-bounce-compacted", linked: true, expectPass: false},
				{name: "multi-bounce-compacted", linked: true, expectPass: false},
				{name: "unborn-compacted", expectPass: false},
				{name: "corrupt-footer-crc", expectPass: false, expectParseErr: true},
				{name: "truncated-segment", expectPass: false, expectParseErr: true},
				{name: "absent-segment", expectPass: false, expectParseErr: true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					base := t.TempDir()
					root := filepath.Join(base, "root")
					oidA, oidB := initTestRepo(t, root, "reftable", objFmt)
					wt := root
					if tc.linked {
						wt = filepath.Join(base, "wt")
						runGit(t, root, "worktree", "add", "-qb", "attached", wt, oidA)
					}
					if tc.detached {
						runGit(t, wt, "checkout", "--detach", "-q", oidA)
					}
					if tc.name == "unborn-compacted" {
						runGit(t, wt, "symbolic-ref", "HEAD", "refs/heads/unborn")
					}
					if tc.name == "no-log-shared-bounce-compacted" {
						runGit(t, root, "config", "core.logAllRefUpdates", "false")
					}

					id, err := CaptureExecutionIdentity(wt, StageExecution, true)
					if err != nil {
						t.Fatalf("CaptureExecutionIdentity: %v", err)
					}
					verify := id.NewSharedReftableVerifier()
					if verify == nil {
						t.Fatal("expected non-nil verifier")
					}
					if err := verify(); err != nil {
						t.Fatalf("initial verify failed: %v", err)
					}

					bulk640 := func(oid string) {
						var sb strings.Builder
						for i := 0; i < 640; i++ {
							fmt.Fprintf(&sb, "update refs/heads/unrelated/%04d %s\n", i, oid)
						}
						runBulkUpdateRef(t, root, []string{"-c", "reftable.blockSize=256"}, nil, sb.String())
					}

					switch tc.name {
					case "private-head-bounce":
						runGit(t, wt, "checkout", "-q", "peer")
						runGit(t, wt, "checkout", "-q", "attached")
					case "main-head-bounce":
						runGit(t, root, "checkout", "-q", "peer")
						runGit(t, root, "checkout", "-q", "main")
					case "shared-ref-bounce":
						runGit(t, root, "update-ref", "refs/heads/attached", oidB)
						runGit(t, root, "update-ref", "refs/heads/attached", oidA)
					case "no-log-shared-bounce-compacted", "multi-bounce-compacted":
						runGit(t, root, "update-ref", "refs/heads/attached", oidB)
						runGit(t, root, "update-ref", "refs/heads/attached", oidA)
						bulk640(oidA)
						runGit(t, root, "-c", "reftable.blockSize=256", "pack-refs", "--all")
					case "unborn-compacted":
						bulk640(oidB)
						runGit(t, root, "-c", "reftable.blockSize=256", "pack-refs", "--all")
					case "corrupt-footer-crc", "truncated-segment", "absent-segment":
						bulk640(oidB)
						rawList, err := os.ReadFile(id.SharedReftablePath())
						if err != nil {
							t.Fatal(err)
						}
						names := strings.Fields(string(rawList))
						segPath := filepath.Join(filepath.Dir(id.SharedReftablePath()), names[len(names)-1])
						segData, err := os.ReadFile(segPath)
						if err != nil {
							t.Fatal(err)
						}
						switch tc.name {
						case "corrupt-footer-crc":
							segData[len(segData)-1] ^= 1
							if err := os.WriteFile(segPath, segData, 0o600); err != nil {
								t.Fatal(err)
							}
						case "truncated-segment":
							if err := os.WriteFile(segPath, segData[:32], 0o600); err != nil {
								t.Fatal(err)
							}
						case "absent-segment":
							if err := os.Rename(segPath, segPath+".aside"); err != nil {
								t.Fatal(err)
							}
						}
					default:
						bulk640(oidB)
						if strings.Contains(tc.name, "packed") || strings.Contains(tc.name, "compaction") {
							runGit(t, root, "-c", "reftable.blockSize=256", "pack-refs", "--all")
						}
					}

					gotErr := verify()
					if tc.expectPass {
						if gotErr != nil {
							t.Fatalf("expected valid transition to pass, got %v", gotErr)
						}
						if err := verify(); err != nil {
							t.Fatalf("second verify after valid transition failed: %v", err)
						}
						if _, err := CaptureExecutionIdentity(wt, StagePrep, true); err != nil {
							t.Fatalf("fresh CaptureExecutionIdentity failed after valid transition: %v", err)
						}
					} else {
						if !errors.Is(gotErr, ErrIdentityDrifted) {
							t.Fatalf("expected ErrIdentityDrifted, got %v", gotErr)
						}
						if tc.expectParseErr {
							if !errors.Is(gotErr, ErrReftableParse) {
								t.Fatalf("expected ErrReftableParse for %s, got %v", tc.name, gotErr)
							}
							if _, snapErr := CaptureReftableStackSnapshot(id.SharedReftablePath(), id.ProtectedSharedRefs()); !errors.Is(snapErr, ErrReftableParse) {
								t.Fatalf("direct CaptureReftableStackSnapshot on corrupted reftable must return ErrReftableParse, got %v", snapErr)
							}
							// Fresh capture on corrupted reftable must ALSO fail closed with ErrIdentityDrifted (never downgrade to HeadNoRepo).
							capID, capErr := CaptureExecutionIdentity(wt, StagePrep, false)
							if !errors.Is(capErr, ErrIdentityDrifted) || capID.HeadState() == HeadNoRepo && capErr == nil {
								t.Fatalf("fresh capture on corrupted reftable must fail closed with ErrIdentityDrifted, got id=%+v err=%v", capID, capErr)
							}
						} else if errors.Is(gotErr, ErrReftableParse) {
							t.Fatalf("policy drift %s must not be classified as ErrReftableParse: %v", tc.name, gotErr)
						}
					}
				})
			}
		})
	}
}

func TestR22ReftableLayoutParserComplexSectionsAndCorruption(t *testing.T) {
	// Generate a rich real-Git reftable containing:
	//  - multi-level ref index ('r' + multi-level 'i')
	//  - multi-block / indexed obj section ('o' + 'i')
	//  - 3-level log index ('g' + multi-level 'i', including multi-root top level)
	//  - annotated peeled tag (vType=2), symref (vType=3), ref deletion (vType=0)
	//  - log-only table with multi-level log index (via `git reflog expire`)
	base := t.TempDir()
	root := filepath.Join(base, "repo")
	oidA, _ := initTestRepo(t, root, "reftable", "sha256")
	tree := runGit(t, root, "rev-parse", "HEAD^{tree}")

	// Create 320 distinct commits so obj section gets an obj index too.
	oids := make([]string, 320)
	for i := range oids {
		oids[i] = runGit(t, root, "commit-tree", tree, "-m", fmt.Sprintf("commit-%d", i))
	}
	var sb strings.Builder
	for i, o := range oids {
		fmt.Fprintf(&sb, "update refs/heads/multi/%04d %s\n", i, o)
	}
	for i := 0; i < 320; i++ {
		fmt.Fprintf(&sb, "update refs/heads/shared/%04d %s\n", i, oidA)
	}
	runBulkUpdateRef(t, root, []string{"-c", "reftable.blockSize=256"}, []string{"-m", strings.Repeat("log payload ", 8)}, sb.String())
	runGit(t, root, "tag", "-a", "-m", "annotated-tag", "v1.0", oids[0])
	runGit(t, root, "symbolic-ref", "refs/heads/sym-main", "refs/heads/main")
	runGit(t, root, "-c", "reftable.blockSize=256", "pack-refs", "--all")

	tablesList := filepath.Join(root, ".git", "reftable", "tables.list")
	packedBytes := readLargestReftable(t, tablesList)
	layout, tbl, err := parseReftableLayoutAndRecords(packedBytes, nil)
	if err != nil {
		t.Fatalf("parseReftableLayoutAndRecords(packed): %v", err)
	}
	if !layout.refs.present || len(layout.refs.indexBlocks) < 2 {
		t.Fatalf("expected multi-level ref index, got blocks=%d", len(layout.refs.indexBlocks))
	}
	if !layout.objs.present || len(layout.objs.indexBlocks) == 0 {
		t.Fatalf("expected indexed obj section, got present=%v idxBlocks=%d", layout.objs.present, len(layout.objs.indexBlocks))
	}
	if !layout.logs.present || len(layout.logs.indexBlocks) < 2 {
		t.Fatalf("expected multi-level log index, got blocks=%d", len(layout.logs.indexBlocks))
	}

	// Verify peeled tag (vType=2) and symref (vType=3) preserved in parsed records.
	var sawPeeled, sawSymref bool
	for _, r := range tbl.refs {
		if r.name == "refs/tags/v1.0" && r.valType == 2 && IsHexOID(r.oid) && r.peeledOID == oids[0] {
			sawPeeled = true
		}
		if r.name == "refs/heads/sym-main" && r.valType == 3 && r.target == "refs/heads/main" {
			sawSymref = true
		}
	}
	if !sawPeeled || !sawSymref {
		t.Fatalf("expected peeled tag (%v) and symref (%v) to be preserved", sawPeeled, sawSymref)
	}

	// Expire reflogs to produce a real Git log-only table with log index and deletion tombstones (vType=0).
	runGit(t, root, "-c", "reftable.blockSize=256", "reflog", "expire", "--expire=now", "--all")
	rawList, err := os.ReadFile(tablesList)
	if err != nil {
		t.Fatal(err)
	}
	var sawLogOnly bool
	for _, name := range strings.Fields(string(rawList)) {
		b, err := os.ReadFile(filepath.Join(filepath.Dir(tablesList), name))
		if err != nil {
			t.Fatal(err)
		}
		l, td, err := parseReftableLayoutAndRecords(b, nil)
		if err != nil {
			t.Fatalf("parseReftableLayoutAndRecords(%s): %v", name, err)
		}
		if !l.refs.present && l.logs.present {
			sawLogOnly = true
			if len(td.logs) == 0 {
				t.Fatalf("expected decoded log records in log-only table %s", name)
			}
		}
	}
	if !sawLogOnly {
		t.Fatal("expected at least one log-only table after git reflog expire")
	}

	// Now run targeted binary corruption mutations WITH recomputed footer CRC so
	// ONLY our structural layout & index-tree validators catch each fault!
	mutate := func(name string, fn func(buf []byte)) {
		t.Run("corrupt/"+name, func(t *testing.T) {
			cp := append([]byte(nil), packedBytes...)
			fn(cp)
			recomputeReftableCRC(t, cp)
			if _, _, err := parseReftableLayoutAndRecords(cp, nil); !errors.Is(err, ErrReftableParse) {
				t.Fatalf("expected ErrReftableParse for %s, got %v", name, err)
			}
		})
	}

	hdrLen := layout.header.hdrLen
	ftrStart := layout.header.payloadEnd

	mutate("corrupt-log-index-block-key", func(cp []byte) {
		ib := layout.logs.indexBlocks[0]
		// Flip a byte inside the first index block's record payload.
		cp[ib.pos+8] ^= 0x01
	})
	mutate("corrupt-ref-index-block-type", func(cp []byte) {
		ib := layout.refs.indexBlocks[0]
		cp[ib.pos] = 'x'
	})
	mutate("corrupt-log-index-offset-to-lower-level", func(cp []byte) {
		// Point footer log_index_offset at the first lower-level 'i' block instead of top-level root.
		binary.BigEndian.PutUint64(cp[ftrStart+hdrLen+32:ftrStart+hdrLen+40], uint64(layout.logs.indexBlocks[0].pos))
	})
	mutate("corrupt-ref-index-offset-to-zero", func(cp []byte) {
		// Claim no ref index while ref 'i' blocks still exist in section.
		binary.BigEndian.PutUint64(cp[ftrStart+hdrLen:ftrStart+hdrLen+8], 0)
	})
	mutate("corrupt-log-index-offset-to-zero", func(cp []byte) {
		// Claim no log index while log 'i' blocks still exist in section.
		binary.BigEndian.PutUint64(cp[ftrStart+hdrLen+32:ftrStart+hdrLen+40], 0)
	})
	mutate("corrupt-g-block-zlib-payload", func(cp []byte) {
		gb := layout.logs.dataBlocks[len(layout.logs.dataBlocks)/2]
		cp[gb.pos+10] ^= 0xff
	})
	mutate("corrupt-g-block-uncompressed-length", func(cp []byte) {
		gb := layout.logs.dataBlocks[0]
		// Increment 24-bit uncompressed length by 1.
		cp[gb.pos+3]++
	})
	mutate("corrupt-non-zero-padding-in-ref-section", func(cp []byte) {
		// Find any block in ref section with padding before next block and set a non-zero byte.
		for _, ib := range layout.refs.indexBlocks {
			if ib.end < layout.refs.end && cp[ib.end] == 0 {
				cp[ib.end] = 0x55
				return
			}
		}
		for _, db := range layout.refs.dataBlocks {
			if db.end < layout.refs.end && cp[db.end] == 0 {
				cp[db.end] = 0x55
				return
			}
		}
		t.Fatal("could not find padded ref block")
	})
	mutate("corrupt-obj-block-type", func(cp []byte) {
		ob := layout.objs.dataBlocks[0]
		cp[ob.pos] = 'z'
	})
	mutate("corrupt-footer-min-gt-max-ui", func(cp []byte) {
		binary.BigEndian.PutUint64(cp[8:16], 999)
		binary.BigEndian.PutUint64(cp[16:24], 1)
		copy(cp[ftrStart:ftrStart+hdrLen], cp[:hdrLen])
	})

	// Also verify bad CRC without recomputing fails closed.
	t.Run("corrupt/bad-crc-unrecomputed", func(t *testing.T) {
		cp := append([]byte(nil), packedBytes...)
		cp[len(cp)-1] ^= 0x80
		if _, _, err := parseReftableLayoutAndRecords(cp, nil); !errors.Is(err, ErrReftableParse) {
			t.Fatalf("expected ErrReftableParse for bad CRC, got %v", err)
		}
	})

	// Also verify update_index regression fails closed in VerifySharedReftableTransition.
	t.Run("update-index-regression-fails-closed", func(t *testing.T) {
		snap, err := CaptureReftableStackSnapshot(tablesList, []string{"HEAD", "refs/heads/main"})
		if err != nil {
			t.Fatalf("CaptureReftableStackSnapshot: %v", err)
		}
		// Artificially inflate baseline MaxUpdateIndex and force a new table append so regression check triggers.
		regressed := snap.clone()
		regressed.MaxUpdateIndex += 1000
		runGit(t, root, "branch", "after-regression-check", oidA)
		_, err = VerifySharedReftableTransition(regressed, []string{"HEAD", "refs/heads/main"})
		if !errors.Is(err, ErrIdentityDrifted) || errors.Is(err, ErrReftableParse) {
			t.Fatalf("expected policy ErrIdentityDrifted (not ErrReftableParse) on update_index regression, got %v", err)
		}
	})

	// Also verify physical directory replacement is distinct from ErrReftableParse.
	t.Run("physical-dir-replacement-distinct-from-parse-error", func(t *testing.T) {
		pBase := t.TempDir()
		pRepo := filepath.Join(pBase, "repo")
		initTestRepo(t, pRepo, "reftable", "sha1")
		id, err := CaptureExecutionIdentity(pRepo, StageExecution, true)
		if err != nil {
			t.Fatalf("CaptureExecutionIdentity: %v", err)
		}
		verify := id.NewSharedReftableVerifier()
		if verify == nil {
			t.Fatal("expected non-nil verifier")
		}
		aside := filepath.Join(pBase, "repo-aside")
		if err := os.Rename(pRepo, aside); err != nil {
			t.Fatal(err)
		}
		initTestRepo(t, pRepo, "reftable", "sha1")
		err = verify()
		if !errors.Is(err, ErrIdentityDrifted) || errors.Is(err, ErrReftableParse) {
			t.Fatalf("physical dir replacement must return ErrIdentityDrifted without ErrReftableParse, got %v", err)
		}
	})
}
