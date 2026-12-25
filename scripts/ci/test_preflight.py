import contextlib
import io
import json
from pathlib import Path
import unittest
from unittest.mock import Mock, call, patch

import preflight


class Preflight(unittest.TestCase):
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
