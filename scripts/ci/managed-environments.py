#!/usr/bin/env python3
"""Run required synthetic runtime fixtures; missing/skipped tests are failures.

Run from the repository root with Go, tmux, Docker and local alpine:3, postgres:16 and redis:7.
The service export fixture requires an isolated GitHub-hosted runner. Creates only
unique disposable test resources and cleans them up. No provider credentials,
paid requests, production mounts, registry resolution or global prune. The
activation fixture mounts only its temporary directories and test executable. CI prepares
its pinned images and explicit real Codex artifact separately; run this script as non-root with sudo
available for the managed launcher fixture and isolated UID65534 qualification; local use never pulls or retags images.
"""
import json
import os
import re
import subprocess
import sys
import stat
import tempfile
from concurrent.futures import ThreadPoolExecutor
from contextlib import contextmanager

PREFIX = 'github.com/crewship-ai/crewship/'
CLI_TESTS = {'cmd/crewship': {'TestKeeperAgentCLIVaultSidecarStandardTool'},
             'internal/orchestrator': {
    'TestNativeCLIShellEnvironment',
    'TestNativeVaultCLITrioProtocols',
    'TestNativeTmuxCurrentRunCannotInheritRevokedToken',
    'TestNativeTmuxFallbackStreamsFailure',
    'TestNativeTmuxFreshServerRunSettles',
    'TestNativeTmuxMissingSnapshotCannotSucceed',
    'TestNativeTmuxObserverCancellationReapsReaderAndRetainsOwner',
    'TestNativeTmuxProbeDoesNotTurnClientFailureIntoStopped',
    'TestNativeTmuxReaderKernelOwnership',
    'TestNativeTmuxRefusalTeardownPreservesOutsideHome',
    'TestNativeTmuxRefusesExistingSetupDirectory',
}}
CLI_ADAPTERS = ('CLAUDE_CODE', 'CODEX_CLI', 'OPENCODE')
EXPORT_TESTS = {'internal/backup': {'TestOrdinaryServiceExportsRealDocker'}}
PACKAGING_TESTS = {'internal/devcontainer': {'TestCodexNativePackaging'}}
SDK_TESTS = {
    'internal/provider/docker': {'TestAgentCLIRealDockerCleanAndRetainedUpgrade'},
    'internal/orchestrator': {'TestNativeVaultRealCrewContainerGlab', 'TestNativeKeeperRealCrewContainer', 'TestNativeKeeperCrewReplyMergedStreams', 'TestNativeKeeperCrewReplyRejectsAmbiguousStreams', 'TestNativeContainerOutputCancellationAndOverflow', 'TestNativeCredentialFixtureUsesProductionBatchStdin'},
}
TESTS = {
    'cmd/crewship-sidecar': {'TestDetachedLaunchSurvivesReaderAndRejectsDuplicate'},
    'internal/managedlaunch': {'TestNativeLauncherConformanceRealDocker'},
    'internal/orchestrator': {'TestManagedLaunchRealDocker', 'TestCodexOuterActualNativeDocker'},
    'internal/provider/docker': {
        'TestSandboxRuntimeRealDocker',
        'TestSandboxDisablesImageHealthcheckRealDocker',
        'TestCacheEvictionRealDockerRetag',
        'TestImageChange_RealHeartbeatSurvivesNewImageAdmission',
        'TestImageChange_RealIdleVerifierProtectsDetachedWork',
        'TestFencedRuntimeUpgradeAfterServerRestart',
        'TestCrewDataSurvivesContainerReplacement',
        'TestRuntimeReadyContainerizedServerBindSource',
    },
    'internal/toolchain': {'TestQualificationThroughDockerRuntime'},
    'internal/devcontainer': {'TestProvisionImmutableArtifact_RealRebuild'},
}
HOST_TESTS = {
    'internal/runoutput': {
        'TestHostCapacityDoesNotDiscountUnresolvedClaim',
        'TestHostCapacityReservationsSerializeAndCollectionReleases',
        'TestHostCapacitySettlesOnlyValidatedTerminalOutput',
        'TestHostCaptureHonorsHostUIDBoundary',
        'TestHostCaptureInspectFailureNeverInventsTerminal',
        'TestHostCaptureNaturalCompletionWinsLateCancellation',
        'TestHostCaptureOverflowStopsOnlyOwnedExecutionAndRetainsTerminal',
        'TestHostCaptureRefusesWorkloadWritableOrSymlinkDirectory',
        'TestHostCaptureSeparatesStreamsScrubsAndRejectsDuplicate',
        'TestHostCaptureStreamErrorStopsOwnedExecutionBeforeOutputError',
        'TestHostCaptureSurvivesActualControllerKill',
        'TestHostReplayExcludesConcurrentProjector',
        'TestHostRetentionRequiresTerminalAcknowledgementAndKeepsClaim',
        'TestHostRetentionResumesAfterLastSourceUnlinkBeforeReservationRelease',
        'TestHostRetentionResumesInterruptedUnlink',
        'TestHostStopConfirmedIsBoundToOneExecution',
        'TestHostStopConfirmedRejectsMalformedRecordsAndIdentities',
        'TestReplayCleansOnlyPrivateKnownCrashTemps',
        'TestReplayDoesNotAcknowledgeIncompleteLineOrInventTerminal',
        'TestReplayRefusesRewrittenAcknowledgedPrefix',
        'TestReplayRetainsStableKeysAcrossLostProjectionAcknowledgements',
        'TestCapturedCompletionTimeSurvivesReplay',
        'TestLegacyCompletionTimeRemainsUnknownAndBytesStable',
        'TestCapturedCompletionUsesExactDurableEventTime',
        'TestMalformedCapturedCompletionIsRejected',
    },
    'internal/orchestrator': {
        'TestHostCancelledRunSettlesOnlyWithItsOwnSessionStopReceipt',
        'TestHostCaptureQualificationFallsBackOnlyWhenUnsupported',
        'TestHostDetachedHoldDoesNotRestopOrOverwriteTerminalOutcome',
        'TestHostForcedLeaderExitRetainsOccupancyUntilWholeContainerAbsent',
        'TestHostRunAgentCompletesThroughDetachedHelperAndPreservesLiteralLaunch',
        'TestHostRunAgentExplicitStopRequiresRetainedTerminal',
        'TestHostRunAgentExplicitStopConfirmsProviderCancelledReceipt',
        'TestHostRunAgentObserverCancellationRetainsHomeThenRecoversResult',
        'TestHostRunAgentPollingStop',
        'TestHostRunAgentBackgroundLoopStopsAndKeepsOwnership',
        'TestHostStopReceiptSettlesProviderStoppedForcedEnds',
        'TestRetainedAcknowledgementRefusesActiveOwnerAndForeignRoot',
        'TestRetainedAcknowledgementRespectsAuthoritativeNonSuccess',
        'TestRetainedAnalysisIgnoresStderrAndRequiresStructuredTerminal',
        'TestRetainedAnalysisUsesSemanticFailureInsteadOfZeroExit',
        'TestRetainedAuthoritativeStatusMirrorsOverLocalTerminalObservation',
        'TestProtectedCompletionCallbackUsesPersistedExit',
    },
    'internal/provider/docker': {
        'TestHostCaptureAdmissionBindsConfirmedFenceStart',
        'TestHostCaptureAuthorityRejectsAmbiguousOrMismatchedInput',
        'TestHostCaptureAuthorityRetainsConfirmedContainerStart',
        'TestHostCaptureControllerUIDSupport',
        'TestHostCaptureDockerQualifiesTrustedStopHelper',
        'TestHostCaptureDockerStopsOnlyAdmittedExec',
        'TestHostCaptureDockerSurvivesControllerSIGKILL',
        'TestHostCapturePrepareRequiresSupportedControllerTransport',
        'TestHostCaptureRejectsBindAliasExposingSpoolAncestor',
        'TestHostCaptureRejectsBindBackedVolumeExposingSpool',
        'TestHostCaptureRejectsExposedSpoolBeforeAuthority',
        'TestHostCaptureRestoreRejectsForeignExecIdentity',
        'TestHostCaptureRestoreTellsAForgottenExec',
        'TestHostCaptureStartRefusesChangedContainerBeforeExecCreate',
        'TestHostCaptureStopRefusesRestartBeforeSignal',
    },
    'internal/server': {
        'TestChatMidRunRestart',
        'TestHostChatRetainedOutputSettlesSameAttemptAfterUnknownReturn',
        'TestHostChatLeaseExpiredRetainedFailureSettlesOnlyConfirmedEnd',
        'TestLegacyRetainedMetadataCannotInventCompletion',
        'TestRetainedCompletionAcknowledgesUntimedStagedResultWithReceipt',
        'TestRetainedCompletionRejectsStagedTimestampMismatch',
        'TestRetainedCompletionUsesCapturedTimeAfterHistoryPruning',
        'TestRetainedDockerServerRestartProjectsActualProviderExit',
        'TestRetainedOutputCannotSettleAnotherAgentWork',
        'TestRetainedOutputCannotSettleForeignWork',
        'TestRetainedOutputRefusesConflictingExitAfterTerminalPruning',
        'TestRetainedOutputRefusesForeignOwnership',
        'TestRetainedOutputRefusesKindConflictWithReceiptWithoutExit',
        'TestRetainedOutputReplaysAcrossAcknowledgementFailure',
        'TestRetainedOutputSettlesAfterRoutineTerminalWithoutExit',
        'TestRetainedOutputTerminalReceiptSurvivesPruningAndLostACK',
        'TestRetainedOutputZeroExitInBandFailureCannotSucceed',
        'TestRetainedRunWithUnverifiableOwnershipSettlesWithoutProjection',
        'TestRetainedRunAgentLookupErrorDoesNotSettle',
    },
}

# All tests guarded by the three shared host-UID fixtures are mandatory here.
# The subprocess helper is invoked by the controller-kill test; running it
# without its private child environment deliberately performs no fixture work.
HOST_FIXTURE_GROUPS = {
    'internal/runoutput': ('host_unix_test.go', 'host_capacity_test.go', 'replay_test.go',
                           'completion_time_test.go'),
    'internal/orchestrator': ('run_output_analysis_test.go', 'run_output_host_test.go',
                              'run_output_runagent_test.go', 'run_completion_time_test.go'),
    'internal/server': ('retained_output_test.go', 'retained_completion_time_test.go',
                        'retained_ownership_settlement_test.go', 'mid_restart_test.go'),
    'internal/provider/docker': ('host_capture_test.go', 'host_capture_linux_test.go'),
}
HOST_FIXTURE_HELPERS = {('internal/runoutput', 'TestHostCaptureSubprocess')}


def host_source_inventory_errors(root='.'):
    errors = []
    for package, files in HOST_FIXTURE_GROUPS.items():
        for filename in files:
            with open(os.path.join(root, package, filename)) as source:
                names = set(re.findall(r'^func (Test\w+)\(', source.read(), re.MULTILINE))
            for name in sorted(names):
                if (package, name) not in HOST_FIXTURE_HELPERS and name not in HOST_TESTS[package]:
                    errors.append(f'{package}/{name}: guarded fixture missing from required lane')
    return errors

REQUIRED = {(PREFIX + package, name)
            for suites in (TESTS, EXPORT_TESTS, HOST_TESTS, CLI_TESTS, PACKAGING_TESTS, SDK_TESTS)
            for package, names in suites.items() for name in names}
REQUIRED.update((PREFIX + 'internal/orchestrator', 'TestNativeCLIShellEnvironment/' + adapter)
                for adapter in CLI_ADAPTERS)
REQUIRED.update((PREFIX + 'internal/orchestrator', 'TestNativeCLIShellEnvironment/' + adapter + '/' + mode)
                for adapter in CLI_ADAPTERS for mode in ('direct', 'tmux', 'fallback'))
REQUIRED.update((PREFIX + 'internal/orchestrator', 'TestNativeVaultCLITrioProtocols/' + adapter)
                for adapter in CLI_ADAPTERS)
REQUIRED.update((PREFIX + 'internal/orchestrator', name + '/' + shell)
                for name in ('TestNativeTmuxReaderKernelOwnership',
                             'TestNativeTmuxObserverCancellationReapsReaderAndRetainsOwner',
                             'TestNativeTmuxFreshServerRunSettles')
                for shell in ('dash', 'busybox'))
REQUIRED.update((PREFIX + 'internal/orchestrator', 'TestNativeTmuxMissingSnapshotCannotSucceed/' + shell + '/' + mode + '/' + missing)
                for shell in ('dash', 'busybox')
                for mode in ('tmux', 'fallback') for missing in ('env', 'run.sh', 'early-exit'))
REQUIRED.add((PREFIX + 'internal/orchestrator',
              'TestNativeTmuxProbeDoesNotTurnClientFailureIntoStopped/exact-session-targets'))
REQUIRED.update((PREFIX + 'internal/devcontainer', 'TestCodexNativePackaging/' + mode)
                for mode in ('clean', 'upgrade'))
REQUIRED.update((PREFIX + 'internal/provider/docker', 'TestAgentCLIRealDockerCleanAndRetainedUpgrade/' + mode)
                for mode in ('clean', 'retained-upgrade'))
REQUIRED.update((PREFIX + 'internal/orchestrator', 'TestNativeContainerOutputCancellationAndOverflow/' + mode)
                for mode in ('cancel', 'overflow'))
CLEANUP_TEST = 'TestCrewCredentialRemovalGateDockerReplay'
REQUIRED.add((PREFIX + 'internal/api', CLEANUP_TEST))
HOST_UID = 65534
CHAT_TEST = 'TestNativeChatJournalDocker'
RESTART_TEST = 'TestRestartCrewAgents_RealDocker'
REQUIRED.add((PREFIX + 'internal/api', CHAT_TEST))
REQUIRED.add((PREFIX + 'internal/api', RESTART_TEST))


def chat_command(go_binary='go'):
    # Both use the preloaded Alpine image. Reuse the static API binary
    # the chat test already needs instead of compiling the package twice.
    return ['env', 'CGO_ENABLED=0', go_binary, 'test', '-tags', 'artifact_project_browser,native_chat',
            '-p', '1', '-count=1', '-timeout=3m', '-json', '-run', '^(' + CHAT_TEST + '|' + RESTART_TEST + ')$', './internal/api']


def cleanup_command(go_binary='go'):
    # -exec scopes the opt-in to this test binary, excluding even the Go build.
    return [go_binary, 'test', '-tags', 'integration', '-p', '1', '-count=1',
            '-timeout=3m', '-json', '-run', '^' + CLEANUP_TEST + '$',
            '-exec', '/usr/bin/env CREWSHIP_TEST_DISPOSABLE_DOCKER=1', './internal/api']


def failures(events, returncode):
    started, passed, rejected = set(), set(), set()
    for event in events:
        key = (event.get('Package'), event.get('Test'))
        if key not in REQUIRED:
            continue
        action = event.get('Action')
        if action == 'run':
            started.add(key)
        elif action == 'pass':
            passed.add(key)
        elif action in ('skip', 'fail'):
            rejected.add(key)
    errors = ['go test failed'] if returncode else []
    errors.extend(f'{package}/{name}: required test did not run and pass'
                  for package, name in sorted(REQUIRED - (started & passed)))
    errors.extend(f'{package}/{name}: required test was skipped or failed'
                  for package, name in sorted(rejected))
    return errors


def active_go_binary():
    # sudo changes HOME/toolchain caches. Resolve the already selected toolchain
    # as the runner before crossing that boundary rather than reselecting Go.
    root = subprocess.check_output(['go', 'env', 'GOROOT'], text=True).strip()
    binary = os.path.join(root, 'bin', 'go')
    if not os.path.isabs(root) or not os.path.isfile(binary) or not os.access(binary, os.X_OK):
        raise RuntimeError('active Go toolchain is not an executable absolute path')
    return binary


def export_command(go_binary='go'):
    # Separate package timeout includes the test's independent cleanup budget.
    name, = EXPORT_TESTS['internal/backup']
    return [go_binary, 'test', '-tags', 'integration', '-p', '1', '-count=1',
            '-timeout=6m', '-json', '-run', '^' + re.escape(name) + '$', './internal/backup']


def commands(go_binary='go'):
    # Preserve the original non-root profile for all existing Docker fixtures.
    # Only the new launcher fixture needs a host UID distinct from agent 1001.
    legacy = {package: names for package, names in TESTS.items()
              if package != 'internal/orchestrator'}
    result = []
    native = os.environ.get('CREWSHIP_TEST_CODEX_NATIVE', '')
    if native and not os.path.isabs(native):
        raise ValueError('real native Codex fixture requires an absolute artifact path')
    privileged_path = os.environ['PATH']
    if os.path.isabs(go_binary):
        privileged_path = os.path.dirname(go_binary) + os.pathsep + privileged_path
    for packages, prefix in (
            (legacy, []),
            ({'internal/orchestrator': TESTS['internal/orchestrator']},
             ['sudo', 'env', 'PATH=' + privileged_path, 'GOTOOLCHAIN=local']),
            (CLI_TESTS, []),
            (PACKAGING_TESTS, []),
            (SDK_TESTS, [])):
        pattern = '^(' + '|'.join(re.escape(name) for names in packages.values()
                                 for name in sorted(names)) + ')$'
        command = prefix + [go_binary, 'test', '-tags', 'integration', '-p', '1', '-count=1',
                            '-timeout=' + ('10m' if packages is PACKAGING_TESTS else ('5m' if packages is SDK_TESTS else ('8m' if prefix else '3m'))), '-json', '-run', pattern]
        command.extend('./' + package for package in packages)
        if prefix and native:
            command.extend(['-args', '-codex-outer-native-artifact=' + native])
        result.append(command)
    return result


def host_commands(artifacts, home, docker_gid, go_binary='go'):
    result = []
    for package, names in HOST_TESTS.items():
        pattern = '^(' + '|'.join(re.escape(name) for name in sorted(names)) + ')$'
        result.append([
            go_binary, 'tool', 'test2json', '-t', '-p', PREFIX + package,
            'sudo', '-n', 'setpriv', '--reuid=' + str(HOST_UID),
            '--regid=' + str(docker_gid), '--clear-groups',
            'env', '-i', 'PATH=' + os.environ['PATH'], 'TMPDIR=/tmp', 'HOME=' + home,
            'CREWSHIP_HOST_CAPTURE_REQUIRE_UNPRIVILEGED=1',
            'CREWSHIP_HOST_CAPTURE_BINARY=' + os.path.join(artifacts, 'crewship'),
            'CREWSHIP_HOST_CAPTURE_SIDECAR=' + os.path.join(artifacts, 'crewship-sidecar'),
            os.path.join(artifacts, package.replace('/', '-') + '.test'),
            '-test.v=test2json', '-test.run=' + pattern, '-test.timeout=3m',
        ])
    return result


@contextmanager
def prepared_host_commands(go_binary='go'):
    endpoint = os.environ.get('DOCKER_HOST', 'unix:///var/run/docker.sock')
    if not endpoint.startswith('unix://'):
        raise RuntimeError('protected capture qualification requires a local Unix Docker socket')
    socket = endpoint[len('unix://'):]
    socket_info = os.stat(socket)
    if not stat.S_ISSOCK(socket_info.st_mode):
        raise RuntimeError('Docker endpoint is not a Unix socket')
    identity = ['sudo', '-n', 'setpriv', '--reuid=' + str(HOST_UID),
                '--regid=' + str(socket_info.st_gid), '--clear-groups']
    # Only fresh build artifacts are public-readable. Test HOME and all runtime
    # spools remain private to the distinct UID; no source checkout is chowned.
    with tempfile.TemporaryDirectory(prefix='crewship-host-qualification-', dir='/tmp') as artifacts:
        os.chmod(artifacts, 0o755)
        for package, name in (('cmd/crewship', 'crewship'),
                              ('cmd/crewship-sidecar', 'crewship-sidecar')):
            build_env = dict(os.environ, CGO_ENABLED='0')
            subprocess.run([go_binary, 'build', '-o', os.path.join(artifacts, name), './' + package], check=True,
                           env=build_env)
        for package in HOST_TESTS:
            subprocess.run([go_binary, 'test', '-tags', 'integration', '-c', '-o',
                            os.path.join(artifacts, package.replace('/', '-') + '.test'),
                            './' + package], check=True)
        for name in os.listdir(artifacts):
            os.chmod(os.path.join(artifacts, name), 0o755)
        home = subprocess.check_output(identity + ['mktemp', '-d',
                    '/tmp/crewship-host-qualification-home.XXXXXXXX'], text=True).strip()
        if not re.fullmatch(r'/tmp/crewship-host-qualification-home\.[A-Za-z0-9]{8}', home):
            raise RuntimeError('unexpected private qualification HOME')
        info = os.lstat(home)
        if not stat.S_ISDIR(info.st_mode) or info.st_uid != HOST_UID or info.st_mode & 0o077:
            raise RuntimeError('qualification HOME is not private to the test UID')
        try:
            commands = host_commands(artifacts, home, socket_info.st_gid, go_binary)
            for command in commands:
                # Preserve an explicitly selected local rootless socket without
                # inheriting the runner's unrelated credentials or configuration.
                command.insert(command.index('CREWSHIP_HOST_CAPTURE_REQUIRE_UNPRIVILEGED=1'),
                               'DOCKER_HOST=' + endpoint)
            yield commands
        finally:
            subprocess.run(identity + ['python3', '-c',
                'import shutil,sys; shutil.rmtree(sys.argv[1])', home], check=True)


def read_suite(suite):
    events = []
    malformed = False
    code = 0
    for command in suite:
        with subprocess.Popen(command, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
                              text=True) as process:
            for line in process.stdout:
                print(line, end='', flush=True)
                try:
                    event = json.loads(line)
                    if not isinstance(event, dict):
                        malformed = True
                    elif event.get('Action') in ('run', 'pass', 'skip', 'fail'):
                        events.append(event)
                except json.JSONDecodeError:
                    malformed = True
            code = process.wait() or code
    return events, malformed, code


def main():
    if os.geteuid() == 0:
        print('ERROR: run this suite as non-root; only the managed launcher test is elevated.',
              file=sys.stderr)
        return True
    if 'CREWSHIP_TEST_DISPOSABLE_DOCKER' in os.environ:
        print('ERROR: disposable Docker opt-in must be scoped to the cleanup test.', file=sys.stderr)
        return True
    events = []
    malformed = False
    code = 0

    def collect(result):
        nonlocal malformed, code
        received, invalid, status = result
        events.extend(received)
        malformed |= invalid
        code = status or code

    def run_suite(suite):
        collect(read_suite(suite))

    def run_existing():
        nonlocal code
        go_binary = active_go_binary()
        run_suite([export_command(go_binary)])
        chat = read_suite([chat_command(go_binary)])
        collect(chat)
        for name in (CHAT_TEST, RESTART_TEST):
            actions = [e['Action'] for e in chat[0]
                       if (e.get('Package'), e.get('Test')) == (PREFIX + 'internal/api', name)]
            if actions != ['run', 'pass']:
                print(f'ERROR: expected run then pass for {name} from the managed API process', file=sys.stderr)
                code = 1
        run_suite(commands(go_binary))
        with prepared_host_commands(go_binary) as suite:
            run_suite(suite)

    try:
        inventory_errors = host_source_inventory_errors()
        if inventory_errors:
            raise RuntimeError('; '.join(inventory_errors))
        # One independent, unprivileged Go build (-p 1) shares the existing
        # step budget. Keep streams separate and join before the verdict.
        with ThreadPoolExecutor(max_workers=1) as pool:
            cleanup = pool.submit(read_suite, [cleanup_command(active_go_binary())])
            run_existing()
            result = cleanup.result()
            collect(result)
            # Other processes cannot supply either half of the replay proof.
            actions = [e['Action'] for e in result[0]
                       if (e.get('Package'), e.get('Test')) == (PREFIX + 'internal/api', CLEANUP_TEST)]
            if actions != ['run', 'pass']:
                print(f'ERROR: expected run then pass from the {CLEANUP_TEST} process', file=sys.stderr)
                code = 1
    except (OSError, RuntimeError, subprocess.SubprocessError) as error:
        print('ERROR: protected host qualification setup failed: ' + str(error), file=sys.stderr)
        code = 1
    errors = failures(events, code)
    if malformed:
        errors.append('go test emitted invalid JSON evidence')
    for error in errors:
        print('ERROR: ' + error, file=sys.stderr)
    if not errors:
        print(f'All {len(REQUIRED)} required managed-environment fixtures passed.')
    return bool(errors)


if __name__ == '__main__':
    sys.exit(main())
