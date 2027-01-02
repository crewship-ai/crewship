import subprocess
import unittest
from unittest.mock import patch

import install_glab


class InstallGlabTests(unittest.TestCase):
    def test_progress_url_does_not_make_compiler_eof_transient(self):
        self.assertFalse(install_glab.transient(
            'go: downloading https://example.org/a v1.0.0\ncompiler: unexpected EOF'))

    def test_permanent_failure_prevents_retry_of_another_module(self):
        missing = 'go: a: https://proxy.golang.org/a: 404 Not Found'
        timeout = 'go: b: https://proxy.golang.org/b: i/o timeout'
        for lines in ((missing, timeout), (timeout, missing)):
            self.assertFalse(install_glab.transient('\n'.join(lines)))
        self.assertTrue(install_glab.transient('go: downloading example.org/b v1.0.0\n' + timeout))
        self.assertFalse(install_glab.transient('go: downloading example.org/b v1.0.0\n'))

    @patch('install_glab.time.sleep')
    @patch('install_glab.subprocess.run')
    def test_partial_transfer_retries_the_same_checksummed_install(self, run, sleep):
        run.side_effect = [
            subprocess.CompletedProcess([], 1, stderr='Get "https://sum.golang.org/tile/1": stream error: stream ID 7; INTERNAL_ERROR'),
            subprocess.CompletedProcess([], 0),
        ]
        install_glab.glab()
        self.assertEqual(run.call_count, 2)
        self.assertEqual(run.call_args_list[0], run.call_args_list[1])
        self.assertEqual(run.call_args.args[0], ['go', 'install', 'gitlab.com/gitlab-org/cli/cmd/glab@v1.130.0'])
        self.assertEqual(run.call_args.kwargs['env']['GOSUMDB'], 'sum.golang.org')
        sleep.assert_called_once_with(2)

    @patch('install_glab.time.sleep')
    @patch('install_glab.subprocess.run')
    def test_integrity_errors_and_non_transport_failures_are_final(self, run, sleep):
        for message in ('sum.golang.org: checksum mismatch\nTLS handshake timeout',
                        'SECURITY ERROR: sum.golang.org: unexpected EOF',
                        'compiler: unexpected EOF', 'https://proxy.golang.org: 404 Not Found'):
            run.reset_mock()
            run.return_value = subprocess.CompletedProcess([], 1, stderr=message)
            with self.assertRaises(SystemExit):
                install_glab.glab()
            self.assertEqual(run.call_count, 1)
        sleep.assert_not_called()

    @patch('install_glab.time.sleep')
    @patch('install_glab.subprocess.run')
    def test_transport_retries_are_bounded(self, run, sleep):
        run.return_value = subprocess.CompletedProcess([], 1, stderr='https://sum.golang.org: HTTP/2 INTERNAL_ERROR')
        with self.assertRaises(SystemExit):
            install_glab.glab()
        self.assertEqual(run.call_count, 3)
        self.assertEqual(sleep.call_count, 2)
