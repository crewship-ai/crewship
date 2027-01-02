import os
import json
import importlib.util
from pathlib import Path
import unittest
from unittest import mock

spec = importlib.util.spec_from_file_location('managed', Path(__file__).with_name('managed-environments.py'))
managed = importlib.util.module_from_spec(spec)
spec.loader.exec_module(managed)


class ManagedEnvironmentEvidenceTests(unittest.TestCase):
    def test_explicit_cancelled_capture_requires_its_own_receipt(self):
        name = 'TestHostRunAgentExplicitStopConfirmsProviderCancelledReceipt'
        key = (managed.PREFIX + 'internal/orchestrator', name)
        self.assertIn(key, managed.REQUIRED)
        missing = [event for event in self.passing()
                   if (event['Package'], event['Test']) != key]
        self.assertTrue(managed.failures(missing, 0))
        skipped = missing + [{'Package': key[0], 'Test': name, 'Action': 'skip'}]
        self.assertTrue(managed.failures(skipped, 0))
        commands = managed.host_commands('/fixture-artifacts', '/fixture-home', 999)
        command = next(c for c in commands
                       if any(arg.startswith('-test.run=') and name in arg for arg in c))
        self.assertIn('/fixture-artifacts/internal-orchestrator.test', command)

    def test_keeper_runtime_requires_real_crew_sidecar_and_native_cli_receipt(self):
        name = 'TestNativeKeeperRealCrewContainer'
        key = (managed.PREFIX + 'internal/orchestrator', name)
        self.assertIn(key, managed.REQUIRED)
        missing = [e for e in self.passing() if (e['Package'], e['Test']) != key]
        self.assertTrue(managed.failures(missing, 0))
        command = next(c for c in managed.commands() if name in c[c.index('-run') + 1])
        self.assertNotIn('sudo', command)
        self.assertIn('./internal/orchestrator', command)

    def test_native_keeper_cli_flow_is_required_without_privilege_escalation(self):
        name = 'TestKeeperAgentCLIVaultSidecarStandardTool'
        key = (managed.PREFIX + 'cmd/crewship', name)
        self.assertIn(key, managed.REQUIRED)
        command = next(c for c in managed.commands() if name in c[c.index('-run') + 1])
        self.assertNotIn('sudo', command)
        self.assertIn('integration', command)
        self.assertIn('./cmd/crewship', command)
        events = [e for e in self.passing() if (e['Package'], e['Test']) != key]
        self.assertTrue(managed.failures(events, 0))

    def test_real_agent_sdk_requires_clean_and_retained_upgrade_without_sudo(self):
        name = 'TestAgentCLIRealDockerCleanAndRetainedUpgrade'
        package = managed.PREFIX + 'internal/provider/docker'
        for test in (name, name + '/clean', name + '/retained-upgrade'):
            key = (package, test)
            self.assertIn(key, managed.REQUIRED)
            missing = [e for e in self.passing() if (e['Package'], e['Test']) != key]
            self.assertTrue(managed.failures(missing, 0))
        command = next(c for c in managed.commands() if name in c[c.index('-run') + 1])
        self.assertNotIn('sudo', command)
        self.assertIn('-timeout=5m', command)

    def test_native_vault_container_tool_cannot_skip_or_omit_receipt(self):
        name = 'TestNativeVaultRealCrewContainerGlab'
        key = (managed.PREFIX + 'internal/orchestrator', name)
        self.assertIn(key, managed.REQUIRED)
        missing = [e for e in self.passing() if (e['Package'], e['Test']) != key]
        self.assertTrue(managed.failures(missing, 0))
        skipped = missing + [{'Package': key[0], 'Test': name, 'Action': 'skip'}]
        self.assertTrue(managed.failures(skipped, 0))
        command = next(c for c in managed.commands() if name in c[c.index('-run') + 1])
        self.assertNotIn('sudo', command)
        self.assertIn('./internal/orchestrator', command)

    def test_actual_cli_trio_requires_each_shell_subtest_and_nonroot_execution(self):
        expected = {'CLAUDE_CODE', 'CODEX_CLI', 'OPENCODE'}
        package = managed.PREFIX + 'internal/orchestrator'
        for adapter in expected:
            self.assertIn((package, 'TestNativeCLIShellEnvironment/' + adapter), managed.REQUIRED)
            for mode in ('direct', 'tmux', 'fallback'):
                self.assertIn((package, 'TestNativeCLIShellEnvironment/' + adapter + '/' + mode), managed.REQUIRED)
        commands = managed.commands()
        command = next(c for c in commands if 'TestNativeCLIShellEnvironment' in c[c.index('-run') + 1])
        self.assertNotIn('sudo', command)
        self.assertIn('./internal/orchestrator', command)

    def test_vault_pipeline_requires_each_actual_cli_not_only_parent_pass(self):
        package = managed.PREFIX + 'internal/orchestrator'
        root = 'TestNativeVaultCLITrioProtocols'
        self.assertIn((package, root), managed.REQUIRED)
        for adapter in ('CLAUDE_CODE', 'CODEX_CLI', 'OPENCODE'):
            key = (package, root + '/' + adapter)
            self.assertIn(key, managed.REQUIRED)
            events = [e for e in self.passing() if (e['Package'], e['Test']) != key]
            self.assertTrue(managed.failures(events, 0))
        command = next(c for c in managed.commands() if root in c[c.index('-run') + 1])
        self.assertNotIn('sudo', command)
    def test_native_mise_packaging_requires_clean_and_upgrade_receipts(self):
        package = managed.PREFIX + 'internal/devcontainer'
        root = 'TestCodexNativePackaging'
        for name in (root, root + '/clean', root + '/upgrade'):
            key = (package, name)
            self.assertIn(key, managed.REQUIRED)
            events = [e for e in self.passing() if (e['Package'], e['Test']) != key]
            self.assertTrue(managed.failures(events, 0))

    def test_all_guarded_host_fixture_sources_are_mandatory(self):
        root = Path(__file__).resolve().parents[2]
        self.assertEqual(managed.host_source_inventory_errors(root), [])
        package = 'internal/runoutput'
        name = 'TestHostCaptureHonorsHostUIDBoundary'
        with mock.patch.dict(managed.HOST_TESTS,
                             {package: managed.HOST_TESTS[package] - {name}}):
            errors = managed.host_source_inventory_errors(root)
            self.assertTrue(any(name in error for error in errors))

    def test_exact_tmux_target_receipt_is_required_despite_green_parent(self):
        key = (managed.PREFIX + 'internal/orchestrator',
               'TestNativeTmuxProbeDoesNotTurnClientFailureIntoStopped/exact-session-targets')
        self.assertIn(key, managed.REQUIRED)
        events = [e for e in self.passing() if (e['Package'], e['Test']) != key]
        self.assertTrue(managed.failures(events, 0))

    def test_native_tmux_requires_shell_ownership_cancellation_and_bootstrap_receipts(self):
        package = managed.PREFIX + 'internal/orchestrator'
        for shell in ('dash', 'busybox'):
            for name in ('TestNativeTmuxReaderKernelOwnership', 'TestNativeTmuxObserverCancellationReapsReaderAndRetainsOwner', 'TestNativeTmuxFreshServerRunSettles'):
                self.assertIn((package, name + '/' + shell), managed.REQUIRED)
            for mode in ('tmux', 'fallback'):
                for missing in ('env', 'run.sh', 'early-exit'):
                    self.assertIn((package, 'TestNativeTmuxMissingSnapshotCannotSucceed/' + shell + '/' + mode + '/' + missing), managed.REQUIRED)

    def test_ordinary_service_exports_require_real_unprivileged_run_and_pass(self):
        name = 'TestOrdinaryServiceExportsRealDocker'
        package = managed.PREFIX + 'internal/backup'
        self.assertIn((package, name), managed.REQUIRED)
        command = managed.export_command('/toolchain/go')
        self.assertEqual(command[0], '/toolchain/go')
        self.assertIn('-timeout=6m', command)
        self.assertEqual(command[command.index('-run') + 1], '^' + name + '$')
        for other in managed.commands():
            self.assertNotIn('./internal/backup', other)
        self.assertNotIn('sudo', command)
        self.assertIn('./internal/backup', command)
        self.assertEqual(command[command.index('-tags') + 1], 'integration')
        self.assertIn('-count=1', command)
        self.assertIn('-json', command)
        self.assertRegex(name, command[command.index('-run') + 1])

        others = [e for e in self.passing() if (e['Package'], e['Test']) != (package, name)]
        for actions in ((), ('run',), ('pass',), ('run', 'skip'), ('run', 'fail'),
                        ('run', 'skip', 'pass'), ('run', 'fail', 'pass')):
            with self.subTest(actions=actions):
                events = others + [dict(Package=package, Test=name, Action=a) for a in actions]
                self.assertTrue(any(name in error for error in managed.failures(events, 0)))
        wrong = [dict(Package=package + '/other', Test=name, Action=a) for a in ('run', 'pass')]
        self.assertTrue(managed.failures(others + wrong, 0))

    def test_native_chat_requires_a_non_root_linux_run(self):
        name = 'TestNativeChatJournalDocker'
        self.assertEqual(managed.RESTART_TEST, 'TestRestartCrewAgents_RealDocker')
        self.assertIn((managed.PREFIX + 'internal/api', managed.RESTART_TEST), managed.REQUIRED)
        key = (managed.PREFIX + 'internal/api', name)
        self.assertIn(key, managed.REQUIRED)
        self.assertEqual(managed.chat_command('/toolchain/go'), [
            'env', 'CGO_ENABLED=0', '/toolchain/go', 'test', '-tags', 'artifact_project_browser,native_chat',
            '-p', '1', '-count=1', '-timeout=3m', '-json', '-run', '^(' + name + '|' + managed.RESTART_TEST + ')$', './internal/api'])
        others = [e for e in self.passing() if (e['Package'], e['Test']) != key]
        for actions in ((), ('run',), ('run', 'skip'), ('run', 'fail')):
            events = others + [dict(Package=key[0], Test=name, Action=a) for a in actions]
            self.assertTrue(any(name in error for error in managed.failures(events, 0)))

    def test_chat_receipt_must_come_from_its_own_process_in_order(self):
        for target in (managed.CHAT_TEST, managed.RESTART_TEST):
            self.check_managed_api_receipt(target)

    def check_managed_api_receipt(self, target):
        binary = '/toolchain/go'
        chat = managed.chat_command(binary)
        legacy = managed.commands(binary)[0]
        cleanup = managed.cleanup_command(binary)

        for actions in ((), ('run',), ('pass',), ('pass', 'run'), ('run', 'run', 'pass'),
                        ('run', 'pass', 'pass'), ('run', 'skip'), ('run', 'pass')):
            def read(suite):
                # Even perfect chat evidence from another process cannot count.
                if legacy in suite:
                    return self.passing(), False, 0
                if cleanup in suite:
                    return [e for e in self.passing() if e['Test'] == managed.CLEANUP_TEST], False, 0
                if chat in suite:
                    return [dict(Package=managed.PREFIX + 'internal/api', Test=name, Action=a)
                            for name in (managed.CHAT_TEST, managed.RESTART_TEST)
                            for a in (actions if name == target else ('run', 'pass'))], False, 0
                return [], False, 0

            with self.subTest(actions=actions), mock.patch.object(
                    managed.os, 'geteuid', return_value=1001), mock.patch.object(
                    managed, 'host_source_inventory_errors', return_value=[]), mock.patch.object(
                    managed, 'active_go_binary', return_value=binary), mock.patch.object(
                    managed, 'prepared_host_commands'), mock.patch.object(
                    managed, 'read_suite', side_effect=read), mock.patch('builtins.print'):
                self.assertEqual(managed.main(), actions != ('run', 'pass'))

    def test_runner_executes_export_command_and_rejects_missing_pass(self):
        command = managed.export_command('/toolchain/go')
        package = managed.PREFIX + 'internal/backup'
        legacy = managed.commands('/toolchain/go')[0]
        cleanup = managed.cleanup_command('/toolchain/go')
        cleanup_key = (managed.PREFIX + 'internal/api', managed.CLEANUP_TEST)
        # The disposable Docker opt-in stays scoped to the cleanup replay.
        self.assertNotIn('CREWSHIP_TEST_DISPOSABLE_DOCKER', ' '.join(command))
        for omit_pass in (False, True):
            with self.subTest(omit_pass=omit_pass), mock.patch.object(
                    managed.os, 'geteuid', return_value=1001), mock.patch.object(
                    managed, 'host_source_inventory_errors', return_value=[]), mock.patch.object(
                    managed, 'active_go_binary', return_value='/toolchain/go'), mock.patch.object(
                    managed, 'prepared_host_commands'), mock.patch.object(
                    managed.subprocess, 'Popen') as popen, mock.patch('builtins.print'):
                calls = []

                def process(args, **kwargs):
                    calls.append(args)
                    events = [e for e in self.passing()
                              if (e['Package'] == package and args == command
                                  and not (omit_pass and e['Action'] == 'pass'))
                              or ((e['Package'], e['Test']) == cleanup_key and args == cleanup)
                              or (e['Package'] != package and (e['Package'], e['Test']) != cleanup_key
                                  and args == legacy)]
                    if args == managed.chat_command('/toolchain/go'):
                        events = [e for e in self.passing() if e['Test'] in (managed.CHAT_TEST, managed.RESTART_TEST)]
                    child = mock.MagicMock()
                    child.__enter__.return_value.stdout = [json.dumps(e) for e in events]
                    child.__enter__.return_value.wait.return_value = 0
                    return child

                popen.side_effect = process
                self.assertEqual(managed.main(), omit_pass)
                self.assertEqual(calls.count(command), 1)
                self.assertEqual(calls.count(cleanup), 1)

    def passing(self):
        return [{'Package': package, 'Test': name, 'Action': action}
                for package, name in managed.REQUIRED for action in ('run', 'pass')]

    def test_requires_every_live_test_not_only_green_package(self):
        self.assertEqual(managed.failures(self.passing(), 0), [])
        self.assertTrue(managed.failures([], 0))
        for missing in managed.REQUIRED:
            with self.subTest(missing=missing):
                events = [event for event in self.passing()
                          if (event['Package'], event['Test']) != missing]
                self.assertTrue(managed.failures(events, 0))

    def test_skips_failure_and_exit_failure_cannot_pass(self):
        for action in ('skip', 'fail'):
            events = self.passing()
            events[-1]['Action'] = action
            self.assertTrue(managed.failures(events, 0))
        self.assertTrue(managed.failures(self.passing(), 1))

    def test_wrong_package_or_missing_start_cannot_satisfy_evidence(self):
        events = self.passing()
        events[-1]['Package'] = 'unrelated/package'
        self.assertTrue(managed.failures(events, 0))
        self.assertTrue(managed.failures([e for e in self.passing() if e['Action'] == 'pass'], 0))

    def test_existing_commands_preserve_their_original_privilege_profiles(self):
        legacy, launcher, cli, packaging, sdk = managed.commands()
        self.assertEqual(legacy[0], 'go')
        self.assertNotIn('sudo', legacy)
        self.assertNotIn('./internal/orchestrator', legacy)
        self.assertEqual(launcher[:2], ['sudo', 'env'])
        self.assertEqual(launcher[-1], './internal/orchestrator')
        self.assertEqual(launcher[launcher.index('-run') + 1], '^(TestCodexOuterActualNativeDocker|TestManagedLaunchRealDocker)$')
        self.assertNotIn('sudo', packaging)
        self.assertIn('./internal/devcontainer', packaging)
        self.assertIn('-timeout=10m', packaging)
        self.assertIn('-timeout=3m', legacy)
        self.assertIn('-timeout=3m', cli)
        self.assertIn('-timeout=8m', launcher)
        self.assertNotIn('sudo', cli)
        self.assertEqual(cli[cli.index('-run') + 1], '^(TestKeeperAgentCLIVaultSidecarStandardTool|TestNativeCLIShellEnvironment|TestNativeTmuxCurrentRunCannotInheritRevokedToken|TestNativeTmuxFallbackStreamsFailure|TestNativeTmuxFreshServerRunSettles|TestNativeTmuxMissingSnapshotCannotSucceed|TestNativeTmuxObserverCancellationReapsReaderAndRetainsOwner|TestNativeTmuxProbeDoesNotTurnClientFailureIntoStopped|TestNativeTmuxReaderKernelOwnership|TestNativeTmuxRefusalTeardownPreservesOutsideHome|TestNativeTmuxRefusesExistingSetupDirectory|TestNativeVaultCLITrioProtocols)$')
        for package, names in managed.TESTS.items():
            for name in names:
                command = launcher if package == 'internal/orchestrator' else legacy
                self.assertIn(name, command[command.index('-run') + 1])
                self.assertIn('./' + package, command)

    def test_protected_tests_run_as_distinct_unprivileged_uid_with_empty_environment(self):
        commands = managed.host_commands('/tmp/artifacts', '/tmp/private-home', 998)
        self.assertEqual(len(commands), len(managed.HOST_TESTS))
        for command, (package, names) in zip(commands, managed.HOST_TESTS.items()):
            self.assertEqual(command[:6], ['go', 'tool', 'test2json', '-t', '-p', managed.PREFIX + package])
            self.assertIn('--reuid=65534', command)
            self.assertIn('--regid=998', command)
            self.assertIn('--clear-groups', command)
            self.assertEqual(command[command.index('env') + 1], '-i')
            self.assertIn('CREWSHIP_HOST_CAPTURE_REQUIRE_UNPRIVILEGED=1', command)
            self.assertIn('CREWSHIP_HOST_CAPTURE_BINARY=/tmp/artifacts/crewship', command)
            self.assertIn('CREWSHIP_HOST_CAPTURE_SIDECAR=/tmp/artifacts/crewship-sidecar', command)
            self.assertIn('HOME=/tmp/private-home', command)
            self.assertIn('TMPDIR=/tmp', command)
            self.assertIn('/tmp/artifacts/' + package.replace('/', '-') + '.test', command)
            pattern = next(arg for arg in command if arg.startswith('-test.run='))
            for name in names:
                self.assertIn(name, pattern)

    def test_protected_evidence_is_required_even_when_legacy_suite_passes(self):
        legacy = {(managed.PREFIX + package, name)
                  for package, names in managed.TESTS.items() for name in names}
        events = [event for event in self.passing()
                  if (event['Package'], event['Test']) in legacy]
        self.assertTrue(managed.failures(events, 0))

    def test_real_codex_artifact_is_explicit_across_sudo(self):
        with mock.patch.dict(os.environ, {'CREWSHIP_TEST_CODEX_NATIVE': '/fixture/native-codex'}):
            legacy, elevated, cli, packaging, sdk = managed.commands()
        self.assertNotIn('-codex-outer-native-artifact=/fixture/native-codex', legacy)
        self.assertNotIn('-codex-outer-native-artifact=/fixture/native-codex', cli)
        self.assertIn('-codex-outer-native-artifact=/fixture/native-codex', elevated)
        self.assertIn('TestCodexOuterActualNativeDocker', elevated[elevated.index('-run') + 1])
        with mock.patch.dict(os.environ, {'CREWSHIP_TEST_CODEX_NATIVE': 'relative'}):
            with self.assertRaises(ValueError):
                managed.commands()

    def test_selected_go_toolchain_survives_sudo_and_nested_fixture_builds(self):
        binary = '/trusted/toolchain/bin/go'
        legacy, elevated, cli, packaging, sdk = managed.commands(binary)
        self.assertEqual(legacy[0], binary)
        self.assertEqual(cli[0], binary)
        self.assertEqual(elevated[elevated.index('test') - 1], binary)
        path = next(arg for arg in elevated if arg.startswith('PATH='))
        self.assertTrue(path.startswith('PATH=/trusted/toolchain/bin:'))
        self.assertIn('GOTOOLCHAIN=local', elevated)
        for command in managed.host_commands('/tmp/artifacts', '/tmp/private-home', 998, binary):
            self.assertEqual(command[0], binary)
            # The restricted workload environment does not gain a toolchain
            # cache path; test2json runs outside the UID transition.
            self.assertIn('PATH=' + managed.os.environ['PATH'], command)

    def test_cleanup_replay_uses_only_the_pinned_managed_image(self):
        import re
        root = Path(__file__).resolve().parents[2]
        source = (root / 'internal/api/credential_cleanup_docker_linux_test.go').read_text()
        workflow = (root / '.github/workflows/ci.yml').read_text()
        lane = workflow.split('\n  managed-environments:\n', 1)[1]
        lane = re.split(r'^  [a-z0-9-]+:$', lane, maxsplit=1, flags=re.M)[0]
        self.assertIn('runs-on: ubuntu-latest', lane)
        self.assertNotIn('CREWSHIP_TEST_DISPOSABLE_DOCKER', workflow)
        ref, = re.findall(r'cleanupImage\s*= "(alpine@sha256:[a-f0-9]{64})"', source)
        self.assertLess(lane.index('docker pull ' + ref + '\n'),
                        lane.index('python3 scripts/ci/managed-environments.py'))

    def test_cleanup_replay_is_scoped_and_cannot_skip_or_lose_evidence(self):
        import json
        import threading
        package = managed.PREFIX + 'internal/api'
        name = 'TestCrewCredentialRemovalGateDockerReplay'
        key = (package, name)
        self.assertIn(key, managed.REQUIRED)
        command = managed.cleanup_command('/toolchain/go')
        self.assertEqual(command, [
            '/toolchain/go', 'test', '-tags', 'integration', '-p', '1', '-count=1',
            '-timeout=3m', '-json', '-run', '^' + name + '$',
            '-exec', '/usr/bin/env CREWSHIP_TEST_DISPOSABLE_DOCKER=1', './internal/api'])
        legacy = managed.commands('/toolchain/go')[0]
        others = [e for e in self.passing() if (e['Package'], e['Test']) != key]
        cases = [
            (('run', 'pass'), 0), ((), 0), (('run',), 0), (('pass',), 0),
            (('pass', 'run'), 0), (('run', 'run', 'pass'), 0),
            (('run', 'skip'), 0), (('run', 'fail'), 0), (('run', 'fail', 'pass'), 0),
            (('run', 'skip', 'pass'), 0), (('run', 'pass'), 1),
        ]
        for actions, status, other in ([(a, s, ()) for a, s in cases] + [
                (('run',), 0, ('pass',)), (('pass',), 0, ('run',)), ((), 0, ('run', 'pass'))]):
            with self.subTest(actions=actions, status=status, other=other):
                started, preparing = threading.Event(), threading.Event()

                def process(args, **kwargs):
                    events, code = [], 0
                    if args == command:
                        started.set()
                        self.assertTrue(preparing.wait(5))
                        events = [dict(Package=package, Test=name, Action=a) for a in actions]
                        code = status
                    else:
                        self.assertNotIn('CREWSHIP_TEST_DISPOSABLE_DOCKER', ' '.join(args))
                        if args == managed.chat_command('/toolchain/go'):
                            events = [e for e in self.passing() if e['Test'] in (managed.CHAT_TEST, managed.RESTART_TEST)]
                        if args == legacy:
                            events = others + [dict(Package='wrong', Test=name, Action='pass')]
                            # Even a matching event in another process cannot complete the pair.
                            events.extend(dict(Package=package, Test=name, Action=a) for a in other)
                    child = mock.MagicMock()
                    child.__enter__.return_value.stdout = [json.dumps(e) for e in events]
                    child.__enter__.return_value.wait.return_value = code
                    return child

                def prepare(*args):
                    preparing.set()
                    self.assertTrue(started.wait(5))
                    return mock.MagicMock()

                with mock.patch.object(managed.os, 'geteuid', return_value=1001), \
                        mock.patch.object(managed, 'active_go_binary', return_value='/toolchain/go'), \
                        mock.patch.object(managed, 'host_source_inventory_errors', return_value=[]), \
                        mock.patch.object(managed, 'prepared_host_commands', side_effect=prepare), \
                        mock.patch.object(managed.subprocess, 'Popen', side_effect=process) as popen, \
                        mock.patch('builtins.print'):
                    self.assertEqual(managed.main(), bool(status) or actions != ('run', 'pass'))
                    self.assertEqual(sum(call.args[0] == command for call in popen.call_args_list), 1)

    def test_inherited_cleanup_opt_in_stops_before_any_command(self):
        with mock.patch.dict(os.environ, {'CREWSHIP_TEST_DISPOSABLE_DOCKER': '1'}), \
                mock.patch.object(managed.os, 'geteuid', return_value=1001), \
                mock.patch.object(managed.subprocess, 'Popen') as popen, mock.patch('builtins.print'):
            self.assertTrue(managed.main())
            popen.assert_not_called()
