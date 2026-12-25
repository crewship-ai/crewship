import json
from pathlib import Path
import subprocess
import sys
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

    def test_editor_actions_have_timing_but_no_browser_or_user_data(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp, 'playwright')
            failed = root / 'secret-workbook'
            failed.mkdir(parents=True)
            (failed / 'seen.png').write_bytes(b'secret-image')
            (failed / 'report.json').write_text('secret-report')
            events = [
                dict(type='context-options', options={'storageState': {'cookies': ['secret-cookie']}}),
                dict(type='before', callId='secret-id', method='expect', startTime=123.5,
                     title='secret-title', params={'selector': 'sheet-panel-state secret-selector',
                                                   'expressionArg': 'data-version', 'token': 'secret-token'}),
                dict(type='after', callId='secret-id', endTime=30123.5,
                     error={'message': 'secret-error'}, attachments=['secret-image']),
                dict(type='before', callId='secret-pending', startTime=30200, title='expect.toBeVisible secret'),
                dict(type='console', text='secret-log'),
            ]
            with zipfile.ZipFile(failed / 'trace.zip', 'w') as archive:
                archive.writestr('0-trace.trace', '\n'.join(map(json.dumps, events)))
                archive.writestr('0-trace.network', 'Authorization: Bearer secret-token')
                archive.writestr('resources/secret', 'secret-source')
            out = Path(tmp, 'evidence')
            export(root, out, actions_only=True)
            path = out / 'failure-1' / 'playwright-actions.zip'
            self.assertEqual(list(out.rglob('*')), [path.parent, path])
            with zipfile.ZipFile(path) as archive:
                self.assertEqual(set(archive.namelist()), {'0-trace.trace', '0-trace.network', 'timeline.json'})
                for name in archive.namelist():
                    self.assertNotIn(b'secret', archive.read(name))
                self.assertEqual(json.loads(archive.read('timeline.json')), [
                    dict(step='Wait for Sheet version', startMs=123.5, durationMs=30000, failed=True),
                    dict(step='toBeVisible', startMs=30200, durationMs=None),
                ])

    def test_missing_trace_cannot_trigger_an_upload(self):
        with tempfile.TemporaryDirectory() as tmp:
            out = Path(tmp, 'evidence')
            with self.assertRaisesRegex(ValueError, 'No editor traces'):
                export(Path(tmp), out, actions_only=True)
            self.assertFalse(out.exists())

    def test_corrupt_second_trace_leaves_no_partial_upload(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp, 'playwright')
            for name in ('a', 'b'):
                (root / name).mkdir(parents=True)
            with zipfile.ZipFile(root / 'a' / 'trace.zip', 'w') as archive:
                archive.writestr('test.trace', json.dumps(dict(type='before', callId='1', startTime=1)))
            (root / 'b' / 'trace.zip').write_bytes(b'broken')
            out = Path(tmp, 'evidence')
            with self.assertRaises(zipfile.BadZipFile):
                export(root, out, actions_only=True)
            self.assertFalse(out.exists())

    def test_cli_hides_corrupt_zip_header_in_both_modes(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp, 'playwright')
            failed = root / 'failed'
            failed.mkdir(parents=True)
            trace = failed / 'trace.zip'
            with zipfile.ZipFile(trace, 'w') as archive:
                archive.writestr('test.trace', '{}')
            # Keep the central directory intact so the exporter opens the bad local header.
            trace.write_bytes(trace.read_bytes().replace(b'test.trace', b'secret-key', 1))
            with zipfile.ZipFile(trace) as archive, self.assertRaisesRegex(zipfile.BadZipFile, 'secret-key'):
                archive.read('test.trace')
            for flags in ([], ['--actions-only']):
                with self.subTest(flags=flags):
                    out = Path(tmp, 'out')
                    result = subprocess.run(
                        [sys.executable, '-B', Path(__file__).with_name('demo_evidence.py'), *flags, root, out],
                        capture_output=True, text=True,
                    )
                    self.assertEqual(result.returncode, 1)
                    self.assertEqual(result.stdout, '')
                    self.assertEqual(result.stderr, 'Could not sanitize Playwright evidence.\n')
                    self.assertFalse(out.exists())
