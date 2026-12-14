"""The root pnpm store and browser downloads have a single CI producer."""
import hashlib
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

import yaml


ROOT = Path(__file__).resolve().parents[2]
CACHE = '55cc8345863c7cc4c66a329aec7e433d2d1c52a9'
NODE = '8fccf151e3ba8038c300f83b40c8fd1e94f9c5ce'
PNPM = '73e46992e05b19abd31f2f3c20e0e7370d762115'


def load(relative):
    return yaml.load((ROOT / '.github' / relative).read_text(), Loader=yaml.BaseLoader)


def named(steps, name):
    step, = [s for s in steps if s.get('name') == name]
    return step


class WebCacheTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.pnpm = load('actions/setup-node-pnpm/action.yml')
        cls.browser = load('actions/setup-playwright-browser/action.yml')
        cls.jobs = load('workflows/ci.yml')['jobs']

    def test_only_pages_saves_on_main_push_after_both_installs_and_no_restore(self):
        pages = self.jobs['pages-apps']
        self.assertNotIn('strategy', pages)
        steps = pages['steps']
        installs = [s for s in steps if s.get('id') in ('pnpm', 'chromium')]
        self.assertEqual([s['uses'] for s in installs], [
            './.github/actions/setup-node-pnpm', './.github/actions/setup-playwright-browser'])
        self.assertEqual(installs[1]['timeout-minutes'], '14')
        for action, name, source, path in (
            (self.pnpm, 'Save the pnpm store', 'pnpm', '${{ steps.pnpm.outputs.store-path }}'),
            (self.browser, 'Save the Playwright browser', 'chromium', '~/.cache/ms-playwright'),
        ):
            self.assertEqual(action['outputs']['cache-miss-key']['value'],
                             "${{ steps.cache.outputs.cache-hit != 'true' && steps.cache.outputs.cache-matched-key == '' "
                             "&& steps.cache.outputs.cache-primary-key || '' }}")
            restore, = [s for s in action['runs']['steps'] if s.get('id') == 'cache']
            self.assertEqual(restore['uses'], 'actions/cache/restore@' + CACHE)
            self.assertNotIn('if', restore)
            self.assertNotIn('restore-keys', restore['with'])
            save = named(steps, name)
            expected = "github.event_name == 'push' && github.ref == 'refs/heads/main' && "
            expected += f"steps.{source}.outputs.cache-miss-key != ''"
            if source == 'pnpm':
                expected += " && steps.pnpm.outputs.store-path != ''"
            self.assertEqual(save['if'], expected)
            self.assertEqual(save['uses'], 'actions/cache/save@' + CACHE)
            self.assertEqual(save['with'], {'path': path, 'key': '${{ steps.' + source + '.outputs.cache-miss-key }}'})
            self.assertGreater(steps.index(save), steps.index(installs[-1]))
        for source in (self.browser, self.pnpm):
            self.assertFalse(any(s.get('uses', '').startswith(('actions/cache@', 'actions/cache/save@'))
                                 for s in source['runs']['steps']))
        for file in ('ci', 'nightly-e2e', 'release', 'nightly', 'smoke-test'):
            text = (ROOT / f'.github/workflows/{file}.yml').read_text()
            self.assertNotIn('cache: pnpm', text)
            self.assertEqual(text.count('outputs.cache-miss-key }}'), 2 if file == 'ci' else 0)

    def test_release_and_nightly_restore_inline_with_the_same_frozen_install_inputs(self):
        shared = self.pnpm['runs']['steps']
        for steps in (shared, load('workflows/release.yml')['jobs']['release']['steps'],
                      load('workflows/nightly.yml')['jobs']['binaries']['steps']):
            setup, = [s for s in steps if s.get('uses', '').startswith('actions/setup-node@')]
            self.assertEqual(setup['uses'], 'actions/setup-node@' + NODE)
            self.assertNotIn('cache', setup['with'])
            self.assertEqual(setup['with']['package-manager-cache'], 'false')
            self.assertIn({'uses': 'pnpm/action-setup@' + PNPM}, steps)
            locate = named(steps, 'Locate the pnpm store')
            self.assertEqual(locate, named(shared, 'Locate the pnpm store'))
            self.assertEqual(locate['env'], {'LOCK_HASH': "${{ hashFiles('pnpm-lock.yaml') }}"})
            restore = named(steps, 'Restore the pnpm store')
            self.assertEqual(restore['uses'], 'actions/cache/restore@' + CACHE)
            self.assertEqual(restore['with'], {'key': '${{ steps.pnpm-store.outputs.key }}',
                                               'path': '${{ steps.pnpm-store.outputs.path }}'})
            install = steps[steps.index(restore) + 1]
            self.assertNotIn('if', install)
            if steps is not shared:
                self.assertEqual(install, {'run': 'pnpm install --frozen-lockfile'})
                self.assertFalse(any(s.get('uses', '').startswith(('./', 'actions/cache/save@')) for s in steps))
        self.assertEqual(self.pnpm['inputs']['generate-prisma']['default'], 'true')
        self.assertEqual(shared[-1]['if'], "inputs.generate-prisma != 'false'")
        smoke = load('workflows/smoke-test.yml')['jobs']['package-smoke-pr']
        self.assertEqual(smoke['if'], "github.event_name == 'pull_request'")
        for job in (smoke, self.jobs['release-rehearsal']):
            steps = job['steps']
            setup = steps[steps.index({'run': 'make licenses'}) - 1]
            self.assertEqual(setup['uses'], './.github/actions/setup-node-pnpm')
            self.assertEqual(setup['with']['generate-prisma'], 'false')

    def test_store_path_and_key_match_setup_node_and_refuse_invalid_data(self):
        script = named(self.pnpm['runs']['steps'], 'Locate the pnpm store')['run']
        lock = (ROOT / 'pnpm-lock.yaml').read_bytes()
        digest = hashlib.sha256(hashlib.sha256(lock).digest()).hexdigest()
        fixture = r'''
pnpm() { [[ "$*" == "store path --silent" ]] || return 1; printf "%s\n" "$STORE"; }
node() { [[ "$*" == '-p require("node:os").arch()' ]] || return 1; printf "%s\n" "$ARCH"; }
'''
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            (root / 'pnpm-lock.yaml').write_bytes(lock)
            out = root / 'outputs'
            env = dict(os.environ, GITHUB_OUTPUT=str(out), RUNNER_OS='Linux', ARCH='x64',
                       LOCK_HASH=digest, STORE='/home/runner/.local/share/pnpm/store/v10')
            for invalid in ({}, {'LOCK_HASH': ''}, {'LOCK_HASH': '0' * 64}, {'LOCK_HASH': 'not-a-hash'},
                            {'RUNNER_OS': ''}, {'ARCH': 'X64'}, {'STORE': ''}, {'STORE': 'relative'},
                            {'STORE': '/a\nkey=other'}):
                with self.subTest(invalid=invalid):
                    out.write_text('')
                    run = subprocess.run(['bash', '-c', fixture + script], cwd=root, env={**env, **invalid},
                                         capture_output=True)
                    self.assertEqual(bool(run.returncode), bool(invalid))
                    expected = f"path={env['STORE']}\nkey=node-cache-Linux-x64-pnpm-{digest}\n"
                    self.assertEqual(out.read_text(), '' if invalid else expected)
            (root / 'pnpm-lock.yaml').unlink()
            run = subprocess.run(['bash', '-c', fixture + script], cwd=root, env=env, capture_output=True)
            self.assertNotEqual(run.returncode, 0)
            self.assertEqual(out.read_text(), '')

    def test_browser_version_is_resolved_and_must_be_one_valid_line(self):
        steps = self.browser['runs']['steps']
        script = named(steps, 'Resolve the installed Playwright version')['run']
        self.assertIn("require('@playwright/test/package.json').version", script)
        with tempfile.TemporaryDirectory() as temp:
            out = Path(temp, 'output')
            for version in ('1.65.3', '', 'undefined', '1.65.3\nkey=wrong'):
                out.write_text('')
                env = dict(os.environ, GITHUB_OUTPUT=str(out), BROWSER='chromium', VERSION=version)
                run = subprocess.run(['bash', '-c', 'node() { echo "$VERSION"; }\n' + script],
                                     env=env, capture_output=True)
                self.assertEqual(run.returncode == 0, version == '1.65.3')
                self.assertEqual(out.read_text(), 'version=1.65.3\n' if run.returncode == 0 else '')

    def test_cache_hits_still_require_bounded_installs_and_browser_launch(self):
        pnpm = self.pnpm['runs']['steps']
        browser = self.browser['runs']['steps']
        restore = named(browser, 'Restore the browser cache')
        self.assertEqual(restore['with'], {
            'path': '~/.cache/ms-playwright',
            'key': 'playwright-${{ runner.os }}-${{ runner.arch }}-${{ inputs.browser }}-${{ steps.pw.outputs.version }}',
        })
        self.assertNotIn('if', named(browser, 'Probe whether the browser launches as-is'))
        for step, expected, attempts in (
            (pnpm[-2], '--kill-after=30s 8m pnpm install --frozen-lockfile', 1),
            (named(browser, 'Download the browser'), '--kill-after=30s 180s pnpm exec playwright install chromium', 2),
        ):
            self.assertNotIn('if', step)
            fixture = 'timeout() { echo "invoked $*"; return "$STATUS"; }\nsleep() { :; }\n'
            for status in ('0', '124'):
                env = dict(os.environ, CACHE_HIT='true', STATUS=status, ATTEMPT_SECONDS='180', BROWSER='chromium')
                run = subprocess.run(['bash', '-e', '-c', fixture + step['run']], env=env, capture_output=True, text=True)
                self.assertEqual(run.returncode == 0, status == '0', run.stderr)
                self.assertEqual(run.stdout.count('invoked ' + expected), 1 if status == '0' else attempts)


if __name__ == '__main__':
    unittest.main()
