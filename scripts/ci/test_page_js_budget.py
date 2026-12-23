import contextlib
import importlib.util
import io
from pathlib import Path
import random
import tempfile
import unittest
from unittest import mock

spec = importlib.util.spec_from_file_location('budget', Path(__file__).with_name('page-js-budget.py'))
budget = importlib.util.module_from_spec(spec)
spec.loader.exec_module(budget)


class PageJsBudgetTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.export = Path(directory.name)
        (self.export / 'chunks').mkdir()
        # Random bytes do not compress, so a file's size is its gzipped size.
        for name, kib in (('a.js', 10), ('b.js', 20), ('old.js', 500), ('late.js', 500)):
            (self.export / 'chunks' / name).write_bytes(random.Random(name).randbytes(kib * 1024))
        self.page('<script src="/chunks/a.js" async=""></script><script src="/chunks/b.js?dpl=1"></script>'
                  '<script src="/chunks/a.js"></script><script src="/chunks/old.js" noModule=""></script>'
                  '<script>"/chunks/late.js"</script>')

    def page(self, html, end='</body></html>'):
        (self.export / 'page.html').write_text(html + end)

    def run_with(self, limit):
        out = io.StringIO()
        with mock.patch.object(budget, 'BUDGETS', {'page.html': limit}), contextlib.redirect_stdout(out):
            return budget.main(['budget', str(self.export)]), out.getvalue()

    def test_counts_each_first_load_script_once(self):
        sizes = budget.page_scripts(self.export, 'page.html')
        self.assertEqual(set(sizes), {'chunks/a.js', 'chunks/b.js'})
        self.assertAlmostEqual(sum(sizes.values()) / 1024, 30, delta=0.2)

    def test_passes_under_and_fails_over_the_limit(self):
        self.assertEqual(self.run_with(31)[0], 0)
        code, out = self.run_with(29)
        self.assertEqual(code, 1)
        self.assertIn('page.html loads 30 KiB of JavaScript, over its 29 KiB budget', out)
        self.assertIn('chunks/b.js', out)

    def test_an_export_it_cannot_measure_is_not_a_pass(self):
        self.page('<p>placeholder</p>')
        self.assertEqual(self.run_with(1000)[0], 1)
        self.page('<script src="/chunks/missing.js"></script>')
        self.assertEqual(self.run_with(1000)[0], 1)
        self.page('<script src="/chunks/a.js"></script>', end='')
        self.assertEqual(self.run_with(1000)[0], 1)
        (self.export / 'page.html').unlink()
        self.assertEqual(self.run_with(1000)[0], 1)

    def test_refuses_scripts_it_cannot_measure_as_the_page_own(self):
        outside = self.export.parent / (self.export.name + '-outside.js')
        outside.write_bytes(b'x' * 4096)
        self.addCleanup(outside.unlink)
        (self.export / 'chunks' / 'link.js').symlink_to(outside)
        for src in ('https://cdn.example/chunks/a.js', '//cdn.example/chunks/a.js', '/\\cdn.example/chunks/a.js',
                    'chunks/a.js', 'HTTPS:cdn.example/a.js',
                    f'/../{outside.name}', f'/%2e%2e/{outside.name}', '/chunks/link.js'):
            with self.subTest(src=src):
                self.page(f'<script src="/chunks/a.js"></script><script src="{src}"></script>')
                with self.assertRaises(ValueError):
                    budget.page_scripts(self.export, 'page.html')
                self.assertEqual(self.run_with(1000)[0], 1)

    def test_refuses_a_page_with_a_base_url(self):
        # With <base href>, a browser fetches even /chunks/a.js from that origin.
        self.page('<base href="https://cdn.example/"><script src="/chunks/a.js"></script>')
        with self.assertRaises(ValueError):
            budget.page_scripts(self.export, 'page.html')
        self.assertEqual(self.run_with(1000)[0], 1)

    def test_covers_login_dashboard_and_chat(self):
        self.assertEqual(set(budget.BUDGETS), {'login.html', 'index.html', 'chat.html', 'artifacts.html'})


if __name__ == '__main__':
    unittest.main()
