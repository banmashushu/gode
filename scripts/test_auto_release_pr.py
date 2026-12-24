"""Offline checks of how auto-release-pr.yml finds the pull request it releases."""

import json
import os
from pathlib import Path
import subprocess
import tempfile
import textwrap
import unittest


ROOT = Path(__file__).resolve().parents[1]
SHA = "a" * 40
# Longer than any system lets one program's arguments and environment be:
# Linux allows 128 KiB for each string, macOS 1 MiB in total.
LONG = "x" * (2 << 20)

# Stands in for gh, with jq for --jq. Like gh, it prints the error's body to
# stdout when a request fails, and does not filter it.
GH = """
gh() {
    local file
    [[ "$1" == api ]] || return 2
    case "$2" in
        repos/owner/repo/pulls\\?*) file=closed.json ;;
        repos/owner/repo/commits/$PUSH_SHA/pulls) file=commit.json ;;
        repos/owner/repo/pulls/*) file="pull-${2##*/}.json" ;;
        *) return 2 ;;
    esac
    if [[ ! -e "$file" ]]; then
        echo '{"message":"Server Error"}'; echo 'gh: Server Error (HTTP 502)' >&2; return 1
    fi
    if [[ "${3:-}" == --jq ]]; then jq -r "$4" "$file"; else cat "$file"; fi
}
sleep() { :; }
"""


def pull(number, **fields):
    return {"number": number, "title": f"feat: change {number}", "body": "One line\nand another",
            "user": {"login": "author"}, "merged": True, "merged_at": "2026-01-02T00:00:00Z",
            "merged_by": {"login": "owner"}, "base": {"ref": "main"}, "labels": [],
            "merge_commit_sha": SHA, **fields}


class ResolvePullRequestTests(unittest.TestCase):
    def resolve(self, *, closed=None, commit=None, pulls=(), message="feat: change"):
        """Runs the step's own shell; a response left out is a failed request."""
        workflow = (ROOT / ".github/workflows/auto-release-pr.yml").read_text()
        step = workflow.split("- name: Resolve merged PR for pushed commit\n", 1)[1]
        body = textwrap.dedent(step.split("run: |\n", 1)[1].split("\n      - name:", 1)[0])
        files = {"closed.json": closed, "commit.json": commit,
                 **{f"pull-{p['number']}.json": p for p in pulls}}
        with tempfile.TemporaryDirectory() as tmp:
            for name, content in files.items():
                if content is not None:
                    Path(tmp, name).write_text(json.dumps(content))
            output = Path(tmp, "output")
            env = dict(os.environ, GH_REPO="owner/repo", REPO_OWNER="owner", PUSH_SHA=SHA,
                       HEAD_COMMIT_MSG=message, GITHUB_OUTPUT=str(output), TMPDIR=tmp)
            result = subprocess.run(["bash", "-c", GH + body], cwd=tmp, env=env,
                                    text=True, capture_output=True, check=False)
            return result, output.read_text() if output.exists() else ""

    def assertReleases(self, number, resolved):
        result, output = resolved
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("should_release=true\n", output)
        self.assertIn(f"number={number}\n", output)

    def assertSkips(self, resolved):
        result, output = resolved
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(output, "should_release=false\n")

    def test_finds_the_pull_request_of_the_push(self):
        other = pull(7, merge_commit_sha="b" * 40)
        resolved = self.resolve(closed=[other, pull(8)], pulls=[pull(8)])
        self.assertReleases(8, resolved)
        self.assertIn("One line\nand another\n", resolved[1])

    def test_a_long_list_of_pull_requests(self):
        closed = [pull(7, merge_commit_sha="b" * 40, body=LONG), pull(8)]
        self.assertReleases(8, self.resolve(closed=closed, pulls=[pull(8)]))

    def test_long_details_of_the_pull_request(self):
        self.assertReleases(8, self.resolve(closed=[pull(8)], pulls=[pull(8, head=LONG)]))

    def test_looks_the_commit_up_when_the_list_lacks_it(self):
        commit = [pull(5, merged_at="2026-01-01T00:00:00Z"), pull(8, body=LONG),
                  pull(9, base={"ref": "other"}, merged_at="2026-01-03T00:00:00Z")]
        self.assertReleases(8, self.resolve(closed=[], commit=commit, pulls=[pull(8)]))

    def test_reads_the_commit_message_when_the_lookup_fails_or_is_empty(self):
        for commit in (None, []):
            with self.subTest(commit=commit):
                self.assertReleases(8, self.resolve(
                    closed=[], commit=commit, pulls=[pull(8)],
                    message="Merge pull request #8 from author/branch\n\nfeat: change"))

    def test_a_failed_lookup_is_not_taken_for_a_push_without_a_pull_request(self):
        result, output = self.resolve(closed=[], pulls=[pull(8)])
        self.assertEqual(result.returncode, 1)
        self.assertIn("cannot tell whether", result.stderr)
        self.assertEqual(output, "")

    def test_a_push_without_a_pull_request_is_skipped(self):
        self.assertSkips(self.resolve(closed=[pull(7, merge_commit_sha="b" * 40)], commit=[]))

    def test_an_unmerged_pull_request_is_skipped(self):
        closed = [pull(8, merged_at=None, merged=False)]
        self.assertSkips(self.resolve(closed=closed, commit=closed))

    def test_a_pull_request_that_asks_for_no_release_is_skipped(self):
        for fields in ({"labels": [{"name": "skip-release"}]}, {"merged_by": {"login": "other"}}):
            with self.subTest(fields=fields):
                self.assertSkips(self.resolve(closed=[pull(8)], pulls=[pull(8, **fields)]))

    def test_a_failed_list_request_stops_the_job(self):
        result, output = self.resolve(pulls=[pull(8)])
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(output, "")


if __name__ == "__main__":
    unittest.main()
