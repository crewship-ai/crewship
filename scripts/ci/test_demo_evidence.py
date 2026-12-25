import json
from pathlib import Path
import tempfile
import unittest
import zipfile

from demo_evidence import export


class DemoEvidenceTests(unittest.TestCase):
    def test_only_failed_screenshots_and_action_timing_leave_the_runner(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp, 'playwright')
            failed = root / 'failed'
            failed.mkdir(parents=True)
            (root / 'passed').mkdir()
            (root / 'passed' / 'seen.png').write_bytes(b'other screen')
            (failed / 'seen.png').write_bytes(b'failed screen')
            events = [
                dict(type='context-options', version=8, contextId='private', browserName='private', platform='private', origin='private', options={'storageState': 'private'}),
                dict(type='before', callId='private', startTime=17, pageId='private', parentId='private-parent', **{'class': 'private'}, method='click', title='private', params={'selector': 'private'}),
                dict(type='after', callId='private', endTime=23, result='private', error={'message': 'private'}),
                dict(type='console', text='private'),
                dict(type='error', message='private'),
                dict(type='before', callId='private-parent', method='private'),
            ]
            with zipfile.ZipFile(failed / 'trace.zip', 'w') as archive:
                archive.writestr('0-trace.trace', '\n'.join(map(json.dumps, events)))
                archive.writestr('0-trace.network', 'private')
                archive.writestr('resources/private', 'private')
            out = Path(tmp, 'evidence')
            export(root, out)
            self.assertFalse((out / 'passed').exists())
            self.assertEqual((out / 'failed' / 'seen.png').read_bytes(), b'failed screen')
            with zipfile.ZipFile(out / 'failed' / 'playwright-actions.zip') as archive:
                self.assertEqual(set(archive.namelist()), {'0-trace.trace', '0-trace.network'})
                self.assertEqual(archive.read('0-trace.network'), b'')
                raw = archive.read('0-trace.trace')
                self.assertNotIn(b'private', raw)
                context, start, end, error, parent = map(json.loads, raw.splitlines())
                self.assertEqual(context['version'], 8)
                self.assertEqual(start['method'], 'click')
                self.assertEqual(start['callId'], end['callId'])
                self.assertEqual(start['parentId'], parent['callId'])
                self.assertNotEqual(start['callId'], parent['callId'])
                self.assertEqual(end['endTime'] - start['startTime'], 6)
                self.assertIn('error', end)
                self.assertEqual(error['type'], 'error')
