#!/usr/bin/env python3
"""Run one package partition of the full (non-race) Go suite.

run INDEX COUNT [--split-api] [go test args...] lists every package, splits them
largest-first by measured cost into COUNT partitions, proves the partitions cover
the listing exactly once, and runs partition INDEX through scripts/ci/go-test.sh.
Costs only decide placement; every listed package always runs in exactly one
partition.

--split-api takes internal/api out of the package partitions and instead runs
top-level test slice INDEX of COUNT of it (the same exact-cover partition the
API race lane uses), concurrently with the package partition. Every top-level
Test/Example/Fuzz of internal/api runs in exactly one shard; the shard proves
from go test's own events that it executed exactly its slice. Flags that would
change the selection or the build (-run, -skip, -shuffle, -list, -bench, -fuzz,
-tags, -race, also as --x or -test.x) are refused: the shuffle
lane keeps the whole package for order-dependence coverage.
"""
import importlib.util
import json
import math
import os
from pathlib import Path
import subprocess
import sys
import time

ROOT = Path(__file__).resolve().parents[2]
PREFIX = "github.com/crewship-ai/crewship/"
API = PREFIX + "internal/api"
MIN_PACKAGES = 90
# Packages the race costs file does not carry (they have dedicated race jobs).
EXTRA_COSTS = {API: 2300, PREFIX + "cmd/crewship": 880}
# Flags that change which API tests run, or build a binary unlike the -list one.
SELECTION_FLAGS = ("-run", "-skip", "-shuffle", "-list", "-bench", "-fuzz", "-tags", "-race")


def _flag(arg):
    """`--x`, `-test.x` and `-x=v` all name flag `-x` to go test."""
    name = "-" + arg.lstrip("-").split("=", 1)[0]
    return "-" + name[len("-test."):] if name.startswith("-test.") else name


def _api_race_shard():
    spec = importlib.util.spec_from_file_location("api_race_shard", Path(__file__).with_name("api-race-shard.py"))
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    if module.PACKAGE != API:
        raise ValueError("API test slices require RACE_SHARD_PACKAGE to be unset or internal/api")
    return module


def partition(packages, count, costs, default, preload=None):
    if count < 1:
        raise ValueError("shard count must be positive")
    if len(packages) < MIN_PACKAGES or len(packages) != len(set(packages)):
        raise ValueError(f"go list returned {len(packages)} packages (need >= {MIN_PACKAGES}, unique)")
    if any(not p.startswith(PREFIX) or any(c.isspace() for c in p) for p in packages):
        raise ValueError("unexpected package in go list inventory")
    if not isinstance(default, (int, float)) or not math.isfinite(default) or default <= 0:
        raise ValueError("default cost must be finite and positive")
    weight = lambda p: max(1, costs.get(p, default))
    groups = [[] for _ in range(count)]
    totals = [float(t) for t in preload] if preload is not None else [0.0] * count
    if len(totals) != count:
        raise ValueError("preload must give one weight per shard")
    for package in sorted(packages, key=lambda p: (-weight(p), p)):
        index = min(range(count), key=lambda i: (totals[i], i))
        groups[index].append(package)
        totals[index] += weight(package)
    flat = [p for g in groups for p in g]
    if sorted(flat) != sorted(packages) or not all(groups):
        raise ValueError("partition does not cover every package exactly once")
    return groups, totals


def split_plan(packages, api_listing, count, costs, default, *, adjacent=False):
    """Package partitions without internal/api, plus its top-level test slices."""
    if packages.count(API) != 1:
        raise ValueError("expected internal/api exactly once in go list")
    names, slices = _api_race_shard().partition(api_listing, count, adjacent=adjacent)
    selected = [name for chunk in slices for name in chunk]
    if len(selected) != len(set(selected)) or sorted(selected) != sorted(names):
        raise ValueError("internal/api slices do not cover its tests exactly once")
    share = max(1, costs.get(API, default)) / count
    groups, totals = partition([p for p in packages if p != API], count, costs, default, [share] * count)
    return groups, totals, names, slices


def verify_api_execution(directory, selected):
    """Package seconds when go test executed exactly `selected` and passed."""
    return _api_race_shard().completed_seconds(Path(directory), selected)


def run(index, count, extra, split_api=False, profile=None):
    if not 0 <= index < count:
        raise ValueError("require 0 <= index < count")
    if split_api and any(a.startswith("-") and _flag(a) in SELECTION_FLAGS for a in extra):
        raise ValueError("--split-api owns test selection and build flags; drop " + "/".join(SELECTION_FLAGS))
    baseline = json.loads((ROOT / "scripts/ci/general-race-costs.json").read_text())
    costs = dict(baseline["packages"], **EXTRA_COSTS)
    if profile == "shuffle":
        baseline = json.loads((ROOT / "scripts/ci/go-platform-costs.json").read_text())
        costs = baseline["platforms"]["shuffle"]
    listed = subprocess.run(["go", "list", "./..."], cwd=ROOT, text=True, stdout=subprocess.PIPE, check=True)
    packages = listed.stdout.split()
    if not split_api:
        groups, totals = partition(packages, count, costs, baseline["default_seconds"])
        print(f"Go package shard {index + 1}/{count}: {len(groups[index])} of {len(packages)} packages "
              f"(estimated weight {totals[index]:.0f}).", flush=True)
        return subprocess.run(["bash", "scripts/ci/go-test.sh", *groups[index], *extra], cwd=ROOT).returncode

    # Same build configuration as the run (no -race), so build-tagged tests match.
    listing = subprocess.run(["go", "test", "./internal/api", "-list", "."], cwd=ROOT, text=True,
                             stdout=subprocess.PIPE, check=True).stdout
    groups, totals, names, slices = split_plan(packages, listing, count, costs, baseline["default_seconds"])
    results = Path(os.environ.get("CI_RESULTS_DIR", ROOT / ".ci-results")).resolve()
    code, _ = run_split(index, count, groups, totals, names, slices, extra, results)
    return code


def run_split(index, count, groups, totals, names, slices, extra, results, *, compact=False):
    race = _api_race_shard()
    selected = slices[index]
    pattern = race.selection_pattern(selected, names if compact else None)
    print(f"Go package shard {index + 1}/{count}: {len(groups[index])} of {sum(map(len, groups))} packages "
          f"+ internal/api slice of {len(selected)} of {len(names)} top-level tests "
          f"(inventory sha256 {race.fingerprint(names)}; estimated weight {totals[index]:.0f}).", flush=True)
    api_dir, packages_dir = results / "api", results / "packages"
    for directory in (api_dir, packages_dir):
        directory.mkdir(parents=True, exist_ok=True)
        (directory / "go-test.jsonl").unlink(missing_ok=True)
        (directory / "timings.json").unlink(missing_ok=True)
    # internal/api is ~90% serial, so its slice runs beside the package
    # partition; its output is buffered and printed after, never interleaved.
    api_log = api_dir / "go-test.log"
    with api_log.open("w") as log:
        api = subprocess.Popen(["bash", "scripts/ci/go-test.sh", API, *extra, "-run", pattern], cwd=ROOT,
                               env=dict(os.environ, CI_RESULTS_DIR=str(api_dir)),
                               stdout=log, stderr=subprocess.STDOUT)
        try:
            code = subprocess.run(["bash", "scripts/ci/go-test.sh", *groups[index], *extra], cwd=ROOT,
                                  env=dict(os.environ, CI_RESULTS_DIR=str(packages_dir))).returncode
        finally:
            api_code = api.wait()
    print(f"\n===== internal/api slice {index + 1}/{count} output =====", flush=True)
    sys.stdout.write(api_log.read_text())
    sys.stdout.flush()
    seconds = None
    if api_code == 0:
        seconds = verify_api_execution(api_dir, selected)
        print(f"internal/api slice {index + 1}/{count}: exactly the {len(selected)} selected top-level tests "
              f"accounted for, package passed ({seconds:.1f}s).", flush=True)
    else:
        print(f"::error::internal/api slice {index + 1}/{count} failed (exit {api_code}); output above.")
    return code or api_code, seconds


def merge_native_timings(results):
    """Keep the existing single native artifact, including both skip counts."""
    reports = [json.loads((results / part / "timings.json").read_text()) for part in ("api", "packages")]
    timings = [event for report in reports for event in report["timings"]]
    timings.sort(key=lambda event: event["Elapsed"], reverse=True)
    merged = {"skips": sum(report["skips"] for report in reports), "timings": timings}
    (results / "timings.json").write_text(json.dumps(merged, indent=2) + "\n")


def native_api_skips(directory, selected):
    """Verify all parents started and expose optional t.Skip results separately."""
    ran, skipped = [], []
    with (directory / "go-test.jsonl").open() as stream:
        for event in map(json.loads, stream):
            name = event.get("Test")
            if event.get("Package") != API or not name or "/" in name:
                continue
            if event["Action"] == "run":
                ran.append(name)
            elif event["Action"] == "skip":
                skipped.append(name)
    if sorted(ran) != sorted(selected) or len(skipped) >= len(selected):
        raise ValueError("macOS API start events differ from the selected parents or all parents skipped")
    return skipped


def run_platform(platform, index, count):
    if platform not in {"macos-arm64", "linux-arm64"} or count != 3 or not 0 <= index < count:
        raise ValueError("expected macos-arm64 or linux-arm64 and a shard index in [0, 3)")
    goos = "darwin" if platform == "macos-arm64" else "linux"
    target = subprocess.check_output(["go", "env", "GOOS", "GOARCH"], cwd=ROOT, text=True).split()
    if target != [goos, "arm64"]:
        raise ValueError(f"{platform}: unexpected Go target {target}")
    source_sha = subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=ROOT, text=True).strip()
    if source_sha != os.environ.get("GITHUB_SHA") or not os.environ.get("GITHUB_RUN_ID"):
        raise ValueError("native shard checkout does not match the workflow identity")
    results = ROOT / ".ci-results"
    results.mkdir(exist_ok=True)
    receipt = results / "platform-shard.json"
    receipt.unlink(missing_ok=True)
    (results / "timings.json").unlink(missing_ok=True)
    baseline = json.loads((ROOT / "scripts/ci/go-platform-costs.json").read_text())
    inventory = subprocess.check_output(["go", "list", "./..."], cwd=ROOT, text=True).split()
    costs = baseline["platforms"][platform]
    if goos == "darwin":
        # A third of the API inventory exceeds the literal argument limit.
        # Adjacent slices allow small prefixes checked against the native list.
        listing_started = time.monotonic()
        listing = subprocess.check_output(["go", "test", "./internal/api", "-list", "."], cwd=ROOT, text=True)
        listing_seconds = time.monotonic() - listing_started
        groups, totals, names, slices = split_plan(inventory, listing, count, costs, baseline["default_seconds"],
                                                  adjacent=True)
    else:
        groups, _ = partition(inventory, count, costs, baseline["default_seconds"])
    selected = groups[index]
    cli_build = PREFIX + "cmd/crewship" in selected
    started = time.monotonic()
    if cli_build:
        subprocess.run(["go", "build", "./cmd/crewship"], cwd=ROOT, check=True)
    built = time.monotonic()
    identity = {"source_sha": source_sha, "run_id": os.environ["GITHUB_RUN_ID"], "index": index, "count": count}
    extra = ["-count=1", "-timeout", "30m"]
    packages_dir = results
    evidence = {}
    if goos == "darwin":
        packages_dir = results / "packages"
        code, seconds = run_split(index, count, groups, totals, names, slices, extra, results, compact=True)
        merge_native_timings(results)
        if code:
            return code
        skipped = native_api_skips(results / "api", slices[index])
        evidence["api"] = {**identity, "package": API, "inventory_count": len(names),
                           "inventory_sha256": _api_race_shard().fingerprint(names),
                           "selected": slices[index], "skipped": skipped, "seconds": seconds,
                           "list_seconds": round(listing_seconds, 3)}
    else:
        subprocess.run(["bash", "scripts/ci/go-test.sh", *selected, *extra],
                       cwd=ROOT, env=dict(os.environ, CI_RESULTS_DIR=str(results)), check=True)
    finished = time.monotonic()
    completed = []
    with (packages_dir / "go-test.jsonl").open() as stream:
        for line in stream:
            event = json.loads(line)
            if event.get("Action") in {"pass", "skip"} and "Test" not in event:
                completed.append(event["Package"])
    if sorted(completed) != sorted(selected):
        raise ValueError(f"{platform} shard {index}: Go events do not cover its assignment exactly once")
    receipt.write_text(json.dumps({
        **identity, **evidence, "platform": platform, "inventory": sorted(inventory),
        "selected": selected, "completed": completed, "cli_build": cli_build,
        "build_seconds": round(built - started, 3), "test_step_seconds": round(finished - built, 3),
    }, indent=2) + "\n")
    return 0


def main(args):
    if len(args) == 4 and args[0] == "native":
        return run_platform(args[1], int(args[2]), int(args[3]))
    if len(args) < 3 or args[0] not in {"run", "shuffle"}:
        raise ValueError("usage: go-package-shard.py {run|shuffle} INDEX COUNT [--split-api] [go test args...]")
    split = len(args) > 3 and args[3] == "--split-api"
    if args[0] == "shuffle" and split:
        raise ValueError("the shuffle lane must keep whole Go packages")
    return run(int(args[1]), int(args[2]), args[4 if split else 3:], split_api=split, profile=args[0])


if __name__ == "__main__":
    try:
        sys.exit(main(sys.argv[1:]))
    except (ValueError, KeyError, OSError, subprocess.CalledProcessError) as error:
        print(f"::error::{error}")
        sys.exit(1)
