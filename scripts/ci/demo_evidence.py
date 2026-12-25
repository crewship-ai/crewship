"""Export only the failed demo's screenshot and Playwright action timeline."""
import json
from pathlib import Path
import re
import shutil
import sys
import zipfile


FIELDS = {
    'origin': ('library', 'testRunner'),
    'browserName': ('chromium',),
    'platform': ('linux', 'darwin', 'win32'),
    'class': ('Test', 'Browser', 'BrowserContext', 'Page', 'Frame', 'Locator', 'ElementHandle', 'APIRequestContext'),
    'method': ('pw:api', 'hook', 'test.step', 'expect', 'launch', 'newContext', 'newPage', 'goto', 'click',
               'count', 'queryCount', 'getAttribute', 'innerText', 'textContent', 'isVisible', 'evaluate',
               'evaluateExpression', 'evaluateExpressionHandle', 'evalOnSelectorAll', 'setContent', 'screenshot',
               'scrollIntoViewIfNeeded', 'waitForSelector', 'fetch', 'close'),
}


def timeline(raw, ids):
    # Even with snapshots off, traces can contain authenticated requests,
    # storage state, form values and evaluated code. Rebuild, never copy.
    for line in raw.splitlines():
        event = json.loads(line)
        kind = event.get('type')
        if kind == 'error':
            yield json.dumps({'type': 'error', 'message': 'Test failed. See the job log.'}) + '\n'
            continue
        if kind not in ('context-options', 'before', 'after'):
            continue
        row = {'type': kind}
        for key in ('version', 'wallTime', 'monotonicTime', 'startTime', 'endTime'):
            if isinstance(event.get(key), (int, float)):
                row[key] = event[key]
        for key, allowed in FIELDS.items():
            if event.get(key) in allowed:
                row[key] = event[key]
        # Calls can span the runner and browser streams in a single archive.
        for key, prefix in (('callId', 'call'), ('parentId', 'call'), ('contextId', 'context'), ('pageId', 'page')):
            value = event.get(key)
            if isinstance(value, str) and value:
                row[key] = ids.setdefault((prefix, value), f'{prefix}@{len(ids) + 1}')
        if kind == 'context-options':
            row['options'] = {}
        if kind == 'before':
            row['params'] = {}
            row['title'] = '.'.join(row.get(key, 'unknown') for key in ('class', 'method'))
        if kind == 'after' and event.get('error'):
            row['error'] = {'name': 'Error', 'message': 'Action failed. See the job log.'}
        yield json.dumps(row) + '\n'


def export(root, destination):
    destination.mkdir()
    for trace in root.glob('*/trace.zip'):
        if trace.is_symlink() or trace.parent.is_symlink():
            continue
        folder = destination / trace.parent.name
        folder.mkdir()
        image = trace.with_name('seen.png')
        if image.is_file() and not image.is_symlink() and image.stat().st_size:
            shutil.copyfile(image, folder / image.name)
        with zipfile.ZipFile(trace) as source, zipfile.ZipFile(folder / 'playwright-actions.zip', 'x', zipfile.ZIP_DEFLATED) as output:
            ids = {}
            for name in source.namelist():
                if re.fullmatch(r'(?:test|(?:[0-9]+-)?trace)\.trace', name):
                    output.writestr(name, ''.join(timeline(source.read(name), ids)))
                    output.writestr(name.removesuffix('.trace') + '.network', b'')


if __name__ == '__main__':
    export(Path(sys.argv[1]), Path(sys.argv[2]))
