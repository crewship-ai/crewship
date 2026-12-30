from contextlib import redirect_stdout
import io
import os
from pathlib import Path
import tempfile
import threading
import unittest
from unittest.mock import patch

import craft_parallel


class CraftParallel(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.output = Path(directory.name, 'outputs')
        self.enterContext(patch.dict(os.environ, GITHUB_OUTPUT=str(self.output)))

    def test_isolated_servers_run_together_and_propagate_either_failure(self):
        for mode, failed in [('demo', 1), ('editors', 2)]:
            barrier = threading.Barrier(2, timeout=5)
            self.output.write_text('')

            def gate(cmd, env):
                index = int(env['CRAFT_GATE_PORT']) - 18480
                self.assertIn(index, (1, 2))
                self.assertEqual(cmd, ['bash', 'scripts/ci/craft-package-gate.sh', './crewship',
                                       'build/craft-components/dist', f'craft-gate-results-{index}'])
                self.assertNotIn('GITHUB_OUTPUT', env)
                if mode == 'demo':
                    self.assertEqual(env['DEMO_WALK_SHARD'], f'{index}/2')
                    self.assertEqual(env['DEMO_WALK_WORKERS'], '2')
                else:
                    self.assertEqual(env['CRAFT_EDITOR_PART'], ('main', 'foreign')[index - 1])
                barrier.wait()
                return craft_parallel.subprocess.CompletedProcess(cmd, int(index == failed))

            with patch('craft_parallel.subprocess.run', side_effect=gate) as run, redirect_stdout(io.StringIO()):
                self.assertEqual(craft_parallel.run(mode), 1)
                self.assertEqual(run.call_count, 2)
                self.assertEqual(self.output.read_text(), f'failed{failed}=true\n')

    @patch('craft_parallel.run_part', return_value=0)
    def test_editor_output_requires_exact_disjoint_completed_union(self, run_part):
        main = {f'e{i}': 'craft-package-gate.spec.ts' for i in range(8)}
        foreign = {f'f{i}': 'foreign-file-cad.spec.ts' for i in range(4)}
        full = {**main, **foreign, **{f'c{i}': 'sheet-concurrency.spec.ts' for i in range(15)}}
        with patch('craft_parallel.discover', return_value=full):
            for pair in [(main, {}), (foreign, main), (main, main | foreign),
                         (main, {'f0': foreign['f0']}), (main, foreign | {'x': 'foreign-file-x.spec.ts'})]:
                with patch('craft_parallel.completed', side_effect=pair), self.assertRaises(ValueError):
                    craft_parallel.run('editors')
                self.assertEqual(self.output.read_text(), '')
            with patch('craft_parallel.completed', side_effect=[main, foreign]):
                self.assertEqual(craft_parallel.run('editors'), 0)
            self.assertEqual(self.output.read_text(), 'shard=editors\n')

    @patch('craft_parallel.run_part', return_value=0)
    def test_editor_discovery_uses_the_package_catalog_with_and_without_pdf(self, _run):
        packages = self.output.parent
        catalog = packages / 'catalog.txt'
        foreign = {'f': 'foreign-file-cad.spec.ts'}
        concurrency = {f'c{i}': 'sheet-concurrency.spec.ts' for i in range(15)}
        base = {f'e{i}': 'craft-package-gate.spec.ts' for i in range(11)}
        pdf = {'pdf': 'shared-editing-pdf.spec.ts'}

        def discover(config, *, CRAFT_GATE_CATALOG):
            self.assertEqual(config, 'craft-packages')
            self.assertEqual(Path(CRAFT_GATE_CATALOG), catalog.resolve())
            pinned = Path(CRAFT_GATE_CATALOG).read_text().split(',')
            optional = pdf if any(p.startswith('pdfcraft=') for p in pinned) else {}
            return {**base, **foreign, **concurrency, **optional}

        for pinned in (False, True):
            with self.subTest(pdf=pinned), patch('craft_parallel.PACKAGES', packages), \
                    patch('craft_parallel.discover', side_effect=discover):
                catalog.write_text('cadcraft=1' + (',pdfcraft=1' if pinned else ''))
                self.output.write_text('')
                expected, wrong = (base | pdf, base) if pinned else (base, base | pdf)
                with patch('craft_parallel.completed', side_effect=[wrong, foreign]), self.assertRaises(ValueError):
                    craft_parallel.run('editors')
                self.assertEqual(self.output.read_text(), '')
                with patch('craft_parallel.completed', side_effect=[expected, foreign]):
                    self.assertEqual(craft_parallel.run('editors'), 0)
                self.assertEqual(self.output.read_text(), 'shard=editors\n')
