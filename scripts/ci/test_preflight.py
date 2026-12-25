import contextlib
import io
import json
import os
import sys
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
          set -eu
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
                self.assertEqual(checks.command.call_args_list,
                                 [call(args[1], args) for args in commands if args[1] not in deferred])
                self.assertEqual(checks.record.call_args_list,
                                 [call(args[1], 'CI', detail=deferred[args[1]])
                                  for args in commands if args[1] in deferred])

    def test_shell_accounts_for_remote_and_unmapped_steps(self):
        workflow = Path('.github/workflows/ci.yml').read_text()
        checks = Mock(spec=preflight.Checks)
        commands = preflight.shell_inventory(checks, workflow)
        self.assertEqual(commands[0], ['bash', 'scripts/skip-budget.sh'])
        self.assertIn(['python3', 'scripts/api-contract/restricted_fixture_test.py'], commands)
        self.assertEqual([c.kwargs['detail'] for c in checks.record.call_args_list],
                         ['GitHub CODEOWNERS API', 'GitHub runner module cache setup'])
        with self.assertRaisesRegex(ValueError, 'skip-budget'):
            preflight.shell_inventory(checks, workflow.replace('bash scripts/skip-budget.sh', 'echo removed'))
        deferred = []
        preflight.shell_commands(workflow.replace('bash scripts/skip-budget.sh',
                                                  'node scripts/new-gate.js'), deferred)
        self.assertIn('unmapped Shell command', [reason for _, reason in deferred])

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
