import json
from pathlib import Path
import re
import subprocess
import unittest
from unittest.mock import patch

import docker_fixture as fixture


class DockerFixtureTests(unittest.TestCase):
    @patch('docker_fixture.subprocess.check_output')
    @patch('docker_fixture.subprocess.run')
    def test_only_the_same_digest_can_be_used_after_mirror_failure(self, run, inspect):
        self.assertRegex(fixture.ALPINE, r'^sha256:[a-f0-9]{64}$')
        image = 'sha256:' + 'b' * 64
        inspect.return_value = image + '\n'
        run.side_effect = [subprocess.CompletedProcess([], 1), subprocess.CompletedProcess([], 0), None]
        self.assertEqual(fixture.alpine(), image)
        refs = [host + '/library/alpine@' + fixture.ALPINE for host in ('mirror.gcr.io', 'public.ecr.aws/docker')]
        self.assertEqual([call.args[0] for call in run.call_args_list],
                         [['docker', 'pull', ref] for ref in refs] + [['docker', 'tag', refs[1], 'alpine:3']])
        self.assertEqual(inspect.call_args.args[0][-1], refs[1])

    @patch('docker_fixture.subprocess.run')
    def test_no_image_is_a_failure(self, run):
        run.side_effect = [subprocess.TimeoutExpired('docker', 60), subprocess.CompletedProcess([], 1)]
        with self.assertRaises(RuntimeError):
            fixture.alpine()
        self.assertEqual(run.call_count, 2)

    def test_all_eleven_linux_docker_tests_must_run(self):
        docker = Path(__file__).resolve().parents[2] / 'internal/provider/docker'
        files = [docker / 'crew_network_integration_linux_test.go', *docker.glob('egress_fence*_integration_linux_test.go')]
        names = {name for path in files for name in re.findall(r'^func (Test\w+Integration)\(', path.read_text(), re.M)}
        self.assertEqual(len(names), 11)
        self.assertEqual(fixture.DOCKER_TESTS, names)
        events = [json.dumps(dict(Package=fixture.DOCKER_PACKAGE, Test=name, Action='pass')) for name in names]
        fixture.require_docker(events)
        for invalid in [events[1:], events + events[:1], [events[0].replace('pass', 'skip'), *events[1:]]]:
            with self.assertRaises(ValueError):
                fixture.require_docker(invalid)
