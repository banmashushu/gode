"""Offline release checks. Never dispatch a workflow or publish a release."""

import datetime
import io
import json
import os
from pathlib import Path
import subprocess
import tempfile
import textwrap
import unittest
import urllib.error
from unittest import mock

if __package__:
    from . import release_macos
else:
    import release_macos


ROOT = Path(__file__).resolve().parents[1]


class WorkerTests(unittest.TestCase):
    """The clock advances between polls, with no real sleeps or API calls."""

    def setUp(self):
        self.now = 0
        self.dispatches = []
        self.cancelled = []
        self.workers = {}
        self.cancel_error = None

    def api(self, method, path, body=None):
        if path == "workflows/release-macos.yml/dispatches" and method == "POST":
            inputs = body["inputs"]
            self.assertEqual((body["ref"], inputs["tag"], inputs["commit"]),
                             ("main", "v1.0.0", "a" * 40))
            self.dispatches.append((self.now, inputs["macos_runner"]))
            return {"workflow_run_id": 100 + len(self.dispatches)}
        run = int(path.split("/")[1])
        if method == "POST":
            self.assertEqual(path, f"runs/{run}/cancel")
            if self.cancel_error:
                raise self.cancel_error
            self.cancelled.append(run)
            return {}
        state, job = self.workers[run]()
        if path == f"runs/{run}":
            return {"id": run, "run_attempt": 1, "status": "completed" if state else "in_progress",
                    "conclusion": state, "path": ".github/workflows/release-macos.yml"}
        self.assertEqual(path, f"runs/{run}/attempts/1/jobs")
        return {"jobs": [] if job is None else [job]}

    def sleep(self, seconds):
        self.now += seconds
        if self.now > 1800:
            self.fail("controller did not terminate")

    def build(self, runner="macos-15"):
        return release_macos.build(runner, "main", "v1.0.0", "a" * 40,
                                   api=self.api, clock=lambda: self.now, sleep=self.sleep)

    @staticmethod
    def queued(created=0):
        stamp = datetime.datetime.fromtimestamp(created, datetime.timezone.utc).isoformat()
        # GitHub populates started_at even before a runner exists.
        return dict(id=17, created_at=stamp, started_at=stamp, status="queued",
                    runner_id=None, runner_name=None, steps=[], conclusion=None)

    def unassigned(self):
        return dict(self.queued(), status="completed", runner_id=0, conclusion="cancelled")

    def test_queue_deadline_uses_job_creation_not_watch_start(self):
        self.workers[101] = lambda: (None, self.queued(13) if self.now >= 13 else None)
        # Delayed allocation in the backup pool must not cause a third dispatch.
        self.workers[102] = lambda: ("success" if self.now >= 480 else None, self.queued(193))
        self.assertEqual(self.build(), 102)
        self.assertEqual(self.dispatches, [(0, "macos-15"), (193, "macos-26")])
        self.assertEqual(self.cancelled, [101])

    def test_primary_starts_at_deadline_and_builds_for_many_minutes(self):
        self.workers[101] = lambda: ("success" if self.now >= 720 else None,
                                    dict(self.queued(), runner_id=45) if self.now >= 180 else self.queued())
        self.assertEqual(self.build(), 101)
        self.assertEqual(self.dispatches, [(0, "macos-15")])
        self.assertFalse(self.cancelled)

    def test_final_check_spots_a_late_assignment(self):
        checks = []

        def at_boundary():
            # A stale poll right after allocation must not cancel an active job.
            if self.now > 210:
                return "success", None
            return None, self.queued()

        request = self.api

        def acquire_on_recheck(method, path, body=None):
            data = request(method, path, body)
            if self.now == 180 and path.endswith("/jobs"):
                checks.append(self.now)
                if len(checks) == 2:
                    data["jobs"][0]["runner_name"] = "GitHub Actions 42"
            return data

        self.api = acquire_on_recheck
        self.workers[101] = at_boundary
        self.assertEqual(self.build(), 101)
        self.assertFalse(self.cancelled)

    def test_completed_during_cancel_does_not_dispatch_twice(self):
        self.workers[101] = lambda: ("success" if self.now > 180 else None, self.queued())
        self.cancel_error = urllib.error.HTTPError("url", 409, "Conflict", None, None)
        self.assertEqual(self.build(), 101)
        self.assertEqual(len(self.dispatches), 1)

    def test_intel_takes_over_when_both_arm_pools_stay_queued(self):
        self.workers[101] = lambda: (None, self.queued(0))
        self.workers[102] = lambda: (None, self.queued(180))
        # The last pool has nothing to switch to, so it keeps waiting.
        self.workers[103] = lambda: ("success" if self.now >= 1100 else None, self.queued(540))
        self.assertEqual(self.build(), 103)
        self.assertEqual(self.dispatches,
                         [(0, "macos-15"), (180, "macos-26"), (540, "macos-15-intel")])
        self.assertEqual(self.cancelled, [101, 102])

    def test_backup_assigned_after_five_minutes_is_not_cancelled(self):
        # v0.9.1: macos-26 got a machine 303 seconds after it was queued.
        self.workers[101] = lambda: (None, self.queued(0))
        self.workers[102] = lambda: (
            "success" if self.now >= 1000 else None,
            dict(self.queued(180), runner_id=45) if self.now >= 483 else self.queued(180))
        self.assertEqual(self.build(), 102)
        self.assertEqual(self.cancelled, [101])

    def test_unassigned_failure_moves_on_even_if_job_was_cancelled(self):
        # v0.7.18 attempt 1: the *run* failed but the unassigned *job*
        # was cancelled. This also preserves the manual runner choices.
        for order in (("macos-15", "macos-26", "macos-15-intel"),
                      ("macos-26", "macos-15", "macos-15-intel"),
                      ("macos-15-intel", "macos-15", "macos-26")):
            with self.subTest(runner=order[0]):
                self.dispatches.clear()
                self.workers[101] = self.workers[102] = lambda: ("failure", self.unassigned())
                self.workers[103] = lambda: ("success", None)
                self.assertEqual(self.build(order[0]), 103)
                self.assertEqual(self.dispatches, [(0, runner) for runner in order])
                self.assertFalse(self.cancelled)

    def test_real_failures_user_cancellation_and_unknown_state_never_fall_back(self):
        for result, job in [
            ("failure", dict(self.queued(), runner_id=9, conclusion="failure")),
            ("failure", dict(self.queued(), steps=[{"name": "Vet"}], conclusion="failure")),
            ("cancelled", dict(self.queued(), conclusion="cancelled")),
            ("failure", None),
        ]:
            with self.subTest(result=result, job=job):
                self.dispatches.clear()
                self.workers[101] = lambda: (result, job)
                with self.assertRaises(RuntimeError):
                    self.build()
                self.assertEqual(len(self.dispatches), 1)
                self.assertFalse(self.cancelled)

    def test_no_pool_available_does_not_select_a_late_primary_or_retry(self):
        self.workers[101] = lambda: ("success" if self.now > 180 else None, self.queued())
        self.workers[102] = self.workers[103] = lambda: ("failure", self.unassigned())
        with self.assertRaises(RuntimeError):
            self.build()
        self.assertEqual(self.dispatches,
                         [(0, "macos-15"), (180, "macos-26"), (180, "macos-15-intel")])

    def test_real_backup_failure_never_reaches_the_next_pool(self):
        self.workers[101] = lambda: (None, self.queued())
        self.workers[102] = lambda: ("failure", dict(self.queued(180), runner_id=9, conclusion="failure"))
        with self.assertRaises(RuntimeError):
            self.build()
        self.assertEqual(self.dispatches, [(0, "macos-15"), (180, "macos-26")])

    def test_explicit_runner_choice_keeps_waiting_after_three_minutes(self):
        self.workers[101] = lambda: ("success" if self.now >= 240 else None, self.queued())
        self.assertEqual(self.build("macos-26"), 101)
        self.assertFalse(self.cancelled)

    def test_cancelled_parent_stops_only_its_active_worker(self):
        self.workers[101] = lambda: (None, self.queued())
        with self.assertRaises(KeyboardInterrupt):
            release_macos.build("macos-15", "main", "v1.0.0", "a" * 40,
                                api=self.api, clock=lambda: 1, sleep=mock.Mock(side_effect=KeyboardInterrupt))
        self.assertEqual(self.cancelled, [101])
        self.assertEqual(len(self.dispatches), 1)

    def test_incomplete_queued_metadata_and_queued_steps_do_not_pin_the_primary(self):
        job = self.queued()
        del job["runner_id"], job["runner_name"]
        job["steps"] = [{"name": "Checkout", "status": "queued", "started_at": None}]
        self.workers[101] = lambda: (None, job)
        self.workers[102] = lambda: ("success", None)
        self.assertEqual(self.build(), 102)
        self.assertEqual(self.cancelled, [101])

    def test_lost_dispatch_reply_is_never_retried(self):
        with mock.patch.dict(os.environ, {"GITHUB_REPOSITORY": "owner/repo",
                                         "GITHUB_API_URL": "https://example.invalid", "GH_TOKEN": "test"}):
            with mock.patch("urllib.request.urlopen", side_effect=TimeoutError) as send:
                with self.assertRaises(TimeoutError):
                    release_macos.build("macos-15", "main", "v1.0.0", "a" * 40)
                self.assertEqual(send.call_count, 1)

    def test_transient_read_failure_does_not_cause_a_second_dispatch(self):
        replies = [
            io.BytesIO(b'{"workflow_run_id": 314}'),
            urllib.error.HTTPError("url", 503, "Unavailable", None, None),
            io.BytesIO(b'{"id":314,"run_attempt":1,"path":".github/workflows/release-macos.yml",'
                       b'"status":"completed","conclusion":"success"}'),
        ]
        env = {"GITHUB_REPOSITORY": "owner/repo", "GITHUB_API_URL": "https://example.invalid",
               "GH_TOKEN": "test"}
        with mock.patch.dict(os.environ, env), mock.patch("time.sleep"), \
                mock.patch("urllib.request.urlopen", side_effect=replies) as send:
            self.assertEqual(release_macos.build("macos-15", "main", "v1.0.0", "a" * 40), 314)
        self.assertEqual([call.args[0].method for call in send.call_args_list], ["POST", "GET", "GET"])

    def test_ambiguous_worker_identity_stops_before_cancelling_or_publishing(self):
        for result in ({}, {"workflow_run_id": "other"}, {"workflow_run_id": 99}):
            with self.subTest(result=result), mock.patch.dict(os.environ, {"GITHUB_RUN_ID": "99"}):
                with self.assertRaises(RuntimeError):
                    release_macos.build("macos-15", "main", "v1.0.0", "a" * 40,
                                        api=lambda *args: result)

    def test_dispatch_and_output_select_only_the_successful_worker(self):
        calls = []

        def send(req, timeout):
            calls.append((req.method, req.full_url, req.data))
            if req.method == "POST":
                self.assertEqual(req.get_header("X-github-api-version"), "2026-03-10")
                return io.BytesIO(b'{"workflow_run_id": 314}')
            return io.BytesIO(b'{"id":314,"run_attempt":1,"path":".github/workflows/release-macos.yml",'
                              b'"status":"completed","conclusion":"success"}')

        with tempfile.TemporaryDirectory() as tmp:
            out = Path(tmp, "output")
            env = {"GITHUB_API_URL": "https://example.invalid", "GITHUB_REPOSITORY": "owner/repo",
                   "GITHUB_REF_NAME": "v1.0.0", "GH_TOKEN": "test", "GITHUB_OUTPUT": str(out),
                   "MACOS_RUNNER": "macos-15", "RELEASE_TAG": "v1.0.0", "RELEASE_COMMIT": "a" * 40}
            with mock.patch.dict(os.environ, env), mock.patch("urllib.request.urlopen", side_effect=send), \
                    mock.patch("signal.signal"):
                release_macos.main()
            self.assertEqual(out.read_text(), "run_id=314\n")
            self.assertEqual(calls[0][1], "https://example.invalid/repos/owner/repo/actions/workflows/release-macos.yml/dispatches")
            self.assertEqual(json.loads(calls[0][2])["ref"], "v1.0.0")
            self.assertEqual(calls[1][1], "https://example.invalid/repos/owner/repo/actions/runs/314")


class PublicationTests(unittest.TestCase):
    def publish(self, existing):
        # Exercise the actual publishing shell with a local gh stand-in. These
        # are the side effects of simultaneous runs entering the tag lock in turn.
        workflow = (ROOT / ".github/workflows/release.yml").read_text()
        step = workflow.split("- name: Publish GitHub Release\n", 1)[1]
        body = textwrap.dedent(step.split("run: |\n", 1)[1])
        with tempfile.TemporaryDirectory() as tmp:
            artifacts = Path(tmp, "artifacts")
            artifacts.mkdir()
            for name in ("gode-1.0.0-darwin-arm64.zip", "SHA256SUMS.txt"):
                (artifacts / name).write_text("test")
            env = dict(os.environ, RELEASE_TAG="v1.0.0", EXISTING=json.dumps(existing), TMPDIR=tmp)
            prefix = """
gh() {
    case "$1 $2" in
        "release view")
            if [[ "$EXISTING" == null ]]; then echo 'release not found' >&2; return 1; fi
            echo "$EXISTING" ;;
        "release upload"|"release edit"|"release create")
            echo "$2" >> writes ;;
        *) return 2 ;;
    esac
}
"""
            result = subprocess.run(["bash", "-c", prefix + body], cwd=tmp, env=env,
                                    text=True, capture_output=True, check=False)
            writes = Path(tmp, "writes")
            return result, writes.read_text().splitlines() if writes.exists() else []

    def test_first_publish_creates_one_release(self):
        result, writes = self.publish(None)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(writes, ["create"])

    def test_repeated_publish_does_not_replace_completed_release(self):
        existing = {"isDraft": False, "assets": [
            {"name": "gode-1.0.0-darwin-arm64.zip", "state": "uploaded", "size": 4},
            {"name": "SHA256SUMS.txt", "state": "uploaded", "size": 4},
        ]}
        result, writes = self.publish(existing)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(writes, [])

    def test_an_existing_draft_is_finished_once(self):
        draft = {"isDraft": True, "assets": [
            {"name": "gode-1.0.0-darwin-arm64.zip", "state": "uploaded", "size": 4},
            {"name": "SHA256SUMS.txt", "state": "uploaded", "size": 4},
        ]}
        result, writes = self.publish(draft)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(writes, ["upload", "edit"])

    def test_unsuccessful_upload_never_publishes_the_draft(self):
        draft = {"isDraft": True, "assets": [
            {"name": "gode-1.0.0-darwin-arm64.zip", "state": "starter", "size": 0},
            {"name": "SHA256SUMS.txt", "state": "uploaded", "size": 4},
        ]}
        result, writes = self.publish(draft)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(writes, ["upload"])


if __name__ == "__main__":
    unittest.main()
