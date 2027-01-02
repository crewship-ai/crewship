"""Compare completed Chromium tests with an independent, unsharded Playwright list."""

import json
import os
from pathlib import Path
import subprocess
import sys


def specs(suite):
    yield from suite.get('specs', [])
    for child in suite.get('suites', []):
        yield from specs(child)


def inventory(report, *, executed):
    if report.get('errors'):
        raise ValueError('Playwright reported errors')
    tests = {}
    for spec in specs(report):
        key = spec['id']
        if not key or key in tests:
            raise ValueError('Missing or duplicate Playwright ID')
        test, = spec['tests']
        if test['projectName'] != 'chromium':
            raise ValueError('Unexpected browser project')
        if executed:
            result, = test['results']
            if (test['expectedStatus'] != 'passed' or test['status'] != 'expected'
                    or result['status'] != 'passed'):
                raise ValueError(f'Test {key} did not pass')
        tests[key] = spec['file']
    return tests


def discover(config, **variables):
    env = dict(os.environ, **variables)
    env.pop('CRAFT_PACKAGE_SHARD', None)
    env.pop('CRAFT_EDITOR_PART', None)
    env.pop('DEMO_WALK_SHARD', None)
    report = json.loads(subprocess.check_output([
        'pnpm', 'exec', 'playwright', 'test', f'--config=playwright.{config}.config.ts',
        '--list', '--reporter=json',
    ], env=env))
    return inventory(report, executed=False)


def completed(directory, shard=None):
    report = json.loads((directory / 'report.json').read_text())
    if shard and report['config']['shard'] != {'current': shard, 'total': 2}:
        raise ValueError('Wrong demo shard in report')
    return inventory(report, executed=True)


def verify_package(full, actual, shard):
    concurrency = {k: v for k, v in full.items() if v == 'sheet-concurrency.spec.ts'}
    editors = {k: v for k, v in full.items() if k not in concurrency}
    if len(editors) < 12 or len(concurrency) < 15:
        raise ValueError('Expected at least 12 editor and 15 concurrency tests')
    if actual != {'editors': editors, 'concurrency': concurrency}[shard]:
        raise ValueError(f'Incorrect completed tests for {shard}')


def verify_demo(full, first, second):
    if len(full) < 73 or len(first) != (len(full) + 1) // 2 or len(second) != len(full) // 2:
        raise ValueError('Unexpected demo walk counts')
    if first.keys() & second.keys() or {**first, **second} != full:
        raise ValueError('Demo walks must cover every test exactly once')


def demo_walks(first, second):
    kinds = (first / 'kinds.txt').read_text().strip()
    if not kinds or kinds != (second / 'kinds.txt').read_text().strip():
        raise ValueError('Demo walks must use the same application kinds')
    full = discover('demo-walk', DEMO_WALK_KINDS=kinds)
    verify_demo(full, completed(first, 1), completed(second, 2))


if __name__ == '__main__':
    mode, one, two = sys.argv[1:]
    if mode == 'demo':
        demo_walks(Path(one), Path(two))
    elif mode == 'packages':
        verify_package(discover('craft-packages'), completed(Path(one)), two)
    else:
        raise ValueError('Unknown Craft test suite')
