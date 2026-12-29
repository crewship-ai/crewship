#!/usr/bin/env python3
import hashlib
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch
from plan import classify, changed_paths, craft_changed, full_matrix, release_changed
from verdict import (ALWAYS, CODE, CRAFT, FULL, GO, PARITY, failures, require_backup_coverage,
                     require_database_coverage, require_native_coverage, require_plain_coverage)
from parity import TESTS, missing_tests


def native_receipts(directory):
    prefix = 'github.com/crewship-ai/crewship/'
    cli, api = prefix + 'cmd/crewship', prefix + 'internal/api'
    inventory = [cli, api, *[f'{prefix}internal/package{i}' for i in range(88)]]
    names = ['ExampleAPI', 'FuzzAPI', 'TestA', 'TestAA']
    digest = hashlib.sha256('\n'.join(names).encode()).hexdigest()
    receipts = []
    for platform in ('linux-arm64', 'macos-arm64'):
        for index in range(3):
            packages = [p for p in inventory if p != api]
            selected = packages[index::3]
            identity = dict(source_sha="reviewed", run_id="123", attempt=2 if index == 2 else 1)
            receipt = dict(**identity, platform=platform, index=index, count=3, inventory=inventory,
                           selected=selected, completed=selected, cli_build=cli in selected)
            if index in (0, 2):
                receipt['api'] = dict(**identity, platform=platform, package=api, index=index // 2, count=2,
                                      inventory_count=4, inventory_sha256=digest, seconds=17,
                                      selected=names[index:index+2], skipped=[] if index else ['FuzzAPI'])
            folder = directory / f'native-coverage-{platform}-{index}-reviewed'
            folder.mkdir(parents=True)
            (folder / 'platform-shard.json').write_text(json.dumps(receipt))
            receipts.append(receipt)
    return receipts


def backup_receipts(directory):
    names = ['TestA', 'TestB']
    digest = hashlib.sha256('\n'.join(names).encode()).hexdigest()
    for index, name in enumerate(names):
        folder = directory / str(index)
        folder.mkdir(parents=True)
        receipt = dict(source_sha='reviewed', run_id='123', index=index, count=2,
                       package='github.com/crewship-ai/crewship/internal/backup',
                       inventory_count=len(names), inventory_sha256=digest, selected=[name], seconds=10)
        (folder / 'api-race-shard.json').write_text(json.dumps(receipt))


def database_receipts(directory):
    names = ['ExampleDB', 'FuzzDB', 'TestA', 'TestAA', 'TestB']
    digest = hashlib.sha256('\n'.join(names).encode()).hexdigest()
    for index, worker in enumerate((0, 4, 5)):
        folder = directory / f'go-test-{worker}-reviewed' / 'database'
        folder.mkdir(parents=True)
        receipt = dict(source_sha='reviewed', run_id='123', attempt=2 if worker == 4 else 1,
                       index=index, count=3, package='github.com/crewship-ai/crewship/internal/database',
                       inventory_count=len(names), inventory_sha256=digest, selected=names[index::3],
                       skipped=['FuzzDB'] if worker == 4 else [], seconds=710 + index)
        (folder / 'database-shard.json').write_text(json.dumps(receipt))


def api_receipts(directory):
    starts = json.loads(Path(__file__).with_name('api-test-cost-boundaries.json').read_text())['upper_starts']
    parts = [['TestA'], *[[name] for name in starts]]
    # The binary tests follow the anchor, even across a measured boundary.
    parts[2].extend(['TestDocumentCreationSubmissionReplayThroughWebSocketAndBinary',
                     'TestPrivateArtifactConversationAudienceThroughBinary'])
    names = sorted(name for part in parts for name in part)
    digest = hashlib.sha256('\n'.join(names).encode()).hexdigest()
    for index, selected in enumerate(parts):
        folder = directory / f'go-test-{index}-reviewed' / 'api'
        folder.mkdir(parents=True)
        row = dict(source_sha='reviewed', run_id='123', attempt=1, index=index, count=6,
                   package='github.com/crewship-ai/crewship/internal/api', inventory_count=len(names),
                   inventory_sha256=digest, selected=selected, skipped=[], seconds=1)
        (folder / 'api-shard.json').write_text(json.dumps(row))


class DatabaseCoverageTests(unittest.TestCase):
    def test_plain_api_needs_all_six_disjoint_parts(self):
        with tempfile.TemporaryDirectory() as tmp, patch.dict(os.environ, GITHUB_RUN_ATTEMPT='1'):
            directory = Path(tmp)
            api_receipts(directory)
            require_plain_coverage(directory, 'reviewed', '123', 'api', range(6))
            for path in directory.rglob('api-shard.json'):
                original = path.read_text()
                path.unlink()
                with self.assertRaises(ValueError):
                    require_plain_coverage(directory, 'reviewed', '123', 'api', range(6))
                path.write_text(original)
            last = directory / 'go-test-5-reviewed/api/api-shard.json'
            last.write_text(json.dumps(dict(json.loads(last.read_text()), selected=['Test0'])))
            with self.assertRaises(ValueError):
                require_plain_coverage(directory, 'reviewed', '123', 'api', range(6))

    def test_plain_api_rejects_all_skipped_and_swapped_parts(self):
        with tempfile.TemporaryDirectory() as tmp, patch.dict(os.environ, GITHUB_RUN_ATTEMPT='1'):
            directory = Path(tmp)
            api_receipts(directory)
            paths = sorted(directory.rglob('api-shard.json'))
            first, second = [json.loads(path.read_text()) for path in paths[:2]]
            paths[0].write_text(json.dumps({**first, 'skipped': first['selected']}))
            with self.subTest('all skipped'), self.assertRaises(ValueError):
                require_plain_coverage(directory, 'reviewed', '123', 'api', range(6))
            paths[0].write_text(json.dumps({**first, 'selected': second['selected']}))
            paths[1].write_text(json.dumps({**second, 'selected': first['selected']}))
            with self.subTest('swapped'), self.assertRaises(ValueError):
                require_plain_coverage(directory, 'reviewed', '123', 'api', range(6))

    def test_partial_rerun_requires_an_exact_cover_from_this_run_and_revision(self):
        with tempfile.TemporaryDirectory() as tmp, patch.dict(os.environ, GITHUB_RUN_ATTEMPT='2'):
            directory = Path(tmp)
            database_receipts(directory)
            require_database_coverage(directory, 'reviewed', '123')
            last = directory / 'go-test-5-reviewed/database/database-shard.json'
            row = json.loads(last.read_text())
            for change in (dict(index=1), dict(count=2), dict(run_id='456'), dict(source_sha='other'),
                           dict(attempt=0), dict(attempt=3), dict(inventory_sha256='different'),
                           dict(package='wrong'), dict(selected=[]), dict(selected=['FuzzDB']),
                           dict(selected=['TestB']), dict(skipped=['TestA', 'TestA']),
                           dict(skipped=['TestAA']), dict(seconds=0), dict(seconds=True)):
                last.write_text(json.dumps({**row, **change}))
                with self.subTest(change=change), self.assertRaises(ValueError):
                    require_database_coverage(directory, 'reviewed', '123')
            last.write_text('broken')
            with self.assertRaises(ValueError):
                require_database_coverage(directory, 'reviewed', '123')
            last.write_text(json.dumps(row))
            extra = directory / 'database-shard.json'
            extra.write_text(json.dumps(row))
            with self.assertRaises(ValueError):
                require_database_coverage(directory, 'reviewed', '123')
            extra.unlink()
            last.unlink()
            with self.assertRaises(ValueError):
                require_database_coverage(directory, 'reviewed', '123')


class BackupCoverageTests(unittest.TestCase):
    def test_exact_partition_and_workflow_identity(self):
        with tempfile.TemporaryDirectory() as tmp:
            directory = Path(tmp)
            backup_receipts(directory)
            require_backup_coverage(directory, 'reviewed', '123')
            last = directory / '1' / 'api-race-shard.json'
            receipt = json.loads(last.read_text())
            for change in (dict(index=0), dict(selected=['TestA']), dict(selected=['TestC']),
                           dict(run_id='456'), dict(source_sha='other'), dict(package='other')):
                last.write_text(json.dumps({**receipt, **change}))
                with self.subTest(change=change), self.assertRaises(ValueError):
                    require_backup_coverage(directory, 'reviewed', '123')
            last.unlink()
            with self.assertRaises(ValueError):
                require_backup_coverage(directory, 'reviewed', '123')


class NativeCoverageTests(unittest.TestCase):
    @patch.dict(os.environ, GITHUB_RUN_ATTEMPT='2')
    def test_reject_missing_duplicate_and_unexecuted_native_packages(self):
        with tempfile.TemporaryDirectory() as tmp:
            directory = Path(tmp)
            receipts = native_receipts(directory)
            inventory = receipts[0]['inventory']
            require_native_coverage(directory, "reviewed", "123")
            last = directory / 'native-coverage-macos-arm64-2-reviewed/platform-shard.json'
            for change in (
                dict(index=1), dict(completed=[]), dict(inventory=inventory[:-1]), dict(source_sha="other"),
                dict(completed={p: False for p in receipts[5]['selected']}),
                dict(selected={p: True for p in receipts[5]['selected']}),
                dict(selected=[False]), dict(completed=[1]), dict(cli_build=0),
                dict(selected=receipts[4]['selected'], completed=receipts[4]['selected']),
                dict(cli_build=True), dict(run_id="456"), dict(platform='linux-arm64'),
                dict(attempt=0), dict(attempt=3), dict(count=True), dict(api=None),
                dict(selected=receipts[5]['selected'] + [inventory[1]],
                     completed=receipts[5]['selected'] + [inventory[1]]),
            ):
                last.write_text(json.dumps({**receipts[5], **change}))
                with self.subTest(change=list(change)), self.assertRaises(ValueError):
                    require_native_coverage(directory, "reviewed", "123")
            last.unlink()
            with self.assertRaises(ValueError):
                require_native_coverage(directory, "reviewed", "123")

    @patch.dict(os.environ, GITHUB_RUN_ATTEMPT='2')
    def test_native_packages_require_real_names_even_when_receipts_agree(self):
        for invalid in ('', ' ', 'github.com/crewship-ai/crewship/', False, 1):
            with self.subTest(invalid=invalid), tempfile.TemporaryDirectory() as tmp:
                directory = Path(tmp)
                receipts = native_receipts(directory)
                original = receipts[0]['inventory'][-1]
                for row in receipts[:3]:
                    for field in ('inventory', 'selected', 'completed'):
                        row[field] = [invalid if p == original else p for p in row[field]]
                    folder = directory / f"native-coverage-linux-arm64-{row['index']}-reviewed"
                    (folder / 'platform-shard.json').write_text(json.dumps(row))
                with self.assertRaises(ValueError):
                    require_native_coverage(directory, 'reviewed', '123')

    @patch.dict(os.environ, GITHUB_RUN_ATTEMPT='2')
    def test_native_api_requires_the_two_assigned_halves_and_matching_owners(self):
        with tempfile.TemporaryDirectory() as tmp:
            directory = Path(tmp)
            receipts = native_receipts(directory)
            paths = [directory / f"native-coverage-{r['platform']}-{r['index']}-reviewed/platform-shard.json"
                     for r in receipts]
            # No Linux half may be missing, duplicated, wholly skipped, or
            # supplied by the other platform even when both inventories match.
            linux = receipts[2]
            for part in (None, receipts[0]['api'], receipts[5]['api'],
                         {**linux['api'], 'selected': receipts[0]['api']['selected']},
                         {**linux['api'], 'skipped': linux['api']['selected']}):
                paths[2].write_text(json.dumps({**linux, 'api': part}))
                with self.subTest(linux_part=part), self.assertRaises(ValueError):
                    require_native_coverage(directory, 'reviewed', '123')
            paths[2].write_text(json.dumps(linux))
            first, last = receipts[3]['api'], receipts[5]['api']
            for change in (dict(index=0), dict(count=3), dict(index=True), dict(package='other'),
                           dict(attempt=1), dict(source_sha='other'), dict(run_id='other'),
                           dict(inventory_count=3), dict(inventory_sha256='other'), dict(selected=[]),
                           dict(selected=first['selected']), dict(selected=['TestA', 'TestOther']),
                           dict(skipped=['TestA', 'TestA']), dict(skipped=['FuzzAPI']),
                           dict(skipped=last['selected']), dict(seconds=True), dict(seconds=0)):
                paths[5].write_text(json.dumps({**receipts[5], 'api': {**last, **change}}))
                with self.subTest(change=change), self.assertRaises(ValueError):
                    require_native_coverage(directory, 'reviewed', '123')
            # A disjoint union alone must not permit trading the two workers' assignments.
            paths[3].write_text(json.dumps({**receipts[3], 'api': {**first, 'selected': last['selected'], 'skipped': []}}))
            paths[5].write_text(json.dumps({**receipts[5], 'api': {**last, 'selected': first['selected']}}))
            with self.assertRaises(ValueError):
                require_native_coverage(directory, 'reviewed', '123')
            paths[3].write_text(json.dumps(receipts[3]))
            paths[5].write_text(json.dumps(receipts[5]))
            for i, change in [(0, {'api': first}), (1, {'api': first}), (4, {'api': first}), (3, {'cli_build': False}),
                              (1, {'attempt': 3}), (5, {'index': 0}),
                              (0, {'index': False}), (1, {'attempt': True}), (3, {'cli_build': 1})]:
                paths[i].write_text(json.dumps({**receipts[i], **change}))
                with self.subTest(worker=i, change=list(change)), self.assertRaises(ValueError):
                    require_native_coverage(directory, 'reviewed', '123')
                paths[i].write_text(json.dumps(receipts[i]))
            paths[3].rename(directory / 'platform-shard.json')
            with self.assertRaises(ValueError):
                require_native_coverage(directory, 'reviewed', '123')


class GateTests(unittest.TestCase):
    def test_api_bootstrap_cannot_be_missing_or_skipped_for_go_change(self):
        self.assertIn('go-race-api-template', GO)
        plan = {'code': 'true', 'go': 'true', 'release': 'true', 'craft': 'true', 'full': 'true', **{key: 'false' for key in PARITY.values()}}
        good = {name: {'result': 'success'} for name in ALWAYS | CODE | GO | CRAFT | {'release-rehearsal'}}
        good.update({name: {'result': 'skipped'} for name in PARITY})
        good['craft-packages']['outputs'] = {'shard': 'editors'}
        good['craft-concurrency']['outputs'] = {'shard': 'concurrency'}
        good['craft-demo']['outputs'] = {'first': '1/2', 'second': '2/2'}
        good['changes']['outputs'] = plan
        self.assertEqual(failures(good), [])
        for result in ['failure', 'cancelled', 'skipped']:
            bad = dict(good, **{'go-race-api-template': {'result': result}})
            self.assertTrue(any('go-race-api-template' in error for error in failures(bad)))
        del good['go-race-api-template']
        self.assertTrue(any('go-race-api-template' in error for error in failures(good)))

    def test_routing(self):
        for paths, expected in [
            (['docs/guide.mdx'], {'code': False, 'go': False, 'docs_inventory': True}),
            (['components/button.tsx', 'docs/guide.mdx'], {'code': True, 'go': False, 'docs_inventory': True}),
            (['internal/api/foo.go'], {'code': True, 'go': True}),
            (['internal/skills/bundled/tool/SKILL.md'], {'code': True, 'go': True}),
            (['pnpm-lock.yaml'], {'code': True, 'go': True}),
            (['.github/workflows/ci.yml'], {'code': True, 'go': True}),
            (['new-runtime/config.toml'], {'code': True, 'go': True}),
            # Release-note fragments are prose like CHANGELOG.md (#4751); only
            # top-level .md files count, anything else there is unknown input.
            (['changelog.d/4751-fragments.md'], {'code': False, 'go': False}),
            (['components/button.tsx', 'changelog.d/4751-fragments.md'], {'code': True, 'go': False}),
            (['changelog.d/nested/4751-fragments.md'], {'code': True, 'go': True}),
            (['changelog.d/4751-fragments.sh'], {'code': True, 'go': True}),
        ]:
            with self.subTest(paths=paths):
                self.assertEqual(classify(paths), {'docs_inventory': False, **expected, 'go_parity': False, 'frontend_parity': False})

    def test_documentation_allowlist_and_unknown_inputs(self):
        for path in ['docs/guide.md', 'docs/guide.mdx', 'docs/llms.txt',
                     'docs/images/example.png', 'docs/images/icon.svg',
                     'docs/images/example.webp', 'docs/images/example.JPG']:
            with self.subTest(path=path):
                self.assertEqual(classify([path]), {
                    'code': False, 'go': False, 'go_parity': False, 'frontend_parity': False,
                    'docs_inventory': path in {'docs/guide.md', 'docs/guide.mdx'},
                })
        for path in ['docs/config.json', 'docs/task.go', 'docs/example.ts',
                     'docs/workflow.yaml', 'docs/check.sh', 'docs/extensionless',
                     'docs/new.unknown', 'docs/guide.mdx.exe']:
            with self.subTest(path=path):
                self.assertTrue(classify([path])['go'])
                self.assertTrue(classify([path])['code'])

    def test_cross_language_parity_routing(self):
        for path in ['docs/configuration/providers.mdx', 'docs/configuration/artifacts.mdx',
                     'docs/api-reference/openapi.mdx',
                     'docs/guides/docker-socket-proxy.mdx', 'lib/crew-icons.ts',
                     'lib/colors.ts', 'lib/notification-categories.ts',
                     'components/features/admin/backups/backups-model.ts']:
            with self.subTest(path=path):
                plan = classify([path])
                self.assertFalse(plan['go'])
                self.assertTrue(plan['go_parity'])
        self.assertEqual(classify(['docs/api-reference/websocket.mdx']), {
            'code': False, 'go': False, 'go_parity': False, 'frontend_parity': True, 'docs_inventory': True,
        })
        # Mixed changes already run the full owning suite; do not add a
        # redundant parity lane or lose evidence when both docs change.
        plan = classify(['internal/api/example.go', 'docs/configuration/providers.mdx'])
        self.assertTrue(plan['go'])
        self.assertFalse(plan['go_parity'])
        plan = classify(['hooks/use-realtime.tsx', 'docs/api-reference/websocket.mdx'])
        self.assertTrue(plan['code'])
        self.assertFalse(plan['frontend_parity'])
        plan = classify(['docs/configuration/providers.mdx', 'docs/api-reference/websocket.mdx'])
        self.assertTrue(plan['go_parity'])
        self.assertTrue(plan['frontend_parity'])

    def test_telemetry_docs_and_cli_inventory_are_not_skipped(self):
        plan = classify(['docs/guides/chat-telemetry.mdx'])
        self.assertTrue(plan['frontend_parity'])
        self.assertTrue(plan['docs_inventory'])
        self.assertFalse(plan['code'])
        for path in ['docs/cli/commands.mdx', 'docs/api-reference/agents.mdx', 'CONTRIBUTING.md']:
            with self.subTest(path=path):
                plan = classify([path])
                self.assertTrue(plan['docs_inventory'])
                self.assertFalse(plan['go'])
        self.assertFalse(classify(['docs/images/icon.svg'])['docs_inventory'])
        self.assertFalse(classify(['README.md'])['docs_inventory'])
        self.assertFalse(classify(['docs/cli/commands.mdx', 'internal/api/example.go'])['docs_inventory'])

    def test_source_rename_to_docs_retains_deleted_input(self):
        # Exercise git, not an invented name-only list: rename detection
        # normally reports only the docs destination for unchanged content.
        with tempfile.TemporaryDirectory() as root:
            def git(*args):
                return subprocess.check_output(['git', '-C', root, *args], text=True).strip()
            git('init', '-q')
            git('config', 'user.name', 'CI routing test')
            git('config', 'user.email', 'ci-routing@example.test')
            Path(root, 'internal').mkdir()
            Path(root, 'internal/source.go').write_text('package source\n')
            git('add', '.')
            git('commit', '-qm', 'source')
            base = git('rev-parse', 'HEAD')
            Path(root, 'docs').mkdir()
            Path(root, 'internal/source.go').rename(Path(root, 'docs/example.md'))
            git('add', '-A')
            git('commit', '-qm', 'rename source to docs')
            head = git('rev-parse', 'HEAD')
            self.assertEqual(git('diff', '--find-renames', '--name-only', f'{base}...{head}'),
                             'docs/example.md')
            previous = os.getcwd()
            try:
                os.chdir(root)
                paths = changed_paths(base, head)
                self.assertEqual(set(paths), {'internal/source.go', 'docs/example.md'})
                self.assertTrue(classify(paths)['go'])
            finally:
                os.chdir(previous)

    def test_parity_verdict_requires_execution_only_when_planned(self):
        for name, flag in PARITY.items():
            for result in ['failure', 'cancelled', 'skipped', None]:
                needs = self.results('false', 'false')
                needs['changes']['outputs'][flag] = 'true'
                needs[name]['result'] = result
                self.assertTrue(failures(needs), (name, result))
            needs[name]['result'] = 'success'
            self.assertEqual(failures(needs), [])
            needs['changes']['outputs'][flag] = 'false'
            self.assertTrue(failures(needs))
            needs[name]['result'] = 'skipped'
            self.assertEqual(failures(needs), [])
            del needs[name]
            self.assertTrue(failures(needs))
            needs = self.results()
            del needs['changes']['outputs'][flag]
            self.assertTrue(failures(needs))

    def test_main_push_and_dispatch_keep_full_suites(self):
        with tempfile.TemporaryDirectory() as root:
            event = Path(root, 'event.json')
            event.write_text('{}')
            for name in ['push', 'workflow_dispatch']:
                output = Path(root, name + '.out')
                environment = {
                    **os.environ, 'GITHUB_EVENT_NAME': name,
                    'GITHUB_EVENT_PATH': str(event), 'GITHUB_OUTPUT': str(output),
                    'GITHUB_REF': 'refs/heads/main', 'PLAN_QUEUE_EVIDENCE': '1',
                }
                result = json.loads(subprocess.check_output(
                    ['python3', str(Path(__file__).with_name('plan.py'))],
                    env=environment, text=True,
                ))
                self.assertTrue(result['code'])
                self.assertTrue(result['go'])
                self.assertTrue(result['full'])
                self.assertEqual(result['release'], name == 'workflow_dispatch')
                self.assertTrue(result['craft'])
                self.assertFalse(result['go_parity'])
                self.assertFalse(result['frontend_parity'])
                self.assertFalse(result['docs_inventory'])

    def test_parity_named_execution_evidence(self):
        events = [
            {'Package': 'github.com/crewship-ai/crewship/' + path.removeprefix('./'),
             'Test': name, 'Action': 'pass'}
            for path, names in TESTS.items() for name in names
        ]
        self.assertEqual(missing_tests(events), [])
        for index in range(len(events)):
            self.assertTrue(missing_tests(events[:index] + events[index + 1:]))
            changed = [dict(event) for event in events]
            changed[index]['Action'] = 'skip'
            self.assertTrue(missing_tests(changed))
        self.assertTrue(missing_tests([]))

    def results(self, code='true', go='true'):
        needs = {n: {'result': 'success'} for n in ALWAYS | CODE | GO}
        needs['changes']['outputs'] = {'code': code, 'go': go, 'release': 'false', 'craft': 'false', 'full': 'true', 'go_parity': 'false', 'frontend_parity': 'false', 'docs_inventory': 'false'}
        needs.update({name: {'result': 'skipped'} for name in PARITY})
        needs['release-rehearsal'] = {'result': 'skipped'}
        needs.update({name: {'result': 'success' if code == 'true' else 'skipped'} for name in CRAFT})
        if code == 'true':
            needs['craft-packages']['outputs'] = {'shard': 'editors'}
            needs['craft-concurrency']['outputs'] = {'shard': 'concurrency'}
            needs['craft-demo']['outputs'] = {'first': '1/2', 'second': '2/2'}
        for n in CODE if code == 'false' else []:
            needs[n]['result'] = 'skipped'
        for n in GO if go == 'false' else []:
            needs[n]['result'] = 'skipped'
        return needs

    def test_release_rehearsal_is_required_when_planned(self):
        self.assertTrue(release_changed(['.goreleaser.yml']))
        self.assertTrue(release_changed(['packaging/crewship.service']))
        self.assertFalse(release_changed(['docs/guide.md']))
        needs = self.results()
        needs['changes']['outputs']['release'] = 'true'
        self.assertTrue(failures(needs))
        needs['release-rehearsal']['result'] = 'success'
        self.assertEqual(failures(needs), [])

    # Paths the gate drives through (#5362, #5365 review) and the inputs of the
    # retired craft-components-candidate.yml: each is code, so the gate runs.
    GATE_PATHS = [
        'components/features/pages/native-craft-editor-host.tsx', 'components/features/pages/native-craft-lease-bar.tsx',
        'components/features/pages/page-workbook.tsx', 'app/(dashboard)/pages/craft/editor/page.tsx',
        'lib/mooring/channel.ts', 'lib/workbooks/bridge.ts', 'lib/editor-lifecycle/use-leave-guard.ts', 'lib/api-fetch.ts',
        'hooks/use-realtime.ts', 'internal/server/security_headers.go', 'internal/server/craft_native.go',
        'internal/server/editor_origin.go', 'internal/server/editor_selfcheck.go', 'internal/api/craft_native_sessions.go',
        'internal/config/craft_native.go', 'cmd/crewship/cmd_admin_instance_applications.go',
        '.github/actions/setup-playwright-browser/action.yml', 'package.json', 'pnpm-lock.yaml',
        'e2e/acceptance/prd/env.ts', 'e2e/craft-packages/craft-package-gate.spec.ts', 'scripts/ci/craft-package-gate.sh',
        'playwright.craft-packages.config.ts',
        # craft-components-candidate.yml on.pull_request.paths
        '.github/workflows/release.yml', 'tools/craft-components/components.json', 'scripts/build-craft-components.py',
        'scripts/test_build_craft_components.py', 'scripts/build-mooring-runtime.py', 'mooring/build-tools.json',
        'scripts/check-craft-packages.sh', '.goreleaser.yml', 'Dockerfile', 'internal/craftassets/catalog.go',
        'internal/craftapps/policy.go', 'internal/craftengine/wasm.go', 'internal/editororigin/editororigin.go',
        'internal/server/craft_apps.go', 'internal/server/craft_apps_release_packages_test.go',
    ]

    def test_craft_gate_runs_with_every_code_change(self):
        self.assertEqual(CRAFT, {'craft-package', 'craft-compile', 'craft-join', 'craft-packages-build', 'craft-server', 'craft-packages', 'craft-concurrency', 'craft-demo'})
        for path in self.GATE_PATHS:
            self.assertTrue(classify([path])['code'], path)
        # A host-only change is code: both jobs must succeed although nothing is rebuilt.
        host = ['components/features/pages/native-craft-editor-host.tsx']
        self.assertFalse(craft_changed(host))
        needs = self.results()
        self.assertEqual(failures(needs), [])
        for name in CRAFT:
            for result in ['failure', 'cancelled', 'skipped', None]:
                bad = {k: dict(v) for k, v in needs.items()}
                bad[name]['result'] = result
                self.assertTrue(failures(bad), (name, result))
            bad = self.results()
            del bad[name]
            self.assertTrue(failures(bad), name)
        for job in ('craft-packages', 'craft-concurrency', 'craft-demo'):
            for key in needs[job]['outputs']:
                for wrong in ('', 'unexpected'):
                    bad = self.results()
                    bad[job]['outputs'][key] = wrong
                    self.assertTrue(failures(bad), (job, key, wrong))
        # Skipped only without code; a plan without the craft key fails closed.
        self.assertEqual(failures(self.results('false', 'false')), [])
        del needs['changes']['outputs']['craft']
        self.assertTrue(failures(needs))

    def test_craft_rebuild_inputs(self):
        for path in ['tools/craft-components/catalog.txt', 'tools/craft-components/patches/gridcraft-wasi.patch',
                     'scripts/build-craft-components.py', 'scripts/build-mooring-runtime.py', 'mooring/build-tools.json',
                     'scripts/check-craft-packages.sh', 'scripts/ci/craft-catalog-pins.sh', '.github/workflows/ci.yml',
                     'scripts/ci/plan.py', 'scripts/test_build_craft_components.py', '.github/workflows/release.yml']:
            self.assertTrue(craft_changed([path]), path)
            self.assertTrue(craft_changed(['scripts/ci/verdict.py', path]), path)
        guide = 'tools/craft-components/README.md'
        self.assertFalse(craft_changed([guide]))
        self.assertTrue(craft_changed([guide, 'tools/craft-components/catalog.txt']))
        self.assertTrue(craft_changed(['tools/craft-components/patches/README.md']))
        self.assertFalse(craft_changed(['components/button.tsx', 'docs/guide.mdx', 'internal/api/foo.go']))

    def craft_repo(self, root):
        def git(*args):
            return subprocess.check_output(['git', *args], cwd=root, text=True).strip()
        git('init', '-q')
        git('config', 'user.email', 'ci@example.invalid')
        git('config', 'user.name', 'CI')
        commits = {}
        for name, path, text in [('base', 'scripts/ci/verdict.py', '# original\n'), ('docs', 'README.md', 'b\n'),
                                 ('pins', 'tools/craft-components/catalog.txt', 'pins\n'),
                                 ('host', 'components/features/pages/native-craft-editor-host.tsx', 'host\n'),
                                 ('verdict', 'scripts/ci/verdict.py', '# updated\n')]:
            Path(root, path).parent.mkdir(parents=True, exist_ok=True)
            Path(root, path).write_text(text)
            git('add', '.')
            git('commit', '-qm', name)
            commits[name] = git('rev-parse', 'HEAD')
        return commits

    def run_plan(self, root, name, event):
        # Inside .git: never part of a later commit's diff.
        event_path, output = Path(root, '.git', 'event.json'), Path(root, '.git', 'out')
        event_path.write_text(json.dumps(event))
        return json.loads(subprocess.check_output(
            ['python3', str(Path(__file__).with_name('plan.py'))], cwd=root, text=True,
            env={**os.environ, 'GITHUB_EVENT_NAME': name, 'GITHUB_EVENT_PATH': str(event_path), 'GITHUB_OUTPUT': str(output)}))

    def test_pull_request_and_merge_group_plan_craft_from_their_diff(self):
        with tempfile.TemporaryDirectory() as root:
            c = self.craft_repo(root)
            for name, wrap in [('pull_request', lambda b, h: {'pull_request': {'base': {'sha': b}, 'head': {'sha': h}, 'labels': []}}),
                               ('merge_group', lambda b, h: {'merge_group': {'base_sha': b, 'head_sha': h}})]:
                pins = self.run_plan(root, name, wrap(c['docs'], c['pins']))
                self.assertTrue(pins['craft'], name)
                self.assertTrue(pins['code'], name)
                host = self.run_plan(root, name, wrap(c['pins'], c['host']))
                # Nothing to rebuild, but the host changed: the gate jobs are planned with code.
                self.assertFalse(host['craft'], name)
                self.assertTrue(host['code'], name)
                verdict = self.run_plan(root, name, wrap(c['host'], c['verdict']))
                self.assertFalse(verdict['craft'], name)
                self.assertTrue(all(verdict[k] for k in ('full', 'code', 'go', 'release')), name)
                docs = self.run_plan(root, name, wrap(c['base'], c['docs']))
                self.assertFalse(docs['craft'] or docs['code'], name)

    def test_craft_uses_merge_base_for_independent_jobs_and_keeps_all_gates(self):
        with tempfile.TemporaryDirectory() as root:
            self.craft_repo(root)
            path = Path(root, '.github/workflows/ci.yml')
            path.parent.mkdir(parents=True)

            def git(*args):
                return subprocess.check_output(['git', *args], cwd=root, text=True).strip()

            def commit(text, parent):
                path.write_text(text)
                git('add', '.')
                return git('commit-tree', git('write-tree'), '-m', 'workflow', '-p', parent)

            workflow = ('jobs:\n  go-lint:\n    timeout-minutes: 10\n'
                        '  managed-environments:\n    name: managed\n'
                        '  playwright-pr:\n    name: browser\n'
                        '  craft-packages:\n    name: craft\n')
            base = commit(workflow, 'HEAD')
            advanced = commit(workflow.replace('name: craft', 'name: updated'), base)
            head = commit(workflow.replace('10', '20').replace('name: managed', 'name: service')
                          .replace('name: browser', 'name: restart'), base)
            for name, event in [
                ('pull_request', {'pull_request': {'base': {'sha': advanced}, 'head': {'sha': head}}}),
                ('merge_group', {'merge_group': {'base_sha': base, 'head_sha': head}}),
                ('push', {'before': base, 'after': head}),
            ]:
                result = self.run_plan(root, name, event)
                self.assertFalse(result['craft'], name)
                self.assertTrue(result['full'] and result['code'] and result['go'], name)
            self.assertTrue(self.run_plan(root, 'push', {'before': base, 'after': advanced})['craft'])

    def test_uncertain_or_related_workflow_edits_force_a_craft_rebuild(self):
        from unittest.mock import patch
        ci = '.github/workflows/ci.yml'
        original = b'jobs:\n  go-lint: {name: lint}\n  craft-packages-build: {name: build}\n'
        for variant in [
            original.replace(b'name: build', b'name: changed'),
            b'env: {RUST: changed}\n' + original,
            original + b'  unknown: {name: new}\n',
            original + b'  go-lint: {name: duplicate}\n',
            original.replace(b'{name: lint}', b'&shared {name: lint}'),
            b'jobs: [',
        ]:
            with self.subTest(variant=variant), patch('plan.subprocess.check_output',
                                                       side_effect=['base\n', original, variant]):
                self.assertTrue(craft_changed([ci], 'base', 'head'))
        with patch.dict('sys.modules', yaml=None):
            self.assertTrue(craft_changed([ci], 'base', 'head'))
        with patch('plan.subprocess.check_output', side_effect=OSError):
            self.assertTrue(craft_changed([ci], 'base', 'head'))
        with patch('plan.subprocess.check_output', side_effect=AssertionError):
            self.assertTrue(craft_changed([ci, 'tools/craft-components/catalog.txt'], 'base', 'head'))

    def test_push_plans_craft_from_its_diff(self):
        with tempfile.TemporaryDirectory() as root:
            c = self.craft_repo(root)
            plan = lambda name, event: self.run_plan(root, name, event)
            # A computable push diff decides; the other suites of a push stay complete.
            quiet = plan('push', {'before': c['base'], 'after': c['docs']})
            self.assertFalse(quiet['craft'])
            self.assertTrue(quiet['code'] and quiet['go'] and quiet['full'])
            self.assertTrue(plan('push', {'before': c['docs'], 'after': c['pins']})['craft'])
            self.assertTrue(plan('push', {'before': c['base'], 'after': c['pins']})['craft'])
            self.assertFalse(plan('push', {'before': c['pins'], 'after': c['host']})['craft'])
            verdict = plan('push', {'before': c['host'], 'after': c['verdict']})
            self.assertFalse(verdict['craft'])
            self.assertTrue(verdict['full'] and verdict['code'] and verdict['go'])
            # No computable diff: a new branch, a forced push, an unknown commit, a dispatch.
            for name, event in [('push', {'before': '0' * 40, 'after': c['docs']}),
                                ('push', {'before': c['base'], 'after': c['docs'], 'forced': True}),
                                ('push', {'before': 'f' * 40, 'after': c['docs']}),
                                ('push', {'after': c['docs']}),
                                ('push', {}),
                                ('workflow_dispatch', {'before': c['base'], 'after': c['docs']})]:
                self.assertTrue(plan(name, event)['craft'], (name, event))

    # The host side of the packaged editors (#5362: #5134's bug was in the host, not
    # in a package). Globs are enumerated from the checkout at test time, so a new file
    # of a family is covered without editing this list.
    HOST_FAMILIES = {
        'native craft host': ['components/features/pages/native-craft-*.tsx'],
        'wordcraft host': ['components/features/pages/wordcraft-editor-host.tsx'],
        # channel.ts defines verifyEditorHello; the native port and the workbook bridge call it.
        'hello verification': ['lib/mooring/channel.ts', 'lib/mooring/native-editor-port.ts', 'lib/workbooks/bridge.ts'],
        # createEditorFrame builds the sandboxed iframe; nativeCraftFrameURL (in the
        # native host above) builds its URL; the server serves the editor origin.
        'frame embedding': ['components/features/pages/workbook-editor-host.tsx', 'internal/server/editor_origin.go'],
        'editor origin': ['internal/editororigin/**', 'internal/server/editor_selfcheck.go', 'internal/server/security_headers.go'],
        'editor assets': ['internal/craftassets/**'],
        'native server': ['internal/server/craft_native.go'],
        'native api': ['internal/api/craft_native_*.go'],
    }

    def host_paths(self):
        root = Path(__file__).resolve().parents[2]
        families = {}
        for family, specs in self.HOST_FAMILIES.items():
            paths = subprocess.check_output(['git', 'ls-files', '-z', '--', *specs], cwd=root, text=True).split('\0')
            families[family] = sorted(p for p in paths if p)
            # Every spec must match: a renamed or moved family must not drop out silently.
            for spec in specs:
                self.assertTrue(subprocess.check_output(['git', 'ls-files', '--', spec], cwd=root, text=True).strip(), spec)
        return families

    def assert_gate_required(self, plan, why):
        self.assertTrue(plan['code'], why)
        needs = self.results()
        needs['changes']['outputs'] = {k: str(v).lower() for k, v in plan.items()}
        for name in sorted(CRAFT):
            bad = {k: dict(v) for k, v in needs.items()}
            bad[name]['result'] = 'skipped'
            self.assertIn(f'{name}: expected success, got skipped', failures(bad), (why, name))

    def test_gate_runs_when_the_host_changes(self):
        families = self.host_paths()
        with tempfile.TemporaryDirectory() as root:
            def git(*args):
                return subprocess.check_output(['git', *args], cwd=root, text=True).strip()
            git('init', '-q')
            git('config', 'user.email', 'ci@example.invalid')
            git('config', 'user.name', 'CI')
            Path(root, 'README.md').write_text('base\n')
            git('add', '.')
            git('commit', '-qm', 'base')
            before = git('rev-parse', 'HEAD')
            events = [('pull_request', lambda b, h: {'pull_request': {'base': {'sha': b}, 'head': {'sha': h}, 'labels': []}}),
                      ('merge_group', lambda b, h: {'merge_group': {'base_sha': b, 'head_sha': h}}),
                      ('push', lambda b, h: {'before': b, 'after': h})]
            for family, paths in families.items():
                for path in paths:
                    # One commit that touches only this host file.
                    Path(root, path).parent.mkdir(parents=True, exist_ok=True)
                    Path(root, path).write_text(f'{path}\n')
                    git('add', '.')
                    git('commit', '-qm', path)
                    after = git('rev-parse', 'HEAD')
                    for name, wrap in events:
                        self.assert_gate_required(self.run_plan(root, name, wrap(before, after)), (family, path, name))
                    before = after

    def test_all_actual_mooring_lane_cannot_be_missing_or_not_executed(self):
        self.assertIn('mooring-actual', CODE)
        for result in ['failure', 'cancelled', 'skipped', None]:
            needs = self.results()
            needs['mooring-actual']['result'] = result
            self.assertTrue(failures(needs), result)
        needs = self.results()
        del needs['mooring-actual']
        self.assertTrue(failures(needs))

    def test_mooring_requires_actual_success_for_code_changes(self):
        self.assertIn('mooring', CODE)
        for result in ['failure', 'cancelled', 'skipped', None]:
            needs = self.results()
            needs['mooring']['result'] = result
            self.assertTrue(failures(needs), result)
        needs = self.results()
        del needs['mooring']
        self.assertTrue(failures(needs))

    def test_valid_plans(self):
        for code, go in [('true', 'true'), ('true', 'false'), ('false', 'false')]:
            self.assertEqual(failures(self.results(code, go)), [])

    def test_fail_closed(self):
        for name in ALWAYS | CODE | GO:
            for result in ['failure', 'cancelled', 'skipped', None]:
                needs = self.results()
                needs[name]['result'] = result
                self.assertTrue(failures(needs), (name, result))
            needs = self.results()
            del needs[name]
            self.assertTrue(failures(needs))
        self.assertTrue(failures({}))

    # ── #4752: expensive lanes run in the merge queue, not twice per PR ──
    EXPENSIVE = {'go-platforms', 'go-race', 'go-race-backup', 'go-race-cli-shards', 'go-race-cli',
                 'go-race-api-template', 'go-race-api-shards', 'go-race-api',
                 'cli-subprocess-race', 'go-shuffle', 'mooring-actual'}

    def test_reduced_matrix_is_exactly_the_expensive_lanes(self):
        self.assertEqual(FULL, self.EXPENSIVE)
        self.assertLessEqual(FULL, GO | CODE)
        # Representative evidence stays on every pull request.
        for name in ['go', 'go-test', 'go-lint', 'frontend', 'frontend-test', 'frontend-test-shards',
                     'mooring', 'binary', 'image', 'harness-pr', 'playwright-pr', 'managed-environments']:
            self.assertNotIn(name, FULL)

    def test_full_matrix_routing(self):
        for event in ['merge_group', 'push', 'workflow_dispatch', None, 'pull_request_target']:
            with self.subTest(event=event):
                self.assertTrue(full_matrix(event, ['internal/api/foo.go'], []))
        self.assertFalse(full_matrix('pull_request', ['internal/api/foo.go'], []))
        self.assertFalse(full_matrix('pull_request', ['components/a.tsx'], ['skip-changelog']))
        self.assertTrue(full_matrix('pull_request', ['internal/api/foo.go'], ['full-ci']))
        for path in ['.github/workflows/ci.yml', 'scripts/ci/verdict.py', '.github/actions/setup-go-embed/action.yml',
                     'go.mod', 'go.sum', 'pnpm-lock.yaml', 'Dockerfile']:
            with self.subTest(path=path):
                self.assertTrue(full_matrix('pull_request', [path], []))

    def test_plan_reads_pull_request_labels(self):
        with tempfile.TemporaryDirectory() as root:
            def git(*args):
                return subprocess.check_output(['git', '-C', root, *args], text=True).strip()
            git('init', '-q')
            git('config', 'user.name', 'CI routing test')
            git('config', 'user.email', 'ci-routing@example.test')
            Path(root, 'internal').mkdir()
            Path(root, 'internal/a.go').write_text('package a\n')
            git('add', '.')
            git('commit', '-qm', 'base')
            base = git('rev-parse', 'HEAD')
            Path(root, 'internal/a.go').write_text('package a\n// change\n')
            git('commit', '-qam', 'head')
            head = git('rev-parse', 'HEAD')
            for labels, expected in [([], False), ([{'name': 'ci/cd'}], False), ([{'name': 'full-ci'}], True)]:
                event = Path(root, 'event.json')
                event.write_text(json.dumps({'pull_request': {'base': {'sha': base}, 'head': {'sha': head}, 'labels': labels}}))
                output = Path(root, 'out')
                result = json.loads(subprocess.check_output(
                    ['python3', str(Path(__file__).with_name('plan.py'))], cwd=root, text=True,
                    env={**os.environ, 'GITHUB_EVENT_NAME': 'pull_request',
                         'GITHUB_EVENT_PATH': str(event), 'GITHUB_OUTPUT': str(output)}))
                self.assertIs(result['full'], expected, labels)
                self.assertIn(f'full={str(expected).lower()}', output.read_text())

    def test_pull_request_may_skip_only_the_expensive_lanes(self):
        needs = self.results()
        needs['changes']['outputs']['full'] = 'false'
        for name in FULL:
            needs[name]['result'] = 'skipped'
        self.assertEqual(failures(needs, 'pull_request'), [])
        # Everything outside the expensive set is still required on the PR.
        for name in (ALWAYS | CODE | GO) - FULL:
            for result in ['failure', 'cancelled', 'skipped', None]:
                bad = {k: dict(v) for k, v in needs.items()}
                bad[name]['result'] = result
                self.assertTrue(failures(bad, 'pull_request'), (name, result))
        # A reduced plan does not tolerate a failed expensive lane that ran.
        for name in FULL:
            bad = {k: dict(v) for k, v in needs.items()}
            bad[name]['result'] = 'failure'
            self.assertTrue(failures(bad, 'pull_request'), name)

    def test_merge_queue_fails_closed_on_reduced_or_skipped_matrix(self):
        for event in ['merge_group', 'push', 'workflow_dispatch', None]:
            reduced = self.results()
            reduced['changes']['outputs']['full'] = 'false'
            reduced['changes']['outputs']['queue_run'] = '42'
            for name in FULL:
                reduced[name]['result'] = 'skipped'
            self.assertTrue(failures(reduced, event), event)
            for name in FULL:
                for result in ['failure', 'cancelled', 'skipped', None]:
                    needs = self.results()
                    needs[name]['result'] = result
                    self.assertTrue(failures(needs, event), (event, name, result))
                needs = self.results()
                del needs[name]
                self.assertTrue(failures(needs, event), (event, name))
            self.assertEqual(failures(self.results(), event), [])
        for value in [None, '', 'yes']:
            needs = self.results()
            if value is None:
                del needs['changes']['outputs']['full']
            else:
                needs['changes']['outputs']['full'] = value
            self.assertTrue(failures(needs, 'pull_request'), value)
            self.assertTrue(failures(needs, 'merge_group'), value)

    def test_verdict_entrypoint_without_event_name_fails_closed(self):
        # The script must not assume a pull_request when the runner omits
        # GITHUB_EVENT_NAME: a reduced plan then fails the CI Result.
        reduced = self.results()
        reduced['changes']['outputs']['full'] = 'false'
        for name in FULL:
            reduced[name]['result'] = 'skipped'
        script = Path(__file__).with_name('verdict.py')
        env = {k: v for k, v in os.environ.items() if k != 'GITHUB_EVENT_NAME'}
        with tempfile.TemporaryDirectory() as tmp:
            native_receipts(Path(tmp) / '.ci-native-platforms')
            backup_receipts(Path(tmp) / '.ci-backup-race')
            database_receipts(Path(tmp) / 'ci-database-tests')
            api_receipts(Path(tmp) / 'ci-database-tests')
            env.update(GITHUB_SHA='reviewed', GITHUB_RUN_ID='123', GITHUB_RUN_ATTEMPT='2', RUNNER_TEMP=tmp)
            for event, needs, code in [(None, reduced, 1), ('merge_group', reduced, 1),
                                       ('merge_group', self.results(), 0), ('push', self.results(), 0),
                                       ('pull_request', reduced, 0), (None, self.results(), 0)]:
                run_env = dict(env, CI_NEEDS=json.dumps(needs))
                if event:
                    run_env['GITHUB_EVENT_NAME'] = event
                result = subprocess.run(['python3', str(script)], cwd=tmp, env=run_env, capture_output=True, text=True)
                self.assertEqual(result.returncode, code, (event, result.stdout))
                if code == 0:
                    self.assertIn('4 passed, 1 skipped, slowest shard 712.000s', result.stdout)
            # A reduced PR still needs the receipts. A planned Go skip does not.
            (Path(tmp) / 'ci-database-tests/go-test-4-reviewed/database/database-shard.json').unlink()
            for needs, code in [(reduced, 1), (self.results(go='false'), 0)]:
                run_env = dict(env, CI_NEEDS=json.dumps(needs), GITHUB_EVENT_NAME='pull_request')
                result = subprocess.run(['python3', str(script)], cwd=tmp, env=run_env, capture_output=True, text=True)
                self.assertEqual(result.returncode, code, result.stdout)


if __name__ == '__main__':
    unittest.main()
