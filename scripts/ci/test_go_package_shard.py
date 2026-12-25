"""Package partitions cover the listing exactly once and refuse truncation."""
import importlib.util
import json
import os
import re
import subprocess
from pathlib import Path
import tempfile
import unittest
from unittest.mock import Mock, patch

SPEC = importlib.util.spec_from_file_location("go_package_shard", Path(__file__).with_name("go-package-shard.py"))
SHARD = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(SHARD)
P = SHARD.PREFIX
API = P + "internal/api"
DB = P + "internal/database"


def api_inventory(n=50):
    tests = [f"TestRoute{i:03}" for i in range(n)] + ["ExampleRequest", "FuzzRoute", "TestČeský"]
    # `go test -list .` also prints benchmarks and a package summary line.
    return tests, "\n".join(reversed(tests)) + "\nBenchmarkRoute\nok  \t" + API + "\t0.1s\n"


class GoPackageShardTests(unittest.TestCase):
    def test_shuffle_entrypoint_owns_its_api_partition(self):
        with patch.object(SHARD, 'run_shuffle', return_value=0) as run:
            self.assertEqual(SHARD.main(['shuffle', '0', '4', '-shuffle=on']), 0)
            run.assert_called_once_with(0, 4, ['-shuffle=on'])
        with self.assertRaises(ValueError):
            SHARD.main(['shuffle', '0', '4', '--split-api'])
        with patch.dict(SHARD.os.environ, GITHUB_RUN_ID='7'):
            for extra in ([], ['-count=1'], ['-shuffle=on', '-run', 'X'], ['-shuffle=on', '--test.skip=X'], ['-shuffle=on', '-race']):
                with self.subTest(extra=extra), self.assertRaisesRegex(ValueError, 'needs -shuffle'):
                    SHARD.run_shuffle(0, 4, extra)
        with patch.dict(SHARD.os.environ):
            for name in ('GITHUB_RUN_ID', 'SHUFFLE_PARTITION_SEED'):
                SHARD.os.environ.pop(name, None)
            with self.assertRaisesRegex(ValueError, 'GITHUB_RUN_ID'):
                SHARD.run_shuffle(0, 4, ['-shuffle=on'])

    def test_shuffle_slices_cover_each_test_once_and_change_with_the_run(self):
        names = [f'TestRoute{i:04}' for i in range(1003)]
        deals = [SHARD.shuffle_slices(reversed(names), 4, seed) for seed in ('1', '1', '2')]
        self.assertEqual(deals[0], deals[1])
        self.assertNotEqual(deals[0], deals[2])
        for deal in deals:
            self.assertEqual(sorted(name for part in deal for name in part), names)
            self.assertLessEqual(max(map(len, deal)) - min(map(len, deal)), 2 * SHARD.SHUFFLE_BLOCK)
        # Any two blocks share a binary in about one run out of four.
        def together(seed):
            home = {name: i for i, part in enumerate(SHARD.shuffle_slices(names, 4, seed)) for name in part}
            return home[names[0]] == home[names[-1]]
        self.assertTrue(60 < sum(together(str(seed)) for seed in range(400)) < 140)
        with self.assertRaises(ValueError):
            SHARD.shuffle_slices(names[:20], 4, '1')

    def test_shuffle_shards_run_every_package_and_split_test_once(self):
        tests, listing = api_inventory(200)
        db_tests = [f'TestMigration{i:03}' for i in range(120)]
        inventory = {'api': (API, tests), 'database': (DB, db_tests)}
        packages = [API, DB, *[P + f'internal/package{i}' for i in range(100)]]
        for fault in (None, 'missing', 'failed'):
            ran, split = [], {'api': [], 'database': []}
            with self.subTest(fault=fault), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                (root / 'scripts/ci').mkdir(parents=True)
                (root / 'scripts/ci/go-platform-costs.json').write_text(json.dumps(
                    {'default_seconds': 5, 'platforms': {'shuffle': {API: 900, DB: 600}}}))

                def worker(args, *, env, **_):
                    directory = Path(env['CI_RESULTS_DIR'])
                    if directory.name == 'packages':
                        ran.extend(a for a in args if a.startswith(P))
                        return Mock(wait=Mock(), returncode=0)
                    self.assertIn('-shuffle=on', args)
                    pattern = args[args.index('-run') + 1]
                    package, names = inventory[directory.name]
                    self.assertEqual(args[2], package)
                    chosen = [name for name in names if re.fullmatch(pattern, name)]
                    split[directory.name].extend(chosen)
                    missing = fault == 'missing' and directory.name == 'database'
                    events = [dict(Package=package, Test=name, Action='pass') for name in chosen[missing:]]
                    (directory / 'go-test.jsonl').write_text(''.join(json.dumps(e) + '\n' for e in [
                        *events, dict(Package=package, Action='pass', Elapsed=1)]))
                    return Mock(wait=Mock(), returncode=int(fault == 'failed'))

                def listed(args, **_):
                    if '-list' in args:
                        return Mock(stdout=listing if args[2] == './internal/api' else '\n'.join(db_tests))
                    return Mock(stdout='\n'.join(packages))

                environ = {'GITHUB_RUN_ID': '51', 'CI_RESULTS_DIR': str(root / 'results')}
                with patch.object(SHARD, 'ROOT', root), patch.dict(SHARD.os.environ, environ), \
                        patch.object(SHARD.subprocess, 'run', side_effect=listed), \
                        patch.object(SHARD.subprocess, 'Popen', side_effect=worker):
                    for index in range(4):
                        if fault == 'missing':
                            with self.assertRaisesRegex(ValueError, 'do not match'):
                                SHARD.run_shuffle(index, 4, ['-count=1', '-shuffle=on'])
                        else:
                            self.assertEqual(SHARD.run_shuffle(index, 4, ['-count=1', '-shuffle=on']), int(fault == 'failed'))
                self.assertEqual(sorted(ran), sorted(p for p in packages if p not in (API, DB)))
                self.assertEqual(sorted(split['api']), sorted(tests))
                self.assertEqual(sorted(split['database']), sorted(db_tests))

    def test_native_receipt_requires_all_terminal_package_events(self):
        cli = P + 'cmd/crewship'
        packages = [cli, API, *[P + f'internal/package{i}' for i in range(88)]]
        for result in ('success', 'missing', 'duplicate', 'failed'):
            with self.subTest(result=result), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                scripts = root / 'scripts/ci'
                scripts.mkdir(parents=True)
                (scripts / 'go-platform-costs.json').write_text(json.dumps({
                    'default_seconds': 1, 'platforms': {'linux-arm64': {API: 100, cli: 50}},
                }))
                output = root / '.ci-results'
                output.mkdir()
                receipt = output / 'platform-shard.json'
                receipt.write_text('{}')

                def run(args, **kwargs):
                    if args[0] == 'go':
                        self.assertEqual(args, ['go', 'build', './cmd/crewship'])
                        return
                    self.assertEqual(args[:2], ['bash', 'scripts/ci/go-test.sh'])
                    self.assertEqual(args[-3:], ['-count=1', '-timeout', '30m'])
                    if result == 'failed':
                        raise subprocess.CalledProcessError(1, args)
                    assigned = args[2:-3]
                    executed = {'missing': assigned[:-1], 'duplicate': assigned + assigned[:1]}.get(result, assigned)
                    events = [dict(Package=p, Action='skip' if p == cli else 'pass') for p in executed]
                    (output / 'go-test.jsonl').write_text(''.join(json.dumps(e) + '\n' for e in events))

                with patch.object(SHARD, 'ROOT', root), patch.dict(SHARD.os.environ, GITHUB_SHA='reviewed', GITHUB_RUN_ID='123', GITHUB_RUN_ATTEMPT='1'), \
                        patch.object(SHARD.subprocess, 'check_output', side_effect=['linux\narm64', 'reviewed', '\n'.join(packages)]), \
                        patch.object(SHARD.subprocess, 'run', side_effect=run):
                    if result == 'success':
                        self.assertEqual(SHARD.run_platform('linux-arm64', 1, 3), 0)
                        proof = json.loads(receipt.read_text())
                        self.assertTrue(proof['cli_build'])
                        self.assertNotIn('api', proof)
                        self.assertEqual(proof['completed'], proof['selected'])
                        self.assertEqual(proof['run_id'], '123')
                    else:
                        with self.assertRaises((ValueError, subprocess.CalledProcessError)):
                            SHARD.run_platform('linux-arm64', 1, 3)
                        self.assertFalse(receipt.exists())

    def test_native_macos_splits_only_api_and_merges_timings(self):
        for platform, goos in [('macos-arm64', 'darwin'), ('linux-arm64', 'linux')]:
            with self.subTest(platform=platform):
                self.check_native_parts(platform, goos)

    def check_native_parts(self, platform, goos):
        cli = P + 'cmd/crewship'
        packages = [cli, API, DB, *[P + f'internal/package{i}' for i in range(200)]]
        costs = json.loads(Path(__file__).with_name('go-platform-costs.json').read_text())
        groups, _ = SHARD.partition(packages, 3, costs['platforms'][platform], costs['default_seconds'])
        names, listing = api_inventory()
        flags = ['-count=1', '-timeout', '30m']
        for index, fault in [(0, ''), (1, ''), (2, ''), (0, 'missing'), (2, 'skipped'), (2, 'failure')]:
            with self.subTest(worker=index, fault=fault), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                (root / 'scripts').symlink_to(SHARD.ROOT / 'scripts', target_is_directory=True)
                output = root / '.ci-results'
                output.mkdir()
                receipt = output / 'platform-shard.json'
                receipt.write_text('{}')
                assigned = [package for package in groups[index] if package != API]
                calls = [goos + '\narm64', 'reviewed', '\n'.join(packages)]
                if index != 1:
                    calls.append(listing)

                def complete(directory):
                    self.events(directory, [dict(Package=p, Action='pass') for p in assigned])

                def run(args, **kwargs):
                    if args[0] == 'go':
                        self.assertEqual(args, ['go', 'build', './cmd/crewship'])
                    else:
                        self.assertEqual(args[2:], [*assigned, *flags])
                        complete(output)

                def launch(worker, started, directory, commands):
                    self.assertEqual(worker, index)
                    self.assertEqual(commands['packages'], [*assigned, *flags])
                    self.assertEqual(commands['api'][:-1], [API, *flags, '-run'])
                    pattern = commands['api'][-1]
                    self.assertIn('.*', pattern)
                    self.assertNotIn('/', pattern)
                    parents = sorted(n for n in names if re.fullmatch(pattern, n))
                    if fault == 'failure':
                        return 8
                    complete(directory / 'packages')
                    events = [dict(Package=API, Test=name, Action='skip' if not i or fault == 'skipped' else 'pass')
                              for i, name in enumerate(parents)]
                    if fault == 'missing':
                        events.pop()
                    events += [dict(Package=API, Test=parents[1] + '/child', Action='pass'),
                               dict(Package=API, Action='pass', Elapsed=12)]
                    self.events(directory / 'api', events)
                    for part, seconds in [('packages', 3), ('api', 12)]:
                        (directory / part / 'timings.json').write_text(json.dumps({
                            'skips': 1, 'timings': [{'Elapsed': seconds}]}))
                    return 0

                with patch.object(SHARD, 'ROOT', root), patch.dict(os.environ, GITHUB_SHA='reviewed',
                        GITHUB_RUN_ID='123', GITHUB_RUN_ATTEMPT='2'), patch.object(
                        SHARD.subprocess, 'check_output', side_effect=calls) as probe, patch.object(
                        SHARD.subprocess, 'run', side_effect=run) as single, patch.object(
                        SHARD, 'run_partitions', side_effect=launch) as split:
                    if fault:
                        with self.assertRaises((ValueError, subprocess.CalledProcessError)):
                            SHARD.run_platform(platform, index, 3)
                        self.assertFalse(receipt.exists())
                        continue
                    self.assertEqual(SHARD.run_platform(platform, index, 3), 0)
                    proof = json.loads(receipt.read_text())
                    self.assertEqual(proof['selected'], assigned)
                    self.assertEqual(proof['completed'], assigned)
                    self.assertEqual(proof['cli_build'], index == 2)
                    self.assertEqual(single.call_count, int(index != 0))
                    if index == 1:
                        split.assert_not_called()
                        self.assertNotIn('api', proof)
                        self.assertIn(DB, assigned)
                        continue
                    self.assertEqual(probe.call_args.args[0], ['go', 'test', './internal/api', '-list', '.'])
                    split.assert_called_once()
                    selected = sorted(names)[:len(names)//2] if index == 0 else sorted(names)[len(names)//2:]
                    self.assertEqual(proof['api']['selected'], selected)
                    self.assertEqual(proof['api']['platform'], platform)
                    self.assertEqual(proof['api']['index'], index // 2)
                    self.assertEqual(proof['api']['skipped'], selected[:1])
                    self.assertEqual(proof['api']['attempt'], 2)
                    self.assertEqual(json.loads((output / 'timings.json').read_text()),
                                     {'skips': 2, 'timings': [{'Elapsed': 12}, {'Elapsed': 3}]})

    def weights(self):
        costs = json.loads(Path(__file__).with_name("go-package-costs.json").read_text())
        return dict(costs["packages"], **SHARD.EXTRA_COSTS), costs["default_seconds"]

    def test_partitions_cover_every_package_once_and_heaviest_lead(self):
        weights, default = self.weights()
        packages = sorted(set(weights) | {P + f"new/pkg{i}" for i in range(3)})
        groups, totals = SHARD.partition(packages, 3, weights, default)
        self.assertEqual(sorted(p for g in groups for p in g), packages)
        self.assertEqual(groups[0][0], API)
        self.assertLessEqual(max(totals) - min(totals), max(weights.values()))

    def test_truncated_duplicate_or_foreign_listing_fails(self):
        good = [P + f"p{i}" for i in range(SHARD.MIN_PACKAGES)]
        for packages, count in [(good[:-1], 3), (good + [good[0]], 3), (good + ["other/x"], 3), (good, 0)]:
            with self.subTest(n=len(packages), count=count), self.assertRaises(ValueError):
                SHARD.partition(packages, count, {}, 150)

    def test_split_runs_every_api_test_exactly_once_and_never_the_whole_package(self):
        weights, default = self.weights()
        packages = sorted(set(weights) | {DB} | {P + f"new/pkg{i}" for i in range(3)})
        tests, inventory = api_inventory()
        starts = json.loads(Path(SHARD.__file__).with_name("api-test-cost-boundaries.json").read_text())["upper_starts"]
        tests.extend(starts)
        inventory += "\n".join(starts) + "\n"
        for count in (1, 2, 3, 5, 6):
            with self.subTest(count=count):
                groups, totals, names, slices = SHARD.split_plan(packages, inventory, count, weights, default)
                self.assertEqual(len(groups), count)
                self.assertEqual(len(slices), count)
                if count == 6:
                    self.assertEqual([part[0] for part in slices[1:]], starts)
                # Every other package exactly once. Both split packages run separately.
                flat = [p for g in groups for p in g]
                self.assertEqual(sorted(flat), sorted(set(packages) - {API, DB}))
                self.assertNotIn(API, flat)
                # Every top-level Test/Example/Fuzz exactly once; benchmarks never selected.
                selected = [t for s in slices for t in s]
                self.assertEqual(len(selected), len(set(selected)))
                self.assertEqual(sorted(selected), sorted(tests))
                self.assertEqual(sorted(names), sorted(tests))
                self.assertNotIn("BenchmarkRoute", selected)
                self.assertTrue(all(slices) and all(groups))
                # The API slices' weight is part of each shard's balance.
                self.assertTrue(all(t >= SHARD.EXTRA_COSTS[API] / count for t in totals))

    def test_split_fails_closed_without_api_package_or_inventory(self):
        weights, default = self.weights()
        packages = sorted(set(weights) | {DB})
        _, inventory = api_inventory()
        for listed, listing, count in [
            ([p for p in packages if p != API], inventory, 3),  # package vanished from go list
            ([p for p in packages if p != DB], inventory, 6),
            (packages + [API], inventory, 6),
            (packages + [DB], inventory, 6),
            (packages, "ok  \t" + API + "\t0.1s\n", 3),          # empty test inventory
            (packages, "TestOnly\n", 2),                          # a shard would run nothing
            (packages, "TestA\nTestA\nTestB\n", 2),               # duplicate parent
        ]:
            with self.subTest(listing=listing[:20], count=count), self.assertRaises(ValueError):
                SHARD.split_plan(listed, listing, count, weights, default)

    def test_split_refuses_flags_that_would_change_the_selection(self):
        # -run would silently intersect with the slice; -shuffle belongs to the
        # go-shuffle lane, which deals its own slices.
        for extra in (["-run", "X"], ["-run=X"], ["-shuffle=on"], ["-shuffle", "on"], ["-skip", "X"], ["-list", "."],
                      ["--run=X"], ["-test.run=X"], ["-bench=."], ["-fuzz=F"], ["-tags=x"], ["-race"]):
            with self.subTest(extra=extra), patch.object(SHARD.subprocess, "run") as run, \
                    self.assertRaises(ValueError):
                SHARD.run(0, 6, ["-count=1", *extra], split_api=True)
            run.assert_not_called()
        with self.assertRaises(ValueError):
            SHARD.run(0, 5, ["-count=1"], split_api=True)

    def test_split_keeps_ordinary_flags(self):
        self.assertEqual([SHARD._flag(a) for a in ["-count=1", "-timeout", "-test.v", "--parallel=4"]],
                         ["-count", "-timeout", "-v", "-parallel"])

    def test_failed_database_launch_still_waits_for_both_started_workers(self):
        packages, api = Mock(returncode=0), Mock(returncode=0)
        with tempfile.TemporaryDirectory() as tmp, patch.object(
                SHARD.subprocess, "Popen", side_effect=[packages, api, OSError("launch failed")]):
            groups = {"packages": [], "api": [], "database": []}
            for name in groups:
                (Path(tmp) / name).mkdir()
            with self.assertRaisesRegex(OSError, "launch failed"):
                SHARD.run_partitions(4, 0, Path(tmp), groups)
            packages.wait.assert_called_once_with()
            api.wait.assert_called_once_with()

    def test_six_workers_start_slices_concurrently_and_remove_stale_evidence_on_failure(self):
        # API-only CLI colocation rules must never move a database test.
        names = sorted(["TestA", "TestAA", "TestČeský", "TestD", "ExampleDB", "FuzzDB", "TestSkip",
                        "TestDocumentCreationSubmissionReplayThroughWebSocketAndBinary",
                        "TestDashboardDataEditShareThroughBinary"])
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "git").write_text("#!/bin/sh\necho reviewed\n")
            (root / "git").chmod(0o755)
            go = root / "go"
            go.write_text(r'''#!/usr/bin/env python3
import json, os, re, sys, time
from pathlib import Path
args = sys.argv[1:]
fail = os.environ.get("FAIL")
barrier = Path(os.environ["BARRIER"])
database = os.environ["INDEX"] in ("0", "4", "5")
prefix = "github.com/crewship-ai/crewship/internal/"
if args == ["list", "./..."]:
    print(*(prefix + str(i) for i in range(90)), prefix + "api", prefix + "database")
    sys.exit(0)
api = ["TestAPI%d" % i for i in range(12)]
api += json.loads(Path("scripts/ci/api-test-cost-boundaries.json").read_text())["upper_starts"]
db = json.loads(os.environ["NAMES"])
if args == ["test", "./internal/api", "-list", "."]:
    print(*api, sep="\n")
    (barrier / "listed-api").touch()
    sys.exit(0)
if args == ["test", "./internal/database", "-list", "."]:
    assert database
    print(*reversed(db), "BenchmarkDB", sep="\n")
    (barrier / "listed-database").touch()
    sys.exit(int(fail == "list"))
assert args[:2] == ["test", "-json"]
# No test starts before enumeration. No child exits until its peers start.
assert (barrier / "listed-api").exists()
assert not database or (barrier / "listed-database").exists()
group = Path(os.environ["CI_RESULTS_DIR"]).name
peers = ["api", "packages"] + (["database"] if database else [])
(barrier / group).touch()
deadline = time.monotonic() + 3
while not all((barrier / peer).exists() for peer in peers):
    if time.monotonic() >= deadline:
        sys.exit("test commands ran sequentially")
    time.sleep(0.01)
print("output-" + group, file=sys.stderr)
if "-run" not in args:
    assert args[-3:] == ["-count=1", "-timeout", "20m"]
    assert prefix + "database" not in args and prefix + "api" not in args
    sys.exit(7 if fail == "packages" else 0)
package = args[2]
kind = package.split("/")[-1]
assert args[3:-1] == ["-count=1", "-timeout", "20m", "-run"]
pattern = args[-1]
assert pattern.startswith("^(") and pattern.endswith(")$") and "/" not in pattern
for name in db if kind == "database" else api:
    if re.fullmatch(pattern, name):
        if name != "TestSkip":
            print(json.dumps(dict(Package=package, Test=name + "/child", Action="pass")))
        print(json.dumps(dict(Package=package, Test=name, Action="skip" if name == "TestSkip" else "pass")))
print(json.dumps(dict(Package=package, Action="pass", Elapsed=12.5)))
sys.exit(8 if fail == kind else 0)
''')
            go.chmod(0o755)
            env = dict(os.environ, PATH=tmp + os.pathsep + os.environ["PATH"], CI_RESULTS_DIR=tmp,
                       GITHUB_STEP_SUMMARY=os.devnull, GITHUB_SHA="reviewed", GITHUB_RUN_ID="123",
                       GITHUB_RUN_ATTEMPT="2", NAMES=json.dumps(names))
            receipt = root / "database/database-shard.json"
            for worker, failure in ([(i, "") for i in range(6)] +
                                    [(4, f) for f in ("list", "api", "database", "packages")]):
                with self.subTest(worker=worker, failure=failure):
                    barrier = root / f"barrier-{worker}-{failure}"
                    barrier.mkdir()
                    result = subprocess.run(["python3", SHARD.__file__, "run", str(worker), "6", "--split-api",
                                             "-count=1", "-timeout", "20m"], capture_output=True, text=True,
                                            timeout=15, env=dict(env, INDEX=str(worker), FAIL=failure, BARRIER=str(barrier)))
                    expected = {"": 0, "list": 1, "api": 8, "database": 8, "packages": 7}
                    self.assertEqual(result.returncode, expected[failure], result.stderr + result.stdout)
                    api_proof = root / "api/api-shard.json"
                    self.assertEqual(api_proof.exists(), not failure)
                    if not failure:
                        self.assertEqual(json.loads(api_proof.read_text())["index"], worker)
                    if failure == "list":
                        self.assertEqual({p.name for p in barrier.iterdir()}, {"listed-api", "listed-database"})
                        self.assertNotIn("GO_TEST_STARTED", result.stdout)
                    else:
                        groups = ["packages", "api"] + (["database"] if worker in (0, 4, 5) else [])
                        self.assertIn(f"GO_TEST_STARTED shard={worker} groups={','.join(groups)} plan_seconds=", result.stdout)
                        for group in groups:
                            self.assertIn("output-" + group, result.stdout)
                    if failure or worker not in (0, 4, 5):
                        self.assertFalse(receipt.exists())
                        continue
                    proof = json.loads(receipt.read_text())
                    part = (0, 4, 5).index(worker)
                    self.assertEqual(proof["index"], part)
                    self.assertEqual(proof["selected"], names[part::3])
                    self.assertEqual(proof["skipped"], [n for n in names[part::3] if n == "TestSkip"])
                    self.assertEqual(proof["seconds"], 12.5)
                    self.assertEqual(proof["attempt"], 2)

    def events(self, directory, lines):
        Path(directory, "go-test.jsonl").write_text("".join(json.dumps(e) + "\n" for e in lines))

    def test_api_execution_must_match_the_selected_slice(self):
        selected = ["TestA", "TestB", "ExampleC"]
        passed = [{"Package": API, "Test": t, "Action": "pass", "Elapsed": 1} for t in selected]
        subtest = [{"Package": API, "Test": "TestA/sub", "Action": "pass", "Elapsed": 1}]
        result = [{"Package": API, "Action": "pass", "Elapsed": 12.5}]
        with tempfile.TemporaryDirectory() as directory:
            race = SHARD._api_race_shard()
            self.events(directory, passed + subtest + result)
            self.assertEqual(race.completed_seconds(Path(directory), selected), 12.5)
            for bad in ([dict(event, Action="skip") for event in passed] + subtest + result,
                        passed[1:] + result,                     # a selected test never ran
                        passed + passed[:1] + result,
                        passed + [dict(subtest[0], Action="fail")] + result,
                        passed + [dict(passed[0], Test="TestZ")] + result,  # an unselected one did
                        passed,                                  # no package result
                        passed + [dict(result[0], Action="fail")]):
                with self.subTest(bad=len(bad)):
                    self.events(directory, bad)
                    with self.assertRaises(ValueError):
                        race.completed_seconds(Path(directory), selected)


if __name__ == "__main__":
    unittest.main()
