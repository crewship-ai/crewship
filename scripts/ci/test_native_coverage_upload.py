import io
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch
import zipfile

import native_coverage_upload as upload


class UploadTests(unittest.TestCase):
    def setUp(self):
        env = dict(GITHUB_RUN_ID='29', GITHUB_SHA='a' * 40, GITHUB_RUN_ATTEMPT='2', SHARD_INDEX='1')
        self.enterContext(patch.dict(os.environ, env))
        self.run = self.enterContext(patch.object(upload.subprocess, 'run'))
        self.api = self.enterContext(patch.object(upload, 'api'))
        self.enterContext(patch.object(upload.time, 'sleep'))
        self.receipt = dict(platform='macos-arm64', index=1, count=3, attempt=2, run_id='29',
                            source_sha=env['GITHUB_SHA'], selected=['pkg'], completed=['pkg'])
        self.raw = json.dumps(self.receipt).encode()
        self.source = Path(self.enterContext(tempfile.TemporaryDirectory())) / upload.FILE
        self.source.write_bytes(self.raw)
        self.name = 'native-coverage-macos-arm64-1-' + env['GITHUB_SHA']
        self.listing = json.dumps(dict(total_count=1, artifacts=[dict(id=13, name=self.name, expired=False)]))
        self.timeout = subprocess.CompletedProcess([], 1, stdout='connect ETIMEDOUT')

    def archive(self, data):
        result = io.BytesIO()
        with zipfile.ZipFile(result, 'w') as archive:
            archive.writestr(upload.FILE, data)
        return result.getvalue()

    def test_lost_ack_requires_the_exact_receipt(self):
        self.run.return_value = self.timeout
        self.api.side_effect = [self.listing, self.archive(self.raw)]
        upload.upload('node', self.source)
        self.run.assert_called_once()
        self.assertEqual(self.api.call_args_list[0].args[0], 'runs/29/artifacts?name=' + self.name)
        self.assertEqual(self.api.call_args.args[0], 'artifacts/13/zip')

    def test_bad_remote_sha_shard_attempt_or_contents_fail_without_replacing(self):
        self.run.return_value = self.timeout
        for changes in (dict(source_sha='other'), dict(index=2), dict(attempt=1), dict(completed=[])):
            self.run.reset_mock()
            self.api.side_effect = [self.listing, self.archive(json.dumps({**self.receipt, **changes}).encode())]
            with self.assertRaises(ValueError):
                upload.upload('node', self.source)
            self.run.assert_called_once()

    def test_retries_only_the_frozen_snapshot(self):
        self.api.return_value = '{"total_count":0,"artifacts":[]}'
        paths = []

        def transfer(cmd, env, **kwargs):
            self.assertEqual(cmd, ['node', '.ci-upload-action/dist/upload/index.js'])
            self.assertEqual(env['INPUT_NAME'], self.name)
            self.assertEqual(env['INPUT_OVERWRITE'], 'false')
            paths.append(Path(env['INPUT_PATH']))
            self.assertEqual(paths[-1].read_bytes(), self.raw)
            self.source.write_bytes(b'changed')
            return self.timeout

        self.run.side_effect = transfer
        with self.assertRaises(RuntimeError):
            upload.upload('node', self.source)
        self.assertEqual(len(paths), 3)
        self.assertEqual(len(set(paths)), 1)

    def test_bad_local_identity_and_permanent_upload_error_fail_closed(self):
        self.source.write_text(json.dumps({**self.receipt, 'index': 0}))
        with self.assertRaises(ValueError):
            upload.upload('node', self.source)
        self.run.assert_not_called()
        self.source.write_bytes(self.raw)
        self.run.return_value = subprocess.CompletedProcess([], 1, stdout='Forbidden')
        with self.assertRaises(RuntimeError):
            upload.upload('node', self.source)
        self.run.assert_called_once()
        self.api.assert_not_called()

    def test_conflict_after_timeout_can_only_reconcile(self):
        self.run.side_effect = [self.timeout, subprocess.CompletedProcess([], 1, stdout='409 Conflict')]
        self.api.side_effect = ['{"total_count":0,"artifacts":[]}', self.listing, self.archive(self.raw)]
        upload.upload('node', self.source)
        self.assertEqual(self.run.call_count, 2)
