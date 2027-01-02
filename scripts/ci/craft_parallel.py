"""Run two isolated Craft servers on one runner, then check the full editor inventory."""
from concurrent.futures import ThreadPoolExecutor
import os
from pathlib import Path
import subprocess
import sys

from craft_browser_coverage import completed, discover, verify_package


PACKAGES = Path('build/craft-components/dist')


def run_part(mode, index):
    env = dict(os.environ, CRAFT_GATE_PORT=str(18480 + index))
    # Only the parent may publish the shard result, after checking both reports.
    env.pop('GITHUB_OUTPUT', None)
    env.pop('CRAFT_EDITOR_PART', None)
    if mode == 'demo':
        env.update(DEMO_WALK_SHARD=f'{index}/2', DEMO_WALK_WORKERS='2')
    else:
        env['CRAFT_EDITOR_PART'] = ('main', 'foreign')[index - 1]
    return subprocess.run(['bash', 'scripts/ci/craft-package-gate.sh', './crewship',
                           str(PACKAGES), f'craft-gate-results-{index}'], env=env).returncode


def run(mode):
    if mode not in ('demo', 'editors'):
        raise ValueError('unknown Craft suite')
    with ThreadPoolExecutor(max_workers=2) as pool:
        results = list(pool.map(lambda i: run_part(mode, i), (1, 2)))
    with open(os.environ['GITHUB_OUTPUT'], 'a') as output:
        for index, code in enumerate(results, 1):
            if code:
                print(f'failed{index}=true', file=output)
                print(f'::error::{mode} part {index} failed ({code})')
        if any(results):
            return 1
        if mode == 'editors':
            first, second = (completed(Path(f'craft-gate-results-{i}')) for i in (1, 2))
            if (not first or not second or first.keys() & second.keys()
                    or any(name.startswith('foreign-file-') for name in first.values())
                    or any(not name.startswith('foreign-file-') for name in second.values())):
                raise ValueError('incorrect editor partitions')
            # Optional editors register tests at module load, before any browser starts.
            catalog = str((PACKAGES / 'catalog.txt').resolve())
            full = discover('craft-packages', CRAFT_GATE_CATALOG=catalog)
            verify_package(full, {**first, **second}, 'editors')
            print('shard=editors', file=output)
    return 0


if __name__ == '__main__':
    sys.exit(run(sys.argv[1]))
