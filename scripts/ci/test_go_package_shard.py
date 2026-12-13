"""Package partitions cover the listing exactly once and refuse truncation."""
import importlib.util
import json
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


def api_inventory(n=50):
    tests = [f"TestRoute{i:03}" for i in range(n)] + ["ExampleRequest", "FuzzRoute", "TestČeský"]
    # `go test -list .` also prints benchmarks and a package summary line.
    return tests, "\n".join(reversed(tests)) + "\nBenchmarkRoute\nok  \t" + API + "\t0.1s\n"


class GoPackageShardTests(unittest.TestCase):
    def test_entrypoint_selects_shuffle_costs_without_splitting_packages(self):
        with patch.object(SHARD, 'run', return_value=0) as run:
            self.assertEqual(SHARD.main(['shuffle', '0', '3', '-shuffle=on']), 0)
            run.assert_called_once_with(0, 3, ['-shuffle=on'], split_api=False, profile='shuffle')
        with self.assertRaises(ValueError):
            SHARD.main(['shuffle', '0', '3', '--split-api'])

    def test_native_receipt_requires_all_terminal_package_events(self):
        cli = P + 'cmd/crewship'
        packages = [cli, *[P + f'internal/package{i}' for i in range(89)]]
        for result in ('success', 'missing', 'duplicate', 'failed'):
            with self.subTest(result=result), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                scripts = root / 'scripts/ci'
                scripts.mkdir(parents=True)
                (scripts / 'go-platform-costs.json').write_text(json.dumps({
                    'default_seconds': 1, 'platforms': {'linux-arm64': {cli: 50}},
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

                with patch.object(SHARD, 'ROOT', root), patch.dict(SHARD.os.environ, GITHUB_SHA='reviewed', GITHUB_RUN_ID='123'), \
                        patch.object(SHARD.subprocess, 'check_output', side_effect=['linux\narm64', 'reviewed', '\n'.join(packages)]), \
                        patch.object(SHARD.subprocess, 'run', side_effect=run):
                    if result == 'success':
                        self.assertEqual(SHARD.run_platform('linux-arm64', 0, 3), 0)
                        proof = json.loads(receipt.read_text())
                        self.assertTrue(proof['cli_build'])
                        self.assertEqual(proof['completed'], proof['selected'])
                        self.assertEqual(proof['run_id'], '123')
                    else:
                        with self.assertRaises((ValueError, subprocess.CalledProcessError)):
                            SHARD.run_platform('linux-arm64', 0, 3)
                        self.assertFalse(receipt.exists())

    def test_native_macos_requires_exact_parent_starts_results_and_both_processes(self):
        cli = P + "cmd/crewship"
        packages = [API, cli, *[P + f"internal/p{i}" for i in range(90)]]
        names, listing = api_inventory()
        flags = ["-count=1", "-timeout", "30m"]
        for result in ("success", "start missing", "parent missing", "package missing", "all skipped",
                       "api failed", "packages failed"):
            with self.subTest(result=result), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                scripts = root / "scripts/ci"
                scripts.mkdir(parents=True)
                (scripts / "go-platform-costs.json").write_text(json.dumps({
                    "default_seconds": 1, "platforms": {"macos-arm64": {cli: 50}},
                }))
                receipt = root / ".ci-results/platform-shard.json"
                receipt.parent.mkdir()
                receipt.write_text("{}")

                def start_api(args, **kwargs):
                    self.assertEqual(args[:-1], ["bash", "scripts/ci/go-test.sh", API, *flags, "-run"])
                    selected = sorted(n for n in names if re.fullmatch(args[-1], n))
                    self.assertEqual(selected, sorted(names)[:len(names) // 3])
                    starts = [dict(Package=API, Test=t, Action="run") for t in selected]
                    ends = [dict(Package=API, Test=t, Action="pass") for t in selected]
                    ends[0]["Action"] = "skip"
                    if result == "all skipped":
                        for end in ends:
                            end["Action"] = "skip"
                    if result == "start missing":
                        starts.pop()
                    if result == "parent missing":
                        ends.pop()
                    package = dict(Package=API, Action="pass", Elapsed=50)
                    directory = Path(kwargs["env"]["CI_RESULTS_DIR"])
                    self.events(directory, starts + ends + [package])
                    (directory / "timings.json").write_text(json.dumps(dict(skips=1, timings=[package])))
                    return Mock(wait=Mock(return_value=int(result == "api failed")))

                def run(args, **kwargs):
                    if args[0] == "go":
                        self.assertEqual(args, ["go", "build", "./cmd/crewship"])
                        return
                    self.assertEqual(args[-3:], flags)
                    self.assertNotIn(API, args)
                    assigned = args[2:-3]
                    if result == "package missing":
                        assigned.pop()
                    events = [dict(Package=p, Action="pass", Elapsed=1) for p in assigned]
                    directory = Path(kwargs["env"]["CI_RESULTS_DIR"])
                    self.events(directory, events)
                    (directory / "timings.json").write_text(json.dumps(dict(skips=2, timings=events)))
                    return Mock(returncode=int(result == "packages failed"))

                with patch.object(SHARD, "ROOT", root), patch.dict(SHARD.os.environ, GITHUB_SHA="reviewed", GITHUB_RUN_ID="123"), \
                        patch.object(SHARD.subprocess, "check_output", side_effect=["darwin\narm64", "reviewed", "\n".join(packages), listing]) as output, \
                        patch.object(SHARD.subprocess, "Popen", side_effect=start_api), \
                        patch.object(SHARD.subprocess, "run", side_effect=run):
                    if "missing" in result or result == "all skipped":
                        with self.assertRaises(ValueError):
                            SHARD.run_platform("macos-arm64", 0, 3)
                    else:
                        self.assertEqual(SHARD.run_platform("macos-arm64", 0, 3), int(result != "success"))
                    self.assertEqual(receipt.exists(), result == "success")
                    if result == "success":
                        self.assertEqual(output.call_args.args[0], ["go", "test", "./internal/api", "-list", "."])
                        proof = json.loads(receipt.read_text())
                        self.assertTrue(proof["cli_build"])
                        self.assertEqual(proof["inventory"], sorted(packages))
                        self.assertNotIn(API, proof["selected"])
                        self.assertEqual(proof["api"]["selected"], sorted(names)[:len(names) // 3])
                        self.assertEqual(proof["api"]["skipped"], [min(names)])
                        merged = json.loads((receipt.parent / "timings.json").read_text())
                        self.assertEqual(merged["skips"], 3)
                        self.assertEqual(merged["timings"][0]["Package"], API)

    def test_native_compact_slices_fit_when_literal_patterns_are_too_large(self):
        names = [f"TestRoute{i:05}_WithAnUnusuallyLongButValidGoTestName" for i in range(10500)]
        packages = [API, *[P + f"internal/p{i}" for i in range(90)]]
        _, _, inventory, slices = SHARD.split_plan(packages, "\n".join(names), 3, {}, 1, adjacent=True)
        helper = SHARD._api_race_shard()
        for selected in slices:
            self.assertGreater(len("|".join(selected)), helper.MAX_PATTERN_BYTES)
            self.assertLess(len(helper.selection_pattern(selected, inventory)), helper.MAX_PATTERN_BYTES)

    def weights(self):
        costs = json.loads(Path(__file__).with_name("general-race-costs.json").read_text())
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
        packages = sorted(set(weights) | {P + f"new/pkg{i}" for i in range(3)})
        tests, inventory = api_inventory()
        for count in (1, 2, 3, 5):
            with self.subTest(count=count):
                groups, totals, names, slices = SHARD.split_plan(packages, inventory, count, weights, default)
                self.assertEqual(len(groups), count)
                self.assertEqual(len(slices), count)
                # Every other package exactly once; internal/api never as a whole package.
                flat = [p for g in groups for p in g]
                self.assertEqual(sorted(flat), sorted(set(packages) - {API}))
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
        packages = sorted(set(weights))
        _, inventory = api_inventory()
        for listed, listing, count in [
            ([p for p in packages if p != API], inventory, 3),  # package vanished from go list
            (packages, "ok  \t" + API + "\t0.1s\n", 3),          # empty test inventory
            (packages, "TestOnly\n", 2),                          # a shard would run nothing
            (packages, "TestA\nTestA\nTestB\n", 2),               # duplicate parent
        ]:
            with self.subTest(listing=listing[:20], count=count), self.assertRaises(ValueError):
                SHARD.split_plan(listed, listing, count, weights, default)

    def test_split_refuses_flags_that_would_change_the_selection(self):
        # -run would silently intersect with the slice; -shuffle needs the
        # whole package for order-dependence coverage (go-shuffle keeps it).
        for extra in (["-run", "X"], ["-run=X"], ["-shuffle=on"], ["-shuffle", "on"], ["-skip", "X"], ["-list", "."],
                      ["--run=X"], ["-test.run=X"], ["-bench=."], ["-fuzz=F"], ["-tags=x"], ["-race"]):
            with self.subTest(extra=extra), patch.object(SHARD.subprocess, "run") as run, \
                    self.assertRaises(ValueError):
                SHARD.run(0, 3, ["-count=1", *extra], split_api=True)
            run.assert_not_called()

    def test_split_keeps_ordinary_flags(self):
        self.assertEqual([SHARD._flag(a) for a in ["-count=1", "-timeout", "-test.v", "--parallel=4"]],
                         ["-count", "-timeout", "-v", "-parallel"])

    def events(self, directory, lines):
        Path(directory, "go-test.jsonl").write_text("".join(json.dumps(e) + "\n" for e in lines))

    def test_api_execution_must_match_the_selected_slice(self):
        selected = ["TestA", "TestB", "ExampleC"]
        passed = [{"Package": API, "Test": t, "Action": "pass", "Elapsed": 1} for t in selected]
        subtest = [{"Package": API, "Test": "TestA/sub", "Action": "pass", "Elapsed": 1}]
        result = [{"Package": API, "Action": "pass", "Elapsed": 12.5}]
        with tempfile.TemporaryDirectory() as directory:
            self.events(directory, passed + subtest + result)
            self.assertEqual(SHARD.verify_api_execution(Path(directory), selected), 12.5)
            for bad in (passed[1:] + result,                     # a selected test never ran
                        passed + [dict(passed[0], Test="TestZ")] + result,  # an unselected one did
                        passed,                                  # no package result
                        passed + [dict(result[0], Action="fail")]):
                with self.subTest(bad=len(bad)):
                    self.events(directory, bad)
                    with self.assertRaises(ValueError):
                        SHARD.verify_api_execution(Path(directory), selected)


if __name__ == "__main__":
    unittest.main()
