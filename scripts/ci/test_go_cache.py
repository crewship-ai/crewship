"""Go cache identity, restore-only consumers and elected main builds."""
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

import yaml


ROOT = Path(__file__).resolve().parents[2]
EMBED = './.github/actions/setup-go-embed'
ACTION = yaml.safe_load((ROOT / EMBED / 'action.yml').read_text())
SETUP, PLATFORM, RESTORE, PRIME, GUARD = ACTION['runs']['steps']
PATHS = '${{ steps.go-setup.outputs.GOMODCACHE }}\n${{ steps.go-setup.outputs.GOCACHE }}\n'
MAIN = "github.event_name == 'push' && github.ref == 'refs/heads/main' && steps.go-cache.outputs.save-key != ''"


def run_step(script, root, **env):
    output = root / 'outputs'
    output.write_text('')
    subprocess.run(['bash', '-eo', 'pipefail', '-c', script], cwd=root,
                   env={**os.environ, **env, 'GITHUB_OUTPUT': str(output)}, check=True)
    return output.read_text().splitlines()


class GoCacheTests(unittest.TestCase):
    def test_setup_go_key_and_ordered_cache_paths(self):
        self.assertRegex(SETUP['uses'], r'^actions/setup-go@[a-f0-9]{40}$')
        self.assertEqual(SETUP['with'], {'go-version': '${{ inputs.go-version }}',
                                         'go-version-file': '${{ inputs.go-version-file }}', 'cache': False})
        self.assertRegex(RESTORE['uses'], r'^actions/cache/restore@[a-f0-9]{40}$')
        self.assertEqual(PLATFORM['env'], {'VERSION': '${{ steps.go-setup.outputs.go-version }}',
                                           'MOD_HASH': "${{ hashFiles('go.mod') }}"})
        self.assertEqual(RESTORE['with'], {'key': '${{ steps.go-platform.outputs.key }}', 'path': PATHS})
        self.assertEqual(RESTORE['if'], 'steps.go-platform.outputs.key && steps.go-setup.outputs.GOMODCACHE && '
                                        'steps.go-setup.outputs.GOCACHE')
        script = 'node() { [[ "$*" == "-p process.arch" ]] && echo "$NODE_ARCH"; }\n' + PLATFORM['run']
        for runner, arch, image, prefix in (
            ('Linux', 'x64', 'ubuntu26', 'setup-go-Linux-x64-ubuntu26-go'),
            ('Linux', 'arm64', 'ubuntu24', 'setup-go-Linux-arm64-ubuntu24-go'),
            ('macOS', 'arm64', 'macos15', 'setup-go-macOS-arm64-go'),
        ):
            with self.subTest(prefix=prefix), tempfile.TemporaryDirectory() as tmp:
                env = dict(RUNNER_OS=runner, NODE_ARCH=arch, ImageOS=image, VERSION='1.27.5', MOD_HASH='a' * 64)
                self.assertEqual(run_step(script, Path(tmp), **env), [f'key={prefix}-1.27.5-' + 'a' * 64])
                env['MOD_HASH'] = ''
                self.assertEqual(run_step(script, Path(tmp), **env), [])

    def test_all_consumers_and_main_only_writers(self):
        self.assertEqual(ACTION['inputs']['check-embed']['default'], 'true')
        self.assertEqual(GUARD['if'], "inputs.check-embed != 'false'")
        self.assertIn('if [ ! -f web/out/.placeholder.html ]; then', GUARD['run'])
        self.assertEqual(PRIME['if'], "inputs.prime-modules == 'true'")
        self.assertEqual(PRIME['run'], 'python3 scripts/ci/prime-go-modules.py')
        self.assertEqual(ACTION['outputs']['save-key']['value'],
                         "${{ steps.go-restore.outcome == 'success' && steps.go-restore.outputs.cache-hit != 'true' && "
                         "!steps.go-restore.outputs.cache-matched-key && steps.go-restore.outputs.cache-primary-key || '' }}")
        for path in ('GOMODCACHE', 'GOCACHE'):
            self.assertEqual(ACTION['outputs'][path]['value'], '${{ steps.go-setup.outputs.' + path + ' }}')

        inline, cold, plain, writers = set(), set(), set(), set()
        for workflow in (ROOT / '.github/workflows').glob('*.yml'):
            for job, spec in yaml.safe_load(workflow.read_text())['jobs'].items():
                site = workflow.stem + '/' + job
                steps = spec.get('steps', [])
                for i, step in enumerate(steps):
                    uses = step.get('uses', '')
                    inputs = step.get('with', {})
                    if uses.startswith('actions/setup-go@'):
                        self.assertEqual(uses, SETUP['uses'], site)
                        self.assertIs(inputs.get('cache'), False, site)
                        if site in ('ci/changes', 'ci/shell'):
                            cold.add(site)
                            self.assertNotIn(RESTORE, steps)
                        else:
                            inline.add(site)
                            self.assertEqual(step['id'], SETUP['id'])
                            self.assertEqual(steps[i+1:i+3], [PLATFORM, RESTORE], site)
                    if uses == EMBED:
                        self.assertTrue(inputs.get('go-version') or inputs.get('go-version-file'), site)
                        if 'check-embed' in inputs:
                            plain.add(site)
                            self.assertEqual(inputs['check-embed'], 'false')
                        elif workflow.stem == 'ci':
                            self.assertEqual(inputs['prime-modules'], 'true', site)
                    if uses.startswith('actions/cache') and ('GOMODCACHE' in str(inputs) or 'GOCACHE' in str(inputs)):
                        if step == RESTORE:
                            continue
                        self.assertEqual(uses, RESTORE['uses'].replace('/restore@', '/save@'), site)
                        self.assertNotIn(site, writers)
                        writers.add(site)
                        self.assertEqual(inputs, {'key': '${{ steps.go-cache.outputs.save-key }}',
                                                  'path': PATHS.replace('go-setup.', 'go-cache.')})
                        guard = 'success() && ' + MAIN
                        if site == 'ci/go-platforms':
                            guard += " && steps.native-cli.outputs.built == 'true'"
                        self.assertEqual(step['if'], guard)
                        self.assertEqual(steps[-1], step)
                        self.assertTrue(any(s.get('id') == 'go-cache' and s['uses'] == EMBED for s in steps[:i]))
        self.assertEqual(writers, {'ci/cli-command-smoke', 'ci/go-platforms'})
        self.assertEqual(cold, {'ci/changes', 'ci/shell'})
        self.assertEqual(plain, {'ci/craft-packages-build', 'ci/craft-concurrency', 'docs-surface/surface',
                                 'migration-lint/lint', 'runtime-conformance/docker', 'runtime-conformance/podman',
                                 'smoke-test/package-smoke-pr'})
        # Keep PR heads, separately verified sources and privileged jobs independent of checkout-local helpers.
        self.assertEqual(inline, {'deps-drift/drift', 'nightly/binaries', 'release/release',
                                  'native-worker-candidate/verify', 'native-worker-release/prepare',
                                  'native-worker-release/publish', 'text-worker-candidate/verify',
                                  'text-worker-release/prepare', 'text-worker-release/publish'})

    def test_native_cache_follows_the_actual_cli_builder(self):
        ci = yaml.safe_load((ROOT / '.github/workflows/ci.yml').read_text())
        steps = ci['jobs']['go-platforms']['steps']
        selector, = [s for s in steps if s.get('id') == 'native-cli']
        self.assertEqual(selector['if'], MAIN)
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / '.ci-results').mkdir()
            for value in (True, False, 'true', None):
                (root / '.ci-results/platform-shard.json').write_text(json.dumps({'cli_build': value}))
                self.assertEqual(run_step(selector['run'], root), ['built=true'] if value is True else [])
