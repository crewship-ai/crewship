"""Unit tests of scripts/build-craft-components.py that need no Rust build."""
import importlib.util
import hashlib
import io
import json
import subprocess
import tarfile
import tempfile
from pathlib import Path
import unittest
from unittest import mock

_spec = importlib.util.spec_from_file_location('build_craft_components', Path(__file__).with_name('build-craft-components.py'))
build = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(build)


class SplitCompilation(unittest.TestCase):
    def test_require_both_matching_modules_and_relocate_word_crate_ids(self):
        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            parts = root / 'parts'
            artifacts = {}
            component, = build.one_application(build.load_recipe(), 'wordcraft')['components']

            def checkout(c, temp):
                folder = temp / 'wordcraft-src'
                folder.mkdir()
                (folder / 'Cargo.lock').write_bytes(b'lock')
                return folder

            def cargo(binary, checkout, env, target_dir, target, package, evidence, profile='release'):
                evidence[target] = ['path+' + checkout.as_uri() + '/lib#1.0']
                out = target_dir / target / profile
                out.mkdir(parents=True)
                (out / (package + '.wasm')).write_bytes(b'\0asm' + target.encode())

            def read():
                return build.read_parts(parts, inputs, source, artifacts)

            with (mock.patch.multiple(build, ROOT=root, WASM_PARTS=parts, fetch_source=checkout, cargo_build=cargo),
                  mock.patch.object(build.mooring, 'ROOT', root),
                  mock.patch.object(build, 'fetch_fonts', return_value=root / 'fonts'),
                  mock.patch.object(build, 'fonts_commit', return_value='fonts'),
                  mock.patch.object(build, 'rust_env', return_value=('cargo', {}, 'rustc'))):
                source = checkout(component, root)
                inputs = build.part_inputs(component, source, root / 'fonts', 'rustc')
                for target in build.WASM_TARGETS:
                    with self.assertRaisesRegex(ValueError, 'missing compilation output'):
                        read()
                    build.compile_part('/rust', 'wordcraft', target)
            wasi, web = read()
            self.assertEqual(artifacts, {t: {'path+' + source.as_uri() + '/lib#1.0'} for t in build.WASM_TARGETS})
            with self.assertRaisesRegex(ValueError, 'mismatched'):
                build.read_parts(parts, dict(inputs, application='pdfcraft'), source, None)
            web.write_bytes(wasi.read_bytes())
            with self.assertRaisesRegex(ValueError, 'mismatched'):
                read()
            web.with_name('part.json').write_bytes(wasi.with_name('part.json').read_bytes())
            with self.assertRaisesRegex(ValueError, 'mismatched'):
                read()

    def test_join_checks_full_archive_even_when_manifest_matches(self):
        pin = next(iter(build.SERIAL_ARCHIVES))
        catalog = 'pdfcraft=1.0=' + pin
        with (mock.patch.object(build, 'build_packages', return_value=catalog),
              mock.patch.object(build, 'EXPECTED') as expected,
              mock.patch.object(build.mooring, 'digest', return_value='0' * 64) as digest):
            expected.read_text.return_value = catalog
            with self.assertRaisesRegex(ValueError, 'differs from serial'):
                build.build_application('/rust', 'pdfcraft', Path('parts'))
            digest.return_value = build.SERIAL_ARCHIVES[pin]
            build.build_application('/rust', 'pdfcraft', Path('parts'))


class RustBuildEnvironment(unittest.TestCase):
    def test_resolves_cargo_home_and_drops_ambient_compiler_settings(self):
        with tempfile.TemporaryDirectory() as d:
            overrides = {
                'CARGO_ENCODED_RUSTFLAGS': 'ignored',
                'CARGO_PROFILE_RELEASE_OPT_LEVEL': '0',
                'CARGO_INCREMENTAL': '1',
                'RUSTC_WRAPPER': 'ignored',
                'RUSTC_WORKSPACE_WRAPPER': 'ignored',
            }
            env = build.gridcraft_cargo_env({**overrides, 'CARGO_HOME': d})
            self.assertEqual(env['CARGO_HOME'], str(Path(d).resolve()))
            self.assertTrue(overrides.keys().isdisjoint(env))

    def test_maps_cargo_home_outside_home_without_splitting_paths(self):
        env = {'CARGO_HOME': '/cache with spaces/cargo'}
        with mock.patch.object(Path, 'home', return_value=Path('/users/builder')):
            mapped = build.remap(
                env, Path('/build/session/gridcraft-src'), Path('/build/session/fonts'),
                Path('/build/target-gridcraft'), 'gridcraft')
        self.assertEqual(mapped['CARGO_ENCODED_RUSTFLAGS'].split('\x1f'), [
            '--remap-path-prefix=/users/builder=/home',
            '--remap-path-prefix=/cache with spaces/cargo=/home/.cargo',
            '--remap-path-prefix=/build/target-gridcraft=/target',
            '--remap-path-prefix=/build/session/gridcraft-src=/gridcraft',
            '--remap-path-prefix=/build/session/fonts=/craft-fonts',
        ])
        self.assertNotIn('CARGO_ENCODED_RUSTFLAGS', env)

    def test_keeps_the_published_wordcraft_remap_order(self):
        env = {'CARGO_HOME': '/runner/.cargo'}
        with mock.patch.object(Path, 'home', return_value=Path('/runner')):
            mapped = build.remap(
                env, Path('/runner/build/wordcraft-src'), Path('/runner/build/fonts'),
                Path('/runner/build/target-wordcraft'), 'wordcraft')
        self.assertEqual(mapped, {
            **env,
            'RUSTFLAGS': '--remap-path-prefix=/runner/build/wordcraft-src=/wordcraft '
                         '--remap-path-prefix=/runner/build/fonts=/craft-fonts '
                         '--remap-path-prefix=/runner=/home',
        })


class LicensePolicy(unittest.TestCase):
    def test_permissive_expressions_pass(self):
        for expression in ['MIT', 'MIT OR Apache-2.0', 'MIT/Apache-2.0', 'Apache-2.0 / MIT', 'BSD-3-Clause/MIT',
                           '(MIT OR Apache-2.0) AND Unicode-3.0', '(Apache-2.0 OR MIT) AND BSD-3-Clause',
                           'Apache-2.0 OR GPL-2.0-only', '(MIT OR Apache-2.0) AND OFL-1.1 AND Ubuntu-font-1.0',
                           'Apache-2.0 WITH LLVM-exception', 'Unlicense OR MIT', 'Zlib']:
            self.assertTrue(build.license_allowed(expression), expression)

    def test_copyleft_unknown_and_malformed_fail(self):
        for expression in ['GPL-2.0-only', 'MIT AND GPL-3.0-or-later', 'LGPL-2.1 OR MPL-2.0', 'AGPL-3.0-only',
                           'GPL-2.0+', 'Apache-2.0 WITH Classpath-exception-2.0', 'see LICENSE', '', None,
                           'MIT OR', '(MIT', 'MIT)', 'MIT AND', 'MIT, Apache-2.0', 'MIT OR Apache-2.0;', 'Proprietary']:
            self.assertFalse(build.license_allowed(expression), expression)

    def test_check_names_every_refused_crate(self):
        with self.assertRaises(ValueError) as refused:
            build.check_licenses([{'name': 'ok', 'version': '1', 'license': 'MIT'},
                                  {'name': 'gpl', 'version': '2', 'license': 'GPL-3.0-only'},
                                  {'name': 'file', 'version': '3', 'license': 'see LICENSE.txt'}])
        self.assertIn('gpl 2', str(refused.exception))
        self.assertIn('file 3', str(refused.exception))
        self.assertNotIn('ok 1', str(refused.exception))

    def test_word_jpeg_exception_requires_the_exact_registry_crate_and_carries_notices(self):
        crate = build.JPEG_071_LICENSE
        with tempfile.TemporaryDirectory() as d:
            lock = Path(d) / 'Cargo.lock'
            pinned_entry = '[[package]]\n' + ''.join(
                f'{key} = {json.dumps(value)}\n' for key, value in build.JPEG_071_LOCK_PIN.items())
            lock.write_text(pinned_entry)
            notices = build.check_licenses([crate], 'wordcraft', lock)
            root = 'jpeg-encoder-0.7.1/'
            self.assertEqual(set(notices), {root + name for name in ('LICENSE-IJG', 'LICENSE-MIT', 'ATTRIBUTION.md')})
            self.assertIn(b'This software is based in part on the work of the Independent JPEG Group.',
                          notices[root + 'ATTRIBUTION.md'])
            for app, dependency in [('gridcraft', crate), ('wordcraft', {**crate, 'version': '0.7.2'}),
                                    ('wordcraft', {**crate, 'name': 'other'}), ('wordcraft', {**crate, 'license': 'IJG'})]:
                with self.subTest(app=app, dependency=dependency), self.assertRaises(ValueError):
                    build.check_licenses([dependency], app, lock)
            lock.write_text(pinned_entry.replace(build.JPEG_071_LOCK_PIN['checksum'], '0' * 64))
            with self.assertRaises(ValueError):
                build.check_licenses([crate], 'wordcraft', lock)


    def test_pdf_jpeg_exception_is_its_own_pin(self):
        crate = {'name': 'jpeg-encoder', 'version': '0.6.1', 'license': '(MIT OR Apache-2.0) AND IJG'}
        entry = next(e for e in build.LICENSE_EXCEPTIONS if e[0] == 'pdfcraft' and e[1] == crate)
        with tempfile.TemporaryDirectory() as d:
            lock = Path(d) / 'Cargo.lock'
            lock.write_text('[[package]]\n' + ''.join(f'{k} = {json.dumps(v)}\n' for k, v in entry[2].items()))
            notices = build.check_licenses([crate], 'pdfcraft', lock)
            self.assertIn(b'Independent JPEG Group', notices['pdfcraft-jpeg-encoder-0.6.1/ATTRIBUTION.md'])
            self.assertIn('pdfcraft-jpeg-encoder-0.6.1/IJG-NOTICE.txt', notices)
            # The 0.7.1 exceptions do not admit 0.6.1, and applications without the pin are refused.
            for app in ('wordcraft', 'cadcraft', 'gridcraft', 'figcraft'):
                with self.subTest(app=app), self.assertRaises(ValueError):
                    build.check_licenses([crate], app, lock)

    def test_pdf_root_certificate_data_is_pinned_and_carries_the_license(self):
        entries = [e for e in build.LICENSE_EXCEPTIONS if e[1]['license'] == 'CDLA-Permissive-2.0']
        self.assertEqual({(e[0], e[1]['name'], e[1]['version']) for e in entries},
                         {('pdfcraft', 'webpki-root-certs', '1.0.10'), ('pdfcraft', 'webpki-roots', '1.0.11')})
        for _, crate, pin, folder, _ in entries:
            with self.subTest(crate=crate['name']), tempfile.TemporaryDirectory() as d:
                lock = Path(d) / 'Cargo.lock'
                lock.write_text('[[package]]\n' + ''.join(f'{k} = {json.dumps(v)}\n' for k, v in pin.items()))
                notices = build.check_licenses([crate], 'pdfcraft', lock)
                self.assertIn(b'Community Data License Agreement - Permissive - Version 2.0', notices[f'{folder}/LICENSE'])
                with self.assertRaises(ValueError):
                    build.check_licenses([crate], 'wordcraft', lock)
                with self.assertRaises(ValueError):
                    build.check_licenses([{**crate, 'version': '9.9.9'}], 'pdfcraft', lock)

    def test_figcraft_mpl_exception_is_pinned_and_carries_the_license(self):
        imbl = {'name': 'imbl', 'version': '7.0.2', 'license': 'MPL-2.0+'}
        entry = next(e for e in build.LICENSE_EXCEPTIONS if e[0] == 'figcraft' and e[1] == imbl)
        with tempfile.TemporaryDirectory() as d:
            lock = Path(d) / 'Cargo.lock'
            # A real lock entry lists its dependencies too.
            lock.write_text('[[package]]\n' + ''.join(f'{k} = {json.dumps(v)}\n' for k, v in entry[2].items())
                            + 'dependencies = ["archery", "imbl-sized-chunks"]\n')
            notices = build.check_licenses([imbl], 'figcraft', lock)
            self.assertIn(b'Mozilla Public License Version 2.0', notices['imbl-7.0.2/LICENCE.md'])
            self.assertIn(b'crates.io/crates/imbl/7.0.2', notices['imbl-7.0.2/SOURCE.md'])
            for app, crate in [('wordcraft', imbl), ('figcraft', {**imbl, 'version': '7.0.3'})]:
                with self.subTest(app=app, crate=crate), self.assertRaises(ValueError):
                    build.check_licenses([crate], app, lock)
            # MPL alone is still not an allowed license.
            self.assertFalse(build.license_allowed('MPL-2.0'))

    def test_deckcraft_mpl_exceptions_are_pinned_and_stay_in_its_recipe(self):
        entries = build.PREVIEW_LICENSES
        self.assertEqual(sum(e[1]['name'].startswith('symphonia') for e in entries), 16)
        self.assertEqual({(e[0], e[1]['license']) for e in entries}, {('deckcraft', 'MPL-2.0')})
        crates = [e[1] for e in entries]
        with tempfile.TemporaryDirectory() as d:
            lock = Path(d) / 'Cargo.lock'
            text = ''.join('[[package]]\n' + ''.join(f'{k} = {json.dumps(v)}\n' for k, v in e[2].items()) for e in entries)
            lock.write_text(text)
            notices = build.check_licenses(crates, 'deckcraft', lock, build.PREVIEW)
            for _, crate, pin, folder, files in entries:
                self.assertIn(b'Mozilla Public License', notices[f'{folder}/{files[0]}'])
                source = notices[f'{folder}/SOURCE.md'].decode()
                self.assertIn(f'https://crates.io/crates/{crate["name"]}/{crate["version"]}', source)
                self.assertIn(pin['checksum'], source)
            core = next(c for c in crates if c['name'] == 'symphonia-core')
            self.assertEqual({n.split('/')[0] for n in build.check_licenses([core], 'deckcraft', lock, build.PREVIEW)}, {'symphonia-0.5.5'})
            # Another application, recipe, version, license or crate still stops the build.
            for app, crate, directory in [
                    ('figcraft', core, build.PREVIEW), ('deckcraft', core, build.RECIPE), ('deckcraft', core, build.CANDIDATE),
                    ('deckcraft', {**core, 'version': '0.5.6'}, build.PREVIEW),
                    ('deckcraft', {'name': 'other', 'version': '1.0.0', 'license': 'MPL-2.0'}, build.PREVIEW),
                    ('deckcraft', {'name': 'webpki-root-certs', 'version': '1.0.11', 'license': 'CDLA-Permissive-2.0'}, build.PREVIEW),
                    ('deckcraft', {'name': 'libfuzzer-sys', 'version': '0.4.13', 'license': '(MIT OR Apache-2.0) AND NCSA'}, build.PREVIEW)]:
                with self.subTest(app=app, crate=crate, directory=directory), self.assertRaises(ValueError):
                    build.check_licenses([crate], app, lock, directory)
            lock.write_text(text.replace(build.DECK_SYMPHONIA['symphonia-core'], '0' * 64))
            with self.assertRaises(ValueError):
                build.check_licenses([core], 'deckcraft', lock, build.PREVIEW)

    def test_every_exception_names_existing_notices(self):
        for app, _, _, folder, files in build.PREVIEW_LICENSES:
            for name in files:
                self.assertTrue((build.PREVIEW / 'notices' / folder / name).is_file(), f'{app}: {folder}/{name}')
        for app, _, _, folder, files in build.LICENSE_EXCEPTIONS:
            for name in files:
                self.assertTrue((build.RECIPE / 'notices' / folder / name).is_file(), f'{app}: {folder}/{name}')

class ComponentFonts(unittest.TestCase):
    def test_a_component_may_pin_its_own_fonts(self):
        recipe = {'fonts': {'commit': 'a' * 40}}
        self.assertEqual(build.component_fonts_commit(recipe, {'application': 'wordcraft'}), 'a' * 40)
        self.assertEqual(build.component_fonts_commit(recipe, {'application': 'figcraft', 'fonts_commit': 'b' * 40}), 'b' * 40)

    def test_the_recipe_pins_figcraft_fonts_and_keeps_word_and_sheet_on_the_shared_pin(self):
        recipe = build.load_recipe()
        pins = {c['application']: build.component_fonts_commit(recipe, c) for c in recipe['components']}
        self.assertEqual(pins['wordcraft'], recipe['fonts']['commit'])
        self.assertEqual(pins['gridcraft'], recipe['fonts']['commit'])
        self.assertNotEqual(pins['figcraft'], recipe['fonts']['commit'])

class WordArtifactInventory(unittest.TestCase):
    def test_records_only_artifacts_for_the_requested_wasm_target(self):
        target = 'wasm32-unknown-unknown'
        directory = Path('/tmp/build-word')
        entries = [
            ('wordcraft-web', 'bin', directory / target / 'release/wordcraft-web.wasm'),
            ('jpeg-encoder', 'lib', directory / target / 'release/deps/libjpeg_encoder.rlib'),
            ('harfbuzz-subset-sys', 'lib', directory / 'release/deps/libharfbuzz_subset_sys.rlib'),
            ('host-build-script', 'custom-build', directory / target / 'release/build/build-script'),
        ]
        lines = [json.dumps({'reason': 'compiler-artifact', 'package_id': name,
                            'target': {'kind': [kind]}, 'filenames': [str(path)]})
                 for name, kind, path in entries]
        with mock.patch.object(build.subprocess, 'Popen') as popen:
            proc = popen.return_value.__enter__.return_value
            proc.stdout = io.StringIO('\n'.join(lines))
            proc.wait.return_value = 0
            artifacts = {}
            build.cargo_build('cargo', Path('/tmp/source'), {}, directory, target, 'wordcraft-web', artifacts)
        self.assertEqual(artifacts, {target: {'wordcraft-web', 'jpeg-encoder'}})

    def test_uses_only_the_observed_crates_and_requires_the_target_root(self):
        names = ['wordcraft-cli', 'wordcraft-web', 'jpeg-encoder', 'webpki-roots']
        packages = [{'id': name, 'name': name, 'version': '1', 'license': 'MIT'} for name in names]
        packages[-1]['license'] = 'CDLA-Permissive-2.0'
        component = {'cli_package': names[0], 'web_package': names[1]}
        artifacts = {'wasm32-wasip1': {names[0], names[2]}, 'wasm32-unknown-unknown': {names[1]}}
        with mock.patch.object(build, 'run', return_value=json.dumps({'packages': packages}).encode()):
            crates = build.crate_inventory(component, Path('/tmp/source'), 'cargo', {}, artifacts)
            self.assertEqual([c['name'] for c in crates], sorted(names[:3]))
            artifacts['wasm32-unknown-unknown'] = {names[0]}
            with self.assertRaisesRegex(ValueError, 'artifact evidence does not match'):
                build.crate_inventory(component, Path('/tmp/source'), 'cargo', {}, artifacts)

    def test_cad_target_license_is_checked_only_when_compiled(self):
        names = ['cadcraft-cli', 'cadcraft-web', 'webpki-root-certs']
        packages = [{'id': name, 'name': name, 'version': '1', 'license': 'MIT'} for name in names]
        packages[-1].update(version='1.0.11', license='CDLA-Permissive-2.0')
        component = {'cli_package': names[0], 'web_package': names[1]}
        artifacts = {'wasm32-wasip1': {names[0]}, 'wasm32-unknown-unknown': {names[1]}}
        with mock.patch.object(build, 'run', return_value=json.dumps({'packages': packages}).encode()):
            def check():
                crates = build.crate_inventory(component, Path('/tmp/source'), 'cargo', {}, artifacts)
                build.check_licenses(crates, 'cadcraft', Path('/tmp/source/Cargo.lock'), build.CANDIDATE)
            check()
            for compiled in artifacts.values():
                compiled.add(names[2])
                with self.assertRaisesRegex(ValueError, 'webpki-root-certs'):
                    check()
                compiled.remove(names[2])


class FontLicenses(unittest.TestCase):
    def test_only_ofl_1_1_fonts_pass(self):
        ofl = b'Copyright 2020 X\nThis Font Software is licensed under the SIL Open Font License, Version 1.1.\n'
        build.check_font_licenses({'fonts/a/OFL.txt': ofl})
        for bad in ({}, {'fonts/b/LICENSE': b'Apache License Version 2.0'},
                    {'fonts/a/OFL.txt': ofl, 'fonts/c/COPYING': b'GNU GENERAL PUBLIC LICENSE Version 2'}):
            with self.assertRaises(ValueError):
                build.check_font_licenses(bad)


class SBOM(unittest.TestCase):
    component = {'application': 'wordcraft', 'version': '0.11.0+b0fb5cb571b6',
                 'source': {'repository': 'https://github.com/storytold/wordcraft', 'commit': 'b' * 40},
                 'licenses': [{'name': 'WordCraft', 'spdx': 'MIT OR Apache-2.0'}]}
    crates = [{'name': 'serde', 'version': '1.0.0', 'license': 'MIT/Apache-2.0'}]

    def test_lists_every_crate_and_the_fonts_deterministically(self):
        raw = build.sbom(self.component, self.crates, 'https://github.com/storytold/craft-fonts.git', 'f' * 40)
        self.assertEqual(raw, build.sbom(self.component, self.crates, 'https://github.com/storytold/craft-fonts.git', 'f' * 40))
        bom = json.loads(raw)
        self.assertEqual((bom['bomFormat'], bom['specVersion']), ('CycloneDX', '1.5'))
        self.assertNotIn('serialNumber', bom)
        self.assertNotIn('timestamp', bom['metadata'])
        self.assertEqual(bom['metadata']['component']['version'], '0.11.0+b0fb5cb571b6')
        purls = {c.get('purl') for c in bom['components']}
        self.assertIn('pkg:cargo/serde@1.0.0', purls)
        serde = next(c for c in bom['components'] if c['name'] == 'serde')
        self.assertEqual(serde['licenses'], [{'expression': 'MIT OR Apache-2.0'}])
        self.assertIn('craft-fonts', {c['name'] for c in bom['components']})


class DocumentFormat(unittest.TestCase):
    def test_a_workbook_component_says_so_and_a_native_one_says_nothing(self):
        self.assertEqual(build.document_format({'application': 'gridcraft', 'document_format': 'workbook'}), {'document_format': 'workbook'})
        self.assertEqual(build.document_format({'application': 'wordcraft'}), {})

    def test_an_unknown_format_or_a_word_workbook_fails(self):
        for c in [{'application': 'gridcraft', 'document_format': 'native'},
                  {'application': 'gridcraft', 'document_format': ''},
                  {'application': 'wordcraft', 'document_format': 'workbook'}]:
            with self.assertRaises(ValueError):
                build.document_format(c)

    def test_the_committed_sheet_recipe_is_a_workbook(self):
        recipe = build.load_recipe()
        sheet = next(c for c in recipe['components'] if c['application'] == 'gridcraft')
        self.assertEqual(build.document_format(sheet), {'document_format': 'workbook'})


class ExpectedCatalog(unittest.TestCase):
    def test_other_pins_fail_and_update_writes(self):
        with tempfile.TemporaryDirectory() as d:
            expected = Path(d) / 'catalog.txt'
            expected.write_text('wordcraft=1=' + 'a' * 64 + '\n')
            build.check_expected('wordcraft=1=' + 'a' * 64 + '\n', expected=expected)
            with self.assertRaises(SystemExit):
                build.check_expected('wordcraft=1=' + 'b' * 64 + '\n', expected=expected)
            build.check_expected('wordcraft=1=' + 'b' * 64 + '\n', update=True, expected=expected)
            self.assertIn('b' * 64, expected.read_text())

    def test_the_committed_catalog_is_well_formed(self):
        catalog = (build.EXPECTED).read_text()
        pin = r'[a-z]+=[A-Za-z0-9.+_-]+=[0-9a-f]{64}'
        self.assertRegex(catalog, rf'^{pin}(,{pin})*\n$')
        apps = [p.split('=')[0] for p in catalog.strip().split(',')]
        self.assertEqual(apps, sorted(apps))
        recipe = [c['application'] for c in build.load_recipe()['components']]
        self.assertEqual(sorted(apps), sorted(recipe))


class Qualification(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.out = Path(directory.name)
        self.make_packages(build.load_recipe())

    def make_packages(self, recipe):
        self.recipe = recipe
        self.manifests = []
        # The same package writer as a real build, without fetching or compiling Rust.
        for r in self.recipe['components']:
            app = r['application']
            def staged(name, raw):
                path = self.out / name
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_bytes(raw)
                return {'path': name, 'sha256': hashlib.sha256(raw).hexdigest(), 'size': len(raw)}

            engine = staged(f'{app}/engine.wasm.zst', app.encode())
            editor_data = f'{app} editor'.encode()
            digest = hashlib.sha256(editor_data).hexdigest()
            editor = staged(f'{app}/editor/{digest}/manifest.json.zst', editor_data)
            component = {
                'application': app, 'version': '1.0+' + r['commit'][:12], 'engine_revision': r['commit'],
                'source': {'repository': r['repository'].removesuffix('.git'), 'commit': r['commit'],
                           'patch_sha256': r['patch_sha256']},
                'engine': engine, 'editor': {'digest': digest, 'files': [editor]}, 'notices': []}
            self.manifests.append(build.write_package(self.out, component, 'test', self.out))

    def test_candidate_assembly_rechecks_archive_contents(self):
        before = build.EXPECTED.read_bytes()
        self.make_packages(build.candidate_recipe())
        pdf = self.out / build.asset_name('pdfcraft')
        data = pdf.read_bytes()
        pdf.unlink()
        # The staging directory also contains fixture inputs. Only the archives
        # are transferred from matrix jobs into the new assembly directory.
        dist = self.out / 'dist'
        dist.mkdir()
        for archive in self.out.glob('*.craftpkg'):
            archive.rename(dist / archive.name)
        with self.assertRaisesRegex(ValueError, 'packages do not match'):
            build.assemble_candidate(dist)
        pdf = dist / pdf.name
        pdf.write_bytes((dist / build.asset_name('wordcraft')).read_bytes())
        with self.assertRaisesRegex(ValueError, 'archive name'):
            build.assemble_candidate(dist)
        pdf.write_bytes(data)
        catalog = build.assemble_candidate(dist)
        self.assertEqual(len(catalog.strip().split(',')), 5)
        self.assertEqual(build.EXPECTED.read_bytes(), before)
        self.assertEqual((dist / 'catalog.txt').read_text(), catalog)
        for row in json.loads((dist / 'qualification.json').read_text())['components']:
            self.assertIn(row['manifest_sha256'], catalog)

    def test_gate_requires_exact_release_or_complete_candidate(self):
        dist = self.out / 'gate'
        dist.mkdir()
        expected = self.out / 'expected.txt'
        with mock.patch.object(build, 'EXPECTED', expected):
            for recipe in (build.load_recipe(), build.candidate_recipe()):
                self.make_packages(recipe)
                for archive in self.out.glob('*.craftpkg'):
                    archive.replace(dist / archive.name)
                build.write_catalog(dist, recipe, self.manifests)
                if not expected.exists():
                    expected.write_bytes((dist / 'catalog.txt').read_bytes())
                build.verify_packages(dist)
                (dist / 'qualification.json').write_text('{}')
                with self.assertRaisesRegex(ValueError, 'qualification.json'):
                    build.verify_packages(dist)
            # Even a self-consistent set of four candidate manifests is not a release.
            (dist / build.asset_name('pdfcraft')).unlink()
            partial = [c for c in recipe['components'] if c['application'] != 'pdfcraft']
            manifests = [m for m in self.manifests if json.loads(m)['component']['application'] != 'pdfcraft']
            build.write_catalog(dist, dict(recipe, components=partial), manifests)
            with self.assertRaisesRegex(ValueError, 'packages do not match'):
                build.verify_packages(dist)

    def release_parts(self, sha):
        """What the matrix jobs hand over: one directory per application, named after the commit."""
        parts = self.out / 'parts'
        for r in self.recipe['components']:
            part = parts / build.part_name(r['application'], sha)
            part.mkdir(parents=True)
            archive = self.out / build.asset_name(r['application'])
            (part / archive.name).write_bytes(archive.read_bytes())
        return parts

    def test_assembly_joins_the_applications_into_the_release_set(self):
        sha = 'a' * 40
        whole, dist, expected = self.out / 'whole', self.out / 'dist', self.out / 'expected.txt'
        whole.mkdir()
        catalog = build.write_catalog(whole, self.recipe, self.manifests)
        expected.write_text(catalog)
        parts = self.release_parts(sha)
        with mock.patch.object(build, 'EXPECTED', expected):
            self.assertEqual(build.assemble(parts, sha, dist), catalog)
            build.verify_packages(dist)
        # Exactly what one build of the whole recipe writes, in the same order.
        for name in ('catalog.txt', 'qualification.json'):
            self.assertEqual((dist / name).read_bytes(), (whole / name).read_bytes())
        for r in self.recipe['components']:
            name = build.asset_name(r['application'])
            self.assertEqual((dist / name).read_bytes(), (self.out / name).read_bytes())

    def test_assembly_refuses_anything_but_one_pinned_package_per_application(self):
        sha, other = 'a' * 40, 'b' * 40
        dist, expected = self.out / 'dist', self.out / 'expected.txt'
        expected.write_text(build.write_catalog(self.out, self.recipe, self.manifests))
        parts = self.release_parts(sha)
        pdf, word = (parts / build.part_name(app, sha) for app in ('pdfcraft', 'wordcraft'))
        archive = pdf / build.asset_name('pdfcraft')
        data = archive.read_bytes()

        def refused(error, text):
            with self.assertRaisesRegex(error, text):
                build.assemble(parts, sha, dist)

        with mock.patch.object(build, 'EXPECTED', expected):
            # Built from another commit, whether it replaces the right part or joins it.
            stale = parts / build.part_name('pdfcraft', other)
            pdf.rename(stale)
            refused(ValueError, 'missing .*pdfcraft-aaaa.*unexpected .*pdfcraft-bbbb')
            stale.rename(pdf)
            stale.mkdir()
            refused(ValueError, r'missing \[\], unexpected .*pdfcraft-bbbb')
            stale.rmdir()
            # Missing: the whole part, then only the package in it.
            aside = self.out / 'aside'
            pdf.rename(aside)
            refused(ValueError, 'missing .*pdfcraft')
            aside.rename(pdf)
            archive.unlink()
            refused(ValueError, 'packages do not match')
            # The same application twice: a second package in a part, then one under another name.
            archive.write_bytes(data)
            extra = pdf / build.asset_name('wordcraft')
            extra.write_bytes((word / extra.name).read_bytes())
            refused(ValueError, 'packages do not match')
            extra.unlink()
            archive.write_bytes((word / extra.name).read_bytes())
            refused(ValueError, 'archive name')
            self.assertFalse(dist.exists())
            # A valid package of the right source whose manifest has another pin.
            component, = [c for c in (json.loads(m)['component'] for m in self.manifests) if c['application'] == 'pdfcraft']
            build.write_package(self.out, component, 'another toolchain', pdf)
            refused(SystemExit, 'other than')
            archive.write_bytes(data)
            build.assemble(parts, sha, dist)
            for bad in ('', 'main', sha[:12]):
                with self.assertRaisesRegex(ValueError, 'full commit id'):
                    build.assemble(parts, bad, dist)

    def test_release_build_of_one_application_checks_its_own_pin(self):
        pin = 'pdfcraft=1.0=' + 'c' * 64
        expected = self.out / 'expected.txt'
        expected.write_text(f'cadcraft=1.0={"d" * 64},{pin}\n')
        with mock.patch.object(build, 'build_packages', return_value=pin + '\n') as package, \
                mock.patch.object(build, 'EXPECTED', expected):
            build.build_application('/rust/bin', 'pdfcraft')
            args = package.call_args.args
            # The release recipe and the release build root (None), limited to one application.
            self.assertEqual(args[1:4], (None, None, build.PARTS / 'pdfcraft'))
            self.assertEqual(args[4], build.one_application(build.load_recipe(), 'pdfcraft'))
            self.assertEqual(args[5], build.RECIPE)
            package.return_value = pin[:-1] + 'e\n'
            with self.assertRaisesRegex(SystemExit, 'built: ' + pin[:-1] + 'e'):
                build.build_application('/rust/bin', 'pdfcraft')
            with self.assertRaises(ValueError):
                build.build_application('/rust/bin', 'deckcraft')

    def test_candidate_build_is_scoped_to_one_application(self):
        with mock.patch.object(build, 'build_packages') as package, mock.patch.object(build, 'check_expected') as pins:
            build.build_candidate('/rust/bin', 'pdfcraft')
            args = package.call_args.args
            self.assertEqual(args[3], build.CANDIDATE_OUTPUT / 'pdfcraft')
            self.assertEqual([c['application'] for c in args[4]['components']], ['pdfcraft'])
            self.assertEqual(args[5], build.CANDIDATE)
            pins.assert_not_called()
            with self.assertRaises(ValueError):
                build.build_candidate('/rust/bin', 'unknown')

    def test_preview_stays_out_of_release_and_candidate(self):
        with mock.patch.object(build, 'build_packages') as package:
            build.build_preview('/rust/bin', 'deckcraft')
            args = package.call_args.args
            self.assertEqual(args[3], build.PREVIEW_OUTPUT / 'deckcraft')
            self.assertEqual([c['application'] for c in args[4]['components']], ['deckcraft'])
            self.assertEqual(args[5], build.PREVIEW)
            with self.assertRaises(ValueError):
                build.build_preview('/rust/bin', 'pdfcraft')
        preview = build.load_recipe(build.PREVIEW)
        self.make_packages(preview)
        with self.assertRaisesRegex(ValueError, 'known Craft applications'):
            build.write_catalog(self.out, preview, self.manifests)
        catalog = build.write_catalog(self.out, preview, self.manifests, build.known_applications(build.PREVIEW))
        self.assertTrue(catalog.startswith('deckcraft='))
        for recipe in (build.load_recipe(), build.candidate_recipe()):
            self.assertNotIn('deckcraft', [c['application'] for c in recipe['components']])

    def test_a_candidate_exception_does_not_reach_the_release(self):
        crate = {'name': 'made-up', 'version': '1.0.0', 'license': 'MPL-2.0'}
        entry = build._exception('cadcraft', 'made-up', '1.0.0', 'MPL-2.0', '0' * 64, 'jpeg-encoder-0.7.1', ('ATTRIBUTION.md',))
        with tempfile.TemporaryDirectory() as d, mock.patch.object(build, 'CANDIDATE_LICENSES', [*build.LICENSE_EXCEPTIONS, entry]):
            lock = Path(d) / 'Cargo.lock'
            lock.write_text('[[package]]\n' + ''.join(f'{k} = {json.dumps(v)}\n' for k, v in entry[2].items()))
            self.assertIn('jpeg-encoder-0.7.1/ATTRIBUTION.md', build.check_licenses([crate], 'cadcraft', lock, build.CANDIDATE))
            with self.assertRaises(ValueError):
                build.check_licenses([crate], 'cadcraft', lock)

    def test_exact_package_bytes_stable_order_and_mismatch(self):
        with mock.patch('sys.stdout', new_callable=io.StringIO) as log:
            catalog = build.write_catalog(self.out, self.recipe, self.manifests)
        data = (self.out / 'qualification.json').read_bytes()
        self.assertIn(hashlib.sha256(data).hexdigest(), log.getvalue())
        report = json.loads(data)
        rows = report.pop('components')
        self.assertEqual(report, {'schema_version': 1, 'protocol': 1, 'engine_abi': 1})
        self.assertEqual([r['application'] for r in rows], sorted(c['application'] for c in self.recipe['components']))
        for row in rows:
            app = row['application']
            with tarfile.open(self.out / build.asset_name(app)) as package:
                raw = package.extractfile('manifest.json').read()
            c = json.loads(raw)['component']
            self.assertEqual(row, {
                'application': app, 'version': c['version'], 'manifest_sha256': hashlib.sha256(raw).hexdigest(),
                'source_commit': c['source']['commit'], 'patch_sha256': c['source']['patch_sha256'],
                'cli_package': app + '-cli', 'engine_sha256': c['engine']['sha256'],
                'editor_sha256': c['editor']['digest']})
            self.assertIn('='.join([app, row['version'], row['manifest_sha256']]), catalog.strip().split(','))
        self.assertEqual(build.write_catalog(self.out, self.recipe, reversed(self.manifests)), catalog)
        with self.assertRaises(SystemExit):
            build.check_expected(catalog, expected=self.out / 'missing.txt')
        self.assertEqual(data, (self.out / 'qualification.json').read_bytes())

    def test_rejects_invalid_recipes_and_editor_or_engine_mismatch(self):
        components = self.recipe['components']
        for invalid in [[], components + components[:1], [{'application': 'unknown'}]]:
            with self.assertRaises(ValueError):
                build.write_catalog(self.out, {'components': invalid}, self.manifests)
        for key in ['editor', 'engine']:
            manifest = json.loads(self.manifests[0])
            c = manifest['component']
            if key == 'editor':
                c['editor']['files'][0]['sha256'] = '0' * 64
            else:
                c['engine']['sha256'] = 'invalid'
            with self.assertRaisesRegex(ValueError, 'invalid engine or editor digest'):
                build.write_catalog(self.out, self.recipe, [json.dumps(manifest).encode()] + self.manifests[1:])
        self.assertFalse((self.out / 'qualification.json').exists())

    def test_rejects_missing_duplicate_or_mixed_builds(self):
        for manifests in [self.manifests[:-1], self.manifests + self.manifests[:1]]:
            with self.assertRaises(ValueError):
                build.write_catalog(self.out, self.recipe, manifests)
        for key in ['patch_sha256', 'commit']:
            manifest = json.loads(self.manifests[0])
            manifest['component']['source'][key] = 'wrong'
            with self.assertRaises(ValueError):
                build.write_catalog(self.out, self.recipe, [json.dumps(manifest).encode()] + self.manifests[1:])
        self.assertFalse((self.out / 'qualification.json').exists())


class PackageGate(unittest.TestCase):
    """scripts/check-craft-packages.sh, the release's pin-to-package gate."""
    script = Path(__file__).with_name('check-craft-packages.sh')

    def package(self, directory, app, manifest):
        with tarfile.open(Path(directory) / f'crewship-craft-{app}.craftpkg', 'w') as tar:
            info = tarfile.TarInfo('manifest.json')
            info.size = len(manifest)
            tar.addfile(info, io.BytesIO(manifest))
        return f'{app}=1.0={hashlib.sha256(manifest).hexdigest()}'

    def check(self, catalog, directory):
        return subprocess.run(['bash', str(self.script), catalog, directory], capture_output=True, text=True).returncode

    def test_exact_match_passes_and_every_mismatch_fails(self):
        with tempfile.TemporaryDirectory() as d:
            word = self.package(d, 'wordcraft', b'{"w":1}')
            sheet = self.package(d, 'gridcraft', b'{"s":1}')
            self.assertEqual(self.check(f'{word},{sheet}', d), 0)
            other = 'gridcraft=1.0=' + hashlib.sha256(b'other').hexdigest()
            for catalog in ['', word,  # a package without a pin
                            f'{word},{other}',  # a pin for different bytes
                            f'{word},{word}',  # the same application twice
                            f'{word},{sheet},powerpoint=1.0={"a" * 64}',  # unknown application
                            f'{word},gridcraft={"v" * 65}={sheet.rsplit("=", 1)[1]}',  # version too long
                            f'{word},{sheet};echo']:
                self.assertNotEqual(self.check(catalog, d), 0, catalog)
            for stray in ('stray.txt', '.hidden'):  # anything unpinned in the directory
                (Path(d) / stray).write_text('x')
                self.assertNotEqual(self.check(f'{word},{sheet}', d), 0, stray)
                (Path(d) / stray).unlink()


if __name__ == '__main__':
    unittest.main()
