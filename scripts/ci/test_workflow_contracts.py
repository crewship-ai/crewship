"""Architecture invariants supplement actionlint's syntax/type validation."""
from pathlib import Path
import re
import json
import os
import subprocess
import tempfile
import textwrap
import unittest

ROOT = Path(__file__).resolve().parents[2]


class WorkflowContracts(unittest.TestCase):
    def test_dependabot_npm_shares_one_version_update_limit(self):
        import yaml
        updates = yaml.safe_load((ROOT / '.github/dependabot.yml').read_text())['updates']
        npm, = [entry for entry in updates if entry['package-ecosystem'] == 'npm']
        self.assertCountEqual(npm['directories'], ['/', '/tools/docs-service'])
        self.assertEqual(npm['open-pull-requests-limit'], 2)
        groups = npm['groups']
        self.assertCountEqual(groups['document-editor']['patterns'], ['@tiptap/*', 'yjs'])
        for group in groups.values():
            self.assertEqual(group['applies-to'], 'version-updates')
            self.assertCountEqual(group['update-types'], ['minor', 'patch'])

    def test_artifact_uploads_exclude_generated_logs_and_browser_captures(self):
        for workflow in (ROOT / '.github/workflows').glob('*.yml'):
            for step in re.split(r'^      - ', workflow.read_text(), flags=re.M):
                if 'uses: docker/build-push-action@' in step:
                    self.assertRegex(step, r'(?m)^        env:\n          DOCKER_BUILD_RECORD_UPLOAD: "false"$',
                                     workflow.name)
                if 'uses: actions/upload-artifact@' not in step:
                    continue
                paths = re.search(r'^          path: (.*)(?:\n((?: {12}[^\n]*\n)*))', step, re.M)
                self.assertIsNotNone(paths, workflow.name)
                for path in (paths[1] + '\n' + paths[2]).split():
                    self.assertNotRegex(path, r'(?i)\.(log|har|webm|pcap|pcapng)(\.|$)|trace\.zip|go-test\.jsonl|text-worker-tests\.jsonl')
                    self.assertNotRegex(path, r'playwright.*report|(?:test|gate)-results/|harbor2-reports/')
                    self.assertNotIn(path, {'.ci-results/', '.ci-api-template/', '/tmp/crewship-pages-ci',
                                            'api-contract-artifacts/', '.ci-results/cli-subprocess-race*'})

    def test_live_chat_targets_require_exact_authorized_origins(self):
        import runpy
        allowed = runpy.run_path(str(ROOT / 'e2e/chat-rebuild-live.py'))['allowed_origin']
        hosts = 'first.example, dev.example'
        for url in ('http://localhost:8110', 'https://127.0.0.1/', 'https://dev.example'):
            self.assertTrue(allowed(url, hosts), url)
        for url in ('https://other.example', 'https://dev.example.attacker.invalid',
                    'http://dev.example', 'https://dev.example:443', 'https://dev.example/path',
                    'https://user@dev.example', 'https://dev.example?', 'https://dev.example#',
                    'https://localhost:65536', 'https://localhost\\@dev.example', 'https://dev.example\n'):
            self.assertFalse(allowed(url, hosts), url)
        self.assertFalse(allowed('https://dev.example', ''))
        self.assertFalse(allowed('https://dev.example', '*.example'))

    def test_only_first_pr_attempts_can_replace_pending_or_active_checks(self):
        names = set()
        for path in ('docs-surface.yml', 'text-worker-candidate.yml', 'native-worker-candidate.yml', 'smoke-test.yml'):
            with self.subTest(path=path):
                header = self.text(path).split('\njobs:\n', 1)[0]
                name = re.search(r'^name: (.+)$', header, re.M).group(1).casefold()
                self.assertNotIn(name, names)
                names.add(name)
                concurrency = header.split('\nconcurrency:\n', 1)[1].split('\n\n', 1)[0].splitlines()
                self.assertIn(
                    "  group: ${{ github.workflow }}-${{ github.event_name == 'pull_request' && github.run_attempt == '1' && "
                    "format('pr-{0}', github.event.pull_request.number) || github.run_id }}",
                    concurrency, "A retry must use its run ID so it cannot evict the pending PR check.")
                self.assertIn(
                    "  cancel-in-progress: ${{ github.event_name == 'pull_request' && github.run_attempt == '1' }}",
                    concurrency, "A retry must leave the active PR check running.")

    def test_claude_action_keeps_explicit_permissions_and_untrusted_pr_restrictions(self):
        workflow = self.text('claude.yml')
        step = self.step(workflow, 'Run Claude Code')
        # v1.0.273 changed the default to auto; keep the prior mode and the
        # restriction on executing code from authors without write access.
        self.assertRegex(step, r'claude_args: --permission-mode acceptEdits\n')
        self.assertRegex(step, r'restrict_untrusted_prs: true\n')
        self.assertNotIn('bypassPermissions', step)
        self.assertNotIn('allowed_bots:', step)

    def test_native_privacy_browser_cases_execute_in_required_frontend_shards(self):
        ci = self.text('ci.yml')
        lane = self.job(ci, 'frontend-test-shards')
        self.assertIn('uses: ./.github/actions/setup-playwright-browser', lane)
        install = lane.index('uses: ./.github/actions/setup-playwright-browser')
        execute = lane.index('vitest-shard.py run')
        self.assertLess(lane.index('uses: ./.github/actions/setup-node-pnpm'), install)
        self.assertLess(install, execute)
        self.assertIn('timeout-minutes: 14', lane)
        job_cap = int(re.search(r'^    timeout-minutes: (\d+)', lane, re.M).group(1))
        self.assertGreaterEqual(job_cap, 8 + 14 + 9 + 4)
        self.assertNotIn('continue-on-error', lane)
        tests = (ROOT / 'lib/mooring/native-draft-privacy.browser.test.ts').read_text()
        self.assertNotIn('skipIf', tests)
        self.assertIn('expect(existsSync(chromium.executablePath())).toBe(true)', tests)
        self.assertIn('await chromium.launch(', tests)
        self.assertIn('frontend-test-shards', self.job(ci, 'frontend-test'))

    def test_clean_installer_has_bounded_pull_build_and_cleanup_daylight(self):
        lane = self.job(self.text('ci.yml'), 'release-rehearsal')
        install = self.step(lane, 'Install full release in a fresh Linux container')
        cap = re.search(r'timeout-minutes: (\d+)', install)
        self.assertIsNotNone(cap, 'installer step can exhaust the job before owned cleanup')
        pull = self.step(lane, 'Prepare pinned clean installer fixture')
        self.assertRegex(pull, r'timeout-minutes: 3\n')
        self.assertIn('timeout --kill-after=15s 150s docker pull ', pull)
        build = int(re.search(r'timeout (\d+)s go build ', install).group(1))
        execute = re.search(r'timeout --signal=TERM --kill-after=(\d+)s (\d+)m ', install)
        grace, runtime = map(int, execute.groups())
        # The fixture has its own 8m deadline and a 30s scoped cleanup budget.
        self.assertGreaterEqual(runtime * 60, 8 * 60 + 30)
        self.assertGreaterEqual(int(cap.group(1)) * 60 - build - runtime * 60 - grace, 15)
        self.assertLessEqual(int(re.search(r'^    timeout-minutes: (\d+)', lane, re.M).group(1)), 35)

    def test_every_workflow_seed_names_its_server(self):
        # The CLI refuses a seed without --server, so a bare call fails every
        # attempt: the throwaway chat specs did not run for weeks (#2768).
        seed = re.compile(r'/crewship"? seed\b')
        for workflow in sorted((ROOT / '.github/workflows').glob('*.yml')):
            # Join shell continuations: flags often sit on the following lines.
            for line in workflow.read_text().replace('\\\n', ' ').splitlines():
                if seed.search(line) and not line.lstrip().startswith('#'):
                    self.assertIn('--server', line, f'{workflow.name}: {line.strip()}')

    def test_throwaway_chat_specs_prove_the_named_spec_executed(self):
        step = (ROOT / '.github/workflows/nightly-e2e.yml').read_text()
        block = step[step.index('Run isolated chat specs'):step.index('  e2e-harbor2:')]
        # A report left by the previous spec must never count for this one.
        self.assertIn('rm -f playwright-nightly-report.json', block)
        for required in ('.stats.expected > 0', '.stats.skipped == 0', '.stats.unexpected == 0',
                         '.stats.flaky == 0', '--arg spec', 'any(.suites[]; .file == \\$spec)'):
            self.assertIn(required, block)

    def test_go_package_partitions_keep_the_measured_budget_and_daylight(self):
        # internal/api is one ~900 s binary (#4740). Both partitioned suites run
        # it, so neither may drop back under 20m, and Go's own timeout must
        # fire with at least 5 minutes left before the job cap (see the
        # daylight rule in ci.yml) so a timeout names the running test.
        ci = self.text('ci.yml')
        for name in ('go-test', 'go-shuffle'):
            lane = self.job(ci, name)
            go_timeout = int(re.search(r'go-package-shard\.py (?:run|shuffle) .*-timeout (\d+)m', lane).group(1))
            job_cap = int(re.search(r'^    timeout-minutes: (\d+)', lane, re.M).group(1))
            self.assertGreaterEqual(go_timeout, 20, name)
            # Slices start concurrently (barrier in test_go_package_shard).
            # Allow for measured 3m07s setup plus 113 s for the extra listing
            # in the plain lane, and retain five minutes after Go times out.
            setup_seconds = 187 + (113 if name == 'go-test' else 0)
            self.assertGreaterEqual((job_cap - go_timeout) * 60 - setup_seconds, 300, name)

    def test_plain_go_lane_slices_api_and_shuffle_keeps_the_whole_package(self):
        # #5214: the whole internal/api binary reached the 20m bound (1200.6 s,
        # run 42540145391). The plain lane runs one exact-cover test slice of
        # it per shard; the slice count is the matrix size, and six keeps each
        # -run regexp under the 120 KB argv guard. go-shuffle must stay whole
        # (order dependence), so it carries a 1.5x bound over 1182 s instead.
        ci = self.text('ci.yml')
        plain = self.job(ci, 'go-test')
        self.assertIn('name: Go test (shard ${{ matrix.shard }})', plain)
        self.assertIn('shard: [0, 1, 2, 3, 4, 5]', plain)
        self.assertRegex(plain, r'go-package-shard\.py run "\$SHARD_INDEX" 6 --split-api ')
        shuffle = self.job(ci, 'go-shuffle')
        command = re.search(r'^        run: (python3 scripts/ci/go-package-shard\.py shuffle .*)$', shuffle, re.M).group(1)
        self.assertNotIn('--split-api', command)
        self.assertNotRegex(command, r' -(run|skip)\b')
        go_timeout = int(re.search(r'-timeout (\d+)m', command).group(1))
        self.assertGreaterEqual(go_timeout * 60, 1.5 * 1182)

    def test_plain_go_database_receipts_are_scoped_to_worker_and_revision(self):
        ci = self.text('ci.yml')
        plain = self.job(ci, 'go-test')
        self.assertIn("if: needs.changes.outputs.go == 'true'\n", plain)
        self.assertIn('timeout-minutes: 30', plain)
        self.assertIn('6 --split-api -count=1 -timeout 20m', plain)
        upload = self.step(plain, 'Upload Go partition timings')
        self.assertIn('name: go-test-${{ matrix.shard }}-${{ github.sha }}', upload)
        self.assertIn('overwrite: true', upload)
        self.assertIn('if-no-files-found: error', upload)
        for path in ('api/timings.json', 'api/api-shard.json', 'packages/timings.json', 'database/timings.json', 'database/database-shard.json'):
            self.assertIn('.ci-results/' + path, upload)
        read = self.step(self.job(ci, 'result'), 'Read database shard receipts')
        self.assertIn("if: needs.go-test.result == 'success'\n", read)
        self.assertIn('pattern: go-test-[0-5]-${{ github.sha }}', read)
        self.assertIn('path: ${{ runner.temp }}/ci-database-tests', read)

    def test_go_platforms_require_all_native_packages_and_keep_timeouts(self):
        ci = self.text('ci.yml')
        lane = self.job(ci, 'go-platforms')
        self.assertIn('platform: [macos-arm64, linux-arm64]', lane)
        self.assertIn('shard: [0, 1, 2]', lane)
        self.assertIn('runner: macos-15', lane)
        self.assertIn('runner: ubuntu-24.04-arm', lane)
        self.assertIn('go-package-shard.py native "$PLATFORM" "$SHARD_INDEX" 3', lane)
        import yaml
        job = yaml.safe_load(ci)['jobs']['go-platforms']
        fetch, upload, linux = job['steps'][3:6]
        self.assertEqual(fetch['with']['repository'], 'actions/upload-artifact')
        self.assertEqual(fetch['with']['ref'], linux['uses'].split('@')[1])
        self.assertEqual(fetch['if'], "matrix.platform == 'macos-arm64'")
        self.assertEqual(upload['if'], fetch['if'])
        self.assertIn('native_coverage_upload.py', upload['with']['script'])
        self.assertNotIn('continue-on-error', upload)
        self.assertEqual(linux['if'], "matrix.platform == 'linux-arm64'")
        self.assertIn('if-no-files-found: error', self.step(lane, 'Upload exact native package coverage'))
        native = (ROOT / 'scripts/ci/go-package-shard.py').read_text().split('def run_platform(', 1)[1]
        self.assertIn('["go", "list", "./..."]', native)
        self.assertIn('["go", "build", "./cmd/crewship"]', native)
        self.assertIn('"-count=1"', native)
        go_timeout = int(re.search(r'"-timeout", "(\d+)m"', native).group(1))
        job_cap = int(re.search(r'^    timeout-minutes: (\d+)', lane, re.M).group(1))
        self.assertGreaterEqual(go_timeout, 30)
        self.assertGreaterEqual(job_cap - go_timeout, 15)
        result = self.job(ci, 'result')
        self.assertIn('go-platforms', result)
        self.assertIn('pattern: native-coverage-*-${{ github.sha }}', result)

    def text(self, name):
        return (ROOT / '.github/workflows' / name).read_text()

    def job(self, text, name):
        return re.search(r'^  ' + re.escape(name) + r':\n(.*?)(?=^  [a-z][\w-]*:\n|\Z)', text, re.M | re.S).group(1)

    def test_frontend_checks_first_load_js_budget_after_static_export(self):
        lane = self.job(self.text('ci.yml'), 'frontend')
        export = lane.index('      - name: Static export emits the /chat routes\n')
        budget = lane.index('      - name: First-load JavaScript budget\n')
        self.assertLess(export, budget)
        self.assertIn('run: python3 scripts/ci/page-js-budget.py out\n', self.step(lane, 'First-load JavaScript budget'))
        self.assertNotIn('continue-on-error', self.step(lane, 'First-load JavaScript budget'))

    def test_all_actual_mooring_lane_executes_public_build_and_every_case(self):
        ci = self.text('ci.yml')
        lane = self.job(ci, 'mooring-actual')
        self.assertIn("if: needs.changes.outputs.code == 'true' && needs.changes.outputs.full == 'true'", lane)
        self.assertIn('./.github/actions/setup-go-embed', lane)
        self.assertIn('rustup toolchain install 1.99.1', lane)
        self.assertIn('sha256sum --check --strict', lane)
        self.assertLess(lane.index('sha256sum --check --strict'), lane.index('tar -xzf'))
        self.assertIn('mooring-actual-fixtures.py --output', lane)
        self.assertIn('mooring-actual.py --fixtures', lane)
        self.assertLess(lane.index('mooring-actual-fixtures.py --output'), lane.index('mooring-actual.py --fixtures'))
        self.assertIn('if-no-files-found: error', lane)
        self.assertIn('${{ runner.temp }}/mooring-actual-fixtures/', lane)
        self.assertNotIn('${{ runner.temp }}/mooring-actual-fixtures/fixtures.json', lane)
        self.assertNotIn('continue-on-error', lane)
        self.assertNotIn('/home/ubuntu', lane)
        self.assertIn('mooring-actual', self.job(ci, 'result').split('runs-on:')[0])

    def test_mooring_executes_native_and_wasm_fixtures_in_required_result(self):
        ci = self.text('ci.yml')
        lane = self.job(ci, 'mooring')
        self.assertIn("if: needs.changes.outputs.code == 'true'", lane)
        self.assertIn('rustup toolchain install 1.99.1', lane)
        self.assertIn('--target wasm32-unknown-unknown', lane)
        self.assertIn('82d12bb940e2d4e72e0d5605387fc1b8ca179044e012b620f0ce4e7440e8320e', lane)
        self.assertIn('sha256sum --check --strict', lane)
        self.assertLess(lane.index('sha256sum --check --strict'), lane.index('tar -xzf'))
        self.assertIn('18m bash scripts/ci/mooring.sh', lane)
        self.assertNotIn('continue-on-error', lane)
        self.assertIn('mooring', self.job(ci, 'result').split('runs-on:')[0])
        runner = (ROOT / 'scripts/ci/mooring.sh').read_text()
        native = runner.index('cargo test ')
        build = runner.index('cargo build ')
        bindgen = runner.index('wasm-bindgen "${CARGO_TARGET_DIR')
        actual = runner.index('node mooring/client/test-wasm.cjs ')
        self.assertLess(native, build)
        self.assertLess(build, bindgen)
        self.assertLess(bindgen, actual)
        self.assertIn('--workspace --locked --offline', runner)
        wasm = (ROOT / 'mooring/client/test-wasm.cjs').read_text()
        self.assertIn('cases.length > 0', wasm)
        self.assertIn('wasm.conformance_case(JSON.stringify(value))', wasm)
        self.assertIn('value.expected', wasm)

    def test_document_image_artifact_requires_qualified_source_without_publication(self):
        lane = self.job(self.text('ci.yml'), 'frontend')
        smoke = lane.index('DOCS_IMAGE="$image" node tools/docs-service/image-smoke.mjs')
        save = lane.index('docker save --output "$artifact/image.tar" "$image_id"')
        upload = lane.index('name: docs-service-image-')
        self.assertLess(smoke, save)
        self.assertLess(save, upload)
        for guard in ('git diff --exit-code -- tools/docs-service',
                      'test "$context_tree" = "$reviewed_tree"',
                      'docker image inspect --format', 'hashlib.sha256',
                      'source_sha', 'context_tree', 'image_id', 'archive_sha256',
                      'run_id', 'run_attempt', 'if-no-files-found: error'):
            self.assertIn(guard, lane)
        for privilege in ('packages: write', 'id-token: write', 'docker login',
                          'docker push', 'if: always()', 'continue-on-error:'):
            self.assertNotIn(privilege, lane)

    def test_document_creation_executes_in_the_required_pages_lane(self):
        ci = self.text('ci.yml')
        lane = self.job(ci, 'pages-apps')
        self.assertIn("if: needs.changes.outputs.code == 'true'", lane)
        self.assertIn('timeout-minutes: 45', lane)
        self.assertIn('node-version: 24.21.0', lane)
        self.assertIn('pnpm --dir tools/docs-service install --frozen-lockfile', lane)
        self.assertIn('python3 scripts/ci/document-create-acceptance.py', lane)
        self.assertNotIn('continue-on-error', lane)
        self.assertLess(lane.index('bash scripts/test-pages-apps.sh'), lane.index('node-version: 24.21.0'))
        self.assertLess(lane.index('document-create-acceptance.py'), lane.index('Preserve Pages test evidence'))

    def test_document_durability_executes_in_the_required_pages_lane(self):
        # #5136: the #5130 proof was opt-in only and no CI run executed it.
        ci = self.text('ci.yml')
        lane = self.job(ci, 'pages-apps')
        name = 'Require Document durability across a real engine crash through the CLI'
        step = self.step(lane, name)
        self.assertIn('run: python3 scripts/ci/document-create-acceptance.py --scenario durability\n', step)
        self.assertIn('timeout-minutes: 8\n', step)
        self.assertIn("'-timeout=5m'", (ROOT / 'scripts/ci/document-create-acceptance.py').read_text())
        for weakening in ('if:', 'continue-on-error', 'env:'):
            self.assertNotIn(weakening, step)
        # It reuses the lane's Node 24 and frozen engine, after the create
        # scenario, and its evidence is preserved even when it fails.
        self.assertLess(lane.index('node-version: 24.21.0'), lane.index(name))
        self.assertLess(lane.index('pnpm --dir tools/docs-service install --frozen-lockfile'), lane.index(name))
        self.assertLess(lane.index('Require actual managed Document creation through the CLI'), lane.index(name))
        self.assertLess(lane.index(name), lane.index('Preserve Pages test evidence'))
        preserve = self.step(lane, 'Preserve Pages test evidence')
        self.assertIn('if: always()', preserve)
        self.assertIn('path: /tmp/crewship-pages-ci/document-durability-measurements.json\n', preserve)
        runner = (ROOT / 'scripts/ci/document-create-acceptance.py').read_text()
        self.assertIn("EVIDENCE_DIR = Path('/tmp/crewship-pages-ci')", runner)
        # The lane is part of the required CI Result.
        result = self.job(ci, 'result')
        self.assertIn('pages-apps', re.search(r'needs: \[([^\]]*)\]', result).group(1).split(', '))
        inventory = json.loads((ROOT / 'scripts/ci/required-inventory.json').read_text())
        self.assertIn('pages-apps', inventory['workflows']['.github/workflows/ci.yml']['required_jobs'])
        # The runner selects exactly this opt-in test and build tag.
        test = (ROOT / 'cmd/crewship/acceptance_doc_durability_test.go').read_text()
        self.assertRegex(test.splitlines()[0], r'^//go:build .*\bdocs_foundation\b')
        self.assertIn('func TestAcceptance_DocumentDurabilityRealEngine(t *testing.T)', test)
        self.assertIn('os.Getenv("TEST_DOCUMENT_DURABILITY") != "1"', test)
        self.assertIn('os.Getenv("TEST_DOCUMENT_DURABILITY_EVIDENCE")', test)

    def test_osv_covers_every_shipped_npm_lockfile(self):
        security = self.text('security.yml')
        osv = self.job(security, 'osv-scan')
        scanned = set(re.findall(r'--lockfile=([^\s\\]+)', osv))
        # Both the application and its isolated Pages compiler ship npm code.
        # Discover their locks so a future nested compiler cannot silently lose
        # scanning when someone edits the workflow.
        shipped = {'pnpm-lock.yaml'} | {
            str(p.relative_to(ROOT)) for p in (ROOT / 'tools' / 'pages-build').rglob('pnpm-lock.yaml')
            if 'node_modules' not in p.parts
        }
        self.assertTrue(shipped - {'pnpm-lock.yaml'})
        self.assertLessEqual(shipped | {'go.mod'}, scanned)
        router = self.job(security, 'changes')
        for pattern in ('**/package.json', '**/pnpm-lock.yaml', '**/pnpm-workspace.yaml'):
            self.assertIn("'" + pattern + "'", router)

    def test_frontend_partitions_preserve_the_merged_gate(self):
        ci = self.text('ci.yml')
        partitions = self.job(ci, 'frontend-test-shards')
        self.assertIn('shard: [1, 2, 3, 4]', partitions)
        self.assertIn('fail-fast: false', partitions)
        self.assertIn('timeout-minutes: 35', partitions)
        self.assertIn('timeout --kill-after=30s 12m', partitions)
        self.assertIn('vitest-shard.py run "$SHARD_INDEX" 4', partitions)
        self.assertIn('if-no-files-found: error', partitions)
        self.assertNotIn('continue-on-error', partitions)
        self.assertNotIn('test:types', partitions)
        aggregate = self.job(ci, 'frontend-test')
        self.assertIn('if: always()', aggregate)
        self.assertIn('frontend-test-types, frontend-test-shards', aggregate)
        self.assertIn('test "$SHARD_RESULT" = success', aggregate)
        self.assertIn('test "$TYPE_RESULT" = success', aggregate)
        self.assertIn('vitest-shard.py merge .ci-results/vitest-downloads 4', aggregate)
        self.assertNotIn('merge-multiple: true', aggregate)
        types = self.job(ci, 'frontend-test-types')
        self.assertIn('pnpm test:types', types)
        self.assertIn('private-artifacts.test.mjs', types)
        self.assertIn('node --test e2e/static-app-engines.test.mjs', types)
        shard_config = (ROOT / 'vitest.ci-shard.config.ts').read_text()
        self.assertIn("import base from './vitest.config'", shard_config)
        self.assertIn('...base.test?.coverage', shard_config)
        self.assertIn('thresholds: undefined', shard_config)
        for override in ['include:', 'exclude:', 'isolate:', 'environment:', 'setupFiles:']:
            self.assertNotIn(override, shard_config)
    def test_cli_subprocess_race_instruments_the_actual_artifact(self):
        ci = self.text('ci.yml')
        lane = self.job(ci, 'cli-subprocess-race')
        self.assertIn('python3 scripts/ci/cli-subprocess-race.py', lane)
        self.assertNotIn('continue-on-error:', lane)
        self.assertIn('include-hidden-files: true', lane)
        self.assertIn('if-no-files-found: error', lane)
        helper = (ROOT / 'cmd/crewship/cmd_model_test.go').read_text()
        self.assertIn('TEST_CREWSHIP_CLI_RACE', helper)
        self.assertIn('args = append(args, "-race")', helper)
        conversation = (ROOT / 'cmd/crewship/cmd_conversation_test.go').read_text()
        self.assertIn('return buildCrewshipBinary(t)', conversation)
        self.assertNotIn('exec.Command("go", "build"', conversation)
    def test_actual_tree_passes_reusable_image_gate(self):
        result = subprocess.run(['bash', 'scripts/pr-image-build-paths.sh'],
                                cwd=ROOT, capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn('Reusable image build is required by CI Result', result.stdout)

    def test_cross_language_parity_lanes_remain_required(self):
        from parity import TESTS
        ci = self.text('ci.yml')
        changes = self.job(ci, 'changes')
        for name, flag in [('go-parity', 'go_parity'), ('frontend-parity', 'frontend_parity'), ('docs-inventory', 'docs_inventory')]:
            self.assertIn(f'{flag}: ${{{{ steps.plan.outputs.{flag} }}}}', changes)
            job = self.job(ci, name)
            self.assertIn(f"if: needs.changes.outputs.{flag} == 'true'", job)
            self.assertNotIn('continue-on-error', job)
        self.assertIn('python3 scripts/ci/parity.py', self.job(ci, 'go-parity'))
        self.assertIn('go run ./scripts/docs-inventory -strict', self.job(ci, 'docs-inventory'))
        self.assertIn('lib/__tests__/telemetry-call-sites.test.ts', self.job(ci, 'frontend-parity'))
        self.assertIn('vitest run hooks/__tests__/realtime-allowlist-docs-parity.test.ts',
                      self.job(ci, 'frontend-parity'))
        # Renaming/deleting a contract requires updating its runner, rather
        # than silently selecting zero tests with Go's successful exit code.
        for path, names in TESTS.items():
            source = '\n'.join(p.read_text() for p in (ROOT / path).glob('*_test.go'))
            for name in names:
                self.assertRegex(source, r'func ' + re.escape(name) + r'\(t \*testing.T\)')

    def test_test_files_reading_docs_have_routing_contracts(self):
        from plan import GO_DOC_TESTS, FRONTEND_DOC_TESTS
        declared = {(doc, test) for mapping in [GO_DOC_TESTS, FRONTEND_DOC_TESTS]
                    for doc, test in mapping.items()}
        discovered = set()
        # Conservative literal discovery covers direct fs reads and constants
        # passed to reads. New computed paths need an explicit reviewed map.
        for root in ['cmd', 'internal', 'app', 'components', 'hooks', 'lib', 'stores', 'scripts']:
            for path in (ROOT / root).rglob('*'):
                if not path.name.endswith(('_test.go', '.test.ts', '.test.tsx')):
                    continue
                source = path.read_text()
                if not re.search(r'os\.ReadFile\(|readFileSync\(|readRepoFile\(', source):
                    continue
                if root == 'scripts':
                    # Script tests construct synthetic docFile/report records and
                    # write temporary pages, sometimes using real page names.
                    # Discover read arguments and named doc constants instead;
                    # constants may live in a sibling package source file.
                    package_source = '\n'.join(p.read_text() for p in path.parent.glob('*.go'))
                    constants = re.findall(r'const\s+(\w+)\s*=\s*[\"\'](docs/[^\"\']+\.mdx?)[\"\']', package_source)
                    docs = {doc for name, doc in constants if re.search(r'\b' + re.escape(name) + r'\b', source)}
                    reads = re.findall(r'(?:os\.ReadFile|readRepoFile)\([^\n]+', source)
                    for read in reads:
                        docs.update(re.findall(r'[\"\'](?:\.\./)*(docs/[^\"\']+\.mdx?)[\"\']', read, re.I))
                else:
                    docs = re.findall(r'[\"\'](?:\.\./)*(docs/[^\"\']+\.mdx?)[\"\']', source, re.I)
                for doc in docs:
                    discovered.add((doc, path.relative_to(ROOT).as_posix()))
        # This literal is synthetic JSON in a seed-pack fixture; its fs read
        # targets a Python script. There is no product document to route.
        fixture = ('docs/x.mdx', 'cmd/crewship/seeddata/packs_test.go')
        self.assertIn(fixture, discovered)
        self.assertFalse((ROOT / fixture[0]).exists())
        discovered.remove(fixture)
        self.assertEqual(discovered, declared, 'Map new test-read documentation into its required parity lane')
        frontend = self.job(self.text('ci.yml'), 'frontend-parity')
        for path in FRONTEND_DOC_TESTS.values():
            self.assertIn(path, frontend)

    def test_race_shards_are_parallel_and_required(self):
        ci = self.text('ci.yml')
        race = self.job(ci, 'go-race')
        self.assertNotIn('go-race-cli', re.search(r'^    needs:.*$', race, re.M).group())
        result = self.job(ci, 'result')
        needs = set(re.search(r'needs: \[(.*?)\]', result).group(1).split(', '))
        jobs = set(re.findall(r'^  ([a-z][\w-]*):$', ci.split('jobs:\n', 1)[1], re.M))
        self.assertEqual(needs, jobs - {'result'})
        self.assertIn('if: always()', result)
        self.assertIn('merge_group:', ci)
        self.assertNotIn('paths-ignore:', ci)

    def test_race_partition_workers_and_complete_evidence_are_required(self):
        ci = self.text('ci.yml')
        for job, indices in [('go-race', '[0, 1, 2]'), ('go-race-backup', '[0, 1]'), ('go-race-api-shards', '[0, 1, 2, 3, 4, 5, 6, 7]'), ('go-race-cli-shards', '[0, 1, 2]')]:
            worker = self.job(ci, job)
            self.assertIn('fail-fast: false', worker)
            self.assertIn('shard: ' + indices, worker)
            self.assertNotIn('continue-on-error:', worker)
            self.assertIn('${{ matrix.shard }}-${{ github.sha }}', worker)
        backup = self.job(ci, 'go-race-backup')
        self.assertIn('RACE_SHARD_PACKAGE: github.com/crewship-ai/crewship/internal/backup', backup)
        self.assertIn('api-race-shard.py run "$SHARD_INDEX" 2 2100', backup)
        result = self.job(ci, 'result')
        self.assertIn("if: needs.go-race-backup.result == 'success'", result)
        self.assertIn('pattern: timings-go-race-backup-*-${{ github.sha }}', result)
        api = self.job(ci, 'go-race-api')
        self.assertIn('name: Go Race (internal/api)', api)
        self.assertIn('needs: [changes, go-race-api-template, go-race-api-shards]', api)
        self.assertIn('test "$BOOTSTRAP_RESULT" = success', api)
        self.assertIn('test "$SHARD_RESULT" = success', api)
        self.assertIn('api-race-shard.py report .ci-api-shards 8 6477 .ci-api-template', api)
        self.assertNotIn('merge-multiple: true', api)
        self.assertIn('path: .ci-api-shards/', api)
        self.assertIn('if: always()', api)
        workers = self.job(ci, 'go-race-api-shards')
        self.assertIn('SHARD_COUNT: "8"', workers)
        self.assertIn('go-race-api-template', re.search(r'^    needs:.*$', workers, re.M).group())
        self.assertIn('api-race-shard.py run "$SHARD_INDEX" "$SHARD_COUNT" "$timeout_s" .ci-api-template .ci-api-binary/api.test', workers)
        self.assertIn('API_BINARY_DIGEST: ${{ needs.go-race-api-template.outputs.binary_digest }}', workers)
        self.assertIn('name: ${{ needs.go-race-api-template.outputs.binary_name }}', workers)
        bootstrap = self.job(ci, 'go-race-api-template')
        self.assertIn("if: needs.changes.outputs.go == 'true' && needs.changes.outputs.full == 'true'", bootstrap)
        self.assertIn('api-race-shard.py bootstrap .ci-api-template 4600 .ci-api-binary/api.test', bootstrap)
        self.assertEqual(bootstrap.count('retention-days: 7\n'), 2)
        self.assertIn('api-race-template-${{ github.sha }}', bootstrap)
        self.assertNotIn('continue-on-error:', bootstrap)
        # Four distinct numbers: the partition timeout basis, the measured
        # combined baseline, the combined alarm and the job cap. The alarm
        # is a report limit only and never feeds a timeout.
        baseline = int(re.search(r'RACE_API_TIMEOUT_BASIS_SECONDS: "(\d+)"', workers).group(1))
        self.assertEqual(baseline, 2300)
        self.assertIn('timeout_s=$(( RACE_API_TIMEOUT_BASIS_SECONDS * 2 ))', workers)
        self.assertNotIn('RACE_API_BASELINE_SECONDS', ci)
        self.assertNotIn('RACE_COMBINED_ALARM_SECONDS', workers + bootstrap)
        self.assertIn('api-race-shard.py bootstrap .ci-api-template ' + str(baseline * 2), bootstrap)
        count, report_baseline = map(int, re.search(r'api-race-shard.py report \.ci-api-shards (\d+) (\d+)', api).groups())
        # The script silently falls back to 1.6x when the variable is absent,
        # so the alarm must be live YAML in the exact step that reports.
        report_step = re.search(r'^      - name: Verify complete API coverage and combined budget\n(.*?)(?=^      - |\Z)', api, re.M | re.S).group(1)
        self.assertEqual(len(re.findall(r'^\s*RACE_COMBINED_ALARM_SECONDS:', ci, re.M)), 1)
        env_block = re.search(r'^        env:\n((?:          .*\n)+)        run: python3 scripts/ci/api-race-shard\.py report ', report_step, re.M).group(1)
        digest_line = '          API_BINARY_DIGEST: ${{ needs.go-race-api-template.outputs.binary_digest }}\n'
        self.assertTrue(env_block.startswith(digest_line))
        env_block = env_block.removeprefix(digest_line)
        alarm = int(re.fullmatch(r'          RACE_COMBINED_ALARM_SECONDS: "(\d+)"\n', env_block).group(1))
        self.assertRegex(report_step, r'(?m)^        run: python3 scripts/ci/api-race-shard\.py report \.ci-api-shards 8 6477 \.ci-api-template$')
        self.assertNotIn('shell:', report_step)
        self.assertEqual((count, report_baseline, alarm), (8, 6477, 10363))
        self.assertGreater(alarm, report_baseline)
        self.assertEqual(int(re.search(r'timeout-minutes: (\d+)', api).group(1)), 5)
        # Recalibrating the API alarm freezes every neighbouring limit.
        cli = self.job(ci, 'go-race-cli')
        cli_workers = self.job(ci, 'go-race-cli-shards')
        self.assertNotIn('RACE_COMBINED_ALARM_SECONDS', cli + cli_workers)
        self.assertIn('api-race-shard.py report .ci-cli-shards 3 2100', cli)
        self.assertIn('SHARD_COUNT: "3"', cli_workers)
        self.assertIn('RACE_CLI_TIMEOUT_BASIS_SECONDS: "1100"', cli_workers)
        self.assertIn('JOB_CAP_MINUTES: "45"', cli_workers)
        self.assertIn('JOB_OVERHEAD_MINUTES: "6"', cli_workers)
        self.assertEqual(int(re.search(r'timeout-minutes: (\d+)', cli_workers).group(1)), 45)
        self.assertEqual(int(re.search(r'timeout-minutes: (\d+)', bootstrap).group(1)), 85)
        cap = int(re.search(r'timeout-minutes: (\d+)', workers).group(1))
        self.assertEqual(cap, 85)
        env_cap = int(re.search(r'JOB_CAP_MINUTES: "(\d+)"', workers).group(1))
        overhead = int(re.search(r'JOB_OVERHEAD_MINUTES: "(\d+)"', workers).group(1))
        self.assertEqual(cap, env_cap)
        self.assertEqual(overhead, 6)
        self.assertGreater(cap * 60, baseline * 2 + overhead * 60)

    def test_managed_environment_lane_is_required_and_credential_free(self):
        ci = self.text('ci.yml')
        lane = self.job(ci, 'managed-environments')
        self.assertIn("if: needs.changes.outputs.go == 'true'", lane)
        self.assertIn('python3 scripts/ci/managed-environments.py', lane)
        self.assertIn('docker pull alpine@sha256:', lane)
        fixture = (ROOT / 'internal/backup/ordinary_service_exports_integration_test.go').read_text()
        self.assertIn('CREWSHIP_TEST_SERVICE_EXPORTS: isolated', lane)
        for image, tag in [('postgres', '16'), ('redis', '7')]:
            with self.subTest(image=image):
                pulls = re.findall(rf'(?m)^ +docker pull (?:--platform=linux/amd64 )?({image}[@:]\S+)$', lane)
                self.assertEqual(len(pulls), 1)
                self.assertRegex(pulls[0], rf'^{image}@sha256:[0-9a-f]{{64}}$')
                self.assertIn(pulls[0], fixture)
                retag = f'docker tag {pulls[0]} {image}:{tag}'
                self.assertLess(lane.index('docker pull --platform=linux/amd64 ' + pulls[0]), lane.index(retag))
                self.assertLess(lane.index(retag), lane.index('python3 scripts/ci/managed-environments.py'))
        self.assertNotIn('secrets.', lane)
        self.assertIn('managed-environments', self.job(ci, 'result'))

    def test_browser_jobs_share_real_build_and_keep_independent_db(self):
        ci = self.text('ci.yml')
        for key in ('playwright-pr', 'onboarding-journey'):
            job = self.job(ci, key)
            self.assertIn('ci-server-${{ github.sha }}', job)
            self.assertNotIn('pnpm build', job)
            self.assertIn('Generate ephemeral', job)
        self.assertIn('nextjs-static-export', self.job(ci, 'playwright-pr'))
        self.assertIn('path: out', self.job(ci, 'playwright-pr'))
        self.assertIn('needs_bootstrap', self.job(ci, 'onboarding-journey'))
        self.assertIn('CREWSHIP_SETUP_TOKEN_FILE=', self.job(ci, 'onboarding-journey'))

    def test_throwaway_chat_specs_have_a_real_isolated_runner(self):
        text = self.text('nightly-e2e.yml')
        bucket = re.search(r'^  THROWAWAY_SPECS: >-\n((?:    [^\n]+\n)+)', text, re.M)
        self.assertIsNotNone(bucket, 'isolated chat suites need an executable bucket')
        self.assertEqual(set(bucket.group(1).split()), {
            'e2e/chat-attachment-queue.spec.ts', 'e2e/chat-search.spec.ts'})
        lane = self.job(text, 'e2e-gate')
        for requirement in ('for spec in $THROWAWAY_SPECS',
                            'scripts/throwaway-server.sh run', '--binary "$PWD/crewship"',
                            'seed --offline-demo', 'CREWSHIP_THROWAWAY_MANIFEST',
                            'export E2E_CREWSHIP_DATA_DIR=', 'export PLAYWRIGHT_BASE_URL="$CREWSHIP_SERVER"',
                            'CREWSHIP_HOME="$E2E_CREWSHIP_DATA_DIR" CREWSHIP_DATA_DIR="$E2E_CREWSHIP_DATA_DIR"',
                            '--workers=1', '--retries=0', '.stats.expected > 0', '.stats.skipped == 0',
                            'cp playwright-nightly-report.json test-results/gate/report.json'):
            self.assertIn(requirement, lane)
        self.assertNotIn('continue-on-error:', lane)

    def test_every_browser_spec_is_classified_once(self):
        text = self.text('nightly-e2e.yml')
        paths = []
        for name in ('GATE_SPECS', 'DRIFT_SPECS', 'HARBOR2_SPECS', 'THROWAWAY_SPECS', 'EXCLUDED_SPECS'):
            block = re.search(r'^  ' + name + r': >-\n((?:    [^\n]+\n)+)', text, re.M).group(1)
            paths.extend(block.split())
        self.assertEqual(len(paths), len(set(paths)), 'duplicate test bucket membership')
        self.assertEqual(set(paths), {str(p.relative_to(ROOT)) for p in (ROOT / 'e2e').glob('*.spec.ts')})

    def test_next_cache_restores_on_every_build_and_saves_only_on_main_pushes(self):
        frontend = self.job(self.text('ci.yml'), 'frontend')
        restore = self.step(frontend, 'Restore .next build artifacts')
        save = self.step(frontend, 'Save .next build artifacts')
        self.assertNotIn('actions/cache@', frontend)
        self.assertNotIn('if:', restore)
        self.assertIn('id: next-cache', restore)
        self.assertIn('uses: actions/cache/restore@', restore)
        key = ("nextjs-v2-${{ runner.os }}-${{ runner.arch }}-${{ env.NODE_VERSION }}-${{ env.PNPM_VERSION }}-"
               "${{ hashFiles('pnpm-lock.yaml', 'package.json', 'next.config.ts', 'tsconfig.json', 'postcss.config.mjs') }}")
        self.assertEqual(re.findall(r'^          key: (.+)$', restore, re.M), [key])
        self.assertNotIn('restore-keys:', restore)
        self.assertNotIn('github.sha', restore)
        self.assertNotIn('steps.next-cache.', frontend[:frontend.index('Save .next')])
        self.assertEqual(frontend.count('uses: actions/cache/save@'), 1)
        self.assertIn("if: github.event_name == 'push' && github.ref == 'refs/heads/main' && "
                      "steps.next-cache.outputs.cache-hit != 'true'\n", save)
        self.assertIn('uses: actions/cache/save@', save)
        self.assertIn('key: ${{ steps.next-cache.outputs.cache-primary-key }}', save)
        for step in (restore, save):
            self.assertEqual(re.findall(r'^          path: (.+)$', step, re.M), ['${{ github.workspace }}/.next/cache'])
        for name in ('Lint', 'Typecheck', 'Build static export', 'Static export emits the /chat routes',
                     'First-load JavaScript budget', 'Upload static export'):
            self.assertNotRegex(self.step(frontend, name), r'(?m)^        if:', name)
        self.assertLess(frontend.index('Restore .next'), frontend.index('run: pnpm build'))
        self.assertLess(frontend.index('run: pnpm build'), frontend.index('Save .next'))

    def test_buildkit_cache_writers_are_main_push_amd64_and_main_dispatch_arm64(self):
        image = self.job(self.text('pr-image-build.yml'), 'build')
        step = self.step(image, 'Validate target platform and select build cache')
        self.assertIn('id: platform', step)
        script = textwrap.dedent(step.split('run: |\n', 1)[1])
        script = 'date() { [[ "$*" == "-u +%F" ]] && echo "$DAY"; }\n' + script
        producers = {('refs/heads/main', 'push', 'linux/amd64'),
                     ('refs/heads/main', 'workflow_dispatch', 'linux/arm64')}
        for ref in ('refs/heads/main', 'refs/heads/topic', 'refs/tags/main'):
            for event in ('push', 'pull_request', 'pull_request_target', 'merge_group', 'workflow_dispatch'):
                for platform, scope in [('linux/amd64', 'pr-image-build'), ('linux/arm64', 'pr-image-build-arm64')]:
                    with self.subTest(ref=ref, event=event, platform=platform), tempfile.TemporaryDirectory() as tmp:
                        for day in ('2026-12-31', '2027-01-01'):
                            output = Path(tmp) / day
                            env = dict(os.environ, GITHUB_REF=ref, GITHUB_EVENT_NAME=event, PLATFORM=platform,
                                       GITHUB_OUTPUT=str(output), DAY=day)
                            subprocess.run(['bash', '-e', '-c', script], env=env, check=True)
                            expected = [f'scope={scope}']
                            if (ref, event, platform) in producers:
                                expected.append(f'marker=buildkit-export-v1-{scope}-{day}')
                            self.assertEqual(output.read_text().splitlines(), expected)

    def test_buildkit_marker_tracks_only_dependency_inputs_and_successful_exports(self):
        image = self.job(self.text('pr-image-build.yml'), 'build')
        lookup = self.step(image, 'Check BuildKit export marker')
        save = self.step(image, 'Save BuildKit export marker')
        self.assertIn("if: steps.platform.outputs.marker != ''\n", lookup)
        self.assertIn('id: marker\n', lookup)
        self.assertIn('uses: actions/cache/restore@', lookup)
        self.assertIn('lookup-only: true\n', lookup)
        self.assertNotIn('restore-keys:', lookup)
        inputs = ('Dockerfile', '.dockerignore', 'package.json', 'pnpm-lock.yaml', 'pnpm-workspace.yaml',
                  'patches/**', '.npmrc', 'prisma.config.ts', 'prisma/**', 'scripts/gen-frontend-licenses.mjs',
                  'go.mod', 'go.sum')
        key = "${{ steps.platform.outputs.marker }}-${{ hashFiles(" + ', '.join(map(repr, inputs)) + ") }}"
        self.assertEqual(re.findall(r'^          key: (.+)$', lookup, re.M), [key])
        self.assertIn('uses: actions/cache/save@', save)
        self.assertIn("if: success() && steps.metadata.outputs.cache_to != '' && steps.build.outcome == 'success'\n", save)
        self.assertIn('key: ${{ steps.marker.outputs.cache-primary-key }}\n', save)
        for check in ('Build image (no push)', 'Scan the built image', 'Probe `crewship version`',
                      'Verify image boot and embedded UI'):
            self.assertGreater(image.index('Save BuildKit'), image.index(check))
        self.assertEqual(image.count('continue-on-error:'), 2)
        for step in (lookup, save):
            self.assertIn('continue-on-error: true\n', step)
            self.assertEqual(re.findall(r'^          path: (.+)$', step, re.M), ['${{ runner.temp }}/buildkit-export'])

    def test_buildkit_exports_only_on_a_successful_marker_miss(self):
        image = self.job(self.text('pr-image-build.yml'), 'build')
        metadata = self.step(image, 'Resolve commit timestamp and cache export')
        self.assertIn('SCOPE: ${{ steps.platform.outputs.scope }}', metadata)
        self.assertIn('LOOKUP: ${{ steps.marker.outcome }}', metadata)
        self.assertIn('MARKER_KEY: ${{ steps.marker.outputs.cache-primary-key }}', metadata)
        self.assertIn('HIT: ${{ steps.marker.outputs.cache-hit }}', metadata)
        script = textwrap.dedent(metadata.split('run: |\n', 1)[1])
        script = 'git() { [[ "$*" == "log -1 --format=%cI HEAD" ]] && echo "$COMMIT_DATE"; }\n' + script

        def select(scope, lookup, key, hit, minute):
            with tempfile.TemporaryDirectory() as tmp:
                output = Path(tmp) / 'outputs'
                env = dict(os.environ, RUNNER_TEMP=tmp, GITHUB_OUTPUT=str(output), LOOKUP=lookup,
                           MARKER_KEY=key, HIT=hit, SCOPE=scope, COMMIT_DATE=f'2026-12-14T03:{minute:02}:00Z')
                subprocess.run(['bash', '-e', '-c', script], cwd=tmp, env=env, check=True)
                lines = output.read_text().splitlines()
                self.assertEqual(lines[0], 'date=' + env['COMMIT_DATE'])
                self.assertEqual((Path(tmp) / 'buildkit-export').is_file(), bool(lines[1:]))
                return lines[1:]

        for scope in ('pr-image-build', 'pr-image-build-arm64'):
            export = [f'cache_to=type=gha,mode=max,scope={scope}']
            # Two commits can miss before either finishes. Only later hits suppress the export.
            self.assertEqual(select(scope, 'success', 'key', '', 0), export)
            self.assertEqual(select(scope, 'success', 'key', '', 1), export)
            self.assertEqual(select(scope, 'success', 'key', 'true', 15), [])
            self.assertEqual(select(scope, 'success', 'new-key', 'false', 16), export)
            self.assertEqual(select(scope, 'skipped', '', '', 17), [])
            self.assertEqual(select(scope, 'failure', 'key', '', 18), [])
            self.assertEqual(select(scope, 'success', '', 'false', 19), [])

    def test_buildkit_reads_both_architecture_caches_and_keeps_image_checks(self):
        image = self.job(self.text('pr-image-build.yml'), 'build')
        build = self.step(image, 'Build image (no push)')
        self.assertIn('cache-from: type=gha,scope=${{ steps.platform.outputs.scope }}', build)
        self.assertEqual(image.count('cache-to:'), 1)
        self.assertIn('cache-to: ${{ steps.metadata.outputs.cache_to }}\n', build)
        for required in ('pull: true', 'no-cache-filters: runtime', 'load: true'):
            self.assertIn(required, build)
        scan = self.step(image, 'Scan the built image')
        for required in ('anchore/scan-action@', 'fail-build: true', 'severity-cutoff: critical'):
            self.assertIn(required, scan)
        smoke = self.step(image, 'Verify image boot and embedded UI')
        self.assertIn('scripts/ci/smoke-image.sh', smoke)
        version = self.step(image, 'Probe `crewship version` inside the built image')
        for step in (build, scan, version, smoke):
            self.assertNotIn('if:', step)
            self.assertNotIn('continue-on-error:', step)

    def test_customer_image_check_runs_on_every_image_build(self):
        image = self.job(self.text('pr-image-build.yml'), 'build')
        name = 'Run a Codex agent in the image as customers start it'
        step = self.step(image, name)
        self.assertIn('run: bash scripts/ci/smoke-customer-image.sh crewship:pr-build\n', step)
        self.assertNotIn('if:', step)
        self.assertNotIn('continue-on-error:', step)
        self.assertGreater(image.index(name), image.index('smoke-managed-image.sh'))
        self.assertGreater(image.index('Save BuildKit'), image.index(name))
        self.assertIn("runs-on: ${{ inputs.platform == 'linux/arm64' && 'ubuntu-24.04-arm' || 'ubuntu-latest' }}\n", image)
        caller = self.job(self.text('ci.yml'), 'image')
        self.assertIn("""platform: ${{ fromJSON(needs.changes.outputs.full == 'true' && '["linux/amd64","linux/arm64"]' || '["linux/amd64"]') }}\n""", caller)
        self.assertIn('platform: ${{ matrix.platform }}\n', caller)
        script = (ROOT / 'scripts/ci/smoke-customer-image.sh').read_text()
        self.assertIn('compose=(docker compose -f "$root/docker/docker-compose.prod.yml")\n', script)
        # The App is opened in a browser on x86_64, so the browser is installed there first.
        browser = image.index('uses: ./.github/actions/setup-playwright-browser\n        if: env.PLATFORM == \'linux/amd64\'\n')
        self.assertGreater(browser, image.index('uses: ./.github/actions/setup-node-pnpm\n        if: env.PLATFORM == \'linux/amd64\'\n'))
        self.assertGreater(image.index(name), browser)
        self.assertIn('if [[ $(uname -m) == x86_64 ]]; then\n  CUSTOMER_IMAGE_PASSWORD=$password node "$here/customer-image/app.mjs"', script)

    def test_image_build_is_native_and_cross_compiles(self):
        dockerfile = (ROOT / 'Dockerfile').read_text()
        self.assertIn('FROM --platform=$BUILDPLATFORM node:', dockerfile)
        self.assertIn('FROM --platform=$BUILDPLATFORM golang:', dockerfile)
        self.assertIn('GOOS=$TARGETOS GOARCH=$TARGETARCH', dockerfile)
        self.assertNotIn('corepack@latest', dockerfile)
        self.assertIn('COPY --from=backend /crewship-sidecar /usr/local/bin/crewship-sidecar', dockerfile)
        self.assertIn('COPY scripts/entrypoint.sh /usr/local/bin/entrypoint.sh', dockerfile)

    def test_superseded_nightly_skips_both_public_smoke_jobs(self):
        smoke = self.text('nightly-smoke.yml')
        self.assertIn('group: nightly-smoke-${{ github.event.workflow_run.id || inputs.run_id }}', smoke)
        for name in ('binary', 'docker'):
            self.assertIn("if: needs.resolve.outputs.published == 'true'", self.job(smoke, name))
        nightly = self.text('nightly.yml')
        self.assertIn('Prevent superseded binaries from advancing self-update', nightly)
        publication = self.step(nightly, 'Publish immutable nightly release')
        promotion = self.step(nightly, 'Promote only the verified image')
        self.assertIn("if: steps.current.outputs.publish == 'true'", publication)
        self.assertIn("if: steps.publication.outputs.published == 'true'", promotion)

    def step(self, text, name):
        return re.search(r'^      - name: ' + re.escape(name) + r'\n(.*?)(?=^      - |\Z)', text, re.M | re.S).group(1)

    def test_nightly_source_fails_closed_before_verification(self):
        step = self.step(self.text('nightly.yml'), 'Resolve trusted source commit')
        self.assertIn('SOURCE_SHA: ${{ github.event.workflow_run.head_sha }}\n', step)
        script = 'git() { [[ "$*" == "merge-base --is-ancestor $SOURCE_SHA origin/main" ]]; }\n'
        script += textwrap.dedent(step.split('run: |\n', 1)[1])
        with tempfile.TemporaryDirectory() as temp:
            output = Path(temp) / 'outputs'
            env = dict(os.environ, GITHUB_OUTPUT=str(output), EVENT='workflow_run', SOURCE_SHA='a' * 40,
                       SOURCE_EVENT='push', SOURCE_BRANCH='main', SOURCE_RESULT='success', SOURCE_REPO='example/repo',
                       REPO='example/repo', GITHUB_REF='refs/heads/main', GITHUB_SHA='b' * 40)
            for override, sha in [
                ({}, env['SOURCE_SHA']),
                ({'EVENT': 'workflow_dispatch'}, env['GITHUB_SHA']),
                ({'EVENT': 'schedule'}, env['GITHUB_SHA']),
                ({'SOURCE_SHA': ''}, None),
                ({'SOURCE_BRANCH': 'other'}, None),
                ({'SOURCE_EVENT': 'pull_request'}, None),
                ({'SOURCE_RESULT': 'failure'}, None),
                ({'SOURCE_REPO': 'fork/repo'}, None),
                ({'EVENT': 'workflow_dispatch', 'GITHUB_REF': 'refs/heads/other'}, None),
            ]:
                with self.subTest(override=override):
                    output.write_text('')
                    result = subprocess.run(['bash', '-c', script], env={**env, **override}, cwd=temp, capture_output=True)
                    self.assertEqual(result.returncode == 0, sha is not None, result.stderr)
                    self.assertEqual(output.read_text().strip(), f'sha={sha}' if sha else '')

    def test_nightly_skips_only_proven_superseded_automatic_candidates(self):
        nightly = self.text('nightly.yml')
        verified = self.job(nightly, 'verified')
        step = self.step(verified, 'Check automatic candidate against main')
        self.assertLess(verified.index('verified_commit.py'), verified.index('id: candidate'))
        self.assertIn("if: github.event_name == 'workflow_run'", step)
        self.assertIn('build: ${{ steps.candidate.outputs.build }}', verified)
        self.assertIn("if: steps.candidate.outputs.build == 'false'", verified)
        self.assertIn('name: nightly-image-manifest\n          path: ${{ runner.temp }}/image-manifest.json', verified)
        self.assertIn("if: github.event_name != 'workflow_run' || needs.verified.outputs.build == 'true'",
                      self.job(nightly, 'craft-packages'))
        for job in ('binaries', 'docker'):
            self.assertIn('      - craft-packages', self.job(nightly, job))
        script = ('gh() { [[ "$*" == "api repos/$REPO/compare/$SHA...main?per_page=1 --jq .status" ]] || return 2\n'
                  '  echo "$STATUS"\n  return "$RC"\n}\n') + textwrap.dedent(step.split('run: |\n', 1)[1])
        for status, rc in [('identical', 0), ('ahead', 0), ('behind', 0), ('diverged', 0), ('', 0), ('ahead', 1)]:
            with self.subTest(status=status, rc=rc), tempfile.TemporaryDirectory() as temp:
                root = Path(temp)
                output = root / 'outputs'
                env = dict(os.environ, REPO='example/repo', SHA='a' * 40, STATUS=status, RC=str(rc),
                           RUNNER_TEMP=temp, GITHUB_OUTPUT=str(output))
                run = subprocess.run(['bash', '-c', script], cwd=root, env=env, capture_output=True)
                valid = status in ('identical', 'ahead') and rc == 0
                self.assertEqual(run.returncode == 0, valid, run.stderr)
                manifest = root / 'image-manifest.json'
                self.assertEqual(manifest.exists(), valid and status == 'ahead')
                if valid:
                    self.assertEqual(output.read_text().strip(), 'build=true' if status == 'identical' else 'build=false')
                else:
                    self.assertFalse(output.exists())
                if manifest.exists():
                    self.assertEqual(json.loads(manifest.read_text()),
                                     {'sha': env['SHA'], 'published': False, 'reason': 'superseded'})
                    smoke = self.job(self.text('nightly-smoke.yml'), 'resolve')
                    reader = self.step(smoke, "Read the triggering run's publication manifest")
                    consume = """gh() {
                      if [[ "$1" == api ]]; then
                        echo '{"name":"Nightly","conclusion":"success","head_repository":{"full_name":"example/repo"},"head_branch":"main"}'
                      else
                        mkdir publication
                        cp image-manifest.json publication/
                      fi
                    }
                    """ + textwrap.dedent(reader.split('run: |\n', 1)[1])
                    subprocess.run(['bash', '-c', consume], cwd=root, env=dict(env, RUN_ID='123'), check=True, capture_output=True)
                    self.assertEqual(output.read_text().splitlines(), ['build=false', 'published=false'])

    def test_nightly_upload_rechecks_main_before_publication(self):
        step = self.step(self.text('nightly.yml'), 'Publish immutable nightly release')
        script = textwrap.dedent(re.search(r'        run: \|\n(.*?)(?=^        if:)', step, re.M | re.S).group(1))
        for current, api_status in [('a' * 40, 0), ('b' * 40, 0), ('', 1)]:
            with self.subTest(current=current, api_status=api_status), tempfile.TemporaryDirectory() as temp:
                root = Path(temp)
                (root / 'dist').mkdir()
                manifest = root / 'dist/image-manifest.json'
                manifest.write_text(json.dumps({'published': True}))
                fake = root / 'gh'
                fake.write_text('#!/bin/bash\nprintf "%s\\n" "$*" >> "$COMMAND_LOG"\n'
                                'if [ "$1" = api ]; then echo "$CURRENT"; exit "$API_STATUS"; fi\n')
                fake.chmod(0o755)
                env = dict(os.environ, PATH=f'{root}:' + os.environ['PATH'],
                           SHA='a' * 40, CURRENT=current, API_STATUS=str(api_status),
                           VERSION='nightly-20260911-r123401', REPO='example/repo',
                           RUNNER_TEMP=temp, GITHUB_OUTPUT=str(root / 'outputs'),
                           COMMAND_LOG=str(root / 'commands'))
                result = subprocess.run(['bash', '-c', script], cwd=root, env=env, capture_output=True, text=True)
                commands = (root / 'commands').read_text().splitlines()
                self.assertIn('--draft --prerelease', commands[0])
                self.assertEqual(commands[1], 'api repos/example/repo/commits/main --jq .sha')
                published = current == env['SHA'] and api_status == 0
                self.assertEqual(any(c.startswith('release edit ') for c in commands), published)
                if api_status:
                    self.assertNotEqual(result.returncode, 0)
                else:
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertEqual(json.loads(manifest.read_text())['published'], published)
                    self.assertIn(f'published={str(published).lower()}', (root / 'outputs').read_text())
                    self.assertEqual(any(c.startswith('release delete ') for c in commands), not published)

    def test_release_rejects_invalid_image_tags_before_build(self):
        step = self.step(self.text('release.yml'), 'Require verified main ancestry and checks')
        validation = textwrap.dedent(step.split('        run: |\n', 1)[1].split('          git merge-base', 1)[0])
        for tag, valid in [('v1.2.3', True), ('v1.2.3-rc.1', True),
                           ('v1.2.3+build.1', False), ('v1.2.3-rc.1+build', False),
                           ('v1.2.3-' + 'a' * 128, False), ('nightly', False)]:
            with self.subTest(tag=tag):
                result = subprocess.run(['bash', '-c', validation], env=dict(os.environ, GITHUB_REF_NAME=tag))
                self.assertEqual(result.returncode == 0, valid)

    def test_release_smoke_compares_the_whole_printed_version(self):
        # The probe looked for the tag with its "v" in output that has none, so
        # it failed on every good release (v0.1.0-rc.3, v0.1.0-rc.4).
        smoke = self.text('smoke-test.yml')
        scripts = [self.step(self.job(smoke, 'binary'), 'Probe `crewship version`').split('run: |\n', 1)[1],
                   self.step(self.job(smoke, 'packages'), 'Check the installed version').split('run: |\n', 1)[1]]
        for script in map(textwrap.dedent, scripts):
            for tag, printed, valid in [('v0.1.0-rc.4', '0.1.0-rc.4', True), ('v0.1.0', '0.1.0', True),
                                        ('v0.1.0-rc.4', '0.1.0-rc.40', False), ('v0.1.0', '0.1.0-rc.4', False),
                                        ('v0.1.0-rc.4', 'v0.1.0-rc.4', False), ('vv0.1.0', '0.1.0', False),
                                        ('v0.1.0', 'dev', False)]:
                with self.subTest(tag=tag, printed=printed), tempfile.TemporaryDirectory() as temp:
                    fake = Path(temp) / 'crewship'
                    fake.write_text(f'#!/bin/sh\necho "crewship {printed}"\necho "  commit:  0.1.0 {tag}"\n')
                    fake.chmod(0o755)
                    env = dict(os.environ, PATH=f'{temp}:' + os.environ['PATH'], TAG=tag)
                    result = subprocess.run(['bash', '-eo', 'pipefail', '-c', script], cwd=temp, env=env,
                                            capture_output=True, text=True)
                    self.assertEqual(result.returncode == 0, valid, result.stdout + result.stderr)

    def test_doctor_probes_accept_exit_1_only_with_a_matching_report(self):
        # Exit 1 is doctor's FAIL code and also any other error, so a probe
        # that accepted every exit 1 passed even when doctor stopped early.
        def report(statuses, failed=None):
            checks = [{'name': 'sidecar binary', 'status': 'PASS', 'detail': ''}]
            checks += [{'name': f'check {i}', 'status': s, 'detail': ''} for i, s in enumerate(statuses)]
            if failed is None:
                failed = statuses.count('FAIL')
            return json.dumps({'checks': checks, 'failed': failed, 'warned': statuses.count('WARN')})
        cases = [(1, report(['FAIL', 'WARN']), True), (0, report(['WARN', 'INFO']), True),
                 (1, '', False), (1, report(['WARN'])[:40], False), (1, report(['WARN']), False),
                 (0, report(['FAIL']), False), (1, report(['FAIL'], failed=2), False),
                 (2, report(['FAIL']), False), (1, json.dumps({'checks': [], 'failed': 1}), False),
                 (1, json.dumps({'checks': [{'name': 'x', 'status': 'BROKEN'}], 'failed': 1}), False),
                 (1, report(['WARN']) + '\n' + report(['FAIL']), False),
                 (1, report(['FAIL']) + '\n' + report(['FAIL']), False)]
        for workflow in ('smoke-test.yml', 'nightly-smoke.yml'):
            step = self.step(self.job(self.text(workflow), 'binary'), 'Probe `crewship doctor --format json`')
            script = textwrap.dedent(step.split('run: |\n', 1)[1])
            for rc, out, valid in cases:
                with self.subTest(workflow=workflow, rc=rc, out=out[:60]), tempfile.TemporaryDirectory() as temp:
                    (Path(temp) / 'out.json').write_text(out)
                    fake = Path(temp) / 'crewship'
                    fake.write_text(f'#!/bin/sh\ncat "{temp}/out.json"\nexit {rc}\n')
                    fake.chmod(0o755)
                    env = dict(os.environ, RUNNER_TEMP=temp)
                    result = subprocess.run(['bash', '-c', script], cwd=temp, env=env, capture_output=True, text=True)
                    self.assertEqual(result.returncode == 0, valid, result.stdout + result.stderr)

    def test_release_package_smoke_runs_its_bash_scripts_in_bash(self):
        # A container job defaults to sh, which is dash on Debian and refuses pipefail.
        job = self.job(self.text('smoke-test.yml'), 'packages')
        self.assertIn('    container:\n', job)
        self.assertIn('    defaults:\n      run:\n        shell: bash\n', job)
        self.assertNotIn('shell: sh', job)

    def test_snapshot_rehearsal_does_not_parse_the_latest_nightly_tag(self):
        job = self.job(self.text('ci.yml'), 'release-rehearsal')
        self.assertIn('GORELEASER_CURRENT_TAG: v0.0.0-ci', job)

    def test_required_go_lint_preserves_shipped_migrations(self):
        ci = self.text('ci.yml')
        early = self.job(ci, 'changes')
        fallback = self.job(ci, 'go-lint')
        for job in (early, fallback):
            self.assertIn('go run ./scripts/lint-migrations "$BASE_SHA"', job)
            self.assertIn('github.event.pull_request.base.sha || github.event.merge_group.base_sha || github.event.before || github.sha', job)
            self.assertIn('fetch-depth: 0', job)
        self.assertIn('migration_lint: ${{ steps.migration_lint.outcome }}', early)
        guard = "if: steps.migration_inputs.outputs.changed == 'true'"
        self.assertRegex(early, r'uses: actions/setup-go@[0-9a-f]{40}\n        ' + re.escape(guard))
        lint = self.step(early, 'Preserve already shipped migrations')
        self.assertIn('id: migration_lint', lint)
        self.assertIn(guard, lint)
        self.assertNotIn('continue-on-error', early)
        self.assertIn("if: needs.changes.outputs.migration_lint != 'success'",
                      self.step(fallback, 'Preserve already shipped migrations'))

    def test_early_migration_lint_tracks_the_checked_out_diff(self):
        step = self.step(self.text('ci.yml'), 'Detect migration inputs')
        script = textwrap.dedent(step.split('run: |\n', 1)[1])
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)

            def git(*args):
                return subprocess.check_output(['git', '-c', 'user.name=Test', '-c', 'user.email=test@example.org',
                                                '-c', 'commit.gpgSign=false', *args], cwd=root, text=True).strip()

            git('init', '-q')
            git('commit', '-qm', 'base', '--allow-empty')
            outputs = root / '.git/outputs'
            sql = 'internal/database/migrations/20260101000000_first.sql'
            for path, target, changed in [
                ('unrelated.go', None, False),
                ('internal/database/migrations/README.md', None, False),
                ('internal/database/helper.go', None, True),
                ('scripts/lint-migrations/main.go', None, True),
                ('internal/database/migrations/post_deploy/20260101000001_later.sql', None, True),
                (sql, None, True),
                (sql, 'docs/moved.md', True),
                ('docs/moved.md', sql, True),
                (sql, '', True),
            ]:
                with self.subTest(path=path, target=target):
                    base = git('rev-parse', 'HEAD')
                    if target is None:
                        (root / path).parent.mkdir(parents=True, exist_ok=True)
                        (root / path).write_text('fixture')
                    elif target:
                        (root / target).parent.mkdir(parents=True, exist_ok=True)
                        (root / path).rename(root / target)
                    else:
                        (root / path).unlink()
                    git('add', '.')
                    git('commit', '-qm', 'change')
                    outputs.write_text('')
                    env = dict(os.environ, GITHUB_OUTPUT=str(outputs), BASE_SHA=base)
                    subprocess.run(['bash', '-c', script], cwd=root, env=env, check=True)
                    self.assertEqual(outputs.read_text().strip(), 'changed=true' if changed else '')
            for base in ('f' * 40, 'HEAD', ''):
                with self.subTest(invalid_base=base):
                    env['BASE_SHA'] = base
                    failed = subprocess.run(['bash', '-c', script], cwd=root, env=env, capture_output=True)
                    self.assertNotEqual(failed.returncode, 0)

    def test_lint_export_preparation_keeps_the_complete_test_graph_and_fails_closed(self):
        ci = self.text('ci.yml')
        job = self.job(ci, 'go-lint')
        warm = self.step(ci, 'Warm Go export data for lint')
        script = textwrap.dedent(re.search(r'        run: \|\n((?:          .*\n|\n)*)', warm).group(1))
        self.assertLess(job.index('Warm Go export data for lint'), job.index('Run golangci-lint'))
        self.assertIn('timeout-minutes: 9', warm)
        self.assertNotIn('continue-on-error', warm)
        self.assertIn('timeout-minutes: 14', self.step(ci, 'Run golangci-lint'))
        self.assertEqual(int(re.search(r'^    timeout-minutes: (\d+)', job, re.M).group(1)), 26)
        # Execute the real preparation shell with a compiler substitute. A
        # failed export must remain a failed step; narrowing to production
        # packages, a selected package, or executing test bodies is forbidden.
        for status in (0, 42):
            with self.subTest(status=status), tempfile.TemporaryDirectory() as temp:
                root = Path(temp)
                fake = root / 'go'
                fake.write_text('#!/bin/bash\nprintf "%s\\n" "$@" > "$COMMAND_LOG"\nexit "$EXPORT_STATUS"\n')
                fake.chmod(0o755)
                env = dict(os.environ, PATH=f'{root}:' + os.environ['PATH'],
                           COMMAND_LOG=str(root / 'args'), EXPORT_STATUS=str(status))
                result = subprocess.run(['bash', '-e', '-o', 'pipefail', '-c', script],
                                        cwd=root, env=env, capture_output=True, text=True)
                self.assertEqual(result.returncode, status, result.stderr)
                self.assertEqual((root / 'args').read_text().splitlines(),
                                 ['list', '-export', '-deps', '-test', './...'])

    def test_manual_codeql_qualification_keeps_both_actual_analysis_languages(self):
        codeql = self.text('codeql.yml')
        self.assertIn('  workflow_dispatch: {}', codeql)
        planner = self.job(codeql, 'changes')
        script = textwrap.dedent(planner.split('        run: |\n', 1)[1])
        with tempfile.TemporaryDirectory() as temp:
            output = Path(temp) / 'outputs'
            result = subprocess.run(['bash', '-e', '-o', 'pipefail', '-c', script],
                                    env=dict(os.environ, GITHUB_EVENT_NAME='workflow_dispatch',
                                             GITHUB_OUTPUT=str(output)), capture_output=True, text=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            matrix = json.loads(output.read_text().strip().removeprefix('include='))
            self.assertCountEqual(matrix, [{'language': 'go', 'build-mode': 'manual'},
                                          {'language': 'javascript-typescript', 'build-mode': 'none'}])

    def test_both_publishers_scan_final_binary_artifacts(self):
        for workflow, job in [('nightly.yml', 'binaries'), ('release.yml', 'release')]:
            block = self.job(self.text(workflow), job)
            self.assertRegex(block, r'path: dist\n +fail-build: true\n +severity-cutoff: critical')

    def test_nightly_does_not_publish_from_unverified_push(self):
        text = self.text('nightly.yml')
        self.assertIn('verified_commit.py', text)
        self.assertIn('SOURCE_REPO', text)
        self.assertIn('SOURCE_EVENT', text)
        self.assertIn('Smoke both image platforms before promotion', text)
        self.assertIn('nightly-image-manifest', text)
        self.assertNotIn('ghcr.io/${{ github.repository_owner }}/crewship:nightly\n', text)
        smoke = self.text('nightly-smoke.yml')
        self.assertIn('needs.resolve.outputs.image', smoke)
        self.assertIn('cosign verify --certificate-identity', smoke)
        self.assertNotIn('docker pull "ghcr.io/$OWNER/crewship:nightly"', smoke)

    def test_candidate_workbook_gate_covers_charts_on_new_sheets(self):
        import shlex
        import yaml
        steps = yaml.safe_load(self.text('craft-candidate.yml'))['jobs']['qualify']['steps']
        step, = [s for s in steps if 'real_gridcraft_engine' in s.get('run', '')]
        self.assertNotIn('continue-on-error', step)
        self.assertIn('export GRIDCRAFT_ENGINE_WASM="$RUNNER_TEMP/gridcraft.wasm"', step['run'])
        command, = [shlex.split(line) for line in step['run'].splitlines() if 'real_gridcraft_engine' in line]
        self.assertIn('./internal/api', command)
        selector = command[command.index('-run') + 1]
        for name in ('TestHostedGridcraftStructuralRoundTrip', 'TestHostedGridcraftChartOnNewSheet'):
            self.assertRegex(name, selector)

    def test_candidate_triggers_on_selected_gridcraft_test_files(self):
        import shlex
        import yaml
        workflow = yaml.load(self.text('craft-candidate.yml'), Loader=yaml.BaseLoader)
        paths = workflow['on']['pull_request']['paths']
        steps = workflow['jobs']['qualify']['steps']
        command, = [shlex.split(line) for step in steps for line in step.get('run', '').splitlines()
                    if 'real_gridcraft_engine' in line]
        selector = re.compile(command[command.index('-run') + 1])
        selected = set()
        for source in (ROOT / 'internal/api').glob('*_test.go'):
            names = re.findall(r'^func (Test\w+)\(', source.read_text(), re.MULTILINE)
            if any(selector.search(name) for name in names):
                selected.add(source.relative_to(ROOT).as_posix())
        self.assertTrue(selected)
        self.assertFalse(selected.difference(paths))

    def test_candidate_package_is_reused_only_for_the_same_inputs(self):
        import yaml
        workflow = yaml.load(self.text('craft-candidate.yml'), Loader=yaml.BaseLoader)
        release = yaml.load(self.text('ci.yml'), Loader=yaml.BaseLoader)
        inputs = lambda key: re.findall(r"'([^']+)'", re.search(r'hashFiles\((.+)\)', key)[1])
        steps = workflow['jobs']['package']['steps']
        cache, = [s for s in steps if s.get('id') == 'package']
        released, = [s for s in release['jobs']['craft-package']['steps'] if s.get('id') == 'packages']
        self.assertEqual(cache['uses'], released['uses'])
        key = cache['with']['key']
        # What the release packages are made of, and the build command in this workflow itself.
        # The candidate workflow conservatively includes the component guide.
        release_inputs = inputs(released['with']['key'])
        self.assertIn('tools/craft-components/**', release_inputs)
        exclusion = '!tools/craft-components/README.md'
        self.assertIn(exclusion, release_inputs)
        self.assertLess(release_inputs.index('tools/craft-components/**'), release_inputs.index(exclusion))
        release_inputs.remove(exclusion)
        self.assertCountEqual(inputs(key), ['.github/workflows/craft-candidate.yml', *release_inputs])
        for part in ('${{ matrix.app }}', '${{ runner.os }}', '${{ runner.arch }}', '${{ steps.tools.outputs.zstd }}'):
            self.assertIn(part, key)
        self.assertNotIn('restore-keys', cache['with'])
        rust, = [s for s in steps if 'rustup toolchain install' in s.get('run', '')]
        build, = [s for s in steps if '--candidate-app' in s.get('run', '')]
        version = re.search(r'toolchain install (\S+)', rust['run'])[1]
        self.assertIn(f'-rust-{version}-', key)
        self.assertIn(f'--toolchain {version} ', build['run'])
        for step in (rust, build):
            self.assertEqual(step['if'], "steps.package.outputs.cache-hit != 'true'")
        # A change of any input is checked in the pull request and saved again on main.
        paths = workflow['on']['push']['paths']
        checked = workflow['on']['pull_request']['paths']
        self.assertEqual(workflow['on']['push']['branches'], ['main'])
        for path in inputs(key):
            self.assertIn(path, paths)
            self.assertIn(path, checked)
        # Every later check runs in a pull request whether the package was cached or not.
        self.assertNotIn('if', workflow['jobs']['catalog'])
        self.assertEqual(workflow['jobs']['qualify']['if'], "github.event_name != 'push'")

    def test_candidate_browser_gate_reopens_only_the_verified_sheet_after_cli_install(self):
        gate = (ROOT / 'scripts/ci/craft-package-gate.sh').read_text()
        # A plain operator pin leaves new workbook pairs preview-only. Staging
        # the whole catalog would preinstall Word before the upgrade scenario.
        check = gate.index('--verify-packages "$packages"')
        install = gate.index('admin instance applications install')
        reopen = gate.index('start_server CREWSHIP_CRAFT_CATALOG_DIR="$packages"')
        browser = gate.index('pnpm exec playwright test')
        self.assertIn('cmp -s "$packages/catalog.txt" "$root/tools/craft-components/catalog.txt"', gate[:check])
        self.assertIn('shasum -a 256 "$packages/qualification.json"', gate[:check])
        self.assertIn('if [ -n "$catalog_sha" ]; then', gate[install:reopen])
        self.assertIn('CREWSHIP_CRAFT_CATALOG_SHA256="$catalog_sha"', gate[reopen:browser])
        self.assertRegex(gate[reopen:browser], r'CREWSHIP_CRAFT_CATALOG_APPS=gridcraft\s')
        self.assertIn('"${word_profile[@]}" "$@" "$binary" start', gate[check:install])

    def test_candidate_runs_real_engine_suites(self):
        import shlex
        import yaml
        steps = yaml.safe_load(self.text('craft-candidate.yml'))['jobs']['qualify']['steps']
        step, = [s for s in steps if 'real_craft_engines' in s.get('run', '')]
        self.assertNotIn('continue-on-error', step)
        script = step['run']
        apps = {
            'gridcraft': 'GRIDCRAFT_ENGINE_WASM',
            'wordcraft': 'WORDCRAFT_AGENT_TEST_WASM',
            'cadcraft': 'CRAFT_CADCRAFT_ENGINE',
            'figcraft': 'FIGCRAFT_ENGINE_WASM',
            'pdfcraft': 'PDFCRAFT_WASM',
        }
        self.assertCountEqual(re.search(r'for app in (.+); do', script)[1].split(), apps.keys())
        for app, variable in apps.items():
            self.assertIn(f'export {variable}="$RUNNER_TEMP/{app}.wasm"', script)
        commands = [shlex.split(line) for line in script.splitlines() if line.startswith('go test ')]
        for package, tag, names in [
            ('./internal/api', 'real_gridcraft_engine', ['TestHostedGridcraft' + suffix for suffix in (
                'NativeMCP', 'MCPWriteTransaction', 'MCPReplaceTransaction', 'MCPClearTransaction',
                'WritesNumericInputsToExistingRow', 'StructuralRoundTrip', 'ChartOnNewSheet', 'WorkerBudgetReal',
                'AgentSaveAfterRecalculation')]),
            ('./internal/craftsession', 'real_craft_engines', ['TestRecalculateRealEngine']),
            ('./internal/server', 'real_craft_engines', ['TestCraftWASIDiscovery']),
            ('./internal/craftagent/pdfcraft', 'real_craft_engines', ['TestRealEngine']),
        ]:
            cmd, = [c for c in commands if package in c]
            self.assertEqual(cmd[cmd.index('-tags') + 1], tag)
            for name in names:
                self.assertRegex(name, cmd[cmd.index('-run') + 1])
                # go test passes when -run selects nothing, so the test has to exist under this tag.
                source, = [p.read_text() for p in (ROOT / package).glob('*_test.go')
                           if f'func {name}(' in p.read_text()]
                self.assertRegex(source, r'^//go:build .*\b' + tag)
        # Include every adapter scenario, including TestEveryWriteToolKeepsTheRestOfARichDocument.
        for package in ('cadcraft', 'figcraft', 'wordcraft', 'wordcraft/wordcrafttest'):
            cmd, = [c for c in commands if './internal/craftagent/' + package in c]
            self.assertEqual(cmd[cmd.index('-tags') + 1], 'real_craft_engines')
            self.assertFalse(any(arg.startswith(('-run', '-skip')) for arg in cmd))

    def test_demo_walk_shards_share_setup_and_report_separately(self):
        import yaml
        ci = self.text('ci.yml')
        jobs = yaml.safe_load(ci)['jobs']
        uploaders = {
            name for name, job in jobs.items() for step in job.get('steps', [])
            if 'seen.png' in str(step.get('with', {}).get('path', ''))
        }
        self.assertEqual(uploaders, {'craft-demo'})
        self.assertEqual(jobs['craft-demo']['outputs'], {
            'first': '${{ steps.coverage.outputs.first }}',
            'second': '${{ steps.coverage.outputs.second }}',
        })

    def test_craft_cache_reuses_only_the_build_before_ci_result(self):
        import yaml
        jobs = yaml.safe_load(self.text('ci.yml'))['jobs']
        self.assertEqual(jobs['changes']['outputs']['craft'], '${{ steps.plan.outputs.craft }}')
        self.assertNotIn('verdict', str(jobs['changes']))
        for name in ('craft-package', 'craft-compile', 'craft-join', 'craft-packages-build', 'craft-server', 'craft-packages', 'craft-concurrency', 'craft-demo'):
            self.assertEqual(jobs[name]['if'], "needs.changes.outputs.code == 'true'")
            self.assertIn(name, jobs['result']['needs'])
            self.assertNotIn('verdict', str(jobs[name]))
        for source in ('scripts/ci/plan.py', 'scripts/build-craft-components.py', 'scripts/build-mooring-runtime.py'):
            self.assertNotRegex((ROOT / source).read_text(), r'\bverdict\.py\b|\b(?:from|import) [^\n]*\bverdict\b')

        # One application per job; the build check still waits for all of them and fails closed with them.
        package = jobs['craft-package']
        self.assertEqual(package['if'], "needs.changes.outputs.code == 'true'")
        self.assertIn('craft-package', jobs['craft-packages-build']['needs'])
        self.assertIn('craft-packages-build', jobs['craft-packages']['needs'])
        self.assertEqual(jobs['craft-packages-build']['name'], 'Craft packages build')
        self.assertEqual(jobs['craft-packages']['name'], 'Craft packages browser gate (editors)')
        self.assertNotIn('continue-on-error', package)
        self.assertIs(package['strategy']['fail-fast'], False)
        recipe = json.loads((ROOT / 'tools/craft-components/components.json').read_text())
        split = ['pdfcraft', 'wordcraft']
        targets = ['wasm32-wasip1', 'wasm32-unknown-unknown']
        compile_job, join = jobs['craft-compile'], jobs['craft-join']
        self.assertEqual(compile_job['strategy']['matrix'], {'app': split, 'target': targets})
        self.assertEqual(join['strategy']['matrix'], {'app': split})
        self.assertIn('craft-compile', join['needs'])
        self.assertIn('craft-join', jobs['craft-packages-build']['needs'])
        self.assertEqual(sorted(package['strategy']['matrix']['app'] + split),
                         sorted(c['application'] for c in recipe['components']))
        for job in (compile_job, join):
            self.assertNotIn('continue-on-error', job)
            self.assertIs(job['strategy']['fail-fast'], False)
        compile_upload = compile_job['steps'][-1]
        self.assertEqual(compile_upload['with']['if-no-files-found'], 'error')
        self.assertEqual(compile_upload['with']['name'], 'craft-wasm-${{ matrix.app }}-${{ github.sha }}-${{ matrix.target }}')
        downloads = [step for step in join['steps'] if step.get('uses', '').startswith('actions/download-artifact@')]
        self.assertEqual([step['with']['name'] for step in downloads],
                         [compile_upload['with']['name'].replace('${{ matrix.target }}', target) for target in targets])
        self.assertEqual([step['with']['path'] for step in downloads], ['build/craft-wasm/' + t for t in targets])
        parts, build, browser = (jobs[name]['steps'] for name in ('craft-package', 'craft-packages-build', 'craft-packages'))
        concurrency = jobs['craft-concurrency']['steps']
        self.assertNotIn('TestReleaseCraftPackagesWordAgentProfiles', str(browser))
        for name, shard in [('craft-packages', 'editors'), ('craft-concurrency', 'concurrency')]:
            job = jobs[name]
            self.assertEqual(job['needs'], jobs['craft-packages']['needs'])
            self.assertEqual(job['outputs']['shard'], '${{ steps.browser.outputs.shard }}')
            step, = [s for s in job['steps'] if s.get('id') == 'browser']
            self.assertEqual(step['env']['CRAFT_GATE_ONLY'], 'packages')
            self.assertEqual(step['env']['CRAFT_PACKAGE_SHARD'], shard)
            self.assertNotIn('strategy', job)
            upload = job['steps'][-1]
            self.assertTrue(upload['uses'].startswith('actions/upload-artifact@'))
            self.assertEqual(upload['with']['retention-days'], 1)
            self.assertEqual(upload['with']['name'], 'editor-actions-${{ github.job }}-${{ github.run_attempt }}')
            failure = "failure() && steps.browser.outcome == 'failure'"
            if shard == 'editors':
                self.assertEqual(step['run'], 'python3 scripts/ci/craft_parallel.py editors')
                self.assertEqual(upload['if'], failure + " && (steps.timeline1.outcome == 'success' || steps.timeline2.outcome == 'success')")
                self.assertEqual(upload['with']['path'].splitlines(), [
                    f'editor-evidence-{i}/*/playwright-actions.zip' for i in (1, 2)])
                for i in (1, 2):
                    prepare, = [s for s in job['steps'] if s.get('id') == f'timeline{i}']
                    self.assertEqual(prepare['if'], f"failure() && steps.browser.outputs.failed{i} == 'true'")
                    self.assertEqual(prepare['run'], f'python3 scripts/ci/demo_evidence.py --actions-only craft-gate-results-{i}/playwright editor-evidence-{i}')
            else:
                prepare = job['steps'][-2]
                self.assertEqual(prepare['id'], 'timeline')
                self.assertEqual(prepare['if'], failure)
                self.assertEqual(prepare['run'], 'python3 scripts/ci/demo_evidence.py --actions-only craft-gate-results/playwright editor-evidence')
                self.assertEqual(upload['if'], failure + " && steps.timeline.outcome == 'success'")
                self.assertEqual(upload['with']['path'], 'editor-evidence/*/playwright-actions.zip')
        demo = jobs['craft-demo']
        self.assertEqual(demo['needs'], jobs['craft-packages']['needs'])
        self.assertNotIn('continue-on-error', demo)
        self.assertGreaterEqual(demo['timeout-minutes'], sum(s['timeout-minutes'] for s in demo['steps']) + 3)
        coverage = demo['steps'][-1]
        self.assertEqual(coverage['id'], 'coverage')
        self.assertNotIn('if', coverage)
        self.assertIn('python3 scripts/ci/craft_browser_coverage.py demo craft-gate-results-1/demo-walk craft-gate-results-2/demo-walk', coverage['run'])
        for proof in ('first=1/2', 'second=2/2'):
            self.assertLess(coverage['run'].index('craft_browser_coverage.py'), coverage['run'].index(proof))
        gate = (ROOT / 'scripts/ci/craft-package-gate.sh').read_text()
        self.assertIn('lsof -nP -a -p "$server_pid" -iTCP:"$port" -sTCP:LISTEN', gate)
        self.assertLess(gate.index('craft_browser_coverage.py packages'), gate.index('echo "shard=$CRAFT_PACKAGE_SHARD"'))
        self.assertNotIn('strategy', demo)
        walks = demo['steps'][-6]
        self.assertEqual(walks['id'], 'walks')
        self.assertEqual(walks['env']['CRAFT_GATE_ONLY'], 'demo')
        self.assertEqual(walks['run'], 'python3 scripts/ci/craft_parallel.py demo')
        self.assertNotIn('if', walks)
        self.assertNotIn('continue-on-error', walks)
        for index, group in enumerate((demo['steps'][-5:-3], demo['steps'][-3:-1]), 1):
            prepare, upload = group
            for evidence in (prepare, upload):
                self.assertEqual(evidence['if'], f"failure() && steps.walks.outputs.failed{index} == 'true'")
            self.assertEqual(prepare['run'], f'python3 scripts/ci/demo_evidence.py craft-gate-results-{index}/demo-walk/playwright demo-evidence-{index}')
            self.assertTrue(upload['uses'].startswith('actions/upload-artifact@'))
            self.assertEqual(upload['with']['path'].splitlines(), [f'demo-evidence-{index}/*/playwright-actions.zip', f'demo-evidence-{index}/*/seen.png'])
            self.assertIn(f'demo-evidence-{index}-', upload['with']['name'])
        server = jobs['craft-server']
        self.assertNotIn('strategy', server)
        self.assertNotIn('continue-on-error', server)
        self.assertEqual(server['needs'], ['merge-conflict-markers', 'changes', 'craft-packages-build'])
        self.assertNotIn('craft-server', demo['needs'])
        self.assertNotIn('go test', str(build))
        self.assertNotIn('TestReleaseCraftPackagesWordAgentProfiles', str(concurrency))
        for job in (server, demo, jobs['craft-packages'], jobs['craft-concurrency']):
            packages, = [s for s in job['steps'] if s.get('name') == 'Download the built packages']
            self.assertEqual(packages['with'], {'name': 'craft-packages-${{ github.sha }}', 'path': 'build/craft-components/dist'})
        # The packages travel under the commit's name and are assembled only under it.
        handed, = [s for s in parts if s.get('uses', '').startswith('actions/upload-artifact@')]
        self.assertEqual(handed['with']['name'], 'craft-package-${{ matrix.app }}-${{ github.sha }}')
        self.assertEqual(handed['with']['if-no-files-found'], 'error')
        self.assertNotIn('if', handed)
        self.assertIs(handed['with']['overwrite'], True)
        # The script's tests run before a build that can fail, not in a job that failure skips.
        order = [next(i for i, s in enumerate(parts) if text in s.get('run', ''))
                 for text in ('unittest scripts/test_build_craft_components.py', '--application')]
        self.assertEqual(order, sorted(order))
        collected, = [s for s in build if s.get('uses', '').startswith('actions/download-artifact@')]
        self.assertEqual(collected['with'], {'pattern': 'craft-package-*', 'path': 'build/craft-parts'})
        shared, = [s for s in build if s.get('uses', '').startswith('actions/upload-artifact@')]
        self.assertIs(shared['with'].get('overwrite'), True)
        taken = [s for s in browser if s.get('uses', '').startswith('actions/download-artifact@')]
        self.assertIn(shared['with']['name'], [s['with']['name'] for s in taken])
        cache, = [s for s in parts if s.get('id') == 'packages']
        self.assertIn('${{ matrix.app }}', cache['with']['key'])
        self.assertTrue(cache['uses'].startswith('actions/cache@'))
        self.assertNotIn('restore-keys', cache['with'])
        rebuild = "steps.packages.outputs.cache-hit != 'true' || needs.changes.outputs.craft == 'true'"
        for step in [*downloads, compile_upload]:
            self.assertEqual(step['if'], rebuild)
            self.assertNotIn('continue-on-error', step)
        for job in (compile_job, join):
            lookup, = [step for step in job['steps'] if step.get('id') == 'packages']
            self.assertEqual(lookup['with'], {**cache['with'], **({'lookup-only': True} if job is compile_job else {})})
        self.assertEqual(join['steps'][-1], handed)
        for steps, command, condition in [
            (compile_job['steps'], '--compile-target "$TARGET"', rebuild),
            (join['steps'], '--join-targets', rebuild),
            (parts, 'rustup toolchain install', rebuild),
            (parts, 'python3 scripts/build-craft-components.py --application', rebuild),
            (parts, 'python3 -m unittest scripts/test_build_craft_components.py', None),
            (build, '--assemble build/craft-parts --source-sha "$GITHUB_SHA"', None),
            (build, '--verify-packages build/craft-components/dist', None),
            (build, 'cmp build/craft-components/dist/catalog.txt', None),
            (build, 'bash scripts/check-craft-packages.sh', None),
            (server['steps'], '-run ReleaseCraftPackages', None),
            (concurrency, 'bash scripts/ci/craft-package-gate.sh', None),
            (server['steps'], 'TestReleaseCraftPackagesWordAgentProfiles', "env.CRAFT_GATE_RETAINED_WORD_DIR != ''"),
            (browser, 'python3 scripts/ci/craft_parallel.py editors', None),
        ]:
            with self.subTest(command=command):
                step, = [s for s in steps if command in s.get('run', '')]
                self.assertEqual(step.get('if'), condition)
                self.assertNotIn('continue-on-error', step)

    def test_expensive_lanes_run_in_merge_queue_not_on_every_pull_request(self):
        # #4752: the expensive matrix runs on merge_group/push (and on PRs that
        # opt in); every other lane keeps running on every pull request.
        from verdict import FULL
        ci = self.text('ci.yml')
        jobs = set(re.findall(r'^  ([a-z][\w-]*):$', ci.split('jobs:\n', 1)[1], re.M)) - {'result'}
        self.assertLessEqual(FULL, jobs)
        self.assertIn('full: ${{ steps.plan.outputs.full }}', self.job(ci, 'changes'))
        gate = "needs.changes.outputs.full == 'true'"
        for name in sorted(jobs):
            condition = re.search(r'^    if: (.*)$', self.job(ci, name), re.M)
            condition = condition.group(1) if condition else ''
            with self.subTest(job=name):
                if name in FULL:
                    self.assertIn(gate, condition)
                    self.assertNotIn('||', condition)
                else:
                    self.assertNotIn('outputs.full', condition)
        # Branch protection requires only the aggregate; it must keep its name,
        # always run, and judge the plan with the triggering event.
        result = self.job(ci, 'result')
        self.assertIn('name: CI Result', result)
        self.assertIn('if: always()', result)
        self.assertIn('python3 scripts/ci/verdict.py', result)
        verdict = (ROOT / 'scripts/ci/verdict.py').read_text()
        self.assertIn("GITHUB_EVENT_NAME", verdict)
        triggers = ci.split('jobs:\n', 1)[0]
        self.assertIn('merge_group:', triggers)
        self.assertRegex(triggers, r'push:\n    branches: \[main\]')


if __name__ == '__main__':
    unittest.main()
