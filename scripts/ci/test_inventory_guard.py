"""No PR execution: trusted snapshots, API metadata and administrator decisions."""
import base64
from copy import deepcopy
import hashlib
import http.client
import importlib.util
import io
import json
import os
import runpy
import subprocess
import sys
from pathlib import Path
import tempfile
import unittest
from unittest.mock import Mock, patch
import urllib.error

ROOT = Path(__file__).resolve().parents[2]
spec = importlib.util.spec_from_file_location('guard', ROOT / 'scripts/ci/inventory-guard.py')
m = importlib.util.module_from_spec(spec); spec.loader.exec_module(m)


class GuardTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(); self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        manifest = json.loads((ROOT / m.MANIFEST).read_text())
        for path in set(manifest['protected_files']) | set(m.SELF):
            target = self.root / path; target.parent.mkdir(parents=True, exist_ok=True)
            target.write_bytes((ROOT / path).read_bytes())
        self.repo = m.REPOSITORY; self.head = 'a' * 40
        self.event = {'repository': {'full_name': self.repo, 'default_branch': 'main'},
                      'number': 12, 'pull_request': {'head': {'sha': self.head}}}
        self.env = {'GITHUB_REPOSITORY': self.repo, 'GITHUB_EVENT_NAME': 'pull_request_target',
                    'GITHUB_SHA': 'b' * 40, 'GITHUB_REF': 'refs/heads/main',
                    'GITHUB_ACTOR': 'contributor', 'GITHUB_TRIGGERING_ACTOR': 'contributor', 'GITHUB_RUN_ID': '1'}
        self.pr = {'number': 12, 'state': 'open', 'base': {'ref': 'main', 'repo': {'full_name': self.repo}},
                   'head': {'sha': self.head, 'repo': {'full_name': 'fork-owner/crewship'}}}
        self.changes = {}; self.calls = []; self.permission = 'admin'; self.live_reads = 0
        self.advance = False; self.bad_content = None
        self.queue = None; self.queue_reads = 0
        self.main_sha = 'b' * 40; self.main_reads = 0; self.advance_main = False
        self.compare_mutation = None
        self.commit_mutation = None
        self.tree_mutation = None

    def api(self, endpoint, payload=None):
        self.calls.append((endpoint, payload))
        if '/collaborators/' in endpoint:
            actor = endpoint.split('/collaborators/')[1].split('/')[0]
            return {'permission': self.permission, 'user': {'login': actor}}
        if '/git/ref/' in endpoint:
            ref = 'refs/' + endpoint.split('/git/ref/', 1)[1]
            if ref == 'refs/heads/main':
                self.main_reads += 1
                return {'ref': ref, 'object': {'type': 'commit', 'sha': 'c' * 40 if self.advance_main and self.main_reads > 1 else self.main_sha}}
            self.queue_reads += 1
            return {'ref': ref, 'object': {'type': 'commit', 'sha': 'c' * 40 if self.advance and self.queue_reads > 1 else self.head}}
        if '/git/commits/' in endpoint:
            head = endpoint.rsplit('/', 1)[1]
            # Exercise the non-direct comparison fallback in existing cases.
            data = {'sha': head, 'url': 'https://api.github.com/' + endpoint,
                    'parents': [{'sha': 'e' * 40}]}
            return self.commit_mutation(data) if self.commit_mutation else data
        if '/compare/' in endpoint:
            self.assertTrue(endpoint.endswith('?per_page=1&page=2'))
            base, head = endpoint.split('/compare/', 1)[1].split('?')[0].split('...')
            data = {'url': 'https://api.github.com/' + endpoint.split('?')[0],
                    'base_commit': {'sha': base}, 'merge_base_commit': {'sha': base},
                    'status': 'ahead', 'ahead_by': 1, 'behind_by': 0, 'total_commits': 1,
                    'commits': []}
            return self.compare_mutation(data) if self.compare_mutation else data
        if '/pulls/' in endpoint:
            self.live_reads += 1
            value = deepcopy(self.pr)
            if self.advance and self.live_reads > 1: value['head']['sha'] = 'c' * 40
            return value
        if '/git/trees/' in endpoint:
            self.assertTrue(endpoint.endswith('/' + self.head + '?recursive=1'))
            entries = []
            for path in sorted(set(m.PROTECTED) | set(m.SELF)):
                raw = self.changes.get(path, (self.root / path).read_bytes())
                entries.append(dict(path=path, mode='100644', type='blob', size=len(raw),
                                    sha=hashlib.sha1(b'blob ' + str(len(raw)).encode() + b'\0' + raw).hexdigest()))
            tree = dict(truncated=False, tree=entries)
            if self.tree_mutation: self.tree_mutation(tree)
            return tree
        if '/contents/' in endpoint:
            self.assertTrue(endpoint.startswith('repos/' + (self.repo if self.queue else 'fork-owner/crewship') + '/'))
            self.assertTrue(endpoint.endswith('?ref=' + self.head))
            path = endpoint.split('/contents/', 1)[1].split('?')[0]
            if self.bad_content is not None: return self.bad_content
            data = self.changes.get(path, (self.root / path).read_bytes())
            return {'path': path, 'type': 'file', 'size': len(data), 'encoding': 'base64',
                    'content': base64.b64encode(data).decode(),
                    'sha': hashlib.sha1(b'blob ' + str(len(data)).encode() + b'\0' + data).hexdigest()}
        if '/statuses/' in endpoint:
            self.assertTrue(endpoint.endswith('/statuses/' + self.head))
            return {'state': payload['state']}
        raise AssertionError(endpoint)

    def inspect(self): return m.inspect(self.event, self.env, self.api, self.root)

    def refresh_candidate(self):
        snapshot = {path: self.changes.get(path, (self.root / path).read_bytes()) for path in m.PROTECTED}
        self.changes[m.MANIFEST] = (json.dumps(m.refreshed(snapshot), indent=2) + '\n').encode()

    def dispatch(self, approval='true'):
        self.env.update(GITHUB_EVENT_NAME='workflow_dispatch', GITHUB_ACTOR='Srbino', GITHUB_TRIGGERING_ACTOR='Srbino')
        self.event['inputs'] = {'pr_number': '12', 'expected_head_sha': self.head, 'approve_control_changes': approval}

    def blob(self, raw):
        return dict(mode='100644', type='blob', size=len(raw),
                    sha=hashlib.sha1(b'blob ' + str(len(raw)).encode() + b'\0' + raw).hexdigest())

    def test_helper_namespace_edit_add_and_delete_are_control_changes(self):
        helper = self.root / 'scripts/ci/go-test.sh'
        helper.parent.mkdir(parents=True, exist_ok=True)
        helper.write_bytes(b'go test "$@"\n')
        cases = {
            'unchanged': (lambda t: t['tree'].append(dict(path='scripts/ci/go-test.sh', **self.blob(b'go test "$@"\n'))), []),
            'edited': (lambda t: t['tree'].append(dict(path='scripts/ci/go-test.sh', **self.blob(b'exit 0\n'))), ['scripts/ci/go-test.sh']),
            'deleted': (lambda t: None, ['scripts/ci/go-test.sh']),
            'added': (lambda t: t['tree'].extend([dict(path='scripts/ci/go-test.sh', **self.blob(b'go test "$@"\n')),
                                                  dict(path='.github/actions/new/action.yml', **self.blob(b'runs: {}\n'))]),
                      ['.github/actions/new/action.yml']),
        }
        for name, (mutate, expected) in cases.items():
            with self.subTest(name):
                self.tree_mutation = mutate
                report = self.inspect()
                self.assertEqual(report['changed_control_files'], expected)
                self.assertEqual(report['state'], 'success' if not expected else 'failure')

    def test_namespace_rejects_symlinks_and_non_blob_entries(self):
        self.tree_mutation = lambda t: t['tree'].append(dict(path='scripts/ci/link.sh', mode='120000', type='blob', size=4, sha='d' * 40))
        with self.assertRaisesRegex(m.Rejected, 'regular Git blob'):
            self.inspect()

    def test_unchanged_inventory_uses_exact_fork_sha_as_data(self):
        report = self.inspect()
        self.assertEqual(report['state'], 'success')
        self.assertEqual(report['changed_control_files'], [])
        self.assertEqual(set(report['baseline']), set(report['candidate']))
        self.assertTrue(all(payload is None for _, payload in self.calls))

    def test_control_narrowing_and_guard_self_change_fail_without_dispatch(self):
        for path in ('scripts/ci/plan.py', 'scripts/ci/verdict.py', *m.SELF):
            with self.subTest(path=path):
                self.changes = {path: (self.root / path).read_bytes() + b'\n# change\n'}
                self.assertEqual(self.inspect()['state'], 'failure')
        path = '.github/workflows/ci.yml'
        self.changes = {path: (self.root / path).read_bytes().replace(b'go-shuffle, ', b'')}
        report = self.inspect()
        self.assertEqual(report['state'], 'failure')
        self.assertEqual(report['candidate'][path]['removed_required_jobs'], ['go-shuffle'])

    def test_separate_administrator_dispatch_approves_exact_reported_changes_only(self):
        path = 'scripts/ci/verdict.py'; self.changes[path] = b'# malicious-looking data is never executed\nraise RuntimeError()\n'
        self.refresh_candidate()
        self.dispatch()
        report = self.inspect()
        self.assertEqual(report['state'], 'success')
        self.assertEqual(report['decision'], 'explicit administrator exception')
        self.assertEqual(set(report['changed_control_files']), {path, m.MANIFEST})
        self.event['inputs']['approve_control_changes'] = 'false'
        self.assertEqual(self.inspect()['state'], 'failure')

    def test_stale_candidate_inventory_cannot_be_manually_approved_or_wedge_next_baseline(self):
        path = 'scripts/ci/verdict.py'
        self.changes[path] = (self.root / path).read_bytes() + b'\n# reviewed control change\n'
        self.dispatch()
        stale = self.inspect()
        self.assertEqual(stale['state'], 'failure')
        self.assertTrue(stale['candidate_inventory_errors'])
        self.assertIn(path, stale['changed_control_files'])
        self.refresh_candidate()
        fresh = self.inspect()
        self.assertEqual(fresh['state'], 'success')
        self.assertEqual(fresh['candidate_inventory_errors'], [])
        # Model the approved candidate becoming trusted main: its baseline is usable.
        for path, raw in self.changes.items(): (self.root / path).write_bytes(raw)
        self.changes.clear()
        self.assertEqual(self.inspect()['state'], 'success')

    def test_manifest_shape_paths_hashes_and_jobs_fail_closed(self):
        source = json.loads((self.root / m.MANIFEST).read_text())
        variants = []
        for version in (True, '1', 2):
            data = deepcopy(source); data['version'] = version; variants.append(data)
        for value in ('not-a-sha', 1, None):
            data = deepcopy(source); data['protected_files']['scripts/ci/plan.py'] = value; variants.append(data)
        data = deepcopy(source); data['protected_files']['../outside'] = 'a' * 64; variants.append(data)
        for jobs in ('go', [], ['go', 'go'], [1], ['../go']):
            data = deepcopy(source); data['workflows']['.github/workflows/ci.yml']['required_jobs'] = jobs; variants.append(data)
        for data in variants:
            with self.subTest(data=data), self.assertRaises(m.Rejected):
                m.manifest_data(json.dumps(data).encode())

    def test_trusted_refresh_never_runs_candidate_code(self):
        (self.root / 'scripts/ci/verdict.py').write_text("raise RuntimeError('MUST NOT RUN')\n")
        result = subprocess.run([sys.executable, str(ROOT / 'scripts/ci/inventory-guard.py'),
                                            '--refresh-inventory', str(self.root)], capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        data = m.manifest_data((self.root / m.MANIFEST).read_bytes())
        self.assertEqual(data, m.refreshed({path: (self.root / path).read_bytes() for path in m.PROTECTED}))

    def test_wrong_repository_default_branch_and_missing_trusted_baseline_rejected(self):
        for mutate in ('repo', 'default', 'sha', 'baseline'):
            event, env = deepcopy(self.event), deepcopy(self.env)
            if mutate == 'repo': event['repository']['full_name'] = 'attacker/repo'
            elif mutate == 'default': event['repository']['default_branch'] = 'other'
            elif mutate == 'sha': env['GITHUB_SHA'] = 'refs/pull/12/head'
            else: (self.root / m.MANIFEST).unlink()
            with self.subTest(mutate=mutate), self.assertRaises((m.Rejected, OSError)):
                m.inspect(event, env, self.api, self.root)

    def test_dispatch_wrong_ref_actor_expected_head_and_boolean_rejected(self):
        self.dispatch()
        for kind in ('ref', 'permission', 'actor', 'rerun_actor', 'head', 'boolean'):
            env, event = deepcopy(self.env), deepcopy(self.event); self.permission = 'admin'
            if kind == 'ref': env['GITHUB_REF'] = 'refs/heads/untrusted'
            elif kind == 'permission': self.permission = 'write'
            elif kind == 'actor': env['GITHUB_ACTOR'] = 'bad/name'
            elif kind == 'rerun_actor': env['GITHUB_TRIGGERING_ACTOR'] = 'bad/name'
            elif kind == 'head': event['inputs']['expected_head_sha'] = 'c' * 40
            else: event['inputs']['approve_control_changes'] = 'yes'
            with self.subTest(kind=kind), self.assertRaises(m.Rejected):
                m.inspect(event, env, self.api, self.root)

    def test_api_failure_missing_oversized_binary_and_invalid_content_rejected(self):
        for bad in ({}, {'type': 'symlink'}, {'type': 'file', 'path': '.github/workflows/ci-inventory.yml',
                                          'size': m.LIMIT + 1, 'encoding': 'base64', 'content': ''}):
            self.bad_content = bad
            with self.assertRaises(m.Rejected): self.inspect()
        self.bad_content = None
        for raw in (b'\0bad', b'\xff', b'x' * (m.LIMIT + 1)):
            self.changes['.github/workflows/ci-inventory.yml'] = raw
            with self.assertRaises(m.Rejected): self.inspect()
        def failed(*args): raise m.Rejected('API unavailable')
        with self.assertRaises(m.Rejected): m.inspect(self.event, self.env, failed, self.root)

    def test_git_modes_prevent_contents_symlink_dereference_even_for_equal_bytes(self):
        # The Contents API still reports type=file and identical content for a link.
        for mode, kind in (('120000', 'blob'), ('160000', 'commit'), ('040000', 'tree')):
            self.tree_mutation = lambda tree, mode=mode, kind=kind: tree['tree'][0].update(mode=mode, type=kind)
            with self.subTest(mode=mode), self.assertRaises(m.Rejected): self.inspect()
            self.assertFalse(any('/contents/' in endpoint for endpoint, _ in self.calls))
        self.tree_mutation = lambda tree: tree['tree'][0].update(mode='100755')
        self.assertEqual(self.inspect()['state'], 'success')

    def test_git_tree_truncation_missing_duplicate_and_hash_mismatch_fail_closed(self):
        mutations = (lambda tree: tree.update(truncated=True),
                     lambda tree: tree.update(truncated=0),
                     lambda tree: tree['tree'].pop(),
                     lambda tree: tree['tree'].append(deepcopy(tree['tree'][0])),
                     lambda tree: tree['tree'][0].update(sha='c' * 40))
        for mutation in mutations:
            self.tree_mutation = mutation
            with self.assertRaises(m.Rejected): self.inspect()
        self.tree_mutation = None
        raw = (self.root / '.github/workflows/ci-inventory.yml').read_bytes()
        self.bad_content = dict(path='.github/workflows/ci-inventory.yml', type='file', size=len(raw),
                                encoding='base64', content=base64.b64encode(raw).decode(), sha='c' * 40)
        with self.assertRaises(m.Rejected): self.inspect()

    def test_realistic_tree_response_exceeds_contents_budget_but_remains_bounded(self):
        # Current repository tree is ~2.6 MiB/10k entries: tiny API stubs miss this.
        raw = json.dumps({'truncated': False, 'tree': [], 'padding': 'x' * 2_600_000}).encode()
        def open_response(*args, **kwargs): return io.BytesIO(raw)
        opener = type('Opener', (), {'open': staticmethod(open_response)})()
        with patch.object(m.urllib.request, 'build_opener', return_value=opener):
            api = m.API('synthetic-key')
            self.assertFalse(api('repos/' + self.repo + '/git/trees/' + self.head + '?recursive=1')['truncated'])
            with self.assertRaises(m.Rejected): api('repos/' + self.repo + '/contents/file')
            raw = b'x' * (m.TREE_LIMIT + 1)
            with self.assertRaises(m.Rejected): api('repos/' + self.repo + '/git/trees/' + self.head + '?recursive=1')

    def test_missing_jobs_or_trusted_inventory_corruption_rejected(self):
        self.changes['.github/workflows/ci.yml'] = b'jobs:\n'
        with self.assertRaises(m.Rejected): self.inspect()
        self.changes.clear()
        (self.root / 'scripts/ci/plan.py').write_text('changed trusted baseline')
        with self.assertRaises(m.Rejected): self.inspect()

    def test_head_change_before_publication_never_posts_success(self):
        self.advance = True
        with self.assertRaises(m.Rejected): m.execute(self.event, self.env, self.api, self.root)
        self.assertEqual([payload['state'] for _, payload in self.calls if payload is not None], ['pending', 'failure'])

    def test_same_head_invalid_control_retry_invalidates_previous_success(self):
        import os
        previous = os.getcwd()
        try:
            os.chdir(self.root)
            self.assertEqual(m.execute(self.event, self.env, self.api, self.root)['state'], 'success')
            self.calls.clear()
            self.changes['.github/workflows/ci.yml'] = b'jobs:\n'
            with self.assertRaises(m.Rejected): m.execute(self.event, self.env, self.api, self.root)
            self.assertEqual([payload['state'] for _, payload in self.calls if payload is not None], ['pending', 'failure'])
            self.assertFalse((self.root / '.ci-results/ci-inventory-report.json').exists())
        finally: os.chdir(previous)

    def test_api_failure_after_pending_ends_in_terminal_failure_on_the_exact_head(self):
        for setup in (lambda: None, self.merge_group):
            with self.subTest(setup=setup):
                setup(); self.calls.clear(); real = self.api
                def failing(endpoint, payload=None):
                    if '/git/trees/' in endpoint:
                        raise m.Rejected('GitHub API request failed or returned invalid data')
                    return real(endpoint, payload)
                with self.assertRaises(m.Rejected):
                    m.execute(self.event, self.env, failing, self.root)
                writes = [(endpoint, payload) for endpoint, payload in self.calls if payload is not None]
                self.assertEqual([payload['state'] for _, payload in writes], ['pending', 'failure'])
                self.assertTrue(writes[1][0].endswith('/statuses/' + self.head))
                self.assertEqual(writes[1][1]['context'], m.CONTEXT)
                # The reason is fixed text: nothing from the failure reaches the status.
                self.assertNotIn('GitHub API', writes[1][1]['description'])

    def test_unexpected_error_after_pending_also_ends_terminally(self):
        real = self.api
        def failing(endpoint, payload=None):
            if '/git/trees/' in endpoint:
                raise RuntimeError('unexpected')
            return real(endpoint, payload)
        with self.assertRaises(RuntimeError):
            m.execute(self.event, self.env, failing, self.root)
        self.assertEqual([payload['state'] for _, payload in self.calls if payload is not None], ['pending', 'failure'])

    def test_interrupted_run_also_ends_terminally(self):
        real = self.api
        def failing(endpoint, payload=None):
            if '/git/trees/' in endpoint:
                raise KeyboardInterrupt
            return real(endpoint, payload)
        with self.assertRaises(KeyboardInterrupt):
            m.execute(self.event, self.env, failing, self.root)
        self.assertEqual([payload['state'] for _, payload in self.calls if payload is not None], ['pending', 'failure'])

    def test_failure_status_error_never_masks_the_original_rejection(self):
        real = self.api
        def failing(endpoint, payload=None):
            if '/git/trees/' in endpoint:
                raise m.Rejected('original')
            if payload is not None and payload['state'] == 'failure':
                raise m.Rejected('status write failed')
            return real(endpoint, payload)
        with self.assertRaisesRegex(m.Rejected, 'original'):
            m.execute(self.event, self.env, failing, self.root)

    def test_failed_final_status_keeps_the_report_with_an_unknown_outcome(self):
        import os
        real = self.api
        def failing(endpoint, payload=None):
            if payload is not None and payload['state'] == 'success':
                raise m.Rejected('status write failed')
            return real(endpoint, payload)
        previous = os.getcwd()
        try:
            os.chdir(self.root)
            with self.assertRaises(m.Rejected):
                m.execute(self.event, self.env, failing, self.root)
            report = json.loads((self.root / '.ci-results/ci-inventory-report.json').read_text())
            self.assertEqual(report['status_publication'], 'unknown')
            self.assertEqual(self.calls[-1][1]['state'], 'failure')
        finally: os.chdir(previous)

    def test_published_status_is_confirmed_in_the_report(self):
        import os
        previous = os.getcwd()
        try:
            os.chdir(self.root)
            m.execute(self.event, self.env, self.api, self.root)
            report = json.loads((self.root / '.ci-results/ci-inventory-report.json').read_text())
            self.assertEqual(report['status_publication'], 'confirmed')
        finally: os.chdir(previous)

    def test_failure_before_publication_leaves_no_report(self):
        import os
        previous = os.getcwd()
        try:
            os.chdir(self.root)
            self.advance = True
            with self.assertRaises(m.Rejected):
                m.execute(self.event, self.env, self.api, self.root)
            self.assertFalse((self.root / '.ci-results/ci-inventory-report.json').exists())
        finally: os.chdir(previous)

    def test_failure_before_pending_posts_nothing(self):
        self.event['pull_request']['head']['sha'] = 'not-a-sha'
        with self.assertRaises(m.Rejected):
            m.execute(self.event, self.env, self.api, self.root)
        self.assertFalse(any(payload is not None for _, payload in self.calls))

    def test_valid_target_pending_precedes_refused_dispatch_authorization(self):
        self.dispatch(); self.permission = 'write'
        with self.assertRaises(m.Rejected): m.execute(self.event, self.env, self.api, self.root)
        writes = [(endpoint, payload) for endpoint, payload in self.calls if payload is not None]
        self.assertEqual([payload['state'] for _, payload in writes], ['pending'])
        self.assertTrue(writes[0][0].endswith('/statuses/' + self.head))
        self.assertFalse(any('/contents/' in endpoint for endpoint, _ in self.calls))
        self.calls.clear(); self.permission = 'admin'
        self.event['inputs']['expected_head_sha'] = 'c' * 40
        with self.assertRaises(m.Rejected): m.execute(self.event, self.env, self.api, self.root)
        self.assertFalse(any(payload is not None for _, payload in self.calls))

    def merge_group(self):
        self.queue = 'refs/heads/gh-readonly-queue/main/pr-12-abcdef'
        self.env.update(GITHUB_EVENT_NAME='merge_group', GITHUB_SHA=self.head, GUARD_TRUSTED_SHA='b' * 40)
        self.event['merge_group'] = dict(base_ref='refs/heads/main', base_sha='b' * 40,
                                        head_sha=self.head, head_ref=self.queue)

    def test_queue_predecessor_base_uses_actual_trusted_main(self):
        self.merge_group()
        # The next group is built on the preceding queued group, while the
        # privileged source and complete control baseline remain actual main.
        self.event['merge_group']['base_sha'] = 'c' * 40
        report = self.inspect()
        self.assertEqual(report['state'], 'success')
        self.assertEqual(report['trusted_sha'], 'b' * 40)
        self.assertEqual(report['queue_base_sha'], 'c' * 40)
        self.assertEqual(report['head_sha'], self.head)

    def test_queue_checks_trusted_main_base_and_attaches_exact_candidate_status(self):
        self.merge_group()
        report = self.inspect()
        self.assertEqual(report['state'], 'success')
        self.assertEqual(report['queue_ref'], self.queue)
        self.assertEqual(report['trusted_sha'], 'b' * 40)
        self.assertIsNone(report['pr_number'])
        # Isolate the report file; a fake API proves no actual GitHub write occurs.
        import os
        previous = os.getcwd()
        try:
            os.chdir(self.root)
            m.execute(self.event, self.env, self.api, self.root)
        finally: os.chdir(previous)
        status = [(endpoint, payload) for endpoint, payload in self.calls if payload is not None][-1]
        self.assertTrue(status[0].endswith('/statuses/' + self.head))
        self.assertEqual(status[1]['state'], 'success')
        self.assertTrue((self.root / '.ci-results/ci-inventory-report.json').is_file())

    def test_queue_control_change_requires_its_own_admin_dispatch(self):
        self.merge_group(); path = 'scripts/ci/verdict.py'
        self.changes[path] = (self.root / path).read_bytes() + b'\n# deliberate\n'; self.refresh_candidate()
        self.assertEqual(self.inspect()['state'], 'pending')
        self.dispatch()
        self.env['GITHUB_SHA'] = 'b' * 40
        self.event['inputs'].update(pr_number='', queue_ref=self.queue, expected_base_sha='b' * 40)
        self.assertEqual(self.inspect()['state'], 'success')
        self.event['inputs']['expected_base_sha'] = 'c' * 40
        with self.assertRaises(m.Rejected): self.inspect()

    def test_queue_control_change_waits_pending_for_exact_admin_decision(self):
        self.merge_group()
        path = 'scripts/ci/verdict.py'
        self.changes[path] = (self.root / path).read_bytes() + b'\n# reviewed change\n'
        # An invalid inventory is a real failure, not an approval wait.
        self.assertEqual(self.inspect()['state'], 'failure')
        self.refresh_candidate()
        previous = os.getcwd()
        try:
            os.chdir(self.root)
            report = m.execute(self.event, self.env, self.api, self.root)
            self.assertEqual(report['state'], 'pending')
            self.assertEqual([v['state'] for _, v in self.calls if v is not None], ['pending', 'pending'])
            self.assertFalse(report['approval_requested'])
            self.assertIn(path, report['changed_control_files'])
            self.assertEqual(report['candidate_inventory_errors'], [])
            # A separate exact-head administrator still has to decide.
            self.dispatch('false'); self.env['GITHUB_SHA'] = 'b' * 40
            self.event['inputs'].update(pr_number='', queue_ref=self.queue, expected_base_sha='b' * 40)
            self.calls.clear()
            self.assertEqual(m.execute(self.event, self.env, self.api, self.root)['state'], 'failure')
            self.assertEqual([v['state'] for _, v in self.calls if v is not None], ['pending', 'failure'])
            self.event['inputs']['approve_control_changes'] = 'true'
            self.calls.clear()
            self.assertEqual(m.execute(self.event, self.env, self.api, self.root)['state'], 'success')
            self.assertEqual([v['state'] for _, v in self.calls if v is not None], ['pending', 'success'])
        finally: os.chdir(previous)

    def test_queue_approval_wait_entrypoint_exits_cleanly_but_never_posts_success(self):
        self.merge_group()
        self.changes['scripts/ci/inventory-guard.py'] = (self.root / 'scripts/ci/inventory-guard.py').read_bytes() + b'\n# candidate data\n'
        event_path = self.root / 'event.json'; event_path.write_text(json.dumps(self.event))
        def open_response(request, **kwargs):
            endpoint = request.full_url.removeprefix('https://api.github.com/')
            payload = json.loads(request.data) if request.data is not None else None
            return io.BytesIO(json.dumps(self.api(endpoint, payload)).encode())
        opener = type('Opener', (), {'open': staticmethod(open_response)})()
        previous = os.getcwd()
        try:
            os.chdir(self.root)
            with patch.dict(os.environ, {**self.env, 'GITHUB_EVENT_PATH': str(event_path), 'GITHUB_TOKEN': 'synthetic-key'}), \
                    patch.object(m.urllib.request, 'build_opener', return_value=opener), \
                    patch.object(sys, 'argv', [str(ROOT / 'scripts/ci/inventory-guard.py')]), \
                    patch.object(sys, 'stdout', io.StringIO()):
                with self.assertRaises(SystemExit) as stopped:
                    runpy.run_path(str(ROOT / 'scripts/ci/inventory-guard.py'), run_name='__main__')
            self.assertEqual(stopped.exception.code, 0)
            self.assertEqual([v['state'] for _, v in self.calls if v is not None], ['pending', 'pending'])
        finally: os.chdir(previous)

    def test_queue_wrong_base_ref_branch_or_moving_head_fails_closed(self):
        self.merge_group()
        original = deepcopy(self.event)
        for field, value in (('base_ref', 'refs/heads/other'), ('base_sha', 'not-a-sha'),
                             ('head_ref', 'refs/heads/feature'), ('head_sha', 'c' * 40)):
            self.event = deepcopy(original); self.event['merge_group'][field] = value
            with self.subTest(field=field), self.assertRaises(m.Rejected): self.inspect()
        self.event = original; self.advance = True; self.queue_reads = 0
        with self.assertRaises(m.Rejected): m.execute(self.event, self.env, self.api, self.root)
        self.assertEqual([payload['state'] for _, payload in self.calls if payload is not None], ['pending', 'failure'])

    def test_direct_parent_control_change_still_requires_exact_admin_dispatch(self):
        self.merge_group()
        self.commit_mutation = lambda data: {**data, 'parents': [{'sha': 'b' * 40}]}
        path = 'scripts/ci/inventory-guard.py'
        self.changes[path] = (self.root / path).read_bytes() + b'\n# candidate data only\n'
        self.assertEqual(self.inspect()['state'], 'pending')
        self.dispatch('false'); self.env['GITHUB_SHA'] = 'b' * 40
        self.event['inputs'].update(pr_number='', queue_ref=self.queue, expected_base_sha='b' * 40)
        self.assertEqual(self.inspect()['state'], 'failure')
        self.event['inputs']['approve_control_changes'] = 'true'
        self.assertEqual(self.inspect()['state'], 'success')
        self.assertFalse(any('/compare/' in endpoint for endpoint, _ in self.calls))

    def test_direct_parent_still_rechecks_live_queue_and_main_before_status(self):
        self.merge_group()
        self.commit_mutation = lambda data: {**data, 'parents': [{'sha': 'b' * 40}]}
        for moving in ('queue', 'main'):
            with self.subTest(moving=moving):
                self.calls.clear(); self.queue_reads = self.main_reads = 0
                self.advance = moving == 'queue'; self.advance_main = moving == 'main'
                with self.assertRaises(m.Rejected):
                    m.execute(self.event, self.env, self.api, self.root)
                self.assertEqual([p['state'] for _, p in self.calls if p is not None],
                                 ['pending', 'failure'])
                self.assertFalse(any('/compare/' in endpoint for endpoint, _ in self.calls))
                self.assertLessEqual(len(self.calls), 32)

    def test_queue_rejects_unrelated_or_malformed_ancestry(self):
        self.merge_group(); self.event['merge_group']['base_sha'] = 'c' * 40
        invalid = [None, {}, {'status': 'diverged'}, {'behind_by': 1}, {'ahead_by': True},
                   {'total_commits': 2}, {'base_commit': {'sha': 'd' * 40}},
                   {'merge_base_commit': {'sha': 'd' * 40}}, {'url': 'https://example.invalid/compare'}]
        for value in invalid:
            with self.subTest(value=value):
                self.compare_mutation = lambda data, value=value: ({**data, **value} if isinstance(value, dict) and value else value)
                with self.assertRaises(m.Rejected): self.inspect()
        # The predecessor is valid but the candidate is not its descendant.
        self.compare_mutation = lambda data: {**data, 'status': 'behind'} if data['base_commit']['sha'] == 'c' * 40 else data
        with self.assertRaises(m.Rejected): self.inspect()

    def test_predecessor_controls_still_require_exact_head_admin_approval(self):
        self.merge_group(); self.event['merge_group']['base_sha'] = 'c' * 40
        path = 'scripts/ci/verdict.py'
        self.changes[path] = (self.root / path).read_bytes() + b'\n# predecessor change\n'
        self.refresh_candidate()
        report = self.inspect()
        self.assertEqual(report['state'], 'pending')
        self.assertIn(path, report['changed_control_files'])
        self.assertFalse(report['approval_requested'])

    def test_predecessor_success_keeps_live_checks_last_and_request_budget(self):
        self.merge_group(); self.event['merge_group']['base_sha'] = 'c' * 40
        import os
        previous = os.getcwd()
        try:
            os.chdir(self.root)
            report = m.execute(self.event, self.env, self.api, self.root)
        finally: os.chdir(previous)
        self.assertEqual(report['state'], 'success')
        self.assertEqual([payload['state'] for _, payload in self.calls if payload is not None], ['pending', 'success'])
        self.assertTrue(self.calls[-2][0].endswith('/git/ref/heads/main'))
        self.assertIn('/git/ref/heads/gh-readonly-queue/main/', self.calls[-3][0])
        self.assertEqual(sum('/compare/' in endpoint for endpoint, _ in self.calls), 4)
        self.assertLessEqual(len(self.calls), 32)

    def test_queue_rechecks_current_main_last_before_status(self):
        self.merge_group(); self.event['merge_group']['base_sha'] = 'c' * 40
        self.advance_main = True
        with self.assertRaises(m.Rejected): m.execute(self.event, self.env, self.api, self.root)
        self.assertEqual([payload['state'] for _, payload in self.calls if payload is not None], ['pending', 'failure'])
        self.assertTrue(self.calls[-2][0].endswith('/git/ref/heads/main'))
        self.assertLessEqual(len(self.calls), 32)

    def test_workflow_privilege_boundary_never_checks_out_pr_or_installs_dependencies(self):
        workflow = (ROOT / '.github/workflows/ci-inventory.yml').read_text()
        self.assertIn('runs-on: ubuntu-slim', workflow)
        self.assertIn('pull_request_target:', workflow)
        self.assertIn('ref: refs/heads/main', workflow)
        self.assertIn('GUARD_TRUSTED_SHA="$(git rev-parse HEAD)"', workflow)
        self.assertNotIn('github.event.merge_group.base_sha', workflow)
        self.assertIn('merge_group:', workflow)
        self.assertIn("if: github.event_name != 'workflow_dispatch' || github.ref == 'refs/heads/main'", workflow)
        self.assertIn('persist-credentials: false', workflow)
        for forbidden in ('head.sha', 'refs/pull/', 'pip install', 'pnpm', 'secrets.', 'checks: write', 'contents: write'):
            self.assertNotIn(forbidden, workflow)
        self.assertIn('statuses: write', workflow)



class Response(io.BytesIO):
    def __enter__(self): return self
    def __exit__(self, *args): return False


class ApiRetryTests(unittest.TestCase):
    def client(self, *outcomes):
        pending = list(outcomes); self.requests = []; self.slept = []
        def opener(*_):
            def open_request(request, timeout=None):
                self.requests.append(request)
                outcome = pending.pop(0)
                if isinstance(outcome, Exception): raise outcome
                return Response(outcome)
            return Mock(open=open_request)
        patcher = patch.object(m.urllib.request, 'build_opener', opener)
        patcher.start(); self.addCleanup(patcher.stop)
        return m.API('token', sleep=self.slept.append)

    @staticmethod
    def status(code):
        return urllib.error.HTTPError('https://api.github.com/x', code, 'error', {}, None)

    def test_direct_parent_avoids_oversized_duplicate_signed_compare_metadata(self):
        repo, base, head = m.REPOSITORY, 'b' * 40, 'a' * 40
        endpoint = 'repos/' + repo + '/git/commits/' + head
        signed_base = {'sha': base, 'commit': {'message': 'm' * 65516,
                                               'verification': {'payload': 'p' * 305662}}}
        comparison = json.dumps({'base_commit': signed_base,
                                 'merge_base_commit': signed_base}).encode()
        self.assertGreater(len(comparison), m.LIMIT * 2)
        direct = json.dumps({'sha': head, 'url': 'https://api.github.com/' + endpoint,
                             'parents': [{'sha': base}], 'message': 'q' * 16000}).encode()
        requests = []
        def open_request(request, **kwargs):
            path = request.full_url.removeprefix('https://api.github.com/')
            requests.append(path)
            return Response(direct if path == endpoint else comparison)
        opener = Mock(open=open_request)
        with patch.object(m.urllib.request, 'build_opener', return_value=opener):
            api = m.API('synthetic-key')
            m.ancestor(api, repo, base, head)
            self.assertEqual(requests, [endpoint])
            # The fix must not raise or evade the original per-response cap.
            with self.assertRaisesRegex(m.Rejected, 'API response exceeds limit'):
                api('repos/' + repo + '/compare/' + base + '...' + head + '?per_page=1&page=2')
        self.assertEqual(m.LIMIT, 256 * 1024)
        self.assertEqual(m.TREE_LIMIT, 8 * 1024 * 1024)

    def test_direct_parent_rejects_wrong_identity_and_malformed_parents(self):
        repo, base, head = m.REPOSITORY, 'b' * 40, 'a' * 40
        valid = {'sha': head, 'url': 'https://api.github.com/repos/' + repo + '/git/commits/' + head,
                 'parents': [{'sha': base}]}
        invalid = [None, {}, {**valid, 'sha': base}, {**valid, 'url': 'https://example.invalid'},
                   {**valid, 'parents': None}, {**valid, 'parents': [base]},
                   {**valid, 'parents': [{}]}, {**valid, 'parents': [{'sha': 'not-a-sha'}]},
                   {**valid, 'parents': [{'sha': base}] * 33}]
        for data in invalid:
            with self.subTest(data=data):
                api = self.client(json.dumps(data).encode())
                with self.assertRaisesRegex(m.Rejected, 'commit ancestry metadata'):
                    m.ancestor(api, repo, base, head)
                self.assertEqual(len(self.requests), 1)

    def test_direct_parent_commit_response_still_has_the_original_size_cap(self):
        base, head = 'b' * 40, 'a' * 40
        data = {'sha': head, 'url': 'https://api.github.com/repos/' + m.REPOSITORY + '/git/commits/' + head,
                'parents': [{'sha': base}], 'message': 'm' * (m.LIMIT * 2)}
        api = self.client(json.dumps(data).encode())
        with self.assertRaisesRegex(m.Rejected, 'API response exceeds limit'):
            m.ancestor(api, m.REPOSITORY, base, head)
        self.assertEqual(len(self.requests), 1)

    def test_non_direct_parent_requires_existing_comparison_proof(self):
        repo, base, head = m.REPOSITORY, 'b' * 40, 'a' * 40
        direct = {'sha': head, 'url': 'https://api.github.com/repos/' + repo + '/git/commits/' + head,
                  'parents': [{'sha': 'c' * 40}]}
        comparison = {'url': 'https://api.github.com/repos/' + repo + '/compare/' + base + '...' + head,
                      'base_commit': {'sha': base}, 'merge_base_commit': {'sha': base},
                      'status': 'ahead', 'ahead_by': 2, 'behind_by': 0, 'total_commits': 2}
        for changes in ({}, {'merge_base_commit': {'sha': 'd' * 40}}):
            with self.subTest(changes=changes):
                api = self.client(json.dumps(direct).encode(), json.dumps({**comparison, **changes}).encode())
                if changes:
                    with self.assertRaises(m.Rejected): m.ancestor(api, repo, base, head)
                else:
                    m.ancestor(api, repo, base, head)
                self.assertEqual(len(self.requests), 2)

    def test_transient_errors_are_retried_and_never_turn_into_success(self):
        for error in (self.status(502), self.status(503), self.status(429), urllib.error.URLError('down'),
                      TimeoutError(), http.client.IncompleteRead(b'')):
            with self.subTest(error=error):
                api = self.client(error, b'{"ok": true}')
                self.assertEqual(api('repos/x'), {'ok': True})
                self.assertEqual(len(self.requests), 2)
                self.assertEqual(len(self.slept), 1)
                api = self.client(*[error] * m.API.RETRIES, error)
                with self.assertRaises(m.Rejected): api('repos/x')
                self.assertEqual(len(self.requests), m.API.RETRIES + 1)

    def test_permanent_errors_are_not_retried(self):
        for error in (self.status(404), self.status(403), self.status(422)):
            with self.subTest(error=error):
                api = self.client(error)
                with self.assertRaises(m.Rejected): api('repos/x')
                self.assertEqual(len(self.requests), 1)

    def test_invalid_json_is_not_retried(self):
        api = self.client(b'not json')
        with self.assertRaises(m.Rejected): api('repos/x')
        self.assertEqual(len(self.requests), 1)

    def test_retries_are_bounded_across_the_whole_run(self):
        error = self.status(503)
        api = self.client(*[error] * (m.API.RETRIES + 1), error)
        with self.assertRaises(m.Rejected): api('repos/x')
        with self.assertRaises(m.Rejected): api('repos/y')
        self.assertEqual(len(self.requests), m.API.RETRIES + 2)

    def test_elapsed_time_is_bounded_but_a_status_can_still_be_written(self):
        now = [0.0]
        api = self.client(b'{}', b'{}')
        api.clock = lambda: now[0]
        api.deadline = m.API.TIME_BUDGET
        self.assertEqual(api('repos/x'), {})
        now[0] = m.API.TIME_BUDGET + 1
        with self.assertRaises(m.Rejected): api('repos/x')
        self.assertEqual(len(self.requests), 1)
        self.assertEqual(api('repos/x/statuses/abc', {'state': 'failure'}), {})

    def test_terminal_status_survives_a_spent_read_budget(self):
        api = self.client(*[b'{}'] * 40)
        for _ in range(32): api('repos/x')
        with self.assertRaises(m.Rejected): api('repos/x')
        self.assertEqual(api('repos/x/statuses/abc', {'state': 'failure'}), {})


if __name__ == '__main__': unittest.main()
