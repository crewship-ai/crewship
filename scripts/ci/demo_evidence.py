"""Rebuild Playwright action timelines. Only demo walks may include a screenshot."""
import argparse
import json
from pathlib import Path
import re
import shutil
import sys
import tempfile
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


def action_name(event, row):
    # Titles, selectors and custom assertion messages can contain arbitrary input.
    # Only emit fixed labels, even for an assertion that includes a workbook name.
    params = event.get('params') or {}
    title = str(event.get('title') or event.get('apiName', ''))
    selector = str(params.get('selector', ''))
    if 'sheet-panel-state' in selector and 'data-version' in str(params.get('expressionArg', '')):
        return 'Wait for Sheet version'
    for name in ('toHaveAttribute', 'toBeVisible', 'toHaveText', 'toBeEnabled', 'toHaveCount',
                 'waitForSelector', 'waitForResponse', 'waitForEvent', 'waitForFunction',
                 'click', 'goto', 'reload', 'fill', 'press', 'evaluate'):
        if event.get('method') == name or re.search(r'\b' + name + r'\b', title):
            return name
    return '.'.join(row.get(key, 'unknown') for key in ('class', 'method'))


def timeline(raw, ids, actions=None):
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
            if actions is None:
                row['title'] = '.'.join(row.get(key, 'unknown') for key in ('class', 'method'))
            else:
                row['title'] = action_name(event, row)
                actions[row['callId']] = dict(step=row['title'], startMs=row['startTime'], durationMs=None)
        if kind == 'after' and actions is not None and row.get('callId') in actions:
            action = actions[row['callId']]
            action['durationMs'] = row['endTime'] - action['startMs']
            action['failed'] = bool(event.get('error'))
        if kind == 'after' and event.get('error'):
            row['error'] = {'name': 'Error', 'message': 'Action failed. See the job log.'}
        yield json.dumps(row) + '\n'


def export(root, destination, *, actions_only=False):
    # Publish the directory only after every input has been sanitized.
    if destination.exists() or destination.is_symlink():
        raise FileExistsError(destination)
    with tempfile.TemporaryDirectory(dir=destination.parent) as temp:
        staging = Path(temp, 'output')
        staging.mkdir()
        write_archives(root, staging, actions_only)
        if actions_only and not any(staging.iterdir()):
            raise ValueError('No editor traces available')
        staging.rename(destination)


def write_archives(root, destination, actions_only):
    for index, trace in enumerate(sorted(root.glob('*/trace.zip')), 1):
        if trace.is_symlink() or trace.parent.is_symlink():
            continue
        folder = destination / (f'failure-{index}' if actions_only else trace.parent.name)
        folder.mkdir()
        image = trace.with_name('seen.png')
        if not actions_only and image.is_file() and not image.is_symlink() and image.stat().st_size:
            shutil.copyfile(image, folder / image.name)
        with zipfile.ZipFile(trace) as source, zipfile.ZipFile(folder / 'playwright-actions.zip', 'x', zipfile.ZIP_DEFLATED) as output:
            ids = {}
            actions = {} if actions_only else None
            stream = 0
            for name in source.namelist():
                if re.fullmatch(r'(?:test|(?:[0-9]+-)?trace)\.trace', name):
                    raw = source.read(name)
                    if actions_only and name != 'test.trace':
                        name = f'{stream}-trace.trace'
                        stream += 1
                    output.writestr(name, ''.join(timeline(raw, ids, actions)))
                    output.writestr(name.removesuffix('.trace') + '.network', b'')
            if actions_only:
                if not actions:
                    raise ValueError('Trace contains no actions')
                rows = sorted(actions.values(), key=lambda row: row['startMs'])
                output.writestr('timeline.json', json.dumps(rows, allow_nan=False, indent=2))


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--actions-only', action='store_true')
    parser.add_argument('root', type=Path)
    parser.add_argument('destination', type=Path)
    args = parser.parse_args()
    try:
        export(args.root, args.destination, actions_only=args.actions_only)
    except Exception:
        # ZIP and OS exceptions can include untrusted filenames in the public log.
        print('Could not sanitize Playwright evidence.', file=sys.stderr)
        sys.exit(1)
