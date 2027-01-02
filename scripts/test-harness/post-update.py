#!/usr/bin/env python3
"""Run the isolated acceptance inventory or verify live post-update receipts."""

import argparse
import json
import os
from pathlib import Path
import re
import subprocess
import time
import uuid

ROOT = Path(__file__).resolve().parents[2]
INVENTORY = Path(__file__).resolve().with_suffix("")
# Keep this list independent of discovery. Removing a manifest must not shrink the gate.
REQUIRED = (
    "chat", "mcp", "skills", "routines", "artifacts", "vault", "roles",
    "automation", "approvals", "upgrade", "issues", "inbox", "chat-continuity",
)
CODES = {"PASS": 0, "FAIL": 1, "BLOCKED": 2, "SKIP": 3}
MODULE = "github.com/crewship-ai/crewship"


def aggregate(statuses):
    for status in ("FAIL", "BLOCKED", "SKIP"):
        if status in statuses:
            return status
    return "PASS" if statuses else "BLOCKED"


def groups(path):
    data = json.loads(path.read_text(encoding="utf-8"))
    if not re.fullmatch("[a-z][a-z0-9_-]*", path.stem) or not isinstance(data, dict) or data.get("id") != path.stem:
        raise ValueError("wrong scenario")
    tests = data.get("tests")
    if not isinstance(tests, list) or not tests:
        raise ValueError("missing tests")
    packages = {}
    for test in tests:
        if not isinstance(test, dict):
            raise ValueError("invalid test")
        pkg, name = test.get("package"), test.get("name")
        if not isinstance(pkg, str) or not re.fullmatch(r"\./[\w-]+(?:/[\w-]+)*", pkg):
            raise ValueError("invalid package")
        if not isinstance(name, str) or not re.fullmatch(r"Test[A-Z0-9_]\w*", name):
            raise ValueError("expected an exact top-level test name")
        names = packages.setdefault(pkg, [])
        if name in names:
            raise ValueError("duplicate test")
        names.append(name)
    return packages


def go_status(result, pkg, names):
    if result.returncode:
        return "FAIL"
    # A successful go test exit alone includes "no tests to run".
    events = {name: [] for name in names}
    package_pass = False
    skipped = False
    for line in result.stdout.splitlines():
        event = json.loads(line)
        if not isinstance(event, dict):
            return "FAIL"
        if event.get("Package") != MODULE + pkg[1:]:
            continue
        name, action = event.get("Test"), event.get("Action")
        if action == "fail":
            return "FAIL"
        if action == "skip":
            skipped = True
        if not name and action == "pass":
            package_pass = True
        if name in events and action in ("run", "pass", "skip"):
            events[name].append(action)
    if not package_pass or any(seq not in (["run", "pass"], ["run", "skip"]) for seq in events.values()):
        return "FAIL"
    return "SKIP" if skipped else "PASS"


def isolated(packages):
    statuses = []
    for pkg, names in packages.items():
        cmd = ["go", "test", "-json", "-count=1", "-run", "^(" + "|".join(names) + ")$", pkg]
        result = subprocess.run(cmd, cwd=ROOT, stdin=subprocess.DEVNULL,
                                stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, timeout=900)
        statuses.append(go_status(result, pkg, names))
    return aggregate(statuses)


def live(args, scenario):
    if not args.driver or not args.digest:
        return "BLOCKED"
    result = subprocess.run(
        [args.driver, scenario, args.revision, args.run_id], cwd=ROOT,
        env=dict(os.environ, CREWSHIP_POST_UPDATE_DIGEST=args.digest),
        stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, timeout=900)
    receipt = json.loads(result.stdout)
    expected = dict(scenario=scenario, revision=args.revision, run_id=args.run_id,
                    digest=args.digest, mode="live")
    if not isinstance(receipt, dict) or any(receipt.get(k) != v for k, v in expected.items()):
        return "FAIL"
    status = receipt.get("status")
    if not isinstance(status, str) or CODES.get(status) != result.returncode:
        return "FAIL"
    return status


def elapsed(start):
    return int((time.monotonic() - start) * 1000)


def clean_checkout(revision):
    status = subprocess.run(
        ["git", "status", "--porcelain=v1", "--untracked-files=all", "--ignore-submodules=none"],
        cwd=ROOT, capture_output=True)
    head = subprocess.run(["git", "rev-parse", "HEAD"], cwd=ROOT, capture_output=True, text=True)
    return (status.returncode == head.returncode == 0 and not status.stdout
            and head.stdout.strip() == revision)


def run(args):
    start = time.monotonic()
    checks = []
    scenarios = list(REQUIRED)
    scenarios.extend(sorted(p.stem for p in INVENTORY.glob("*.json") if p.stem not in REQUIRED))
    if args.scenario:
        scenarios = [args.scenario]
    mode = "live" if args.release or args.driver else "isolated"
    blocked = args.require_all and not clean_checkout(args.revision)
    for scenario in scenarios:
        then = time.monotonic()
        try:
            if blocked:
                raise OSError("unclean checkout")
            packages = groups(INVENTORY / (scenario + ".json"))
            status = live(args, scenario) if mode == "live" else isolated(packages)
        except OSError:
            status = "BLOCKED"
        except (ValueError, subprocess.TimeoutExpired):
            status = "FAIL"
        checks.append(dict(id=scenario, status=status, code=CODES[status],
                           duration_ms=elapsed(then), mode=mode))
    if args.require_all and not blocked and not clean_checkout(args.revision):
        for check in checks:
            if check["status"] == "PASS":
                check.update(status="BLOCKED", code=CODES["BLOCKED"])
    status = aggregate([c["status"] for c in checks])
    return dict(schema=1, suite="post-update", run_id=args.run_id, commit=args.revision,
                digest=args.digest, status=status, code=CODES[status],
                duration_ms=elapsed(start), checks=checks)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--scenario")
    parser.add_argument("--revision")
    parser.add_argument("--digest")
    parser.add_argument("--run-id", default=str(uuid.uuid4()))
    parser.add_argument("--driver", type=Path)
    parser.add_argument("--output", type=Path)
    parser.add_argument("--release", action="store_true")
    parser.add_argument("--require-all", action="store_true", help="require the full isolated inventory")
    args = parser.parse_args()
    if args.scenario and not re.fullmatch("[a-z][a-z0-9_-]*", args.scenario):
        parser.error("invalid scenario id")
    if args.require_all and (args.driver or args.release):
        parser.error("--require-all is for isolated checks")
    if args.scenario and (args.release or args.require_all):
        parser.error("strict checks require the complete inventory")
    if args.driver and not args.driver.is_absolute():
        parser.error("--driver must be absolute")
    if args.digest is not None and not re.fullmatch("[a-fA-F0-9]{64}", args.digest):
        parser.error("expected a SHA-256 digest")
    try:
        if str(uuid.UUID(args.run_id)) != args.run_id.lower():
            parser.error("expected a UUID")
    except ValueError:
        parser.error("expected a UUID")
    if args.revision is not None and not re.fullmatch("[0-9a-f]{40}", args.revision):
        parser.error("expected a full revision")
    if args.driver or args.release:
        if not args.revision:
            parser.error("live checks require --revision")
    else:
        head = subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=ROOT, text=True).strip()
        if args.revision and args.revision != head:
            parser.error("isolated revision must match checkout HEAD")
        args.revision = head
    report = run(args)
    payload = json.dumps(report, separators=(",", ":"))
    if args.output:
        try:
            with args.output.open("x", encoding="utf-8") as out:
                out.write(payload + "\n")
        except OSError:
            parser.error("cannot create output file")
    print(payload)
    return report["code"]


if __name__ == "__main__":
    raise SystemExit(main())
