"""Partition completeness, real runner evidence, failure propagation and budgets."""
import copy
from contextlib import redirect_stdout
import importlib.util
import io
import json
import os
from pathlib import Path
import re
import subprocess
import tempfile
import unittest
from unittest.mock import patch

ROOT = Path(__file__).resolve().parents[2]
SCRIPT = ROOT / 'scripts/ci/api-race-shard.py'
spec = importlib.util.spec_from_file_location('api_race_shard', SCRIPT)
shard = importlib.util.module_from_spec(spec)
spec.loader.exec_module(shard)

BINARY_BUILDERS = (
    'TestDocumentCreationSubmissionReplayThroughWebSocketAndBinary',
    'TestPrivateArtifactConversationAudienceThroughBinary',
    'TestDashboardDataEditShareThroughBinary',
    'TestRunScopeDocumentReach_DraftViewBinaryThroughSidecar',
)


def load_for(package):
    with patch.dict(os.environ, {'RACE_SHARD_PACKAGE': package}):
        module_spec = importlib.util.spec_from_file_location('race_shard_for_package', SCRIPT)
        module = importlib.util.module_from_spec(module_spec)
        module_spec.loader.exec_module(module)
        return module


class APIRaceShards(unittest.TestCase):
    def test_package_selection_defaults_to_api_and_accepts_only_module_packages(self):
        self.assertEqual(shard.PACKAGE_DIR, './internal/api')
        cli = load_for('github.com/crewship-ai/crewship/cmd/crewship')
        self.assertEqual((cli.PACKAGE, cli.PACKAGE_DIR), ('github.com/crewship-ai/crewship/cmd/crewship', './cmd/crewship'))
        for bad in ['github.com/other/repo/pkg', 'github.com/crewship-ai/crewship/../x', 'github.com/crewship-ai/crewship/a b', './internal/api']:
            with self.assertRaises(SystemExit):
                load_for(bad)

    def manifests(self, names=None):
        names = names or [f'TestRoute{i:03}' for i in range(81)] + ['ExampleRequest', 'FuzzRoute', 'TestČeský']
        inventory, partitions = shard.partition('\n'.join(reversed(names)) + '\nok package 0.1s\n', 4)
        return [{'index': i, 'count': 4, 'inventory_count': len(inventory),
                 'inventory_sha256': shard.fingerprint(inventory), 'selected': selected,
                 'seconds': 10, 'package': shard.PACKAGE, 'source_sha': 'a' * 40}
                for i, selected in enumerate(partitions)]

    def test_complete_disjoint_inventory_includes_new_tests_and_unicode(self):
        manifests = self.manifests()
        self.assertEqual(shard.validate_manifests(manifests, 4), (40, 84))
        for item in manifests:
            pattern = shard.selection_pattern(item['selected'])
            self.assertTrue(all(re.fullmatch(pattern, name) for name in item['selected']))
            self.assertFalse(re.fullmatch(pattern, item['selected'][0] + 'Extra'))
        expanded = self.manifests([f'TestNew{i}' for i in range(89)])
        self.assertEqual(shard.validate_manifests(expanded, 4)[1], 89)

    def test_api_binary_builds_share_anchor_without_changing_other_membership(self):
        anchor = 'TestDocumentCreationSubmissionReplayThroughWebSocketAndBinary'
        peer = 'TestPrivateArtifactConversationAudienceThroughBinary'
        names = sorted([anchor, peer] + [f'TestFiller{i}' for i in range(12)])
        for count in [1, 2, 3, 4]:
            with self.subTest(count=count):
                expected = [names[i::count] for i in range(count)]
                inventory, parts = shard.partition('\n'.join(names), count)
                self.assertEqual(inventory, names)
                self.assertEqual(sorted(n for part in parts for n in part), names)
                self.assertEqual(sum(part.count(peer) for part in parts), 1)
                anchor_index = next(i for i, part in enumerate(expected) if anchor in part)
                self.assertIn(peer, parts[anchor_index])
                for index, original in enumerate(expected):
                    self.assertEqual([n for n in parts[index] if n != peer],
                                     [n for n in original if n != peer])
                    self.assertEqual(parts[index], sorted(parts[index]))
                self.assertEqual(shard.partition('\n'.join(reversed(names)), count),
                                 (inventory, parts))

        self.assertEqual(shard.validate_manifests(self.manifests(names), 4)[1], len(names))
        result, manifest = self.invoke(inventory='\n'.join(names))
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn(anchor, manifest['selected'])
        self.assertIn(peer, manifest['selected'])

    def test_binary_affinity_absence_and_other_package_keep_round_robin(self):
        anchor = 'TestDocumentCreationSubmissionReplayThroughWebSocketAndBinary'
        peer = 'TestPrivateArtifactConversationAudienceThroughBinary'
        filler = [f'TestFiller{i}' for i in range(12)]
        for selected in [filler, filler + [anchor], filler + [peer]]:
            names = sorted(selected)
            self.assertEqual(shard.partition('\n'.join(reversed(names)), 4),
                             (names, [names[i::4] for i in range(4)]))
        cli = load_for('github.com/crewship-ai/crewship/cmd/crewship')
        names = sorted(filler + [anchor, peer])
        self.assertEqual(cli.partition('\n'.join(names), 4),
                         (names, [names[i::4] for i in range(4)]))

    def test_every_api_binary_builder_joins_the_anchor_shard(self):
        anchor, *peers = BINARY_BUILDERS
        names = sorted([anchor] + peers + [f'TestGroup{letter}{i}' for letter in 'ABCDEFGHRSTU' for i in range(9)])
        for adjacent in [False, True]:
            for count in [2, 3, 4, 6]:
                with self.subTest(adjacent=adjacent, count=count):
                    if adjacent:
                        expected = [names[i * len(names) // count:(i + 1) * len(names) // count] for i in range(count)]
                    else:
                        expected = [names[i::count] for i in range(count)]
                    inventory, parts = shard.partition('\n'.join(reversed(names)), count, adjacent=adjacent)
                    self.assertEqual(sorted(n for part in parts for n in part), names)
                    anchor_index = next(i for i, part in enumerate(parts) if anchor in part)
                    self.assertTrue(all(peer in parts[anchor_index] for peer in peers))
                    for index, original in enumerate(expected):
                        self.assertEqual([n for n in parts[index] if n not in peers],
                                         [n for n in original if n not in peers])
                        self.assertEqual(parts[index], sorted(parts[index]))

    def test_measured_eight_shards_cover_each_root_once_and_share_binary_builds(self):
        starts = json.loads(SCRIPT.with_name('api-race-cost-boundaries.json').read_text())['upper_starts']
        names = ['FuzzA', *starts, *BINARY_BUILDERS, 'TestSlugify']
        inventory, parts = shard.partition('\n'.join(names), 8, adjacent=True, boundaries=starts)
        self.assertEqual(len(parts), 8)
        self.assertCountEqual([name for part in parts for name in part], names)
        self.assertEqual([part[0] for part in parts[1:]], starts)
        self.assertTrue(any(set(BINARY_BUILDERS).issubset(part) for part in parts))
        for part in parts:
            pattern = shard.selection_pattern(part, inventory)
            self.assertEqual([name for name in inventory if re.fullmatch(pattern, name)], part)

    def test_upgrade_images_are_shared_only_in_eight_adjacent_api_shards(self):
        anchor = 'TestCredentialApproval_WaitingRequestAfterTheUpgrade'
        peers = {
            'TestComposioUpgrade_OwnKeyWithACopyNothingUses',
            'TestComposioUpgrade_RunsUseOnlyTheWorkspacesOwnKey',
            'TestComposioUpgrade_ServerKeyRecovery',
            'TestUpgradeChecksThePeopleLeftAgain',
            'TestUpgradeClosesTheChoiceAtOnce',
            'TestUpgradeCopiesAreIndependent',
            'TestUpgradeKeepsTheFirstChoiceToTheOwnersOfThatTime',
            'TestUpgradeLeavesTheConfiguredOwner',
            'TestUpgradeThatSuspendsTheLastAdministratorNamesNobodyElse',
            'TestUpgradeWithoutAWorkspaceStillWaitsForTheFirstOne',
        }
        starts = json.loads(SCRIPT.with_name('api-race-cost-boundaries.json').read_text())['upper_starts']
        names = sorted(['FuzzA', *starts, anchor, *peers, 'TestUpgradeOther', 'TestComposioUpgrade_Other'])
        inventory = '\n'.join(reversed(names))
        for count, adjacent, package in [(8, True, shard.PACKAGE), (6, True, shard.PACKAGE),
                                         (2, True, shard.PACKAGE), (8, False, shard.PACKAGE),
                                         (8, True, shard.BACKUP_PACKAGE)]:
            with self.subTest(count=count, adjacent=adjacent, package=package):
                boundaries = starts if adjacent and count == 8 else None
                roots, parts = shard.partition(inventory, count, adjacent=adjacent,
                                               boundaries=boundaries, package=package)
                self.assertEqual(roots, names)
                self.assertCountEqual([n for part in parts for n in part], names)
                if boundaries:
                    expected = [[n for n in names if sum(n >= b for b in starts) == i] for i in range(count)]
                    if package == shard.PACKAGE:
                        self.assertIn(anchor, expected[2])
                        expected = [sorted(set(part) - peers) for part in expected]
                        expected[2] = sorted(expected[2] + list(peers))
                elif adjacent:
                    expected = [names[i * len(names) // count:(i + 1) * len(names) // count] for i in range(count)]
                else:
                    expected = [names[i::count] for i in range(count)]
                self.assertEqual(parts, expected)

    def test_binary_affinity_cannot_silently_empty_a_shard(self):
        names = ['TestDocumentCreationSubmissionReplayThroughWebSocketAndBinary',
                 'TestPrivateArtifactConversationAudienceThroughBinary']
        with self.assertRaisesRegex(ValueError, 'empty'):
            shard.partition('\n'.join(names), 2)

    def test_invalid_empty_duplicate_inventory_and_argv_growth_fail(self):
        for inventory, count in [('', 4), ('TestOne', 4), ('TestOne\nTestOne', 1), ('TestOne', 0)]:
            with self.assertRaises(ValueError):
                shard.partition(inventory, count)
        names = ['Test' + 'a' * 40 + str(i) for i in range(7612)]
        _, two = shard.partition('\n'.join(names), 2)
        with self.assertRaisesRegex(ValueError, 'argv'):
            shard.selection_pattern(two[0])
        _, four = shard.partition('\n'.join(names), 4)
        self.assertTrue(all(len(shard.selection_pattern(part).encode()) < shard.MAX_PATTERN_BYTES for part in four))

    def test_adjacent_api_chunks_keep_all_roots_and_binary_affinity(self):
        anchor = 'TestDocumentCreationSubmissionReplayThroughWebSocketAndBinary'
        peer = 'TestPrivateArtifactConversationAudienceThroughBinary'
        names = sorted([anchor, peer] + [f'TestGroup{letter}{i}' for letter in 'ABCDEFGH' for i in range(9)])
        for count in [1, 2, 3, 4, 6]:
            expected = [names[i * len(names) // count:(i + 1) * len(names) // count] for i in range(count)]
            inventory, parts = shard.partition('\n'.join(reversed(names)), count, adjacent=True)
            self.assertEqual(inventory, names)
            self.assertEqual(sorted(n for part in parts for n in part), names)
            self.assertTrue(all(parts))
            anchor_index = next(i for i, part in enumerate(expected) if anchor in part)
            self.assertIn(peer, parts[anchor_index])
            for index, original in enumerate(expected):
                self.assertEqual([n for n in parts[index] if n != peer], [n for n in original if n != peer])
                pattern = shard.selection_pattern(parts[index], inventory)
                self.assertEqual({n for n in inventory if re.fullmatch(pattern, n)}, set(parts[index]))
        cli = load_for('github.com/crewship-ai/crewship/cmd/crewship')
        with self.assertRaises(ValueError):
            cli.partition('\n'.join(names), 3, adjacent=True)

    def test_compact_patterns_preserve_inventory_membership_and_prefix_terminals(self):
        names = ['ExampleČeský', 'FuzzRoute', 'TestA', 'TestAB', 'TestAC',
                 'TestB', 'TestBA', 'TestČeský', 'TestČeskýExtra']
        selections = [names, names[:1], names[2:4], names[3:5], names[5:7], names[7:8]]
        for selected in selections:
            pattern = shard.selection_pattern(selected, names)
            self.assertEqual({n for n in names if re.fullmatch(pattern, n)}, set(selected))
            self.assertEqual(shard.selection_pattern(list(reversed(selected)), list(reversed(names))), pattern)
        for selected, inventory in [([], names), (['TestAbsent'], names), (['TestA', 'TestA'], names), (['TestA'], names + ['TestA'])]:
            with self.assertRaises(ValueError):
                shard.selection_pattern(selected, inventory)
        # A newly observed matching parent is not silently added to expected.
        with tempfile.TemporaryDirectory() as temp:
            directory = Path(temp)
            events = [dict(Package=shard.PACKAGE, Action='pass', Test=name) for name in ['TestA', 'TestAdded']]
            events.append(dict(Package=shard.PACKAGE, Action='pass', Elapsed=1))
            (directory / 'go-test.jsonl').write_text('\n'.join(map(json.dumps, events)))
            with self.assertRaisesRegex(ValueError, 'do not match'):
                shard.completed_seconds(directory, ['TestA'])

    def test_real_go_testing_matcher_preserves_unicode_prefixes_and_all_subtests(self):
        names = ['TestA', 'TestAB', 'TestAC', 'TestČeský', 'TestČeskýExtra']
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            source = root / 'selection_test.go'
            source.write_text('package selection\nimport "testing"\n' + ''.join(
                f'func {name}(t *testing.T) {{ t.Run("nested/unicode-č", func(t *testing.T) {{}}) }}\n'
                for name in names))
            binary = root / 'selection.test'
            build = subprocess.run(['go', 'test', '-c', '-o', str(binary), str(source)],
                                   capture_output=True, text=True, timeout=120)
            self.assertEqual(build.returncode, 0, build.stderr)
            for selected in [names, ['TestA'], ['TestAB', 'TestAC'], ['TestČeský']]:
                pattern = shard.selection_pattern(selected, names)
                result = subprocess.run(['go', 'tool', 'test2json', '-p', 'selection', str(binary),
                                         '-test.v=test2json', '-test.count=1', '-test.run=' + pattern],
                                        capture_output=True, text=True, timeout=30)
                self.assertEqual(result.returncode, 0, result.stderr)
                events = [json.loads(line) for line in result.stdout.splitlines()]
                passed = {e['Test'] for e in events if e.get('Test') and e.get('Action') == 'pass'}
                self.assertEqual({name for name in passed if '/' not in name}, set(selected))
                for name in selected:
                    self.assertTrue(any(test.startswith(name + '/nested/') for test in passed))
                self.assertFalse(any(e.get('Action') in ('fail', 'skip') for e in events))

    def test_aggregate_rejects_missing_duplicate_overlap_and_partial_evidence(self):
        good = self.manifests()
        cases = [good[:-1], good + [good[0]]]
        for mutation in ['index', 'overlap', 'missing', 'hash', 'count', 'duration', 'package', 'sha']:
            items = copy.deepcopy(good)
            if mutation == 'index': items[0]['index'] = 1
            if mutation == 'overlap': items[0]['selected'][0] = items[1]['selected'][0]
            if mutation == 'missing': items[0]['selected'].pop()
            if mutation == 'hash': items[0]['inventory_sha256'] = 'bad'
            if mutation == 'count': items[0]['count'] = 2
            if mutation == 'duration': items[0]['seconds'] = float('nan')
            if mutation == 'package':
                for item in items: item['package'] = 'github.com/crewship-ai/crewship/cmd/crewship'
            if mutation == 'sha': items[0]['source_sha'] = 'b' * 40
            cases.append(items)
        for items in cases:
            with self.subTest(items=items), self.assertRaises(ValueError):
                shard.validate_manifests(items, 4)
        with self.assertRaisesRegex(ValueError, 'this revision'):
            shard.validate_manifests(good, 4, 'c' * 40)
        self.assertEqual(shard.validate_manifests(good, 4, 'a' * 40)[1], 84)

    def invoke(self, inventory='TestOne\nTestTwo\nTestThree\nTestFour', list_exit=0, test_exit=0, omit=False):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            fake = root / 'go'
            fake.write_text('''#!/usr/bin/env python3
import json, os, re, sys
if '-list' in sys.argv:
    assert '-race' in sys.argv
    print(os.environ['INVENTORY'])
    sys.exit(int(os.environ['LIST_EXIT']))
assert '-race' in sys.argv and '-count=1' in sys.argv
assert sys.argv[sys.argv.index('-timeout') + 1] == '4600s'
pattern = sys.argv[sys.argv.index('-run') + 1]
package = 'github.com/crewship-ai/crewship/internal/api'
selected = [n for n in os.environ['INVENTORY'].splitlines() if re.fullmatch(pattern, n)]
if os.environ['OMIT'] == 'true': selected = selected[:-1]
for name in selected:
    print(json.dumps({'Package': package, 'Test': name, 'Action': 'run'}))
    print(json.dumps({'Package': package, 'Test': name, 'Action': 'pass', 'Elapsed': .1}))
print(json.dumps({'Package': package, 'Action': 'pass', 'Elapsed': 1.5}))
sys.exit(int(os.environ['TEST_EXIT']))
''')
            fake.chmod(0o755)
            results = root / 'results'
            results.mkdir()
            (results / 'api-race-shard.json').write_text('{"stale_success": true}')
            env = dict(os.environ, PATH=f'{root}:' + os.environ['PATH'], INVENTORY=inventory,
                       LIST_EXIT=str(list_exit), TEST_EXIT=str(test_exit), OMIT=str(omit).lower(),
                       CI_RESULTS_DIR=str(results), GITHUB_STEP_SUMMARY=str(root / 'summary'))
            result = subprocess.run(['python3', str(SCRIPT), 'run', '0', '4', '4600'], env=env,
                                    capture_output=True, text=True)
            manifest = results / 'api-race-shard.json'
            return result, json.loads(manifest.read_text()) if manifest.exists() else None

    def test_real_wrapper_records_selected_execution(self):
        result, manifest = self.invoke()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(manifest['seconds'], 1.5)
        self.assertEqual(manifest['selected'], ['TestFour'])

    def test_enumeration_failure_test_failure_and_unexecuted_tests_fail(self):
        for args in [{'list_exit': 7}, {'test_exit': 9}, {'omit': True}]:
            result, manifest = self.invoke(**args)
            self.assertNotEqual(result.returncode, 0)
            self.assertIsNone(manifest)
        result, _ = self.invoke(test_exit=9)
        self.assertEqual(result.returncode, 9)

    def test_budget_is_summed_and_excess_fails_every_event(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            for manifest in self.manifests():
                directory = root / str(manifest['index'])
                directory.mkdir()
                (directory / 'api-race-shard.json').write_text(json.dumps(manifest))
            for event in (None, '', 'pull_request', 'merge_group', 'push', 'workflow_dispatch', 'schedule'):
                output = io.StringIO()
                with patch.dict(os.environ, GITHUB_STEP_SUMMARY=os.devnull, GITHUB_SHA='a' * 40), redirect_stdout(output):
                    if event is None:
                        os.environ.pop('GITHUB_EVENT_NAME', None)
                    else:
                        os.environ['GITHUB_EVENT_NAME'] = event
                    self.assertEqual(shard.report(root, 4, 20), 1)
                self.assertIn('::error::', output.getvalue())
                self.assertNotIn('::warning::', output.getvalue())
            output = io.StringIO()
            with patch.dict(os.environ, GITHUB_EVENT_NAME='push', GITHUB_STEP_SUMMARY=os.devnull, GITHUB_SHA='a' * 40), redirect_stdout(output):
                self.assertEqual(shard.report(root, 4, 100), 0)
            self.assertNotIn('::error::', output.getvalue())


    def test_explicit_alarm_is_the_limit_and_keeps_policy_and_coverage(self):
        # Four shards of 10 s: the measured baseline 30 s with the 1.6x rule
        # would alarm at 48 s; an explicit alarm replaces only that limit.
        def run(event, alarm, manifests=None):
            with tempfile.TemporaryDirectory() as temp:
                root = Path(temp)
                for manifest in manifests or self.manifests():
                    directory = root / str(manifest['index'])
                    directory.mkdir()
                    (directory / 'api-race-shard.json').write_text(json.dumps(manifest))
                output = io.StringIO()
                env = dict(GITHUB_EVENT_NAME=event, GITHUB_STEP_SUMMARY=os.devnull, GITHUB_SHA='a' * 40)
                if alarm is not None:
                    env['RACE_COMBINED_ALARM_SECONDS'] = alarm
                with patch.dict(os.environ, env), redirect_stdout(output):
                    if alarm is None:
                        os.environ.pop('RACE_COMBINED_ALARM_SECONDS', None)
                    return shard.report(root, 4, 30), output.getvalue()
        code, out = run('push', None)
        self.assertEqual(code, 0)
        self.assertIn('erosion alarm: 48s', out)
        code, out = run('push', '39')
        self.assertEqual(code, 1)
        self.assertIn('erosion alarm: 39s', out)
        for event in ('pull_request', 'merge_group', 'workflow_dispatch', ''):
            code, out = run(event, '39')
            self.assertEqual(code, 1)
            self.assertIn('::error::', out)
        for event in ('pull_request', 'merge_group', 'push', 'workflow_dispatch', ''):
            self.assertEqual(run(event, '40')[0], 0)
        for bad in ('', '29', '-5', '4.5e3', 'x'):
            with self.assertRaises(ValueError):
                run('push', bad)
        with patch.dict(os.environ):
            os.environ.pop('RACE_COMBINED_ALARM_SECONDS', None)
            self.assertEqual(shard.combined_alarm(2100), 3360)
        partial = self.manifests()[:-1]
        with self.assertRaises(ValueError):
            run('push', '5200', partial)

if __name__ == '__main__':
    unittest.main()
