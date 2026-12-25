"""Prepare one digest-pinned Alpine image per Linux Docker partition and require real test passes."""
import json
import os
from pathlib import Path
import re
import subprocess
import sys

ALPINE = 'sha256:294b683cb724975bec92580e1e685676bd4b50bda910ddb8c51d4cabeaec77e6'
DOCKER_PACKAGE = 'github.com/crewship-ai/crewship/internal/provider/docker'
DOCKER_TESTS = {
    'TestCrewNetworkIsolationIntegration', 'TestCleanupRuntimeCrewNetworkIntegration',
    'TestCrewNetworkMovesExistingServiceWithRuntimeIntegration', 'TestCrewNetworkInheritsInternalIntegration',
    'TestEgressFenceIntegration', 'TestEgressFenceOwnServicesIntegration',
    'TestEgressFenceServiceAddressChangeIntegration', 'TestEgressFenceServiceUnavailableIntegration',
    'TestEgressFenceServiceMoveFailureIntegration', 'TestEgressFenceStopEnsureIntegration',
    'TestCrewRuntimePauseEnsureIntegration',
}


def alpine():
    for registry in ('mirror.gcr.io', 'public.ecr.aws/docker'):
        ref = f'{registry}/library/alpine@{ALPINE}'
        try:
            pull = subprocess.run(['docker', 'pull', ref], stdout=sys.stderr, timeout=60)
        except subprocess.TimeoutExpired:
            continue
        if pull.returncode == 0:
            subprocess.run(['docker', 'tag', ref, 'alpine:3'], check=True, timeout=10)
            image = subprocess.check_output(['docker', 'image', 'inspect', '--format', '{{.Id}}', ref],
                                            text=True, timeout=10).strip()
            if not re.fullmatch(r'sha256:[0-9a-f]{64}', image):
                raise ValueError('Missing Alpine image ID')
            return image
    raise RuntimeError('Pinned Alpine unavailable from both mirrors')


def require_docker(events):
    results = []
    for line in events:
        event = json.loads(line)
        if (event.get('Package') == DOCKER_PACKAGE and event.get('Test') in DOCKER_TESTS
                and event['Action'] in ('pass', 'skip', 'fail')):
            results.append((event['Test'], event['Action']))
    if sorted(results) != sorted((test, 'pass') for test in DOCKER_TESTS):
        raise ValueError('All eleven real Docker integration tests must pass exactly once')


if __name__ == '__main__':
    command, = sys.argv[1:]
    if command == 'alpine':
        print(alpine())
    elif command == 'docker-results':
        with (Path(os.environ.get('CI_RESULTS_DIR', '.ci-results')) / 'go-test.jsonl').open() as events:
            require_docker(events)
    else:
        raise SystemExit('Unknown CI transfer')
