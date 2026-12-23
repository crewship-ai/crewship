#!/usr/bin/env python3
"""Limit the JavaScript four pages load first, in the static export.

Counts every script a page's HTML names, gzipped, once each. The `nomodule`
polyfill is left out: browsers the app supports never fetch it. Chunks loaded
later (a dialog, the pages prefetched for visible links) are not counted, so this says what
the first view costs, not what a whole visit costs.

    python3 scripts/ci/page-js-budget.py [out]
"""
import gzip
from html.parser import HTMLParser
from pathlib import Path
import sys
from urllib.parse import unquote, urlsplit

# KiB, about 5 % above the sizes of 10 December 2026 (329, 784 and 2050),
# and for the Artifacts library of 23 December (755). Over
# the limit, look first for an import that moved a whole feature onto every
# page: app/not-found.tsx, app/layout.tsx and the top bar are on all of them.
# Raise a limit only for something the first view needs.
BUDGETS = {'login.html': 345, 'index.html': 825, 'chat.html': 2150, 'artifacts.html': 795}


class Scripts(HTMLParser):
    def __init__(self):
        super().__init__()
        self.paths = set()
        self.base = False

    def handle_starttag(self, tag, attrs):
        attrs = dict(attrs)
        if tag == 'base':
            self.base = True
        if tag == 'script' and attrs.get('src') and 'nomodule' not in attrs:
            self.paths.add(attrs['src'])


def export_file(export, page, src):
    """The file inside the export that a same-origin script src names.

    A script from another origin, or a path that leaves the export (through
    .. or a symlink), is not measured here, so the page is refused rather
    than counted with a size that is not its own.
    """
    # Only a plain root-relative path is unambiguous: urlsplit is not a
    # browser's URL parser, so //host, a backslash or a scheme is refused.
    url = urlsplit(src)
    if not src.startswith('/') or src.startswith('//') or '\\' in src or url.scheme or url.netloc:
        raise ValueError(f'{page} loads a script that is not a same-origin path: {src}')
    root = export.resolve()
    file = (root / unquote(url.path).lstrip('/')).resolve()
    if not file.is_relative_to(root):
        raise ValueError(f'{page} names a script outside the export: {src}')
    return file


def page_scripts(export, page):
    """The page's first-load scripts as {path: gzipped bytes}."""
    parser = Scripts()
    html = (export / page).read_text(encoding='utf-8')
    if '</html>' not in html[-200:]:
        raise ValueError(f'{page} is cut off: no closing </html>')
    parser.feed(html)
    if parser.base:
        raise ValueError(f'{page} sets <base>, so its script paths may load from another origin')
    if not parser.paths:
        raise ValueError(f'{page} names no scripts: not a page of the export')
    files = {export_file(export, page, src) for src in parser.paths}
    root = export.resolve()
    return {file.relative_to(root).as_posix(): len(gzip.compress(file.read_bytes(), compresslevel=9, mtime=0)) for file in files}


def main(argv):
    export = Path(argv[1] if len(argv) > 1 else 'out')
    over = False
    for page, limit in BUDGETS.items():
        try:
            sizes = page_scripts(export, page)
        except (OSError, ValueError) as error:
            print(f'::error::page JavaScript budget: {error}')
            return 1
        total = sum(sizes.values()) / 1024
        print(f'{page}: {total:.0f} KiB of {limit} KiB in {len(sizes)} scripts')
        if total > limit:
            over = True
            print(f'::error::{page} loads {total:.0f} KiB of JavaScript, over its {limit} KiB budget (scripts/ci/page-js-budget.py)')
            for path, size in sorted(sizes.items(), key=lambda item: -item[1])[:5]:
                print(f'  {size / 1024:.0f} KiB {path}')
    return 1 if over else 0


if __name__ == '__main__':
    sys.exit(main(sys.argv))
