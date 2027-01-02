"""Execute the actual wrapper/reporter with synthetic Go; never run Go tests here."""
import importlib.util
import json
import os
from pathlib import Path
import re
import shutil
import sys
import tempfile
import unittest
from unittest.mock import patch

import yaml

ROOT = Path(__file__).resolve().parents[2]
SPEC = importlib.util.spec_from_file_location('profile_diagnostic', ROOT / 'scripts/ci/api-race-profile.py')
diagnostic = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(diagnostic)
runner = diagnostic.runner

FAKE_GO = r'''
import json,os,re,sys
from pathlib import Path
args=sys.argv[1:]
with open(os.environ['FAKE_GO_ARGS'],'a') as out:out.write(json.dumps(args)+'\n')
if args[:2]==['test','-c']:
    assert args[2:5]==['-race',os.environ['RACE_GCFLAGS'],'-o'] and args[6:]==['./internal/api']
    Path(args[5]).write_bytes(b'instrumented')
    sys.exit(int(os.environ.get('FAKE_BUILD_EXIT','0')))
if args==['env','GOROOT']:print(Path(sys.argv[0]).parent.parent);sys.exit(0)
if args[:2]==['tool','test2json']:
    assert args[2:5]==['-t','-p','github.com/crewship-ai/crewship/internal/api']
    assert args[6:10]==['-test.v=test2json','-test.paniconexit0','-test.count=1','-test.timeout=4600s']
    assert Path.cwd()==Path(os.environ['PWD']).resolve()==Path(sys.argv[0]).resolve().parent.parent/'internal/api'
    assert os.environ['GOMAXPROCS']=='3' and Path(os.environ['CREWSHIP_TESTUTIL_IMPORT_BUNDLE']).is_absolute()
    args=['test','-run',args[10].split('=',1)[1]]
if '-list' in args:
    if os.environ.get('FAKE_LIST_FAIL'):sys.exit(19)
    print('\n'.join('Test'+c for c in 'ABCDEFGH'));sys.exit(0)
if args[:2]==['tool','pprof']:
    print('synthetic stack summary');sys.exit(0)
if args==['version']:print('go version go1.27.3 linux/amd64');sys.exit(0)
if args==['env','GOOS','GOARCH']:print('linux\namd64');sys.exit(0)
if args[0]!='test':sys.exit(23)
pattern=args[args.index('-run')+1]
package='github.com/crewship-ai/crewship/internal/api'
names=[n for n in ['Test'+c for c in 'ABCDEFGH'] if re.fullmatch(pattern,n)]
for name in names if not os.getenv('FAKE_MISSING') else []:
    print(json.dumps({'Action':'run','Package':package,'Test':name}))
    print(json.dumps({'Action':'pass','Package':package,'Test':name,'Elapsed':1}))
for arg in args:
    if any(arg.startswith(prefix) for prefix in ['-cpuprofile=','-memprofile=','-o=']):
        Path(arg.split('=',1)[1]).write_bytes(b'synthetic artifact, not a real profile')
code=int(os.environ.get('FAKE_NATIVE_EXIT','0'))
print(json.dumps({'Action':'fail' if code else 'pass','Package':package,'Elapsed':2}))
sys.exit(code)
'''


class ProfileForwarding(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        scripts = self.root / 'scripts/ci'
        scripts.mkdir(parents=True)
        for name in ['go-test.sh', 'go-events.py']:
            shutil.copy(ROOT / 'scripts/ci' / name, scripts / name)
        (scripts / 'api-race-cost-boundaries.json').write_text(json.dumps({
            'upper_starts': ['TestB', 'TestC', 'TestD', 'TestE', 'TestF', 'TestG', 'TestH'],
        }))
        binary = self.root / 'bin'
        binary.mkdir()
        go = binary / 'go'
        go.write_text('#!' + sys.executable + '\n' + FAKE_GO)
        go.chmod(0o700)
        self.log = self.root / 'forwarded.jsonl'
        self.results = self.root / 'results'
        self.profile_dir = self.root / 'profiles'
        self.profile_dir.mkdir()
        self.env = patch.dict(os.environ, {'PATH': str(binary) + os.pathsep + os.environ['PATH'],
                                         'CI_RESULTS_DIR': str(self.results),
                                         'FAKE_GO_ARGS': str(self.log), 'RACE_GCFLAGS': runner.RACE_GCFLAGS})
        self.env.start()
        self.addCleanup(self.env.stop)
        root = patch.object(runner, 'ROOT', self.root)
        root.start()
        self.addCleanup(root.stop)
        self.bundle = patch.object(runner, 'validate_bootstrap', return_value=(3, 'a' * 64))
        self.bundle.start()
        self.addCleanup(self.bundle.stop)

    def executed(self):
        return [json.loads(line) for line in self.log.read_text().splitlines() if '-run' in json.loads(line)]

    def shared_binary(self):
        (self.root / 'internal/api').mkdir(parents=True)
        binary = self.root / 'api.test'
        binary.write_text('#!/bin/sh\ntest "$PWD" = "$GOROOT/internal/api" || exit 1\n'
                          'test "$3" = "-test.list=." || exit 1\nprintf "Test%s\\n" A B C D E F G H\n')
        binary.chmod(0o600)
        git = self.root / 'bin/git'
        git.write_text('#!/bin/sh\necho revision\n')
        git.chmod(0o700)
        os.environ.update(GITHUB_SHA='revision', GITHUB_RUN_ID='42', GOMAXPROCS='3')
        os.environ['API_BINARY_DIGEST'] = runner.binary_digest(binary)
        return binary

    def test_build_publishes_digest_only_after_both_steps_succeed(self):
        binary = self.shared_binary()
        output = self.root / 'outputs'
        os.environ.update(GITHUB_OUTPUT=str(output), GITHUB_RUN_ATTEMPT='2')
        for build, bootstrap in [(1, 0), (0, 1), (0, 0)]:
            with patch.dict(os.environ, FAKE_BUILD_EXIT=str(build)), patch.object(
                    runner, 'bootstrap', return_value=bootstrap):
                status = runner.build_and_bootstrap('bundle', 4600, binary)
                self.assertEqual(status, build or bootstrap)
                self.assertEqual(output.exists(), status == 0)
        self.assertEqual(output.read_text().splitlines(), [
            'binary_digest=' + runner.binary_digest(binary), 'binary_name=api-race-binary-42-2'])

    def test_outer_deadline_kills_the_whole_pipeline(self):
        with patch.object(runner.subprocess, 'Popen') as launch, patch.object(os, 'killpg') as kill:
            process = launch.return_value.__enter__.return_value
            process.communicate.side_effect = runner.subprocess.TimeoutExpired('pipeline', 4660)
            with self.assertRaisesRegex(ValueError, 'outer timeout'):
                runner.execute_binary('api.test', os.environ, 4600, 'TestC')
            self.assertTrue(launch.call_args.kwargs['start_new_session'])
            process.communicate.assert_called_once_with(timeout=4660)
            kill.assert_called_once_with(process.pid, runner.signal.SIGKILL)

    def test_shared_binary_uses_package_directory_and_reports_exact_coverage(self):
        binary = self.shared_binary()
        for index, name in [(2, 'TestC'), (7, 'TestH')]:
            self.assertEqual(runner.run(index, 8, 4600, 'bundle', binary), 0)
            self.assertEqual(json.loads((self.results / 'api-race-shard.json').read_text())['selected'], [name])
        self.assertTrue((self.results / 'timings.json').is_file())
        self.assertFalse(self.executed())
        with patch.dict(os.environ, FAKE_MISSING='1'), self.assertRaisesRegex(ValueError, 'inventory'):
            runner.run(2, 8, 4600, 'bundle', binary)
        with patch.dict(os.environ, FAKE_NATIVE_EXIT='17'):
            self.assertEqual(runner.run(2, 8, 4600, 'bundle', binary), 17)
        self.assertFalse((self.results / 'api-race-shard.json').exists())

    def test_shared_binary_fails_closed_before_execution(self):
        binary = self.shared_binary()
        for key in ['GITHUB_SHA', 'GITHUB_RUN_ID', 'API_BINARY_DIGEST', 'GOFLAGS']:
            with patch.dict(os.environ, {key: 'different'}), self.assertRaises(ValueError):
                runner.run(2, 8, 4600, 'bundle', binary)
        binary.write_bytes(b'changed')
        with self.assertRaisesRegex(ValueError, 'digest'):
            runner.run(2, 8, 4600, 'bundle', binary)
        binary.unlink()
        with self.assertRaises(FileNotFoundError):
            runner.run(2, 8, 4600, 'bundle', binary)
        self.assertFalse(self.log.exists())

    def test_default_real_wrapper_forwards_unchanged_race_and_exact_selection(self):
        self.assertEqual(runner.run(2, 8, 4600, 'bundle'), 0)
        args, = self.executed()
        self.assertEqual(args[:7], ['test', '-json', runner.RACE_GCFLAGS, runner.PACKAGE, '-race', '-count=1', '-timeout'])
        self.assertEqual(args[7:9], ['4600s', '-run'])
        self.assertEqual([n for n in ['TestA', 'TestB', 'TestC', 'TestD', 'TestE', 'TestF', 'TestG', 'TestH'] if re.fullmatch(args[9], n)], ['TestC'])
        self.assertEqual(len(args), 10)
        receipt = json.loads((self.results / 'api-race-shard.json').read_text())
        self.assertEqual(receipt['selected'], ['TestC'])
        self.assertNotIn('diagnostic_profile', receipt)

    def test_profile_forwards_cpu_and_only_explicit_allocations(self):
        for allocations in [False, True]:
            with self.subTest(allocations=allocations):
                self.log.unlink(missing_ok=True)
                self.assertEqual(runner.run(2, 8, 4600, 'bundle', profile_directory=self.profile_dir, allocations=allocations), 0)
                args, = self.executed()
                self.assertIn('-cpuprofile=' + str(self.profile_dir / 'cpu.pprof'), args)
                self.assertEqual(any(x.startswith('-memprofile=') for x in args), allocations)
                self.assertEqual('-memprofilerate=524288' in args, allocations)
                self.assertEqual([n for n in ['TestB', 'TestC', 'TestD'] if re.fullmatch(args[9], n)], ['TestC'])
                self.assertTrue(json.loads((self.results / 'api-race-shard.json').read_text())['diagnostic_profile'])

    def test_actual_pipefail_preserves_native_failure_and_invalidates_old_success(self):
        (self.results).mkdir()
        (self.results / 'api-race-shard.json').write_text('{"old_success":true}')
        with patch.dict(os.environ, FAKE_NATIVE_EXIT='17'):
            self.assertEqual(runner.run(2, 8, 4600, 'bundle', profile_directory=self.profile_dir), 17)
        self.assertFalse((self.results / 'api-race-shard.json').exists())

    def test_enumeration_failure_never_executes_partition(self):
        import subprocess
        with patch.dict(os.environ, FAKE_LIST_FAIL='1'), self.assertRaises(subprocess.CalledProcessError):
            runner.run(2, 8, 4600, 'bundle', profile_directory=self.profile_dir)
        self.assertEqual(self.executed(), [])
        self.assertFalse((self.results / 'api-race-shard.json').exists())

    def test_profile_requires_measured_api_eight_shards_and_no_symlink(self):
        for count, bundle in [(6, 'bundle'), (8, None)]:
            with self.assertRaises(ValueError):
                runner.run(0, count, 4600, bundle, profile_directory=self.profile_dir)
        link = self.root / 'link'
        link.symlink_to(self.profile_dir)
        with self.assertRaises(ValueError):
            runner.run(0, 8, 4600, 'bundle', profile_directory=link)
        self.assertFalse(self.log.exists())

    def test_diagnostic_executes_wrapper_and_pprof_then_retains_bound_receipt_not_binary(self):
        output = self.root / 'exclusive-output'
        identity = {'GITHUB_SHA': 'a' * 40, 'GITHUB_RUN_ID': '123', 'GITHUB_RUN_ATTEMPT': '1'}
        with patch.object(diagnostic, 'guarded_identity', return_value=identity), \
                patch.object(diagnostic, 'telemetry', side_effect=[{'phase': 'before'}, {'phase': 'after'}]), \
                patch.dict(os.environ, identity):
            self.assertEqual(diagnostic.profile(2, 'bundle', output, allocations=False), 0)
        receipt = json.loads((output / 'profile-receipt.json').read_text())
        self.assertEqual(receipt['status'], 'profile_complete_not_budget_evidence')
        self.assertEqual(receipt['selected_count'], 1)
        self.assertEqual(receipt['inventory_count'], 8)
        self.assertEqual(receipt['parent_outcomes'], {'pass': 1})
        self.assertEqual(receipt['bootstrap_sha256'], 'a' * 64)
        self.assertFalse((output / 'api.test').exists())
        self.assertTrue((output / 'cpu-top.txt').read_text().startswith('synthetic stack summary'))
        self.assertFalse((output / 'alloc.pprof').exists())
        self.assertEqual(receipt['before'], {'phase': 'before'})
        self.assertEqual(receipt['after'], {'phase': 'after'})
        with patch.object(diagnostic, 'guarded_identity', return_value=identity):
            with self.assertRaises(FileExistsError):
                diagnostic.profile(2, 'bundle', output)

    def test_diagnostic_native_failure_stays_failed_and_no_summary_or_binary_upload(self):
        output = self.root / 'failed-output'
        with patch.object(diagnostic, 'guarded_identity', return_value={}), \
                patch.object(diagnostic, 'telemetry', return_value={}), \
                patch.dict(os.environ, FAKE_NATIVE_EXIT='17'):
            self.assertEqual(diagnostic.profile(2, 'bundle', output), 17)
        receipt = json.loads((output / 'profile-receipt.json').read_text())
        self.assertEqual(receipt['status'], 'incomplete')
        self.assertEqual(receipt['native_exit'], 17)
        self.assertFalse((output / 'cpu-top.txt').exists())
        self.assertFalse((output / 'api.test').exists())


class DiagnosticBoundary(unittest.TestCase):
    def test_diagnostic_cannot_replace_ordinary_aggregate(self):
        with self.assertRaisesRegex(ValueError, 'diagnostic'):
            runner.validate_manifests([{'index': 0, 'diagnostic_profile': True}], 1)

    def test_dispatch_guard_refuses_unprotected_pr_and_nonmain(self):
        cases = [('pull_request', 'refs/heads/main', 'true'), ('workflow_dispatch', 'refs/heads/topic', 'true'),
                 ('workflow_dispatch', 'refs/heads/main', 'false')]
        for event, ref, protected in cases:
            with patch.dict(os.environ, GITHUB_EVENT_NAME=event, GITHUB_REF=ref, GITHUB_REF_PROTECTED=protected):
                with self.assertRaisesRegex(ValueError, 'protected main'):
                    diagnostic.guarded_identity()

    def test_workflow_is_dispatch_only_pinned_readonly_and_uploads_no_binary(self):
        workflow = yaml.safe_load((ROOT / '.github/workflows/api-race-profile.yml').read_text())
        trigger = workflow.get('on', workflow.get(True))
        self.assertEqual(set(trigger), {'workflow_dispatch'})
        inputs = trigger['workflow_dispatch']['inputs']
        self.assertEqual(inputs['shard']['options'], [str(i) for i in range(8)])
        self.assertFalse(inputs['allocations']['default'])
        self.assertEqual(workflow['permissions'], {'contents': 'read'})
        ordinary = yaml.safe_load((ROOT / '.github/workflows/ci.yml').read_text())
        self.assertEqual(workflow['env']['GO_VERSION'], ordinary['env']['GO_VERSION'])
        self.assertEqual(set(workflow['jobs']), {'template', 'profile'})
        for job in workflow['jobs'].values():
            self.assertEqual(job['timeout-minutes'], 85)
            self.assertIn('github.ref_protected', job['if'])
            checkout = job['steps'][0]
            self.assertEqual(checkout['with'], {'ref': '${{ github.sha }}', 'persist-credentials': False})
            for step in job['steps']:
                if 'uses' in step and not step['uses'].startswith('./'):
                    self.assertRegex(step['uses'], r'@[a-f0-9]{40}$')
        upload = workflow['jobs']['profile']['steps'][-1]['with']['path']
        self.assertNotIn('api.test', upload)
        self.assertNotIn('go-test.jsonl', upload)
        self.assertNotIn('**', upload)


if __name__ == '__main__':
    unittest.main()
