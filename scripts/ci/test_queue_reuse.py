"""Exercise both planning and final validation against the Actions API contract."""
from pathlib import Path
import os
import tempfile
import unittest
from unittest.mock import patch

import yaml

import plan as v
import verdict


class QueueReuse(unittest.TestCase):
    repo = 'example/project'
    sha = 'a' * 40

    def setUp(self):
        env = patch.dict(os.environ, GITHUB_EVENT_NAME='push', GITHUB_REF='refs/heads/main',
                         GITHUB_REPOSITORY=self.repo, GITHUB_SHA=self.sha)
        env.start()
        self.addCleanup(env.stop)
        self.runs = {}
        self.jobs = {}
        for number, (workflow, result) in enumerate(v.WORKFLOWS.items(), 1):
            self.runs[workflow] = [dict(id=number, run_attempt=1, repository=dict(full_name=self.repo),
                                        head_repository=dict(full_name=self.repo), head_sha=self.sha,
                                        head_branch='gh-readonly-queue/main/pr-1-' + 'b' * 40,
                                        event='merge_group', path='.github/workflows/' + workflow,
                                        status='completed', conclusion='success')]
            names = [result]
            if workflow == 'ci.yml':
                names.extend(name for block in v.BLOCKS.values() for lane in block.values() for name in lane)
            self.jobs[number] = [dict(run_id=number, run_attempt=1, head_sha=self.sha, name=name,
                                      status='completed', conclusion='success') for name in names]
        self.guard = dict(context='CI Inventory Guard', creator=dict(id=41898282, login='github-actions[bot]'),
                          state='success', description='unchanged controls',
                          target_url=f'https://github.com/{self.repo}/actions/runs/4')

    def get(self, path):
        if '/workflows/' in path:
            items = self.runs[path.split('/workflows/')[1].split('/')[0]]
            return dict(total_count=len(items), workflow_runs=items)
        if '/attempts/' in path:
            items = self.jobs[int(path.split('/runs/')[1].split('/')[0])]
            return dict(total_count=len(items), jobs=items)
        self.assertEqual(path, f'repos/{self.repo}/commits/{self.sha}/statuses?per_page=100')
        return [self.guard]

    def evidence(self):
        return v.queue_evidence(self.repo, self.sha, self.get)

    def test_ui_only_and_docs_only(self):
        self.assertEqual(set(self.evidence()), {'ui', 'go'})
        self.jobs[1] = self.jobs[1][:-5]
        self.assertEqual(set(self.evidence()), {'ui'})
        self.jobs[1] = self.jobs[1][:1]
        self.assertEqual(self.evidence(), {})

    def test_missing_or_skipped_shard_runs_entire_block(self):
        for block, lanes in v.BLOCKS.items():
            for names in lanes.values():
                for name in names:
                    with self.subTest(job=name):
                        row = next(j for j in self.jobs[1] if j['name'] == name)
                        with patch.dict(row, conclusion='skipped'):
                            self.assertEqual(set(self.evidence()), set(v.BLOCKS) - {block})
                        self.jobs[1].remove(row)
                        self.assertEqual(set(self.evidence()), set(v.BLOCKS) - {block})
                        self.jobs[1].append(row)

    def test_latest_attempt_and_identity(self):
        for workflow, runs in self.runs.items():
            for change in (dict(conclusion='failure'), dict(status='in_progress'),
                           dict(head_repository=dict(full_name='another/repo')), dict(head_sha='c' * 40),
                           dict(repository=dict(full_name='another/repo')), dict(path='untrusted'),
                           dict(event='pull_request'), dict(head_branch='gh-readonly-queue/other/pr-1')):
                with self.subTest(workflow=workflow, change=change):
                    with patch.dict(self.runs, {workflow: runs + [dict(runs[0], run_attempt=2, **change)]}):
                        with self.assertRaises(ValueError):
                            self.evidence()
            with patch.dict(self.jobs[runs[0]['id']][0], conclusion='skipped'):
                with self.assertRaises(ValueError):
                    self.evidence()

    def test_wrong_job_or_guard(self):
        for obj, change in [(self.jobs[1][1], dict(run_attempt=2)), (self.jobs[1][1], dict(run_id=2)),
                            (self.jobs[1][1], dict(head_sha='b' * 40)), (self.guard, dict(state='pending')),
                            (self.guard, dict(target_url=self.guard['target_url'] + '0')),
                            (self.guard, dict(creator=dict(id=123, login='github-actions[bot]')))]:
            with patch.dict(obj, change), self.assertRaises(ValueError):
                self.evidence()

    def test_api_error_plans_no_skips(self):
        with tempfile.TemporaryDirectory() as d:
            output = Path(d) / 'outputs'
            output.touch()
            with patch.dict(os.environ, GITHUB_OUTPUT=str(output)), patch.object(v, 'api', side_effect=TimeoutError):
                v.plan_reuse()
            self.assertEqual(output.read_text(), '')

    def test_final_verdict_rechecks_proof_and_only_permits_planned_skips(self):
        plan = dict(code='true', go='true', full='true', release='false', craft='true',
                    reuse_ui=self.evidence()['ui'], **{key: 'false' for key in verdict.PARITY.values()})
        needs = {job: dict(result='success') for job in verdict.ALWAYS | verdict.CODE | verdict.CRAFT | verdict.GO}
        needs['changes']['outputs'] = plan
        needs['craft-packages']['outputs'] = dict(shard='editors')
        needs['craft-concurrency']['outputs'] = dict(shard='concurrency')
        needs['craft-demo']['outputs'] = dict(first='1/2', second='2/2')
        for job in [*verdict.PARITY, 'release-rehearsal', *v.BLOCKS['ui']]:
            needs[job] = dict(result='skipped')
        with patch.object(v, 'api', self.get):
            self.assertEqual(verdict.failures(needs, 'push'), [])
            for job in ('go-race', 'go-platforms', 'go-test', 'frontend', 'go-shuffle'):
                with patch.dict(needs[job], result='skipped'):
                    self.assertTrue(verdict.failures(needs, 'push'))
            with patch.dict(os.environ, GITHUB_EVENT_NAME='merge_group'), self.assertRaises(ValueError):
                verdict.failures(needs, 'merge_group')
            with patch.dict(plan, reuse_ui='other run'), self.assertRaises(ValueError):
                verdict.failures(needs, 'push')
            with patch.dict(self.runs['ci.yml'][0], conclusion='failure'), self.assertRaises(ValueError):
                verdict.failures(needs, 'push')

    def test_allowlist_matches_live_matrix_and_no_other_job(self):
        jobs = yaml.safe_load((Path(__file__).parents[2] / '.github/workflows/ci.yml').read_text())['jobs']
        for block, lanes in v.BLOCKS.items():
            condition = f"needs.changes.outputs.reuse_{block} == ''"
            self.assertEqual({key for key, job in jobs.items() if condition in job.get('if', '')}, set(lanes))
            for job, names in lanes.items():
                spec = jobs[job]
                shards = spec.get('strategy', {}).get('matrix', {}).get('shard', [None])
                self.assertEqual([spec['name'].replace('${{ matrix.shard }}', str(i)) for i in shards], names)

    def test_queue_executes_required_steps_in_every_reused_lane(self):
        jobs = yaml.safe_load((Path(__file__).parents[2] / '.github/workflows/ci.yml').read_text())['jobs']
        required = {
            'frontend-test-types': ['Type-check tests once', 'E2E private artifact security tests',
                                    'Typecheck helper regressions', 'Static App preview engine selection tests',
                                    'PRD acceptance runner tests'],
            'frontend-test-shards': ['Run isolated partition with complete coverage inventory'],
            'frontend-test': ['Require every partition and type check',
                              'Require complete test union and global coverage thresholds'],
            'playwright-pr': ['Require restored chat after restart and successful teardown',
                              'Verify the fixture login stays on its authorized origin',
                              'Run named Playwright PR subset', 'Verify local chat table workers',
                              'Verify control contrast and reduced motion', 'Verify bounded credential reveal UI',
                              'Verify account group UI and role gating', 'Verify restricted member shell UI'],
            'mooring-actual': ['Qualify actual runner evidence and discovery guards',
                               'Execute every actual test with no skipped or missing cases'],
            'go-race': ['Go test (race)'],
            'managed-environments': ['Require executed Docker and protected capture fixtures'],
            'cli-subprocess-race': ['Require instrumented CLI and named acceptance scenarios'],
        }
        self.assertEqual(set(required), {key for block in v.BLOCKS.values() for key in block})
        for key, names in required.items():
            with self.subTest(job=key):
                job = jobs[key]
                self.assertNotIn('continue-on-error', job)
                self.assertNotIn('github.event', job['if'])
                for name in names:
                    matches = [step for step in job['steps'] if step.get('name') == name]
                    self.assertEqual(len(matches), 1, name)
                    self.assertNotIn('if', matches[0], name)
                    self.assertNotIn('continue-on-error', matches[0], name)
