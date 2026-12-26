import contextlib
import io
import json
import os
import re
import sys
import threading
import time
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import Mock, call, patch

import preflight


class Preflight(unittest.TestCase):
    def test_changelog_guard_checks_the_selected_base_without_pr_exemptions(self):
        def git(*args):
            return subprocess.check_output(['git', *args], text=True).strip()

        with tempfile.TemporaryDirectory() as tmp, contextlib.chdir(tmp):
            git('init', '-q', '-b', 'main')
            git('config', 'user.name', 'Fixture')
            git('config', 'user.email', 'fixture@example.invalid')
            workflow = Path('.github/workflows/changelog-guard.yml')
            workflow.parent.mkdir(parents=True)
            workflow.write_bytes((preflight.ROOT / workflow).read_bytes())
            Path('CHANGELOG.md').write_text('## [Unreleased]\n')
            git('add', '.')
            git('commit', '-qm', 'base')
            base = git('rev-parse', 'HEAD')
            Path('app').mkdir()
            Path('app/page.tsx').write_text('export default function Page() { return null }')
            git('add', 'app')
            git('commit', '-qm', 'visible')
            git('update-ref', 'refs/remotes/origin/main', 'HEAD')
            with patch.dict('os.environ', PR_ACTOR='dependabot[bot]', HAS_SKIP_LABEL='true'):
                with self.assertRaisesRegex(ValueError, 'changelog[.]d/<PR-number>-<slug>[.]md'):
                    preflight.changelog_guard(base)
            Path('changelog.d').mkdir()
            Path('changelog.d/123-page.md').write_text('- Add a page.\n')
            git('add', 'changelog.d')
            git('commit', '-qm', 'note')
            preflight.changelog_guard(base)
            workflow.write_text('jobs: {}')
            with self.assertRaisesRegex(ValueError, 'differs from the local workflow'):
                preflight.changelog_guard(base)

    def test_reverse_edge_including_test_imports_stops_after_one_hop(self):
        graph = {'a': set(), 'b': {'repo/a'}, 'c': {'repo/b'}, 'test': {'repo/a'}}
        self.assertEqual(preflight.packages(['a/old.go', 'a/new_test.go'], graph, 'repo'),
                         ({'a'}, {'b', 'test'}))
        del graph['a']
        self.assertEqual(preflight.packages(['a/old.go'], graph, 'repo'), (set(), {'b', 'test'}))

    def test_shell_uses_workflow_not_a_test_filename_glob(self):
        workflow = """jobs:
  shell:
    steps:
      - run: bash scripts/new-check.sh
      - run: |
          set -euo pipefail
          python3 scripts/example_test.py
  browser:
    steps:
      - run: bash scripts/browser-test.sh
"""
        self.assertEqual(preflight.shell_commands(workflow),
                         [['bash', 'scripts/new-check.sh'], ['python3', 'scripts/example_test.py']])
        with self.assertRaises(ValueError):
            preflight.shell_commands(workflow.replace('new-check.sh', 'new-check.sh && true'))

    def test_linux_runs_every_shell_script_and_other_hosts_only_defer_known_scripts(self):
        commands = preflight.shell_commands(Path('.github/workflows/ci.yml').read_text())
        self.assertLessEqual(set(preflight.LINUX_SCRIPTS), {args[1] for args in commands})
        commands.append(['bash', 'scripts/new-check.sh'])
        for platform in ('linux', 'darwin'):
            with self.subTest(platform=platform):
                checks = Mock(spec=preflight.Checks)
                preflight.run_shell(checks, commands, platform)
                deferred = {} if platform == 'linux' else preflight.LINUX_SCRIPTS
                self.assertCountEqual(checks.command.call_args_list,
                                      [call('actionlint' if args[0] == 'go' else args[1], args)
                                       for args in commands if args[1] not in deferred])
                self.assertCountEqual(checks.record.call_args_list,
                                      [call(path, 'CI', detail='Linux only, not run: ' + reason)
                                       for path, reason in deferred.items()])

    def test_shell_accounts_for_remote_and_unmapped_steps(self):
        workflow = Path('.github/workflows/ci.yml').read_text()
        checks = Mock(spec=preflight.Checks)
        commands = preflight.shell_inventory(checks, workflow)
        self.assertEqual(commands[0], ['bash', 'scripts/skip-budget.sh'])
        self.assertIn(['python3', 'scripts/api-contract/restricted_fixture_test.py'], commands)
        self.assertEqual([c.kwargs['detail'] for c in checks.record.call_args_list],
                         ['GitHub CODEOWNERS API', 'GitHub runner module cache setup'])
        with self.assertRaisesRegex(ValueError, 'skip-budget'):
            preflight.shell_inventory(checks, workflow.replace('bash scripts/skip-budget.sh', 'bash scripts/other.sh'))

    def test_shell_reviews_action_inputs_and_environment(self):
        import yaml
        doc = yaml.safe_load(Path('.github/workflows/ci.yml').read_text())
        for step in doc['jobs']['shell']['steps']:
            for key in ('with', 'env'):
                for field in step.get(key, {}):
                    with self.subTest(field=field), patch.dict(step[key], {field: 'changed'}), \
                            self.assertRaisesRegex(ValueError, 'Shell'):
                        preflight.shell_commands(yaml.safe_dump(doc))

    def test_graph_error_preserves_failed_package_and_selection_diagnostic(self):
        checks = preflight.Checks()
        log = io.StringIO()
        with patch.object(preflight, 'output', return_value='darwin'), \
                patch.object(preflight, 'go_graph', side_effect=[
                    ('m', {'pkg': []}), FileNotFoundError('missing Linux graph')]), \
                patch.object(checks, 'go_tests', side_effect=RuntimeError('broken package')), \
                patch.object(checks, 'command'), contextlib.redirect_stdout(log):
            checks.check('Go selection', lambda: preflight.go_checks(checks, ['pkg/main.go']))
            self.assertEqual(checks.summary(), 1)
        self.assertIn('broken package', log.getvalue())
        self.assertIn('missing Linux graph', log.getvalue())
        self.assertCountEqual([(name, result) for name, result, _ in checks.rows],
                              [('Go selection', 'CI'), ('Go packages', 'FAIL')])

    def test_repository_error_does_not_discard_openapi_failure(self):
        checks = preflight.Checks()
        with patch.object(preflight, 'repository_contracts'), \
                patch.object(preflight.plan, 'classify', return_value={'go': False}), \
                patch.object(preflight, 'openapi', side_effect=SystemExit(3)), \
                patch.object(preflight, 'check_repository', side_effect=ValueError('bad input')), \
                contextlib.redirect_stdout(io.StringIO()), self.assertRaisesRegex(ValueError, 'bad input'):
            preflight.preflight(checks, [], 'HEAD')
        self.assertEqual(checks.rows, [('OpenAPI', 'FAIL', 0)])

    def test_packages_vet_and_types_share_four_slots(self):
        checks = preflight.Checks()
        started = threading.Barrier(5, timeout=5)
        release = threading.Event()

        def hold(*args, **kwargs):
            started.wait()
            release.wait(5)
            return subprocess.CompletedProcess(args, 0)

        with patch.object(preflight, 'run_go_package', hold), patch.object(subprocess, 'run', hold), \
                contextlib.redirect_stdout(io.StringIO()), preflight.worker_group(checks, 4) as submit:
            submit('packages', checks.go_tests, ['pkg'])
            for name in ('vet linux', 'vet darwin', 'TypeScript test types'):
                submit(name, checks.command, name, [name])
            try:
                started.wait()
                self.assertFalse(preflight.COMMAND_SLOTS.acquire(blocking=False))
            finally:
                release.set()
        self.assertEqual([status for _, status, _ in checks.rows], ['PASS'] * 4)

    def test_vet_overlaps_package_tests_on_each_target(self):
        checks = Mock(spec=preflight.Checks)
        together = threading.Barrier(4, timeout=5)
        def vet(name, args, env):
            together.wait()
            if env['GOOS'] == 'windows':
                raise SystemExit(0)

        checks.command.side_effect = vet
        checks.go_tests.side_effect = lambda packages: together.wait()
        with patch.object(preflight, 'output', return_value='darwin'), \
                patch.object(preflight, 'go_graph', return_value=('m', {'pkg': [], 'caller': ['m/pkg']})):
            preflight.go_checks(checks, ['pkg/main.go'])
        checks.go_tests.assert_called_once_with(['pkg', 'caller'])
        self.assertCountEqual([c.args[0] for c in checks.command.call_args_list],
                              ['vet darwin', 'vet linux', 'vet windows'])
        checks.record.assert_called_once_with('vet windows', 'FAIL', detail='SystemExit: 0')

    def test_openapi_uses_isolated_copy_of_selected_head(self):
        with tempfile.TemporaryDirectory() as tmp, contextlib.chdir(tmp):
            def git(*args):
                subprocess.run(['git', *args], check=True)

            git('init', '-q')
            spec = Path(preflight.OPENAPI)
            spec.parent.mkdir(parents=True)
            spec.write_text('committed')
            git('add', str(spec))
            git('-c', 'user.name=Fixture', '-c', 'user.email=test@example.com', 'commit', '-qm', 'fixture')
            git('checkout', '-q', '--detach')
            spec.write_text('other check')
            checks = Mock(spec=preflight.Checks)
            def command(name, args, *, cwd):
                target = Path(cwd) / spec
                if name == 'OpenAPI':
                    self.assertEqual(target.read_text(), 'committed')
                    target.write_text('generated')
                else:
                    self.assertEqual(target.read_text(), 'generated')
            checks.command.side_effect = command
            preflight.openapi(checks)
            self.assertEqual([c.args[0] for c in checks.command.call_args_list], ['OpenAPI', 'OpenAPI diff'])
            self.assertEqual(spec.read_text(), 'other check')

    def test_parallel_checks_report_every_worker_exit_even_zero(self):
        checks = preflight.Checks()
        def command(name, *_args, **_kwargs):
            if name == 'gofmt':
                raise SystemExit(0)

        with patch.object(preflight, 'inventory', side_effect=SystemExit(3)), \
                patch.object(preflight, 'changelog_guard'), patch.object(preflight, 'openapi'), \
                patch.object(checks, 'command', command), \
                patch.object(preflight.plan, 'classify', return_value={'go': False, 'code': False}), \
                contextlib.redirect_stdout(io.StringIO()):
            preflight.preflight(checks, ['scripts/agents-invariants/main.go'], 'HEAD')
            self.assertEqual(checks.summary(), 1)
        self.assertCountEqual([name for name, result, _ in checks.rows if result == 'FAIL'],
                              ['Required inventory', 'gofmt'])

    def test_shell_rejects_uncovered_workflow_steps(self):
        workflow = Path('.github/workflows/ci.yml').read_text()
        import yaml
        for extra in ({'run': 'node scripts/another.js'}, {'uses': 'example/check@v1'},
                      {'run': 'set -euo pipefail'}, {'run': 'go run ./scripts/agents-invariants'},
                      {'run': 'bash scripts/check.sh', 'working-directory': 'other'}):
            with self.subTest(extra=extra):
                doc = yaml.safe_load(workflow)
                doc['jobs']['shell']['steps'].append(extra)
                with self.assertRaisesRegex(ValueError, 'Shell'):
                    preflight.shell_inventory(preflight.Checks(), yaml.safe_dump(doc))
        for marker in ('codeowners/errors', 'scripts/ci/prime-go-modules.py', 'go test ./scripts/host-paths'):
            with self.subTest(marker=marker), self.assertRaisesRegex(ValueError, 'Shell'):
                preflight.shell_inventory(preflight.Checks(), workflow.replace(marker, marker + ' && extra'))

    def test_shell_runs_the_workflow_actionlint_without_using_path_version(self):
        workflow = Path('.github/workflows/ci.yml').read_text()
        checks = Mock(spec=preflight.Checks)
        commands = preflight.shell_inventory(checks, workflow)
        preflight.run_shell(checks, commands, 'darwin')
        checks.command.assert_any_call('actionlint', [
            'go', 'run', 'github.com/rhysd/actionlint/cmd/actionlint@v1.7.7', '-shellcheck=', '-pyflakes='])
        for path in preflight.LINUX_SCRIPTS:
            self.assertTrue(any(c.args == (path, 'CI') and 'Linux only' in c.kwargs['detail']
                                for c in checks.record.call_args_list), path)

    def test_shell_enforces_skip_budget_on_tracked_files(self):
        script = Path('scripts/skip-budget.sh')
        contents = script.read_bytes()
        with tempfile.TemporaryDirectory() as tmp, contextlib.chdir(tmp):
            subprocess.run(['git', 'init', '-q'], check=True)
            script.parent.mkdir()
            script.write_bytes(contents)
            script.with_suffix('.txt').write_text('2\n')
            test = Path('case_test.go')
            test.write_text('t.Skip("one"); t.Skipf("two")\n')
            Path('untracked_test.go').write_text('t.SkipNow()\n')
            subprocess.run(['git', 'add', str(test)], check=True)
            for extra, expected in [('', 0), ('t.SkipNow()\n', 1)]:
                with self.subTest(extra=extra), contextlib.redirect_stdout(io.StringIO()) as out:
                    test.write_text('t.Skip("one"); t.Skipf("two")\n' + extra)
                    checks = preflight.Checks()
                    preflight.run_shell(checks, [['bash', str(script)]], 'darwin')
                    self.assertEqual(checks.summary(), expected, out.getvalue())
                    if extra:
                        self.assertIn('3 > 2', out.getvalue())

    def test_go_failure_includes_full_test_and_only_defers_confirmed_mac_mount(self):
        package = 'github.com/crewship-ai/crewship/internal/provider/docker'
        name = 'TestResilienceNetworkRecreate'
        root = '/tmp/crewship-resilience-123'
        proof = ('mandatory bind source is unreachable from the daemon (#1706) '
                 f'daemon cannot see the host path {root}/.runtime/crewship-sidecar. '
                 'It exists on this machine')
        error = f'bind source path does not exist: {root}/res-001'
        for platform, evidence, other, expected in [
            ('darwin', proof, False, 'CI'), ('linux', proof, False, 'FAIL'),
            ('darwin', '', False, 'FAIL'), ('darwin', proof, True, 'FAIL'),
            ('darwin', proof.replace('123', '456'), False, 'FAIL'),
        ]:
            with self.subTest(platform=platform, evidence=evidence, other=other):
                events = [('output', name, 'first line'), ('output', name, evidence),
                          ('output', name, error), ('fail', name, ''), ('fail', '', '')]
                if other:
                    events.extend([('output', 'TestOther/sub', 'second failure'), ('fail', 'TestOther', '')])
                events.extend([('output', 'TestPassed', 'noise')] * 30)
                log = io.StringIO(''.join(json.dumps(dict(Package=package, Action=a, Test=t, Output=o + '\n'))
                                          + '\n' for a, t, o in events))
                checks = preflight.Checks()
                out = io.StringIO()
                with patch.object(preflight.sys, 'platform', platform), contextlib.redirect_stdout(out), \
                        patch.object(preflight.tempfile, 'gettempdir', return_value='/tmp'):
                    checks.check('Go packages', lambda: preflight.go_failure(log, 1))
                self.assertEqual([row[1] for row in checks.rows], [expected])
                self.assertIn('first line', out.getvalue())
                self.assertIn(error, out.getvalue())
                self.assertNotIn('noise', out.getvalue())
                if other:
                    self.assertIn('second failure', out.getvalue())

    def test_go_order_prioritizes_changes_then_importers(self):
        self.assertEqual(preflight.go_test_order(
            {'internal/orchestrator', 'internal/api', 'internal/x'},
            {'cmd/crewship', 'internal/a', 'internal/x'}),
            ['internal/x', 'internal/api', 'internal/orchestrator', 'internal/a', 'cmd/crewship'])

    def test_go_budget_shared_and_failure_wins(self):
        checks = preflight.Checks()
        now = [0]
        def run(package, deadline):
            self.assertEqual(deadline, 120)
            now[0] += 60
            if package == 'bad':
                raise ValueError('failed before timeout')
        with patch.object(preflight.time, 'monotonic', side_effect=lambda: now[0]), \
                patch.object(preflight, 'run_go_package', side_effect=run), contextlib.redirect_stdout(io.StringIO()):
            checks.go_tests(['bad', 'ok', 'later'])
            self.assertEqual(checks.summary(), 1)
        self.assertEqual([(n, s) for n, s, _ in checks.rows], [
            ('Go test ./bad', 'FAIL'), ('Go test ./ok', 'PASS'), ('Go test ./later', 'CI')])

    @unittest.skipUnless(os.name == 'posix', 'Unix process groups')
    def test_go_timeout_stops_driver_and_child_and_preserves_partial_failure(self):
        import fcntl
        # Both processes hold the file lock until they exit. A surviving
        # grandchild would retain it even after the driver has been reaped.
        with tempfile.TemporaryDirectory() as tmp:
            tool = Path(tmp, 'go')
            tool.write_text(f'''#!{sys.executable}
import fcntl, os, signal, sys, time
signal.signal(signal.SIGTERM, signal.SIG_IGN)
lock = open(os.environ['PROBE'], 'w')
fcntl.flock(lock, fcntl.LOCK_EX)
if os.fork() == 0:
    lock.write('ready')
    lock.flush()
    if sys.argv[-1] == './failed':
        print('{{"Action":"fail","Test":"TestBroken","Output":"real failure"}}', flush=True)
    print('{{"Action":', end='', flush=True)
time.sleep(10)
''')
            tool.chmod(0o755)
            for package, expected in [('running', 2), ('failed', 1)]:
                marker = Path(tmp, package)
                checks = preflight.Checks()
                with self.subTest(package=package), patch.dict(os.environ, PATH=tmp, PROBE=str(marker)), \
                        patch.object(preflight, 'GO_TEST_SECONDS', 1), contextlib.redirect_stdout(io.StringIO()) as out:
                    checks.go_tests([package, 'pending'])
                    self.assertEqual(checks.summary(), expected, out.getvalue())
                    self.assertIn('Go test ./pending', out.getvalue())
                    self.assertIn('Not started', out.getvalue())
                    self.assertIn('Interrupted', out.getvalue())
                    if expected == 1:
                        self.assertIn('real failure', out.getvalue())
                    self.assertEqual(marker.read_text(), 'ready')
                    with marker.open() as handle:
                        # Give the kernel a moment to finish the child exit.
                        for _ in range(100):
                            try:
                                fcntl.flock(handle, fcntl.LOCK_EX | fcntl.LOCK_NB)
                                break
                            except BlockingIOError:
                                time.sleep(0.01)
                        else:
                            self.fail('test helper survived timeout')

    def test_source_guards_follow_files_across_packages(self):
        durable = 'internal/consolidate/crash_safe_writes_invariant_test.go'
        reads = 'internal/api/agent_files_read_guard_test.go'
        debt = 'internal/todogate/todo_gate_test.go'
        readers = 'internal/orchestrator/credential_value_readers_repo_test.go'
        repo = {'internal/api/credential_audit_writer_invariant_test.go', 'internal/api/webhook_fence_gate_test.go'}
        common = repo | {debt, readers, 'internal/crewstart/chokepoint_test.go', 'internal/creddelivery/invariant_test.go'}
        for paths, expected in [
            (['internal/conversation/torn_tail.go', 'internal/memory/gone.go'], common | {durable}),
            (['internal/orchestrator/run.go'], common - {readers} | {durable}),
            (['internal/sidecar/read.go'], common | {reads}),
            (['internal/memory/sub/run.go'], common),
            (['internal/memory/foo_test.go'], {debt}),
            ([durable], {durable, debt}),
            (['scripts/example.go'], repo),
            (['ee/reader.go'], repo | {readers}),
            (['index.ts', 'README.md'], set()),
        ]:
            with self.subTest(paths=paths):
                checks = Mock(spec=preflight.Checks)
                preflight.source_guards(checks, paths)
                self.assertCountEqual([c.args[1] for c in checks.command.call_args_list],
                                      [['go', 'test', './' + f, '-count=1'] for f in expected])
        for file in common | {durable, reads}:
            self.assertRegex((preflight.ROOT / file).read_text(), r'(?m)^func Test\w+\(t \*testing.T\)')

    def test_guard_directories_match_the_go_scans(self):
        for file, inputs in preflight.GUARD_DIRS.items():
            source = preflight.ROOT / file
            scan = re.search(r'(?:dirs :=|range) \[\]string\{([^}]+)\}', source.read_text())
            self.assertIsNotNone(scan, file)
            self.assertEqual(inputs, {
                str((source.parent / path).resolve().relative_to(preflight.ROOT))
                for path in re.findall(r'"([^"]+)"', scan.group(1))
            }, file)

    def test_typecheck_only_for_typescript_even_deleted_or_e2e(self):
        for inputs, run in [(['lib/deleted.ts'], True), (['e2e/form.tsx'], True),
                            (['a.ts', 'b.tsx'], True), (['x.jsx', 'a.ts.md'], False)]:
            with self.subTest(inputs=inputs), tempfile.TemporaryDirectory() as tmp, contextlib.chdir(tmp):
                checks = Mock(spec=preflight.Checks)
                preflight.test_types(checks, inputs)
                self.assertEqual([c.args[1] for c in checks.command.call_args_list], [
                    ['pnpm', 'db:generate'], ['node', 'scripts/typecheck-tests.mjs']
                ] if run else [])

    def test_repository_contracts_follow_source_inputs(self):
        docs = call('Documentation contracts', ['go', 'test', './scripts/docs-inventory', '-count=1'])
        tags = call('CLI JSON/YAML tags', ['go', 'test', './cmd/crewship/cli_yaml_tag_guard_test.go', '-count=1'])
        audit = call('Audit log writers', ['go', 'test', './internal/api/audit_logs_writer_guard_test.go', '-count=1'])
        for paths, expected in [
            (['internal/api/openapi.gen.json'], [docs]),
            (['docs/api-reference/openapi.mdx', 'docs/removed.md'], [docs]),
            (['scripts/docs-inventory/cli-parity-exemptions.txt'], [docs]),
            (['internal/api/router.go'], [docs, audit]),
            (['internal/api/router_admin.go', 'internal/api/openapi.gen.json', 'docs/a.md'], [docs, audit]),
            (['cmd/crewship/cmd_inspect.go', 'cmd/crewship/cmd_doctor.go'], [docs, tags, audit]),
            (['cmd/crewship/api_helpers.go'], [docs, tags, audit]),
            (['internal/api/sheet_recalculation.go', 'cmd/other/main.go'], [audit]),
            (['cmd/crewship/cli_yaml_tag_guard_test.go'], [docs, tags]),
            (['internal/api/audit_logs_writer_guard_test.go'], [audit]),
            (['cmd/crewship/sub/a.go'], [docs, audit]),
            (['internal/cli/reader.go'], [docs, audit]),
            (['docs-old/a.md', 'internal/api/routerish_test.go', 'README.md'], []),
        ]:
            with self.subTest(paths=paths):
                checks = Mock(spec=preflight.Checks)
                preflight.repository_contracts(checks, paths)
                self.assertEqual(checks.command.call_args_list, expected)

    def test_older_checkout_uses_pinned_probe_without_writing_to_checkout(self):
        with tempfile.TemporaryDirectory() as tmp, contextlib.chdir(tmp):
            checks = Mock(spec=preflight.Checks)
            probe = Path('scripts/docs-inventory/fast_contracts_test.go')
            def inspect(name, args):
                self.assertEqual(args[-2], '-overlay')
                paths = json.loads(Path(args[-1]).read_text())['Replace']
                self.assertEqual(paths, {str(probe.absolute()): str(preflight.ROOT / probe)})
            checks.command.side_effect = inspect
            preflight.repository_contracts(checks, [preflight.OPENAPI])
            checks.command.assert_called_once()
            self.assertFalse(probe.exists())

    def test_go_lint_uses_selected_base_for_diff_checks_only(self):
        checks = Mock(spec=preflight.Checks)
        base = 'a' * 40
        preflight.go_lint(checks, base)
        self.assertEqual(checks.command.call_args_list, [
            call('lint-tsformat', ['go', 'run', './scripts/lint-tsformat', base]),
            call('lint-migrations', ['go', 'run', './scripts/lint-migrations', base]),
            call('docker-api-surface', ['go', 'run', './scripts/docker-api-surface']),
        ])

    def test_real_shell_and_protected_inventory(self):
        commands = preflight.shell_commands(Path('.github/workflows/ci.yml').read_text())
        self.assertIn(['bash', 'scripts/restricted-shell-gate-test.sh'], commands)
        self.assertIn(['bash', 'scripts/skip-budget.sh'], commands)
        self.assertEqual(len(commands), len({args[1] for args in commands}))
        preflight.inventory()

    def test_missing_yaml_stops_before_any_checks_with_one_install_hint(self):
        with patch.dict(sys.modules, {'yaml': None}), patch.object(sys, 'argv', ['preflight']), \
                patch.object(preflight, 'output') as git, contextlib.redirect_stderr(io.StringIO()) as err, \
                self.assertRaises(SystemExit) as failure:
            preflight.main()
        self.assertEqual(failure.exception.code, 1)
        self.assertIn('python3 -m pip install PyYAML', err.getvalue())
        self.assertEqual(len(err.getvalue().splitlines()), 1)
        git.assert_not_called()

    def test_invalid_input_is_not_ci_only(self):
        for args in (['preflight', '--head'], ['preflight']):
            with self.subTest(args=args), patch.object(preflight.sys, 'argv', args), \
                    patch.object(preflight, 'output', return_value=' M file'), \
                    contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit) as failure:
                preflight.main()
            self.assertEqual(failure.exception.code, 1)

    def test_failures_dominate_missing_tools_and_do_not_stop_later_checks(self):
        checks = preflight.Checks()
        with contextlib.redirect_stdout(io.StringIO()):
            checks.check('ok', lambda: None)
            self.assertEqual(checks.summary(), 0)
            checks.command('missing', ['./no-such-tool'])
            self.assertEqual(checks.summary(), 2)
            checks.command('failure', ['git', 'not-a-preflight-command'])
            checks.check('later', lambda: None)
            self.assertEqual(checks.summary(), 1)
        self.assertEqual(checks.rows[-1][1], 'PASS')
