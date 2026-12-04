"""Merge-queue supersession cancels only runs of abandoned groups of the same PR."""
import importlib.util
import json
from pathlib import Path
import re
import subprocess
import unittest
from unittest.mock import patch

ROOT = Path(__file__).resolve().parents[2]
SPEC = importlib.util.spec_from_file_location('supersede', Path(__file__).with_name('merge-queue-supersede.py'))
SUP = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(SUP)

REPO = 'owner/repo'
OLD = 'gh-readonly-queue/main/pr-7-' + 'a' * 40
NEW = 'gh-readonly-queue/main/pr-7-' + 'b' * 40


def run(**kw):
    record = dict(id=10, name='CI', event='merge_group', status='in_progress', head_branch=OLD,
                  head_repository={'full_name': REPO})
    record.update(kw)
    return record


def done(stdout='', stderr='', code=0):
    return subprocess.CompletedProcess([], code, stdout, stderr)


class SupersedeTests(unittest.TestCase):
    def test_only_older_active_runs_of_the_same_pr_are_candidates(self):
        keep = [
            run(head_branch=NEW),                                         # own group
            run(head_branch='gh-readonly-queue/main/pr-8-' + 'a' * 40),   # other PR
            run(head_branch='gh-readonly-queue/main/pr-70-' + 'a' * 40),  # prefix lookalike
            run(event='pull_request'), run(status='completed'),
            run(head_repository={'full_name': 'fork/repo'}), run(head_repository=None),
            run(id=99), run(id=100), run(id='10'),                        # not older than this run
            run(head_branch='feature/pr-7-' + 'a' * 40), run(head_branch=None),
        ]
        stale = [run(), run(id=11, status='queued', name='Security')]
        picked = SUP.stale_runs(keep + stale, REPO, NEW, '7', 99)
        self.assertEqual([r['id'] for r in picked], [10, 11])

    def test_queue_ref_parsing_is_strict(self):
        self.assertEqual(SUP.queue_branch('refs/heads/' + NEW), (NEW, '7'))
        for ref in (None, '', 'refs/heads/main', 'refs/heads/gh-readonly-queue/main/pr-7-abc',
                    'refs/heads/gh-readonly-queue/other/pr-7-' + 'a' * 40, 'refs/heads/' + NEW + 'x'):
            self.assertEqual(SUP.queue_branch(ref), (None, None))

    def calls(self, ref_result, cancel_result=done()):
        made = []

        def fake(*args):
            made.append(args)
            if args[0].endswith('per_page=100'):
                return done(json.dumps({'workflow_runs': [run()]}))
            if '/git/ref/heads/' in args[0]:
                return ref_result
            return cancel_result
        env = {'REPO': REPO, 'HEAD_REF': 'refs/heads/' + NEW, 'RUN_ID': '99'}
        with patch.dict('os.environ', env), patch.object(SUP, 'gh', side_effect=fake):
            SUP.main()
        return [a for a in made if a[:2] == ('--method', 'POST')]

    def test_cancels_only_when_the_old_queue_ref_is_proven_gone(self):
        self.assertEqual(self.calls(done(stderr='gh: Not Found (HTTP 404)', code=1)),
                         [('--method', 'POST', f'repos/{REPO}/actions/runs/10/cancel')])
        self.assertEqual(self.calls(done('{"ref": "x"}')), [])
        self.assertEqual(self.calls(done(stderr='gh: Server Error (HTTP 502)', code=1)), [])

    def test_non_queue_ref_does_nothing_and_errors_never_fail_the_caller(self):
        with patch.dict('os.environ', {'REPO': REPO, 'HEAD_REF': 'refs/heads/main', 'RUN_ID': '1'}), \
                patch.object(SUP, 'gh') as gh:
            SUP.main()
        gh.assert_not_called()
        with patch.dict('os.environ', {'REPO': REPO, 'HEAD_REF': 'refs/heads/' + NEW, 'RUN_ID': '1'}), \
                patch.object(SUP, 'gh', return_value=done(stderr='boom', code=1)):
            SUP.main()

    def test_workflow_is_merge_group_only_with_minimal_permissions(self):
        text = (ROOT / '.github/workflows/merge-queue-supersede.yml').read_text()
        self.assertRegex(text, r"(?m)^on:\n  merge_group:\n    types: \[checks_requested\]\n\n")
        self.assertIn('permissions: {}', text)
        self.assertEqual(re.findall(r'(?m)^      (\w+): (read|write)$', text), [('actions', 'write'), ('contents', 'read')])
        self.assertIn('persist-credentials: false', text)
        self.assertIn('timeout-minutes: 3', text)
        self.assertIn('python3 scripts/ci/merge-queue-supersede.py', text)
        # Not a required check: CI Result and the inventory must not depend on it.
        ci = (ROOT / '.github/workflows/ci.yml').read_text()
        self.assertNotIn('merge-queue-supersede', ci)


if __name__ == '__main__':
    unittest.main()
