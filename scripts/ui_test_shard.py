"""Run one shard of the internal/ui tests, e.g. `ui_test_shard.py 2/4`.

Every top-level test belongs to exactly one shard. The names come from
`go test -list`, so new tests are picked up on their own. The slow ones are
spread using the seconds in ui-test-weights.json. That file only affects
balance: a missing or stale entry never drops a test.
"""

import argparse
import json
import pathlib
import re
import shlex
import subprocess
import sys

PACKAGE = "./internal/ui"
DEFAULT_WEIGHT = 0.5
WEIGHTS = pathlib.Path(__file__).with_name("ui-test-weights.json")
NAME = re.compile(r"(Test|Example|Fuzz)\w*")
# Windows refuses command lines over 32767 characters.
MAX_PATTERN = 30000


def parse_shard(text):
    match = re.fullmatch(r"([1-9]\d*)/([1-9]\d*)", text)
    if not match or int(match[1]) > int(match[2]):
        raise argparse.ArgumentTypeError(f"want INDEX/TOTAL such as 1/4, got {text!r}")
    return int(match[1]), int(match[2])


def partition(names, weights, total):
    """Give the heaviest remaining test to the lightest shard."""
    shards = [[] for _ in range(total)]
    loads = [0.0] * total
    for name in sorted(set(names), key=lambda n: (-weights.get(n, DEFAULT_WEIGHT), n)):
        lightest = loads.index(min(loads))
        shards[lightest].append(name)
        loads[lightest] += weights.get(name, DEFAULT_WEIGHT)
    return shards


def pattern(names):
    return "^(" + "|".join(sorted(names)) + ")$"


def list_tests(go):
    out = subprocess.run([*go, "test", "-list", ".", PACKAGE], check=True,
                         stdout=subprocess.PIPE, text=True).stdout
    return [line for line in out.splitlines() if NAME.fullmatch(line)]


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("shard", type=parse_shard, metavar="INDEX/TOTAL")
    parser.add_argument("--go", default="go", help="command that runs go (default: go)")
    args = parser.parse_args()
    index, total = args.shard
    go = shlex.split(args.go)

    names = list_tests(go)
    selected = partition(names, json.loads(WEIGHTS.read_text(encoding="utf-8")), total)[index - 1]
    if not selected:
        sys.exit(f"shard {index}/{total} is empty: go test -list found {len(names)} tests")
    run = pattern(selected)
    if len(run) > MAX_PATTERN:
        sys.exit(f"shard {index}/{total} selects too many tests for one command line; use more shards")
    print(f"shard {index}/{total}: {len(selected)} of {len(names)} tests", flush=True)
    sys.exit(subprocess.run([*go, "test", "-count=1", "-timeout=15m", "-run", run, PACKAGE]).returncode)


if __name__ == "__main__":
    main()
