#!/usr/bin/env python3
"""Fixture tests for merge-when-green.sh.

The script decides whether a pull request opened by the release automation
merges, and nothing reviews those pull requests by hand. A defect either
merges a change CI never passed or leaves the branches diverged, so each case
below drives it through a sequence of CI states with a stub gh on PATH.

Run: python3 hack/merge_when_green_test.py
"""
import json
import os
import subprocess
import sys
import tempfile
from pathlib import Path

SCRIPT = Path(__file__).with_name("merge-when-green.sh")
SHA = "0123456789abcdef0123456789abcdef01234567"

# Stands in for gh. Each poll reads workflow runs, then check runs; the
# check-runs call advances to the next state, and the last state repeats.
STUB = """#!/usr/bin/env python3
import json, os, sys
d = os.environ["STUB_DIR"]
states = json.load(open(os.path.join(d, "states.json")))
counter = os.path.join(d, "polls")
polls = int(open(counter).read()) if os.path.exists(counter) else 0
state = states[min(polls, len(states) - 1)]
args = sys.argv[1:]
if args[:2] == ["pr", "view"]:
    print(os.environ["STUB_SHA"])
elif args[:2] == ["pr", "merge"]:
    with open(os.path.join(d, "merged"), "w") as f:
        json.dump({"args": args[2:], "after_polls": polls}, f)
elif args[0] == "api" and "/actions/runs" in args[1]:
    for line in state["runs"]:
        print(line)
elif args[0] == "api" and "/check-runs" in args[1]:
    for line in state["checks"]:
        print(line)
    open(counter, "w").write(str(polls + 1))
else:
    sys.exit("unexpected gh call: " + " ".join(args))
"""

GREEN = {
    "runs": ["completed success run ci", "completed success run codeql"],
    "checks": ["completed success check test", "completed success check Analyze (Go)"],
}

CASES = {
    "merges the tested commit once CI has passed": {
        "states": [
            {"runs": [], "checks": []},
            {"runs": ["in_progress - run ci"], "checks": ["queued - check test"]},
            GREEN,
            GREEN,
        ],
        "merged": True,
        "after_polls": 4,
    },
    "skipped and neutral checks count as passing": {
        "states": [
            {
                "runs": ["completed success run ci"],
                "checks": ["completed skipped check e2e", "completed neutral check lint"],
            },
        ],
        "merged": True,
        "after_polls": 2,
    },
    # A workflow can create checks after its first ones complete, as a
    # matrix built from an earlier job's output does.
    "a check that appears after the others is waited for": {
        "states": [
            GREEN,
            {
                "runs": GREEN["runs"],
                "checks": GREEN["checks"] + ["queued - check FuzzServeHTTP"],
            },
            {
                "runs": GREEN["runs"],
                "checks": GREEN["checks"] + ["completed success check FuzzServeHTTP"],
            },
        ],
        "merged": True,
        "after_polls": 4,
    },
    "a failed check stops the merge": {
        "states": [
            {
                "runs": ["completed failure run ci"],
                "checks": ["completed success check test", "completed failure check lint"],
            },
        ],
        "merged": False,
    },
    "a run waiting for approval is not a pass": {
        "states": [{"runs": ["completed action_required run ci"], "checks": []}],
        "merged": False,
    },
    "CI that never starts times out": {
        "states": [{"runs": [], "checks": []}],
        "timeout": "0",
        "merged": False,
    },
    # A check can come from something other than a workflow; passing ones
    # with no workflow run behind them mean CI never ran.
    "passing checks without a workflow run are not CI": {
        "states": [{"runs": [], "checks": ["completed success check external"]}],
        "timeout": "1",
        "merged": False,
    },
}


def run(case):
    with tempfile.TemporaryDirectory() as tmp:
        d = Path(tmp)
        (d / "states.json").write_text(json.dumps(case["states"]))
        gh = d / "gh"
        gh.write_text(STUB)
        gh.chmod(0o755)

        env = dict(
            os.environ,
            PATH=f"{d}{os.pathsep}{os.environ['PATH']}",
            STUB_DIR=str(d),
            STUB_SHA=SHA,
            GITHUB_REPOSITORY="owner/repo",
            CI_TIMEOUT=case.get("timeout", "60"),
            POLL_INTERVAL="0",
        )
        result = subprocess.run(
            ["bash", str(SCRIPT), "back-merge/test"],
            env=env,
            capture_output=True,
            text=True,
        )
        merged = d / "merged"
        return result, json.loads(merged.read_text()) if merged.exists() else None


def check(case):
    result, merge = run(case)
    failures = []

    if case["merged"]:
        if result.returncode != 0:
            failures.append(f"exited {result.returncode}: {result.stderr.strip()}")
        if merge is None:
            failures.append("did not merge")
        else:
            if merge["args"][-2:] != ["--match-head-commit", SHA]:
                failures.append(f"merged without pinning the tested commit: {merge['args']}")
            if merge["after_polls"] != case["after_polls"]:
                failures.append(f"merged after {merge['after_polls']} polls, want {case['after_polls']}")
    else:
        if result.returncode == 0:
            failures.append("exited 0")
        if merge is not None:
            failures.append(f"merged: {merge['args']}")

    return failures


def main():
    failed = 0
    for name, case in CASES.items():
        failures = check(case)
        print(f"{'FAIL' if failures else 'ok  '}  {name}")
        for failure in failures:
            print(f"        {failure}")
        failed += bool(failures)
    sys.exit(1 if failed else 0)


if __name__ == "__main__":
    main()
