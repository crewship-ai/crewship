#!/usr/bin/env python3
"""Build the Word and Sheet packages published with a Crewship release (#5315).

Reads tools/craft-components/components.json and writes, per application,
crewship-craft-<application>.craftpkg: a tar of a WASI document engine, a
browser editor bundle and license notices, every file zstd-compressed and
pinned by the SHA-256 of its decompressed bytes in manifest.json. It also
writes catalog.txt, the pins the release binary is built with
("<application>=<version>=<sha256 of manifest.json>", comma separated).
Qualification metadata in qualification.json describes this exact set of packages,
including when a pin mismatch stops the build. Its digest is printed for review.
Crewship downloads a package when an administrator turns the application on
and accepts it only if its manifest matches that pin. Nothing outside the
build directory and the output directory is touched.
"""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import io
import shutil
import subprocess
import sys
import tarfile
import tempfile
import tomllib

ROOT = Path(__file__).resolve().parents[1]
RECIPE = ROOT / 'tools/craft-components'
CANDIDATE = RECIPE / 'candidate'
CANDIDATE_OUTPUT = ROOT / 'build/craft-candidate'
# Applications being prepared: in neither the release nor the candidate recipe.
PREVIEW = RECIPE / 'preview'
PREVIEW_OUTPUT = ROOT / 'build/craft-preview'
OUTPUT = ROOT / 'build/craft-components/dist'
# One directory per release application built on its own (--application, --assemble).
PARTS = ROOT / 'build/craft-parts'
# The pins this recipe is expected to produce. A build that produces others
# fails: the recipe changed without its pins, or the build is not
# reproducible. Reviewers see a pin change in the diff.
EXPECTED = ROOT / 'tools/craft-components/catalog.txt'
SCHEMA_VERSION = 2
sys.path.insert(0, str(ROOT / 'scripts'))

# Reuse the verified tool download and pinned-source helpers of the Mooring
# recipe instead of a second implementation of the same checks.
import importlib.util  # noqa: E402

_spec = importlib.util.spec_from_file_location('mooring_runtime', ROOT / 'scripts/build-mooring-runtime.py')
mooring = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(mooring)

HEX40 = re.compile(r'[0-9a-f]{40}')
HEX64 = re.compile(r'[0-9a-f]{64}')
MAX_EDITOR_BYTES = 128 * 1024 * 1024  # editororigin's bundle limit (maxBundleBytes)


def sha256_bytes(raw):
    return hashlib.sha256(raw).hexdigest()


def run(args, cwd=ROOT, env=None, capture=False):
    args = [str(a) for a in args]
    if capture:
        return subprocess.check_output(args, cwd=cwd, env=env)
    subprocess.run(args, cwd=cwd, env=env, check=True)
    return None


def load_recipe(directory=RECIPE):
    recipe = json.loads((directory / 'components.json').read_text())
    if recipe.get('schema_version') != 1:
        raise ValueError('unsupported components.json')
    if not HEX40.fullmatch(recipe['fonts']['commit']):
        raise ValueError('fonts must be pinned to a commit')
    if any('fonts_commit' in c and not HEX40.fullmatch(str(c['fonts_commit'])) for c in recipe['components']):
        raise ValueError('a component fonts_commit must be a full commit id')
    seen = set()
    for c in recipe['components']:
        if c['application'] not in known_applications(directory) or c['application'] in seen:
            raise ValueError('unknown or repeated application')
        seen.add(c['application'])
        if not HEX40.fullmatch(c['commit']) or not HEX64.fullmatch(c['patch_sha256']):
            raise ValueError(c['application'] + ': commit and patch must be pinned')
        if sha256_bytes((directory / c['patch']).read_bytes()) != c['patch_sha256']:
            raise ValueError(c['application'] + ': patch does not match its pin')
        document_format(c)
    return recipe


# The bundled applications (internal/craftapps/registry.go). A file application keeps its own
# native file as each version and is hosted through crewship-host.js (FILE_APPLICATIONS).
APPLICATIONS = ('wordcraft', 'gridcraft', 'pdfcraft', 'cadcraft', 'figcraft')
PREVIEW_APPLICATIONS = ('deckcraft',)
FILE_APPLICATIONS = ('pdfcraft', 'cadcraft', 'figcraft') + PREVIEW_APPLICATIONS
HOST_BRIDGE = RECIPE / 'crewship-host.js'
# A second script for an application whose document can be presented as a slide show. It is its own
# file, so the bundles of the other applications stay as they are.
SHOW_BRIDGES = {'deckcraft': PREVIEW / 'deckcraft-show.js'}


def known_applications(directory):
    """The applications a recipe may name; a preview never enters the release or the candidate."""
    return PREVIEW_APPLICATIONS if directory == PREVIEW else APPLICATIONS


def document_format(c):
    """The manifest field telling the server how a component's documents are stored: a Sheet
    whose editor and engine keep the xlsx/xlsm file as the document says "workbook", a file
    application says "file". A component without it keeps native documents, as every package
    before it did."""
    if c['application'] in FILE_APPLICATIONS:
        if c.get('document_format') != 'file':
            raise ValueError(c['application'] + ': a file application needs document_format "file"')
        return {'document_format': 'file'}
    if 'document_format' not in c:
        return {}
    if c['application'] != 'gridcraft' or c['document_format'] != 'workbook':
        raise ValueError(c['application'] + ': unknown document_format')
    return {'document_format': c['document_format']}


def web_profile(c):
    """The Cargo profile of the editor build: release, or the component's own web profile."""
    profile = c.get('web_profile', 'release')
    if not re.fullmatch(r'[a-z][a-z0-9-]{0,31}', profile):
        raise ValueError(c['application'] + ': invalid web_profile')
    return profile


def rust_env(rust_bin, version, targets):
    rustc, cargo = Path(rust_bin) / 'rustc', Path(rust_bin) / 'cargo'
    if not rustc.is_file() or not cargo.is_file():
        raise ValueError('--rust-bin must contain rustc and cargo')
    actual = run([rustc, '--version'], capture=True).decode().split()
    if len(actual) < 2 or actual[1] != version:
        raise ValueError(f'Rust {version} required, found {" ".join(actual)}')
    env = {k: v for k, v in os.environ.items() if not k.startswith(('CARGO_TARGET_', 'RUSTFLAGS', 'CARGO_BUILD_'))}
    env['PATH'] = str(rust_bin) + os.pathsep + '/usr/bin:/bin'
    env['RUSTC'] = str(rustc)
    for target in targets:
        libdir = Path(run([rustc, '--print', 'target-libdir', '--target', target], capture=True).decode().strip())
        if not any(libdir.glob('libcore-*.rlib')):
            raise ValueError(f'Rust target {target} is not installed for {rustc}')
    return cargo, env, ' '.join(actual)


def compress(raw, destination):
    destination.parent.mkdir(parents=True, exist_ok=True)
    # Level 19 keeps the default 8 MiB window, which every zstd decoder accepts.
    compressed = subprocess.run(['zstd', '-19', '-q', '-c', '--no-progress'], input=raw, check=True, capture_output=True).stdout
    destination.write_bytes(compressed)
    return compressed


def add_file(stage, relative, raw):
    """Compresses raw into stage/relative.zst and returns its manifest entry."""
    if not raw:
        raise ValueError(relative + ' is empty')
    compress(raw, stage / (relative + '.zst'))
    return {'path': relative + '.zst', 'sha256': sha256_bytes(raw), 'size': len(raw)}


def fetch_source(c, temp, directory=RECIPE):
    source = temp / (c['application'] + '-src')
    mooring.pinned_git(c['repository'], c['commit'], source)
    run(['git', '-C', source, 'checkout', '--quiet', 'FETCH_HEAD'], env=mooring.git_environment())
    run(['git', '-C', source, 'apply', '--whitespace=nowarn', directory / c['patch']], env=mooring.git_environment())
    return source


def component_fonts_commit(recipe, c):
    """The craft-fonts commit a component builds with: its own pin when its
    release needs newer faces (FigCraft's web build requires Inter), else the
    recipe's."""
    return c.get('fonts_commit') or recipe['fonts']['commit']


def fetch_fonts(recipe, temp, commit=None):
    commit = commit or recipe['fonts']['commit']
    fonts = temp / ('craft-fonts' if commit == recipe['fonts']['commit'] else 'craft-fonts-' + commit[:12])
    if (fonts / 'fonts/manifest.txt').is_file():
        return fonts
    mooring.pinned_git(recipe['fonts']['repository'], commit, fonts)
    run(['git', '-C', fonts, 'checkout', '--quiet', 'FETCH_HEAD'], env=mooring.git_environment())
    if not (fonts / 'fonts/manifest.txt').is_file():
        raise ValueError('craft-fonts checkout has no fonts/manifest.txt')
    return fonts


def gridcraft_cargo_env(env):
    ignored = {'CARGO_ENCODED_RUSTFLAGS', 'CARGO_INCREMENTAL', 'RUSTC_WRAPPER', 'RUSTC_WORKSPACE_WRAPPER'}
    env = {k: v for k, v in env.items() if k not in ignored and not k.startswith('CARGO_PROFILE_')}
    env['CARGO_HOME'] = str(Path(env.get('CARGO_HOME') or Path.home() / '.cargo').resolve())
    return env


def remap(env, source, fonts, target_dir, application):
    env = dict(env)
    sources = [(source, '/' + application), (fonts, '/craft-fonts')]
    if application == 'gridcraft':
        # Keep CI's existing dependency paths when Cargo's cache is outside
        # HOME. Put narrower remaps last so they win over HOME.
        pairs = [(Path.home(), '/home'), (env['CARGO_HOME'], '/home/.cargo'), (target_dir, '/target'), *sources]
        env['CARGO_ENCODED_RUSTFLAGS'] = '\x1f'.join(f'--remap-path-prefix={a}={b}' for a, b in pairs)
    else:
        # The published WordCraft pin uses this order.
        pairs = [*sources, (Path.home(), '/home')]
        env['RUSTFLAGS'] = ' '.join(f'--remap-path-prefix={a}={b}' for a, b in pairs)
    return env


def cargo_build(cargo, source, env, target_dir, target, package, artifacts, profile='release'):
    args = [str(cargo), 'build', '--release' if profile == 'release' else '--profile=' + profile, '--locked', '--target', target, '-p', package]
    if artifacts is None:
        run(args, cwd=source, env=env)
        return
    target_output = target_dir / target
    compiled = set()
    args.append('--message-format=json-render-diagnostics')
    with subprocess.Popen(args, cwd=source, env=env, stdout=subprocess.PIPE, text=True, encoding='utf-8') as proc:
        for line in proc.stdout:
            try:
                message = json.loads(line)
            except ValueError:
                print(line, end='', flush=True)
                continue
            if message.get('reason') == 'compiler-message':
                rendered = message['message'].get('rendered')
                if rendered:
                    print(rendered, end='', file=sys.stderr, flush=True)
            if (message.get('reason') == 'compiler-artifact' and
                    not {'custom-build', 'proc-macro'}.intersection(message['target']['kind']) and
                    any(Path(name).is_relative_to(target_output) for name in message['filenames'])):
                compiled.add(message['package_id'])
        if proc.wait() != 0:
            raise subprocess.CalledProcessError(proc.returncode, args)
    if not compiled:
        raise ValueError(f'{package}: Cargo reported no artifacts for {target}')
    artifacts[target] = compiled


def build_engine(c, source, fonts, cargo, env, target_dir, artifacts):
    env = remap(env, source, fonts, target_dir, c['application'])
    env.update(CARGO_TARGET_DIR=str(target_dir), CRAFT_FONTS_DIR=str(fonts), CRAFT_FONTS_REQUIRED='1')
    # The build identity the engine reports with --version: the pinned source and its patch.
    env.update(CRAFT_SOURCE_COMMIT=c['commit'], CRAFT_PATCH_SHA256=c['patch_sha256'])
    cargo_build(cargo, source, env, target_dir, 'wasm32-wasip1', c['cli_package'], artifacts)
    module = target_dir / 'wasm32-wasip1/release' / (c['cli_package'] + '.wasm')
    raw = module.read_bytes()
    if raw[:4] != b'\0asm':
        raise ValueError(c['application'] + ': engine is not a WebAssembly module')
    return raw


def editor_options(c):
    profile = {'profile': 'release'}
    if c['application'] == 'wordcraft':
        # Keep the full document engine within the editor origin budget.
        profile['rust_opt_level'] = 'z'
    if web_profile(c) != 'release':
        profile['cargo_profile'] = web_profile(c)
    return profile


def compile_editor(c, source, fonts, cargo, env, target_dir, artifacts):
    app, package = c['application'], c['web_package']
    env = remap(env, source, fonts, target_dir, app)
    env.update(CARGO_TARGET_DIR=str(target_dir), CRAFT_FONTS_DIR=str(fonts),
               CRAFT_SOURCE_COMMIT=c['commit'], CRAFT_PATCH_SHA256=c['patch_sha256'])
    profile = editor_options(c)
    if 'rust_opt_level' in profile:
        env['CARGO_PROFILE_RELEASE_OPT_LEVEL'] = profile['rust_opt_level']
    cargo_profile = web_profile(c)
    cargo_build(cargo, source, env, target_dir, 'wasm32-unknown-unknown', package, artifacts, cargo_profile)
    return target_dir / 'wasm32-unknown-unknown' / cargo_profile / (package + '.wasm')


def build_editor(c, source, fonts, raw_wasm, bindgen, binaryen, temp, rustc_version, bindgen_version):
    app, package = c['application'], c['web_package']
    profile = editor_options(c)
    out = temp / (app + '-web')
    print(f'{app}: Rust editor WASM {raw_wasm.stat().st_size} bytes', flush=True)
    run([bindgen / 'wasm-bindgen', raw_wasm,
         '--target', 'web', '--weak-refs', '--no-typescript', '--out-name', package, '--out-dir', out])
    wasm = out / (package + '_bg.wasm')
    print(f'{app}: wasm-bindgen editor WASM {wasm.stat().st_size} bytes', flush=True)
    optimized = out / (package + '_bg.opt.wasm')
    run([binaryen / 'bin/wasm-opt', '-Oz', '--all-features', wasm, '-o', optimized])
    optimized.replace(wasm)
    html = (source / 'apps' / package / 'index.html').read_text()
    file_app = app in FILE_APPLICATIONS
    if file_app:
        # The editor origin runs no workers (worker-src 'none'): a worker bundle (PdfCraft's OCR)
        # is left out, and the app reports that feature unavailable.
        html, workers = re.subn(r'[ \t]*(<!--[^\n]*-->\n[ \t]*)?<link data-trunk rel="rust"[^\n]*data-type="worker"[^\n]*\n', '', html)
        bridge = f'<script defer src="./crewship-host.js" data-app="{app}"></script>'
        shutil.copyfile(HOST_BRIDGE, out / 'crewship-host.js')
        if app in SHOW_BRIDGES:
            # First: in a view-only editor crewship-host.js stops the keys that turn slides.
            bridge = f'<script defer src="./{SHOW_BRIDGES[app].name}"></script>' + bridge
            shutil.copyfile(SHOW_BRIDGES[app], out / SHOW_BRIDGES[app].name)
    else:
        bridge = ''
    icon = f'{app}.ico'
    html, icons = re.subn(r'[ \t]*<link data-trunk rel="icon"[^\n]*\n', f'  <link rel="icon" href="./{icon}" />\n', html)
    html, rusts = re.subn(r'([ \t]*)<link data-trunk rel="rust"[^\n]*\n',
                          lambda m: (m.group(1) + bridge + '\n' if bridge else '') +
                          f'{m.group(1)}<script type="module">import init from "./{package}.js";await init();</script>\n', html)
    if icons != (0 if file_app else 1) or rusts != 1 or 'data-trunk' in html:
        raise ValueError(app + ': unexpected editor index.html')
    if file_app and html.count('<canvas') != 1:
        raise ValueError(app + ': the editor page must hold exactly one canvas')
    (out / 'index.html').write_text(html)
    if icons:
        shutil.copyfile(source / 'assets/app-icon' / icon, out / icon)
    assets = [p for p in sorted(out.rglob('*')) if p.is_file()]
    sizes = {str(p.relative_to(out)): p.stat().st_size for p in assets}
    for name, size in sizes.items():
        print(f'{app}: editor asset {name} {size} bytes', flush=True)
    decoded_size = sum(sizes.values())
    print(f'{app}: decoded editor bundle {decoded_size} bytes (limit {MAX_EDITOR_BYTES})', flush=True)
    if decoded_size > MAX_EDITOR_BYTES:
        raise ValueError(f'{app}: editor bundle exceeds the editor origin limit by {decoded_size - MAX_EDITOR_BYTES} bytes')
    files = {str(p.relative_to(out)): sha256_bytes(p.read_bytes()) for p in assets}
    lock = sha256_bytes((source / 'Cargo.lock').read_bytes())
    manifest = json.dumps({'files': files, 'source_commit': c['commit'], 'toolchain': {
        'cargo_lock_sha256': lock, 'fonts_commit': fonts_commit(fonts), 'patch_sha256': c['patch_sha256'],
        **profile, 'rustc': rustc_version, 'wasm_bindgen': bindgen_version}}, indent=2, sort_keys=True) + '\n'
    (out / 'manifest.json').write_text(manifest)
    return out, sha256_bytes(manifest.encode())


def fonts_commit(fonts):
    return run(['git', '-C', fonts, 'rev-parse', 'HEAD'], capture=True, env=mooring.git_environment()).decode().strip()


def crate_inventory(c, source, cargo, env, artifacts=None):
    """The runtime crates of each target with their declared licenses."""
    crates = {}
    # metadata resolves the whole lock file, more than the build fetched: fetch
    # it once (--locked, checksums from Cargo.lock), then read it offline.
    run([cargo, 'fetch', '--locked'], cwd=source, env=env)
    for target, root in [('wasm32-wasip1', c['cli_package']), ('wasm32-unknown-unknown', c['web_package'])]:
        meta = json.loads(run([cargo, 'metadata', '--locked', '--offline', '--format-version', '1',
                               '--filter-platform', target], cwd=source, env=env, capture=True))
        packages = {p['id']: p for p in meta['packages']}
        if artifacts is not None:
            seen = artifacts[target]
            if not seen <= packages.keys() or not any(packages[pid]['name'] == root for pid in seen):
                raise ValueError(f'{root}: Cargo artifact evidence does not match the {target} metadata')
            print(f"{root} {target} target crates: " +
                  ', '.join(sorted(f"{packages[pid]['name']}@{packages[pid]['version']}" for pid in seen)), flush=True)
        else:
            # Keep the already-published Sheet inventory until its recipe is requalified.
            nodes = {n['id']: n for n in meta['resolve']['nodes']}
            roots = [p['id'] for p in meta['packages'] if p['name'] in (c['cli_package'], c['web_package'])]
            stack, seen = list(roots), set()
            while stack:
                pid = stack.pop()
                if pid in seen:
                    continue
                seen.add(pid)
                for dep in nodes[pid]['deps']:
                    if any(k['kind'] in (None, 'normal') for k in dep['dep_kinds']):
                        stack.append(dep['pkg'])
        for pid in seen:
            p = packages[pid]
            if not p.get('license') and not p.get('license_file'):
                raise ValueError(f'{p["name"]} {p["version"]} declares no license')
            crates[(p['name'], p['version'])] = p.get('license') or ('see ' + p['license_file'])
    return [{'name': n, 'version': v, 'license': l} for (n, v), l in sorted(crates.items())]


# Licenses a crate may be distributed under in a package. An expression passes
# when the OR/AND tree can be satisfied with these alone; anything else, an
# unknown identifier or a crate that names only a license file, stops the
# build. Copyleft is never chosen: "Apache-2.0 OR GPL-2.0-only" passes through
# Apache-2.0, "GPL-2.0-only" alone does not.
ALLOWED_LICENSES = frozenset({
    '0BSD', 'Apache-2.0', 'BSD-2-Clause', 'BSD-3-Clause', 'BSL-1.0', 'CC0-1.0', 'ISC', 'MIT', 'MIT-0',
    'OFL-1.1', 'Ubuntu-font-1.0', 'Unicode-3.0', 'Unicode-DFS-2016', 'Unlicense', 'Zlib',
})
ALLOWED_EXCEPTIONS = frozenset({'LLVM-exception'})


def license_allowed(expression):
    """Whether an SPDX expression (Cargo's legacy "A/B" included) is satisfiable."""
    if not expression or not re.fullmatch(r'[A-Za-z0-9.+()/ -]+', expression):
        return False
    tokens = re.findall(r'\(|\)|[A-Za-z0-9.+-]+', re.sub(r'\s*/\s*', ' OR ', expression))
    pos = 0

    def peek():
        return tokens[pos] if pos < len(tokens) else None

    def take(expected=None):
        nonlocal pos
        tok = peek()
        if tok is None or (expected and tok != expected):
            raise ValueError(expression)
        pos += 1
        return tok

    def factor():
        if peek() == '(':
            take('(')
            value = disjunction()
            take(')')
            return value
        name = take()
        if name in ('AND', 'OR', 'WITH', ')'):
            raise ValueError(expression)
        ok = name in ALLOWED_LICENSES
        if peek() == 'WITH':
            take('WITH')
            ok = ok and take() in ALLOWED_EXCEPTIONS
        return ok

    def conjunction():
        value = factor()
        while peek() == 'AND':
            take('AND')
            value = factor() and value
        return value

    def disjunction():
        value = conjunction()
        while peek() == 'OR':
            take('OR')
            value = conjunction() or value
        return value

    try:
        value = disjunction()
        return value and pos == len(tokens)
    except ValueError:
        return False


JPEG_071_LICENSE = {
    'name': 'jpeg-encoder',
    'version': '0.7.1',
    'license': '(MIT OR Apache-2.0) AND IJG',
}
JPEG_071_LOCK_PIN = {
    'name': JPEG_071_LICENSE['name'],
    'version': JPEG_071_LICENSE['version'],
    'source': 'registry+https://github.com/rust-lang/crates.io-index',
    'checksum': 'a0370574b86f7eca156b9f298392b5e69a23f8c86f3f865add60bbc2e79467a6',
}


REGISTRY = 'registry+https://github.com/rust-lang/crates.io-index'


def _exception(application, name, version, license, checksum, folder, files):
    return (application, {'name': name, 'version': version, 'license': license},
            {'name': name, 'version': version, 'source': REGISTRY, 'checksum': checksum}, folder, files)


# Crates outside ALLOWED_LICENSES that a package may still carry, each named by
# application, exact crate and Cargo.lock entry, so another version, source or
# application still stops. The package carries the crate's notices.
#  - jpeg-encoder (IJG): the IJG notice obliges an acknowledgement.
#  - imbl (MPL-2.0+, FigCraft's document model): unmodified, file-level
#    copyleft; the package carries the license and where its source is.
#    Approved by the owner on 10 Dec 2026 for exactly these pinned versions.
LICENSE_EXCEPTIONS = [
    ('wordcraft', JPEG_071_LICENSE, JPEG_071_LOCK_PIN, 'jpeg-encoder-0.7.1',
     ('ATTRIBUTION.md', 'LICENSE-IJG', 'LICENSE-MIT')),
    ('cadcraft', JPEG_071_LICENSE, JPEG_071_LOCK_PIN, 'jpeg-encoder-0.7.1',
     ('ATTRIBUTION.md', 'LICENSE-IJG', 'LICENSE-MIT')),
    _exception('figcraft', 'jpeg-encoder', '0.7.1', '(MIT OR Apache-2.0) AND IJG',
               'a0370574b86f7eca156b9f298392b5e69a23f8c86f3f865add60bbc2e79467a6',
               'figcraft-jpeg-encoder-0.7.1', ('ATTRIBUTION.md', 'LICENSE-IJG', 'LICENSE-MIT')),
    _exception('figcraft', 'imbl', '7.0.2', 'MPL-2.0+',
               '46bad832b9b463ed9398b8506488cc2e3b897a9d44f13af115f382aac71f4fec',
               'imbl-7.0.2', ('LICENCE.md', 'SOURCE.md')),
    _exception('figcraft', 'imbl-sized-chunks', '0.2.0', 'MPL-2.0+',
               '2a0813be332553f857953298749fa19549e8b61b80589757c29b4e2a804fa9c6',
               'imbl-sized-chunks-0.2.0', ('LICENCE.md', 'SOURCE.md')),
    _exception('pdfcraft', 'jpeg-encoder', '0.6.1', '(MIT OR Apache-2.0) AND IJG',
               'b454d911ac55068f53495488d8ccd0646eaa540c033a28ee15b07838afafb01f', 'pdfcraft-jpeg-encoder-0.6.1',
               ('ATTRIBUTION.md', 'IJG-NOTICE.txt', 'SIMD-NOTICE.txt', 'LICENSE-MIT', 'LICENSE-APACHE', 'SOURCE.json')),
    # The Mozilla root certificate data PdfCraft's signature check trusts (permissive data license).
    _exception('pdfcraft', 'webpki-root-certs', '1.0.10', 'CDLA-Permissive-2.0',
               '58ec80e73fd8baf57bf0d9615554c75348bda990d6d5bbeab964dd068319fecb',
               'pdfcraft-webpki-root-certs-1.0.10', ('LICENSE', 'SOURCE.md')),
    _exception('pdfcraft', 'webpki-roots', '1.0.11', 'CDLA-Permissive-2.0',
               'f5f280bbb2b287bc8e7de7e3852945a0ff50d1bbcb5ed42b6c7a568c546df171',
               'pdfcraft-webpki-roots-1.0.11', ('LICENSE', 'SOURCE.md')),
]


# The candidate recipe equals the release now. A candidate crate that the release
# does not carry gets its exception here, not in the list above.
CANDIDATE_LICENSES = LICENSE_EXCEPTIONS


# DeckCraft reads the sound of a presentation with Symphonia (MPL-2.0, unmodified,
# file-level copyleft). The package carries the license and where the source of
# every crate is. Approved by the owner on 23 Dec 2026 for DeckCraft's MPL-2.0
# crates, so for exactly these pinned versions and no other license.
# colored and option-ext are in Cargo.lock too; they reach the package, and their
# notices with them, only when a WebAssembly target really links them.
DECK_SYMPHONIA = {
    'symphonia':
        '5773a4c030a19d9bfaa090f49746ff35c75dfddfa700df7a5939d5e076a57039',
    'symphonia-bundle-flac':
        'c91565e180aea25d9b80a910c546802526ffd0072d0b8974e3ebe59b686c9976',
    'symphonia-bundle-mp3':
        '4872dd6bb56bf5eac799e3e957aa1981086c3e613b27e0ac23b176054f7c57ed',
    'symphonia-codec-aac':
        '4c263845aa86881416849c1729a54c7f55164f8b96111dba59de46849e73a790',
    'symphonia-codec-adpcm':
        '2dddc50e2bbea4cfe027441eece77c46b9f319748605ab8f3443350129ddd07f',
    'symphonia-codec-alac':
        '8413fa754942ac16a73634c9dfd1500ed5c61430956b33728567f667fdd393ab',
    'symphonia-codec-pcm':
        '4e89d716c01541ad3ebe7c91ce4c8d38a7cf266a3f7b2f090b108fb0cb031d95',
    'symphonia-codec-vorbis':
        'f025837c309cd69ffef572750b4a2257b59552c5399a5e49707cc5b1b85d1c73',
    'symphonia-core':
        'ea00cc4f79b7f6bb7ff87eddc065a1066f3a43fe1875979056672c9ef948c2af',
    'symphonia-format-caf':
        'b8faf379316b6b6e6bbc274d00e7a592e0d63ff1a7e182ce8ba25e24edd3d096',
    'symphonia-format-isomp4':
        '243739585d11f81daf8dac8d9f3d18cc7898f6c09a259675fc364b382c30e0a5',
    'symphonia-format-mkv':
        '122d786d2c43a49beb6f397551b4a050d8229eaa54c7ddf9ee4b98899b8742d0',
    'symphonia-format-ogg':
        '2b4955c67c1ed3aa8ae8428d04ca8397fbef6a19b2b051e73b5da8b1435639cb',
    'symphonia-format-riff':
        'c2d7c3df0e7d94efb68401d81906eae73c02b40d5ec1a141962c592d0f11a96f',
    'symphonia-metadata':
        '36306ff42b9ffe6e5afc99d49e121e0bd62fe79b9db7b9681d48e29fa19e6b16',
    'symphonia-utils-xiph':
        'ee27c85ab799a338446b68eec77abf42e1a6f1bb490656e121c6e27bfbab9f16',
}
PREVIEW_LICENSES = [
    _exception('deckcraft', name, '0.5.5', 'MPL-2.0', checksum, 'symphonia-0.5.5', ('LICENSE', 'SOURCE.md'))
    for name, checksum in DECK_SYMPHONIA.items()
] + [
    _exception('deckcraft', 'colored', '2.2.0', 'MPL-2.0',
               '117725a109d387c937a1533ce01b450cbde6b88abceea8473c4d7a85853cda3c',
               'colored-2.2.0', ('LICENSE', 'SOURCE.md')),
    _exception('deckcraft', 'option-ext', '0.2.0', 'MPL-2.0',
               '04744f49eae99ab78e0d5c0b603ab218f515ea8cfe5a456d7629ad883a3b6e7d',
               'option-ext-0.2.0', ('LICENSE.txt', 'SOURCE.md')),
]


def check_licenses(crates, application=None, lock_path=None, directory=RECIPE):
    exceptions = {CANDIDATE: CANDIDATE_LICENSES, PREVIEW: PREVIEW_LICENSES}.get(directory, LICENSE_EXCEPTIONS)
    notices = {}
    refused = []
    packages = None
    for crate in crates:
        if license_allowed(crate['license']):
            continue
        exception = next((e for e in exceptions if e[0] == application and e[1] == crate), None)
        if exception and lock_path is not None:
            _, _, lock_pin, folder, files = exception
            if packages is None:
                packages = tomllib.loads(lock_path.read_text())['package']
            # The lock entry's identity; its dependency list is not part of the pin.
            matches = [{k: p.get(k) for k in lock_pin} for p in packages
                       if p['name'] == crate['name'] and p['version'] == crate['version']]
            if matches == [lock_pin]:
                source = directory / 'notices' / folder
                if directory == CANDIDATE and not source.exists():
                    source = RECIPE / 'notices' / folder
                notices.update({f'{folder}/{name}': (source / name).read_bytes() for name in files})
                continue
        refused.append(f'{crate["name"]} {crate["version"]}: {crate["license"]}')
    if refused:
        raise ValueError('crates under a license the packages may not carry:\n  ' + '\n  '.join(refused))
    return notices


def sbom(component, crates, fonts_repository, fonts_commit_id):
    """A CycloneDX 1.5 inventory of what the package is built from. It is
    deterministic (no timestamp, no serial number), so it is covered by the
    package's pin like every other file."""
    app, version = component['application'], component['version']
    return json.dumps({
        'bomFormat': 'CycloneDX', 'specVersion': '1.5', 'version': 1,
        'metadata': {'component': {
            'type': 'application', 'bom-ref': app, 'name': app, 'version': version,
            'licenses': [{'expression': component['licenses'][0]['spdx']}],
            'externalReferences': [{'type': 'vcs', 'url': component['source']['repository'] + '@' + component['source']['commit']}]}},
        'components': [
            {'type': 'library', 'bom-ref': f'pkg:cargo/{c["name"]}@{c["version"]}', 'name': c['name'], 'version': c['version'],
             'purl': f'pkg:cargo/{c["name"]}@{c["version"]}', 'licenses': [{'expression': re.sub(r'\s*/\s*', ' OR ', c['license'])}]}
            for c in crates] + [
            {'type': 'data', 'bom-ref': 'craft-fonts', 'name': 'craft-fonts', 'version': fonts_commit_id,
             'licenses': [{'expression': 'OFL-1.1'}],
             'externalReferences': [{'type': 'vcs', 'url': fonts_repository.removesuffix('.git') + '@' + fonts_commit_id}]}],
    }, indent=1, sort_keys=True).encode() + b'\n'


def font_notices(fonts):
    names = [p for p in sorted((fonts / 'fonts').rglob('*')) if p.is_file() and re.search(r'(OFL|LICEN[CS]E|COPYING)', p.name, re.I)]
    check_font_licenses({str(p.relative_to(fonts)): p.read_bytes() for p in names})
    return {str(p.relative_to(fonts)): p.read_bytes() for p in names}


def check_font_licenses(notices):
    """The package and its SBOM declare the fonts as OFL-1.1; every font
    license text must be the SIL Open Font License 1.1, or the build stops."""
    if not notices:
        raise ValueError('the fonts carry no license text')
    for name, raw in notices.items():
        text = raw.decode('utf-8', 'replace')
        if 'SIL OPEN FONT LICENSE' not in text.upper() or 'Version 1.1' not in text:
            raise ValueError(f'{name} is not the SIL Open Font License 1.1')


def asset_name(app):
    return f'crewship-craft-{app}.craftpkg'


def write_package(stage, component, toolchain, out):
    """Writes one application's package deterministically and returns the exact manifest bytes."""
    manifest = (json.dumps({'schema_version': SCHEMA_VERSION, 'toolchain': toolchain, 'component': component},
                           indent=2) + '\n').encode()
    files = [component['engine']] + component['editor']['files'] + component['notices']
    out.mkdir(parents=True, exist_ok=True)
    target = out / asset_name(component['application'])
    with tarfile.open(target, 'w', format=tarfile.PAX_FORMAT) as tar:
        def add(name, raw):
            info = tarfile.TarInfo(name)
            info.size, info.mode, info.mtime, info.uid, info.gid, info.uname, info.gname = len(raw), 0o644, 0, 0, 0, '', ''
            tar.addfile(info, io.BytesIO(raw))
        add('manifest.json', manifest)
        for f in sorted(files, key=lambda f: f['path']):
            add(f['path'], (stage / f['path']).read_bytes())
    return manifest


def write_catalog(out, recipe, manifests, known=APPLICATIONS):
    """Derive both catalogs from the same package manifest bytes before checking expected pins."""
    recipes = {c['application']: c for c in recipe['components']}
    if not recipes or len(recipes) != len(recipe['components']) or not recipes.keys() <= set(known):
        raise ValueError('qualification requires unique recipes for known Craft applications')
    entries = {}
    for raw in manifests:
        manifest = json.loads(raw)
        c = manifest['component']
        app = c['application']
        if manifest['schema_version'] != SCHEMA_VERSION or app not in recipes or app in entries:
            raise ValueError('invalid or duplicate Craft manifest')
        r = recipes[app]
        source = c['source']
        if (source['commit'] != r['commit'] or c['engine_revision'] != r['commit']
                or source['patch_sha256'] != r['patch_sha256']
                or source['repository'] != r['repository'].removesuffix('.git')
                or r['cli_package'] != app + '-cli'):
            raise ValueError(app + ': manifest and recipe disagree')
        editor = c['editor']
        digest = editor['digest']
        path = f'{app}/editor/{digest}/manifest.json.zst'
        if (not HEX64.fullmatch(c['engine']['sha256']) or not HEX64.fullmatch(digest)
                or [f['sha256'] for f in editor['files'] if f['path'] == path] != [digest]):
            raise ValueError(app + ': invalid engine or editor digest')
        entries[app] = {
            'application': app, 'version': c['version'], 'manifest_sha256': sha256_bytes(raw),
            'engine_sha256': c['engine']['sha256'], 'editor_sha256': digest,
            'patch_sha256': source['patch_sha256'], 'source_commit': source['commit'],
            'cli_package': r['cli_package'],
        }
    if entries.keys() != recipes.keys():
        raise ValueError('qualification requires all Craft packages')
    ordered = [entries[app] for app in sorted(entries)]
    # Host compatibility levels are explicit, independent of package and manifest versions.
    report = {'schema_version': 1, 'protocol': 1, 'engine_abi': 1, 'components': ordered}
    data = (json.dumps(report, sort_keys=True, indent=2) + '\n').encode()
    catalog = ','.join(f'{c["application"]}={c["version"]}={c["manifest_sha256"]}' for c in ordered) + '\n'
    (out / 'catalog.txt').write_text(catalog)
    (out / 'qualification.json').write_bytes(data)
    print('qualification.json sha256: ' + sha256_bytes(data), flush=True)
    return catalog


def build(rust_bin, keep, build_dir=None, out=None, update_expected=False):
    catalog = build_packages(rust_bin, keep, build_dir, out, load_recipe(), RECIPE)
    check_expected(catalog, update_expected)


def one_application(recipe, app):
    selected = [c for c in recipe['components'] if c['application'] == app]
    if len(selected) != 1:
        raise ValueError('unknown application: ' + app)
    return dict(recipe, components=selected)


SPLIT_APPS = ('pdfcraft', 'wordcraft')
# Serial archives from the queue and main at 3eb8acb39d, the last one from the
# recipe of 297c5ddbb3. Each reference applies only to its original manifest,
# never to a later package revision.
SERIAL_ARCHIVES = {
    'a9c720de4a112e0756179b0597e604d2715f78c59f9cc0dfbb28c9885b62a21a':
        '667edb35cca425846dfe71fbea0eacb46155d80bec5eb463885f16ce0ce158fd',
    '3b6fff65ff11aa9cbcad9faf03e31b19e0d83f1583874c91d06f3e69549bcf17':
        '60f3755bd9cb085dcc278a82b33e64b247d1609e5413e1dea38e1b6dfb7aa54d',
    'c8d351fea20afd2281ff3d1a58ee89b5289b751fafdf40569126c11be4f4238d':
        '1ca709d3389510e49ad6f74b15098186761111d4a5b20ec2a2064056756b6e16',
}
WASM_TARGETS = ('wasm32-wasip1', 'wasm32-unknown-unknown')
WASM_PARTS = ROOT / 'build/craft-wasm'


def part_inputs(c, source, fonts, rustc_version):
    return {'application': c['application'], 'commit': c['commit'], 'patch': c['patch_sha256'],
            'lock': sha256_bytes((source / 'Cargo.lock').read_bytes()), 'fonts': fonts_commit(fonts),
            'rustc': rustc_version, 'editor': editor_options(c)}


def compile_part(rust_bin, app, target):
    recipe = one_application(load_recipe(), app)
    c, = recipe['components']
    cargo, env, rustc = rust_env(rust_bin, recipe['rust_version'], recipe['targets'])
    root = mooring.confined(ROOT / 'build/craft-components')
    root.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(prefix='craft-', dir=root) as temp:
        source = fetch_source(c, Path(temp))
        fonts = fetch_fonts(recipe, Path(temp), component_fonts_commit(recipe, c))
        artifacts = {} if app == 'wordcraft' else None
        args = (c, source, fonts, cargo, env, root / ('target-' + app), artifacts)
        out = mooring.confined(WASM_PARTS / target)
        out.mkdir(parents=True)
        module = out / 'module.wasm'
        if target == 'wasm32-wasip1':
            module.write_bytes(build_engine(*args))
        else:
            shutil.copyfile(compile_editor(*args), module)
        # Cargo path package IDs include the temporary checkout's absolute URI.
        ids = sorted(pid.replace(source.as_uri(), '{source}') for pid in artifacts[target]) if artifacts else []
        meta = {'inputs': part_inputs(c, source, fonts, rustc), 'target': target,
                'sha256': mooring.digest(module), 'packages': ids}
        (out / 'part.json').write_text(json.dumps(meta, sort_keys=True))


def read_parts(root, inputs, source, artifacts):
    modules = []
    for target in WASM_TARGETS:
        folder = root / target
        module = folder / 'module.wasm'
        if not module.is_file() or not (folder / 'part.json').is_file():
            raise ValueError(f'{target}: missing compilation output')
        meta = json.loads((folder / 'part.json').read_text())
        if meta['inputs'] != inputs or meta['target'] != target or mooring.digest(module) != meta['sha256']:
            raise ValueError(f'{target}: mismatched compilation output')
        if artifacts is not None:
            if not meta['packages']:
                raise ValueError(f'{target}: missing Cargo evidence')
            artifacts[target] = {pid.replace('{source}', source.as_uri()) for pid in meta['packages']}
        modules.append(module)
    return modules


def build_application(rust_bin, app, parts=None):
    """One application of the release recipe, checked against its own pin."""
    # The build root stays the release one, so the package is byte for byte the one a full build writes.
    catalog = build_packages(rust_bin, None, None, PARTS / app, one_application(load_recipe(), app), RECIPE, parts=parts)
    if catalog.strip() not in EXPECTED.read_text().strip().split(','):
        raise SystemExit(f'{app}: the build produced a pin that {EXPECTED} does not hold:\n  built: {catalog.strip()}')
    if parts is not None:
        digest = mooring.digest(PARTS / app / asset_name(app))
        print(f'{app}: joined archive SHA256 {digest}', flush=True)
        reference = SERIAL_ARCHIVES.get(catalog.strip().split('=')[-1])
        if reference and reference != digest:
            raise ValueError(f'{app}: archive differs from serial build')


def part_name(app, source_sha):
    """The directory and CI artifact that carry one application to the assembly of a Crewship commit."""
    return f'craft-package-{app}-{source_sha}'


def assemble(parts, source_sha, out=None):
    """Join the applications built on their own into the release set. It takes exactly one part per
    application, each handed over under source_sha, so parts of two runs never mix. What a package
    holds is proved by the recipe and the committed pins, not by that name: a cached one may come
    from an earlier commit with the same recipe."""
    if not HEX40.fullmatch(source_sha):
        raise ValueError('--source-sha must be a full commit id')
    recipe = load_recipe()
    names = {part_name(c['application'], source_sha): c['application'] for c in recipe['components']}
    found = {p.name for p in parts.iterdir()}
    if found != names.keys():
        raise ValueError(f'parts do not match the recipe: missing {sorted(names.keys() - found)}, unexpected {sorted(found - names.keys())}')
    for name, app in names.items():
        package_manifests(parts / name, one_application(recipe, app))
    out = Path(out).resolve() if out else mooring.confined(OUTPUT)
    if out.exists():
        shutil.rmtree(out)
    out.mkdir(parents=True)
    for name, app in names.items():
        shutil.copyfile(parts / name / asset_name(app), out / asset_name(app))
    catalog = write_catalog(out, recipe, package_manifests(out, recipe))
    check_expected(catalog)
    return catalog


def build_packages(rust_bin, keep, build_dir, out, recipe, directory, *, parts=None):
    config = json.loads((ROOT / 'mooring/build-tools.json').read_text())
    cargo, env, rustc_version = rust_env(rust_bin, recipe['rust_version'], recipe['targets'])
    build_root = Path(build_dir).resolve() if build_dir else mooring.confined(ROOT / 'build/craft-components')
    build_root.mkdir(parents=True, exist_ok=True)
    out = Path(out).resolve() if out else mooring.confined(OUTPUT)
    with tempfile.TemporaryDirectory(prefix='craft-', dir=build_root) as temp:
        temp = Path(temp)
        bindgen = mooring.tool_archive(config['tools']['wasm-bindgen'], temp / 'bindgen')
        binaryen = mooring.tool_archive(config['tools']['binaryen'], temp / 'binaryen')
        fonts = fetch_fonts(recipe, temp)
        stage = temp / 'generated'
        components = []
        for c in recipe['components']:
            app = c['application']
            fonts = fetch_fonts(recipe, temp, component_fonts_commit(recipe, c))
            component_env = gridcraft_cargo_env(env) if app == 'gridcraft' else env
            source = fetch_source(c, temp, directory)
            target_dir = build_root / ('target-' + app)
            version = tomllib.loads((source / 'Cargo.toml').read_text()).get('workspace', {}).get('package', {}).get('version') \
                or tomllib.loads((source / 'apps' / c['cli_package'] / 'Cargo.toml').read_text())['package']['version']
            # CadCraft's workspace metadata includes native TLS roots. Like
            # WordCraft, inventory both actual WASM builds and verify their roots.
            artifacts = {} if app in ('wordcraft', 'cadcraft') else None
            if parts is None:
                args = (c, source, fonts, cargo, component_env, target_dir, artifacts)
                engine = add_file(stage, f'{app}/engine.wasm', build_engine(*args))
                raw_web = compile_editor(*args)
            else:
                inputs = part_inputs(c, source, fonts, rustc_version)
                wasi, web = read_parts(parts, inputs, source, artifacts)
                raw_web = temp / (c['web_package'] + '.wasm')
                shutil.copyfile(web, raw_web)
                engine = add_file(stage, f'{app}/engine.wasm', wasi.read_bytes())
            editor_dir, editor_digest = build_editor(c, source, fonts, raw_web, bindgen, binaryen, temp,
                                                     rustc_version, config['tools']['wasm-bindgen']['version'])
            editor_files = [add_file(stage, f'{app}/editor/{editor_digest}/{p.relative_to(editor_dir)}', p.read_bytes())
                            for p in sorted(editor_dir.rglob('*')) if p.is_file()]
            notices = [add_file(stage, f'{app}/licenses/{name}', (source / name).read_bytes()) for name in c['notices']]
            for name, raw in font_notices(fonts).items():
                notices.append(add_file(stage, f'{app}/licenses/craft-fonts/{name}', raw))
            crates = crate_inventory(c, source, cargo, component_env, artifacts)
            for name, raw in check_licenses(crates, app, source / 'Cargo.lock', directory).items():
                notices.append(add_file(stage, f'{app}/licenses/{name}', raw))
            notices.append(add_file(stage, f'{app}/licenses/crates.json', json.dumps(crates, indent=1).encode() + b'\n'))
            component = {
                'application': app, 'version': f'{version}+{c["commit"][:12]}', 'engine_revision': c['commit'],
                'source': {'repository': c['repository'].removesuffix('.git'), 'commit': c['commit'], 'patch_sha256': c['patch_sha256']},
                'engine': engine, 'editor': {'digest': editor_digest, 'files': editor_files},
                'licenses': [c['license'], {'name': 'craft-fonts', 'spdx': 'OFL-1.1'}], 'notices': notices,
                **document_format(c)}
            notices.append(add_file(stage, f'{app}/licenses/sbom.cdx.json',
                                    sbom(component, crates, recipe['fonts']['repository'], fonts_commit(fonts))))
            components.append(component)
            print(f'{app}: engine {engine["sha256"]} ({engine["size"]} bytes), editor {editor_digest}', flush=True)
        toolchain = f'{rustc_version}; wasm-bindgen {config["tools"]["wasm-bindgen"]["version"]}; binaryen {config["tools"]["binaryen"]["version"]}'
        if out.exists():
            shutil.rmtree(out)
        manifests = [write_package(stage, c, toolchain, out) for c in components]
        catalog = write_catalog(out, recipe, manifests, known_applications(directory))
        if keep:
            shutil.copytree(temp, Path(keep), dirs_exist_ok=False)
    print('Craft packages written to ' + str(out))
    print('catalog: ' + catalog.strip())
    return catalog


def candidate_recipe():
    recipe = load_recipe(CANDIDATE)
    if {c['application'] for c in recipe['components']} != set(APPLICATIONS):
        raise ValueError('candidate must include all five Craft applications')
    return recipe


def build_candidate(rust_bin, app):
    # Preserve the release build root so remapped source paths stay identical.
    build_packages(rust_bin, None, None, CANDIDATE_OUTPUT / app, one_application(candidate_recipe(), app), CANDIDATE)


def build_preview(rust_bin, app):
    build_packages(rust_bin, None, None, PREVIEW_OUTPUT / app, one_application(load_recipe(PREVIEW), app), PREVIEW)


def package_manifests(directory, recipe, metadata=()):
    expected = {asset_name(c['application']) for c in recipe['components']}
    if {p.name for p in directory.iterdir()} != expected.union(metadata):
        raise ValueError('packages do not match the recipe')
    manifests = []
    for name in sorted(expected):
        with tarfile.open(directory / name, 'r:') as tar:
            entry = tar.next()
            if not entry or entry.name != 'manifest.json' or not entry.isfile() or entry.size > 16 << 20:
                raise ValueError('missing or oversized Craft manifest')
            raw = tar.extractfile(entry).read()
            if asset_name(json.loads(raw)['component']['application']) != name:
                raise ValueError('candidate archive name disagrees with manifest')
            manifests.append(raw)
    return manifests


def assemble_candidate(directory):
    recipe = candidate_recipe()
    return write_catalog(directory, recipe, package_manifests(directory, recipe))


def verify_packages(directory):
    """Check both catalogs against the exact release or the entire candidate recipe."""
    metadata = ('catalog.txt', 'qualification.json')
    recipe = load_recipe() if (directory / 'catalog.txt').read_bytes() == EXPECTED.read_bytes() else candidate_recipe()
    manifests = package_manifests(directory, recipe, metadata)
    with tempfile.TemporaryDirectory() as tmp:
        write_catalog(Path(tmp), recipe, manifests)
        for name in metadata:
            if (directory / name).read_bytes() != (Path(tmp) / name).read_bytes():
                raise ValueError(name + ' does not match the package manifests')


def check_expected(catalog, update=False, expected=None):
    expected = expected or EXPECTED
    if update:
        expected.write_text(catalog)
        print('expected catalog updated: ' + str(expected))
        return
    want = expected.read_text() if expected.exists() else ''
    if catalog != want:
        raise SystemExit(f'the build produced pins other than {expected}:\n  built:    {catalog.strip()}\n'
                         f'  expected: {want.strip()}\nRebuild with --update-catalog after a deliberate recipe change.')


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument('--rust-bin', help='directory with the pinned rustc and cargo')
    parser.add_argument('--build-dir', help='Cargo target and scratch directory (default build/craft-components)')
    parser.add_argument('--keep', help='copy the intermediate build tree here (debugging)')
    parser.add_argument('--out', help='package directory (default build/craft-components/dist)')
    parser.add_argument('--update-catalog', action='store_true', help='write the produced pins to ' + str(EXPECTED.relative_to(ROOT)))
    candidates = parser.add_mutually_exclusive_group()
    candidates.add_argument('--application', choices=APPLICATIONS, help='build one application of the release recipe into ' + str(PARTS.relative_to(ROOT)))
    candidates.add_argument('--assemble', type=Path, metavar='PARTS', help='join the applications built with --application into the release set')
    candidates.add_argument('--candidate-app', choices=APPLICATIONS)
    candidates.add_argument('--preview-app', choices=PREVIEW_APPLICATIONS)
    candidates.add_argument('--assemble-candidate', action='store_true')
    candidates.add_argument('--verify-packages', type=Path, help='verify both catalogs and all package manifests before installation')
    parser.add_argument('--source-sha', help='with --assemble: the commit every part must be handed over under')
    split = parser.add_mutually_exclusive_group()
    split.add_argument('--compile-target', choices=WASM_TARGETS)
    split.add_argument('--join-targets', action='store_true')
    args = parser.parse_args()
    if (args.compile_target or args.join_targets) and args.application not in SPLIT_APPS:
        parser.error('split compilation requires --application pdfcraft or wordcraft')
    if bool(args.assemble) != bool(args.source_sha):
        parser.error('--assemble and --source-sha belong together')
    if args.assemble:
        if args.update_catalog or args.out or args.keep or args.build_dir or args.rust_bin:
            parser.error('assembly takes only the parts and their commit')
        print('catalog: ' + assemble(args.assemble, args.source_sha).strip())
        raise SystemExit(0)
    if args.verify_packages:
        if args.update_catalog or args.out or args.keep or args.build_dir or args.rust_bin:
            parser.error('package verification takes only the package directory')
        verify_packages(args.verify_packages)
        raise SystemExit(0)
    if not args.assemble_candidate and not args.rust_bin:
        parser.error('--rust-bin is required to build packages')
    if args.application or args.candidate_app or args.assemble_candidate or args.preview_app:
        if args.update_catalog or args.out or args.keep or args.build_dir:
            parser.error('single applications, candidate and preview packages use a separate fixed output directory')
        if args.application:
            if args.compile_target:
                compile_part(args.rust_bin, args.application, args.compile_target)
            else:
                build_application(args.rust_bin, args.application, WASM_PARTS if args.join_targets else None)
        elif args.assemble_candidate:
            print(assemble_candidate(CANDIDATE_OUTPUT / 'dist').strip())
        elif args.preview_app:
            build_preview(args.rust_bin, args.preview_app)
        else:
            build_candidate(args.rust_bin, args.candidate_app)
    else:
        build(args.rust_bin, args.keep, args.build_dir, args.out, args.update_catalog)
