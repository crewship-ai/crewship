import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

from craft_browser_coverage import demo_walks, inventory, verify_demo, verify_package


def report(ids, shard=1):
    tests = [{'id': key, 'file': 'demo-walk.spec.ts', 'tests': [{
        'projectName': 'chromium', 'expectedStatus': 'passed', 'status': 'expected',
        'results': [{'status': 'passed'}],
    }]} for key in ids]
    return {'config': {'shard': {'current': shard, 'total': 2}},
            'suites': [{'suites': [{'specs': tests}]}]}


class CraftBrowserCoverage(unittest.TestCase):
    def test_skip_missing_execution_retry_and_duplicate_are_rejected(self):
        for results in ([], [{'status': 'skipped'}], [{'status': 'failed'}], [{'status': 'passed'}] * 2):
            data = report(['a'])
            data['suites'][0]['suites'][0]['specs'][0]['tests'][0]['results'] = results
            with self.assertRaises(ValueError):
                inventory(data, executed=True)
        with self.assertRaises(ValueError):
            inventory(report(['a', 'a']), executed=True)

    def test_new_tests_belong_to_editors_and_missing_or_wrong_tests_fail(self):
        editors = {f'e{i}': 'editor.spec.ts' for i in range(12)}
        concurrency = {f'c{i}': 'sheet-concurrency.spec.ts' for i in range(15)}
        full = {**editors, **concurrency, 'new': 'new.spec.ts'}
        verify_package(full, {**editors, 'new': 'new.spec.ts'}, 'editors')
        verify_package(full, concurrency, 'concurrency')
        for actual in (editors, {**editors, 'c1': 'sheet-concurrency.spec.ts'}):
            with self.assertRaises(ValueError):
                verify_package(full, actual, 'editors')
        with self.assertRaises(ValueError):
            verify_package(editors, editors, 'editors')

    @patch('craft_browser_coverage.subprocess.check_output')
    def test_demo_discovery_uses_runtime_kinds_and_checks_both_reports(self, run):
        ids = [str(i) for i in range(73)]
        run.return_value = json.dumps(report(ids))
        with tempfile.TemporaryDirectory() as root:
            first, second = Path(root) / 'one', Path(root) / 'two'
            for i, directory in enumerate((first, second), 1):
                directory.mkdir()
                (directory / 'kinds.txt').write_text('app,pdf,word')
                (directory / 'report.json').write_text(json.dumps(report(ids[i-1::2], i)))
            demo_walks(first, second)
            self.assertEqual(run.call_args.kwargs['env']['DEMO_WALK_KINDS'], 'app,pdf,word')
            with self.assertRaises(ValueError):
                demo_walks(second, first)
            (second / 'kinds.txt').write_text('app')
            with self.assertRaises(ValueError):
                demo_walks(first, second)

    def test_overlapping_missing_or_substituted_demo_ids_fail(self):
        full = dict.fromkeys(range(73), 'demo-walk.spec.ts')
        for ids in (range(36, 72), range(38, 73), range(38, 74)):
            with self.assertRaises(ValueError):
                verify_demo(full, dict.fromkeys(range(37), 'demo-walk.spec.ts'),
                            dict.fromkeys(ids, 'demo-walk.spec.ts'))
