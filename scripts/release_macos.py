"""Run one macOS build for a release and return its GitHub Actions run ID."""

import datetime
import json
import os
import signal
import sys
import time
import urllib.error
import urllib.request

WORKFLOW = "release-macos.yml"
# Intel machines are a separate pool and cross-compile the same arm64 app.
BACKUPS = {
    "macos-15": ("macos-26", "macos-15-intel"),
    "macos-26": ("macos-15", "macos-15-intel"),
    "macos-15-intel": ("macos-15", "macos-26"),
}
POLL_SECONDS = 15
QUEUE_SECONDS = 180
# A congested pool often assigns a machine about 300 seconds after queueing.
BACKUP_QUEUE_SECONDS = 360


def github(method, path, body=None):
    """Only retry reads. A dispatch with a lost response may already have run."""
    url = f"{os.environ['GITHUB_API_URL']}/repos/{os.environ['GITHUB_REPOSITORY']}/actions/{path}"
    req = urllib.request.Request(url, method=method, headers={
        "Authorization": "Bearer " + os.environ["GH_TOKEN"],
        "Accept": "application/vnd.github+json",
        "Content-Type": "application/json",
        # This version returns the dispatched workflow_run_id in a 200 response.
        "X-GitHub-Api-Version": "2026-03-10",
    }, data=json.dumps(body).encode() if body is not None else None)
    for attempt in range(4):
        try:
            with urllib.request.urlopen(req, timeout=15) as response:
                return json.loads(response.read() or b"{}")
        except (urllib.error.URLError, TimeoutError) as exc:
            if method != "GET" or attempt == 3:
                raise
            if isinstance(exc, urllib.error.HTTPError) and exc.code not in (404, 429, 500, 502, 503, 504):
                raise
            time.sleep(2 ** attempt)


def worker_job(api, path):
    # Each dispatch owns a new run containing exactly one macOS job.
    jobs = api("GET", f"{path}/attempts/1/jobs")["jobs"]
    if len(jobs) > 1:
        raise RuntimeError(f"ambiguous macOS jobs for {path}")
    return jobs[0] if jobs else None


def acquired(job):
    # The job's started_at can equal created_at even with no machine.
    if job.get("runner_id") or job.get("runner_name") or job["status"] == "in_progress":
        return True
    return any(step.get("started_at") or step.get("status") != "queued"
               for step in job.get("steps") or [])


def queued(job):
    return job and job["status"] == "queued" and not acquired(job)


def cancel_worker(api, path):
    try:
        api("POST", f"{path}/cancel")
    except urllib.error.HTTPError as exc:
        if exc.code != 409:
            raise
        # Already finishing. Observe its result instead of dispatching twice.
        return False
    return True


def queue_limit(runner, position, last):
    """Seconds to queue before switching pools, or None to wait for GitHub."""
    if last:
        return None
    if position > 0:
        return BACKUP_QUEUE_SECONDS
    # Any other first choice was picked by hand, so do not give up on it early.
    return QUEUE_SECONDS if runner == "macos-15" else None


def wait_for_build(api, run_id, runner, limit, last, clock, sleep):
    """Return False only for a confirmed allocation failure or a queue switch."""
    path = f"runs/{run_id}"
    assigned = False
    while True:
        run = api("GET", path)
        if (run["id"] != run_id or run["path"] != f".github/workflows/{WORKFLOW}"
                or run["run_attempt"] != 1):
            raise RuntimeError(f"unexpected workflow or attempt for {path}")
        if run["status"] == "completed":
            result = run["conclusion"]
            if result == "success":
                return True
            # A user cancelling the worker cancels the run. A missed allocation
            # can instead fail the run with a cancelled job and zero steps.
            if not last and not assigned and result == "failure":
                job = worker_job(api, path)
                if (job and job["status"] == "completed" and not acquired(job)
                        and job["conclusion"] in ("cancelled", "failure")):
                    print(f"release: {runner} failed before acquiring a runner", flush=True)
                    return False
            raise RuntimeError(f"macOS worker {run_id}: {result}")

        delay = POLL_SECONDS
        if not last and not assigned:
            job = worker_job(api, path)
            if limit is not None and queued(job):
                created = datetime.datetime.fromisoformat(job["created_at"].replace("Z", "+00:00"))
                remaining = created.timestamp() + limit - clock()
                if remaining > 0:
                    delay = min(delay, remaining)
                else:
                    # Recheck the same job at the boundary. Remember any
                    # assignment, even if a later poll returns stale data.
                    job_id = job["id"]
                    job = worker_job(api, path)
                    if queued(job) and job["id"] == job_id and cancel_worker(api, path):
                        print(f"release: {runner} still queued after {limit}s, switching", flush=True)
                        return False
            if job and acquired(job):
                assigned = True
                print(f"release: {runner} acquired, waiting for build", flush=True)
        sleep(delay)


def build(primary, ref, tag, commit, *, api=github, clock=time.time, sleep=time.sleep):
    """Only a successful worker can supply the artifact to the parent."""
    runners = (primary, *BACKUPS[primary])
    for position, runner in enumerate(runners):
        last = position == len(runners) - 1
        data = api("POST", f"workflows/{WORKFLOW}/dispatches", {
            "ref": ref, "inputs": {"macos_runner": runner, "tag": tag, "commit": commit},
        })
        run_id = data.get("workflow_run_id")
        if type(run_id) is not int or run_id <= 0 or str(run_id) == os.getenv("GITHUB_RUN_ID"):
            raise RuntimeError("missing or invalid macOS worker run ID")
        print(f"release: {tag} on {runner}, worker {data.get('html_url') or run_id}", flush=True)
        try:
            limit = queue_limit(runner, position, last)
            if wait_for_build(api, run_id, runner, limit, last, clock, sleep):
                return run_id
        except KeyboardInterrupt:
            cancel_worker(api, f"runs/{run_id}")
            raise
    raise RuntimeError("no successful macOS worker")


def main():
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    run_id = build(os.environ["MACOS_RUNNER"], os.environ["GITHUB_REF_NAME"],
                   os.environ["RELEASE_TAG"], os.environ["RELEASE_COMMIT"])
    with open(os.environ["GITHUB_OUTPUT"], "a", encoding="utf-8") as output:
        print(f"run_id={run_id}", file=output)


if __name__ == "__main__":
    try:
        main()
    except (RuntimeError, OSError, ValueError) as err:
        sys.exit(f"release: macOS scheduling failed: {err}")
