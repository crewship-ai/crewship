#!/usr/bin/env python3
"""Run one package partition of the full (non-race) Go suite.

run INDEX COUNT [--split-api] [go test args...] lists every package, splits them
largest-first by measured cost into COUNT partitions, proves the partitions cover
the listing exactly once, and runs partition INDEX through scripts/ci/go-test.sh.
Costs only decide placement; every listed package always runs in exactly one
partition.

--split-api splits internal/api across six jobs and internal/database across
three of those jobs. Each slice checks Go's terminal events against its
assigned top-level Test/Example/Fuzz inventory. Flags that would
change the selection or the build (-run, -skip, -shuffle, -list, -bench, -fuzz,
-tags, -race, also as --x or -test.x) are refused.

shuffle INDEX COUNT [go test args...] is the order-dependence lane. Every package
runs whole in one partition, except internal/api and internal/database: their
tests are dealt to all COUNT partitions in small blocks of neighbouring names. The deal is drawn from
the workflow run id, so all jobs of a run agree on it, every test runs in
exactly one of them, and any two blocks meet in one binary in one run out of
COUNT. SHUFFLE_PARTITION_SEED repeats the deal of an earlier run.
"""
from contextlib import nullcontext
import importlib.util
import json
import math
import os
from pathlib import Path
import random
import shutil
import subprocess
import sys
import time

ROOT = Path(__file__).resolve().parents[2]
PREFIX = "github.com/crewship-ai/crewship/"
API = PREFIX + "internal/api"
DATABASE = PREFIX + "internal/database"
DATABASE_SHARDS = (0, 4, 5)
NATIVE_API_WORKERS = (0, 2)
SHUFFLE_BLOCK = 16
# Too long for one shuffle partition: directory and worker name -> package.
SHUFFLE_SPLIT = {"api": API, "database": DATABASE}
MIN_PACKAGES = 90
# Packages go-package-costs.json does not carry.
EXTRA_COSTS = {API: 2300, PREFIX + "cmd/crewship": 880}
# Flags that change which tests run, or build a binary unlike the -list one.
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


def split_plan(packages, api_listing, count, costs, default):
    """Reserve both split packages, then balance all remaining packages."""
    for package in (API, DATABASE):
        if packages.count(package) != 1:
            raise ValueError(f"go list must contain {package} exactly once")
    # Normal and race runs have different costs. Only the six-worker CI
    # layout has measured boundaries. Always enumerate the current binary.
    boundaries = None
    if count == 6:
        boundaries = json.loads((ROOT / "scripts/ci/api-test-cost-boundaries.json").read_text())["upper_starts"]
    names, slices = _api_race_shard().partition(api_listing, count, adjacent=count == 6, boundaries=boundaries)
    selected = [name for chunk in slices for name in chunk]
    if len(selected) != len(set(selected)) or sorted(selected) != sorted(names):
        raise ValueError("internal/api slices do not cover its tests exactly once")
    share = max(1, costs.get(API, default)) / count
    groups, totals = partition([p for p in packages if p not in (API, DATABASE)], count, costs, default, [share] * count)
    return groups, totals, names, slices


def shuffle_slices(names, count, seed):
    """Deal blocks of neighbouring names to COUNT slices, differently per seed."""
    names = sorted(names)
    blocks = [names[i:i + SHUFFLE_BLOCK] for i in range(0, len(names), SHUFFLE_BLOCK)]
    if count < 1 or len(blocks) < count:
        raise ValueError("too few tests for the shuffle partitions")
    random.Random(f"shuffle-{seed}").shuffle(blocks)
    slices = [sorted(name for block in blocks[i::count] for name in block) for i in range(count)]
    dealt = [name for chunk in slices for name in chunk]
    if len(dealt) != len(set(dealt)) or sorted(dealt) != names:
        raise ValueError("shuffle slices do not cover the tests exactly once")
    return slices


def run_shuffle(index, count, extra):
    if not 0 <= index < count:
        raise ValueError("require 0 <= index < count")
    flags = [_flag(a) for a in extra if a.startswith("-")]
    if "-shuffle" not in flags or any(f in SELECTION_FLAGS and f != "-shuffle" for f in flags):
        raise ValueError("the shuffle lane needs -shuffle and owns every other selection and build flag")
    seed = os.environ.get("SHUFFLE_PARTITION_SEED") or os.environ.get("GITHUB_RUN_ID")
    if not seed:
        raise ValueError("the shuffle lane needs GITHUB_RUN_ID or SHUFFLE_PARTITION_SEED")
    started = time.monotonic()
    baseline = json.loads((ROOT / "scripts/ci/go-platform-costs.json").read_text())
    packages = subprocess.run(["go", "list", "./..."], cwd=ROOT, text=True, stdout=subprocess.PIPE,
                              check=True).stdout.split()
    for package in SHUFFLE_SPLIT.values():
        if packages.count(package) != 1:
            raise ValueError(f"go list must contain {package} exactly once")
    whole = [p for p in packages if p not in SHUFFLE_SPLIT.values()]
    groups, totals = partition(whole, count, baseline["platforms"]["shuffle"], baseline["default_seconds"])
    race = _api_race_shard()
    selected, described = {}, []
    for name, package in SHUFFLE_SPLIT.items():
        listing = subprocess.run(["go", "test", "./" + package[len(PREFIX):], "-list", "."], cwd=ROOT, text=True,
                                 stdout=subprocess.PIPE, check=True).stdout
        names, _ = race.partition(listing, 1, package=package)
        chosen = shuffle_slices(names, count, seed)[index]
        selected[name] = (chosen, race.selection_pattern(chosen, names))
        described.append(f"internal/{name} slice of {len(chosen)} of {len(names)} top-level tests "
                         f"(inventory sha256 {race.fingerprint(names)})")
    results = Path(os.environ.get("CI_RESULTS_DIR", ROOT / ".ci-results")).resolve()
    for name in ("packages", *SHUFFLE_SPLIT):
        (results / name).mkdir(parents=True, exist_ok=True)
        for stale in ("go-test.jsonl", "timings.json"):
            (results / name / stale).unlink(missing_ok=True)
    print(f"Go shuffle shard {index + 1}/{count}: {len(groups[index])} of {len(whole)} packages "
          f"(estimated weight {totals[index]:.0f}) + {' + '.join(described)}. Repeat this selection with "
          f"SHUFFLE_PARTITION_SEED={seed} and the printed -test.shuffle seeds.", flush=True)
    code = run_partitions(index, started, results, {
        "packages": [*groups[index], *extra],
        **{name: [SHUFFLE_SPLIT[name], *extra, "-run", pattern] for name, (_, pattern) in selected.items()},
    })
    if code:
        return code
    for name, (chosen, _) in selected.items():
        verify_slice(race, SHUFFLE_SPLIT[name], chosen, results / name)
    return 0


def run_partitions(index, started, results, commands):
    """Start all binaries before waiting so they share the same deadline window."""
    workers = {}
    try:
        for name, args in commands.items():
            directory = results / name
            # Stream the package partition live. Buffer each slice separately.
            output = nullcontext() if name == "packages" else (directory / "go-test.log").open("w")
            with output as stream:
                workers[name] = subprocess.Popen(
                    ["bash", "scripts/ci/go-test.sh", *args], cwd=ROOT,
                    env=dict(os.environ, CI_RESULTS_DIR=str(directory)), stdout=stream, stderr=subprocess.STDOUT)
        print(f"GO_TEST_STARTED shard={index} groups={','.join(workers)} "
              f"plan_seconds={time.monotonic() - started:.3f}", flush=True)
    finally:
        # Even if the last launch fails, reap every earlier child before
        # reading any log or checking execution evidence.
        for worker in workers.values():
            worker.wait()
        for name, worker in workers.items():
            if name != "packages":
                print(f"\n===== internal/{name} slice output =====", flush=True)
                with (results / name / "go-test.log").open() as stream:
                    shutil.copyfileobj(stream, sys.stdout)
            if worker.returncode:
                print(f"::error::{name} failed (exit {worker.returncode})", flush=True)
    return next((worker.returncode for worker in workers.values() if worker.returncode), 0)


def verify_slice(race, package, selected, directory):
    seconds, skipped = race.completed_tests(directory, selected, package)
    print(f"{package}: {len(selected) - len(skipped)} passed, {len(skipped)} skipped "
          f"of {len(selected)} selected parents ({seconds:.3f}s).", flush=True)
    return seconds, skipped


def run(index, count, extra, split_api=False):
    if not 0 <= index < count:
        raise ValueError("require 0 <= index < count")
    if split_api and any(a.startswith("-") and _flag(a) in SELECTION_FLAGS for a in extra):
        raise ValueError("--split-api owns test selection and build flags; drop " + "/".join(SELECTION_FLAGS))
    if split_api:
        started = time.monotonic()
        if count != 6:
            raise ValueError("--split-api requires the six plain Go shards")
        results = Path(os.environ.get("CI_RESULTS_DIR", ROOT / ".ci-results")).resolve()
        db_dir = results / "database"
        receipt = db_dir / "database-shard.json"
        # A failed enumeration or invocation must not leave evidence from a retry.
        receipt.unlink(missing_ok=True)
        api_receipt = results / "api/api-shard.json"
        api_receipt.unlink(missing_ok=True)
        for directory in (results / "api", results / "packages", db_dir):
            directory.mkdir(parents=True, exist_ok=True)
            for name in ("go-test.jsonl", "timings.json"):
                (directory / name).unlink(missing_ok=True)
    baseline = json.loads((ROOT / "scripts/ci/go-package-costs.json").read_text())
    costs = dict(baseline["packages"], **EXTRA_COSTS)
    listed = subprocess.run(["go", "list", "./..."], cwd=ROOT, text=True, stdout=subprocess.PIPE, check=True)
    packages = listed.stdout.split()
    if not split_api:
        groups, totals = partition(packages, count, costs, baseline["default_seconds"])
        print(f"Go package shard {index + 1}/{count}: {len(groups[index])} of {len(packages)} packages "
              f"(estimated weight {totals[index]:.0f}).", flush=True)
        return subprocess.run(["bash", "scripts/ci/go-test.sh", *groups[index], *extra], cwd=ROOT).returncode

    sha = subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=ROOT, text=True).strip()
    if sha != os.environ.get("GITHUB_SHA") or not os.environ.get("GITHUB_RUN_ID"):
        raise ValueError("Go shard checkout does not match the workflow identity")
    attempt = int(os.environ["GITHUB_RUN_ATTEMPT"])
    # Same build configuration as the run (no -race), so build-tagged tests match.
    listing = subprocess.run(["go", "test", "./internal/api", "-list", "."], cwd=ROOT, text=True,
                             stdout=subprocess.PIPE, check=True).stdout
    groups, totals, names, slices = split_plan(packages, listing, count, costs, baseline["default_seconds"])
    race = _api_race_shard()
    print(f"Go package shard {index + 1}/{count}: {len(groups[index])} of {len(packages) - 2} packages "
          f"+ internal/api slice of {len(slices[index])} of {len(names)} top-level tests "
          f"(inventory sha256 {race.fingerprint(names)}; estimated weight {totals[index]:.0f}).", flush=True)
    commands = {
        "packages": [*groups[index], *extra],
        "api": [API, *extra, "-run", race.selection_pattern(slices[index], names)],
    }
    if index in DATABASE_SHARDS:
        # Enumerate independently after the API build has warmed shared dependencies.
        listing = subprocess.check_output(["go", "test", "./internal/database", "-list", "."],
                                          cwd=ROOT, text=True)
        part, parts = DATABASE_SHARDS.index(index), len(DATABASE_SHARDS)
        db_names, db_slices = race.partition(listing, parts, package=DATABASE)
        selected = db_slices[part]
        commands["database"] = [DATABASE, *extra, "-run", race.selection_pattern(selected)]
    code = run_partitions(index, started, results, commands)
    if code:
        return code
    seconds, skipped = verify_slice(race, API, slices[index], results / "api")
    api_receipt.write_text(json.dumps({
        "package": API, "source_sha": sha, "run_id": os.environ["GITHUB_RUN_ID"],
        "attempt": attempt, "index": index, "count": count,
        "inventory_count": len(names), "inventory_sha256": race.fingerprint(names),
        "selected": slices[index], "skipped": skipped, "seconds": seconds,
    }) + "\n")
    if index in DATABASE_SHARDS:
        seconds, skipped = verify_slice(race, DATABASE, selected, db_dir)
        receipt.write_text(json.dumps({
            "package": DATABASE, "source_sha": sha, "run_id": os.environ["GITHUB_RUN_ID"],
            "attempt": attempt, "index": part, "count": parts,
            "inventory_count": len(db_names), "inventory_sha256": race.fingerprint(db_names),
            "selected": selected, "skipped": skipped, "seconds": seconds,
        }) + "\n")
    return 0


def run_native_part(index, started, results, selected, flags, identity):
    """Run one native API half alongside the worker's existing package list."""
    for directory in (results / "packages", results / "api"):
        directory.mkdir(exist_ok=True)
        for name in ("go-test.jsonl", "timings.json"):
            (directory / name).unlink(missing_ok=True)
    race = _api_race_shard()
    listing = subprocess.check_output(["go", "test", "./internal/api", "-list", "."], cwd=ROOT, text=True)
    part = NATIVE_API_WORKERS.index(index)
    names, halves = race.partition(listing, len(NATIVE_API_WORKERS), adjacent=True)
    parents = halves[part]
    commands = {
        "packages": [*selected, *flags],
        "api": [API, *flags, "-run", race.selection_pattern(parents, names)],
    }
    code = run_partitions(index, started, results, commands)
    # Keep one timings artifact per native worker, including failed test runs.
    paths = [results / name / "timings.json" for name in commands]
    if not code or all(path.is_file() for path in paths):
        reports = [json.loads(path.read_text()) for path in paths]
        timings = [event for report in reports for event in report["timings"]]
        timings.sort(key=lambda event: event["Elapsed"], reverse=True)
        merged = {"skips": sum(report["skips"] for report in reports), "timings": timings}
        (results / "timings.json").write_text(json.dumps(merged) + "\n")
    if code:
        raise subprocess.CalledProcessError(code, "native Go partitions")
    seconds, skipped = verify_slice(race, API, parents, results / "api")
    if len(skipped) == len(parents):
        raise ValueError("all native API parents skipped")
    return {
        **identity, "package": API, "index": part, "count": len(halves),
        "inventory_count": len(names), "inventory_sha256": race.fingerprint(names),
        "selected": parents, "skipped": skipped, "seconds": seconds,
    }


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
    for name in ("go-test.jsonl", "timings.json"):
        (results / name).unlink(missing_ok=True)
    identity = {"source_sha": source_sha, "run_id": os.environ["GITHUB_RUN_ID"],
                "attempt": int(os.environ["GITHUB_RUN_ATTEMPT"])}
    baseline = json.loads((ROOT / "scripts/ci/go-platform-costs.json").read_text())
    inventory = subprocess.check_output(["go", "list", "./..."], cwd=ROOT, text=True).split()
    groups, _ = partition(inventory, count, baseline["platforms"][platform], baseline["default_seconds"])
    selected = groups[index]
    # Partition first so the database stays on worker 1 and CLI on worker 2.
    # Workers 0 and 2 run disjoint API halves alongside their other packages.
    if API not in inventory:
        raise ValueError("missing internal/api in native inventory")
    selected = [package for package in selected if package != API]
    if not selected:
        raise ValueError("empty native package assignment")
    cli_build = PREFIX + "cmd/crewship" in selected
    started = time.monotonic()
    if cli_build:
        subprocess.run(["go", "build", "./cmd/crewship"], cwd=ROOT, check=True)
    built = time.monotonic()
    flags = ["-count=1", "-timeout", "30m"]
    packages_dir = results
    evidence = {}
    if index in NATIVE_API_WORKERS:
        packages_dir = results / "packages"
        evidence["api"] = run_native_part(index, started, results, selected, flags, identity)
        evidence["api"]["platform"] = platform
    else:
        subprocess.run(["bash", "scripts/ci/go-test.sh", *selected, *flags],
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
        **identity, **evidence,
        "platform": platform, "index": index, "count": count, "inventory": sorted(inventory),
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
    if args[0] == "shuffle":
        if split:
            raise ValueError("the shuffle lane has its own internal/api partition")
        return run_shuffle(int(args[1]), int(args[2]), args[3:])
    return run(int(args[1]), int(args[2]), args[4 if split else 3:], split_api=split)


if __name__ == "__main__":
    try:
        sys.exit(main(sys.argv[1:]))
    except (ValueError, KeyError, OSError, subprocess.CalledProcessError) as error:
        print(f"::error::{error}")
        sys.exit(1)
