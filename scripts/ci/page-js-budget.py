#!/usr/bin/env python3
"""Limit the JavaScript three pages load first, in the static export.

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

# KiB, about 5 % above the sizes of 10 December 2026 (329, 784 and 2050). Over
# the limit, look first for an import that moved a whole feature onto every
# page: app/not-found.tsx, app/layout.tsx and the top bar are on all of them.
# Raise a limit only for something the first view needs.
BUDGETS = {'login.html': 345, 'index.html': 825, 'chat.html': 2150}


class Scripts(HTMLParser):
    def __init__(self):
        super().__init__()
        self.paths = set()

    def handle_starttag(self, tag, attrs):
        attrs = dict(attrs)
        if tag == 'script' and attrs.get('src') and 'nomodule' not in attrs:
            self.paths.add(unquote(urlsplit(attrs['src']).path).lstrip('/'))


def page_scripts(export, page):
    """The page's first-load scripts as {path: gzipped bytes}."""
    parser = Scripts()
    html = (export / page).read_text(encoding='utf-8')
    if '</html>' not in html[-200:]:
        raise ValueError(f'{page} is cut off: no closing </html>')
    parser.feed(html)
    if not parser.paths:
        raise ValueError(f'{page} names no scripts: not a page of the export')
    return {path: len(gzip.compress((export / path).read_bytes(), compresslevel=9, mtime=0)) for path in parser.paths}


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
