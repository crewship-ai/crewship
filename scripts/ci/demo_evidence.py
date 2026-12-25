"""Export only the failed demo's screenshot and Playwright action timeline."""
import json
from pathlib import Path
import re
import shutil
import sys
import zipfile


def timeline(raw):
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
        for key in ('origin', 'browserName', 'platform', 'contextId', 'callId', 'parentId', 'pageId', 'class', 'method'):
            value = event.get(key)
            if isinstance(value, str) and re.fullmatch(r'[\w@.-]{1,96}', value):
                row[key] = value
        if kind == 'context-options':
            row['options'] = {}
        if kind == 'before':
            if event.get('method') == 'pw:api':
                row['method'] = 'pw:api'
            row['params'] = {}
            row['title'] = '.'.join(row.get(key, '') for key in ('class', 'method'))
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
            for name in source.namelist():
                if re.fullmatch(r'[\w-]+\.trace', name):
                    output.writestr(name, ''.join(timeline(source.read(name))))
                    output.writestr(name.removesuffix('.trace') + '.network', b'')


if __name__ == '__main__':
    export(Path(sys.argv[1]), Path(sys.argv[2]))
