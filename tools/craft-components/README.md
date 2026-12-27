# Craft application components

Recipe for the Word (WordCraft) and Sheet (GridCraft) packages published with a
Crewship release (#5315). `scripts/build-craft-components.py` reads
`components.json`, fetches each pinned public source, applies its patch and
writes one package per application, `crewship-craft-<application>.craftpkg`
(a tar), to `build/craft-components/dist/`:

- the document engine, compiled to `wasm32-wasip1` and run inside Crewship by
  wazero (no helper process, same bytes on every platform);
- the browser editor, compiled to `wasm32-unknown-unknown`, bound with the
  pinned `wasm-bindgen`, optimized with the pinned `wasm-opt`, and laid out as
  an editor-origin bundle pinned by the SHA-256 of its `manifest.json`;
- license notices of the application and an inventory of its Rust crates.

Every file is zstd-compressed and listed in the package's `manifest.json` with
the SHA-256 and size of its decompressed bytes. The script also writes
`catalog.txt`: per application the version and the SHA-256 of its
`manifest.json`. The release workflow builds the binaries with that catalog
(`-X …/craftassets.releaseCatalog`) and publishes the packages next to the
archives; Crewship downloads a package when an administrator turns the
application on and accepts it only if its manifest matches the pin. Ordinary
`go build` does not need any of this: such a binary trusts no package and
reports `component_missing`. The tar itself is deterministic: the same files
always give the same package and pin.

## Patches

`patches/*.patch` are the source changes on top of the pinned public commits. The patches adapt file I/O and dependencies for WASI and provide the private-port
editor hosts used by Crewship:

| File | Change |
|---|---|
| `engine/src/io.rs` | file I/O is browser-only on `wasm32-unknown-unknown`, not on every `wasm32` |
| `engine/src/safe_save.rs` (Word) | no `process::id()` on WASI |
| `fonts/build.rs` (Word) | the web size budget applies to the browser build only; WASI embeds every craft-fonts face so server PDFs match the editor |
| `apps/wordcraft-web/src/private_host.rs` and Word engine/UI | `?host=port` adds a read-only bootstrap, native snapshots, save receipts and exports over a private `MessagePort` (mooring protocol 1) |
| `ui-egui/src/table_mouse.rs`, `table_resize.rs`, `engine/src/cmd/column.rs`, `cmd/edit.rs`, `cmd/paste_cells.rs`, `session/run.rs` (Word) | a click beside a table that selects a row, a column or a cell leaves the keyboard on the page, and selected cells lose their text only to Delete and Cut: typing, paste and Enter go to the start of the first cell, Backspace ends the selection |
| `wordcraft-web/src/web.rs` (Word) | a focused frame gives the keys to the canvas, so typing works again after a question outside the frame |
| `wordcraft-web/src/private_host.rs`, `capability.rs` (Word) | a host that sends `confirm-keyboard` hears `keyboard` once the document is unlocked and its text input has the focus; `cancel-keyboard` ends the question, and so do 12 seconds |
| `core/src/date.rs`, `core/Cargo.toml` (Sheet) | the clock comes from `std` on WASI, not `js-sys` |
| `engine/src/cmd/file.rs`, `engine/src/io.rs` (Sheet) | `file.open` takes `calculate` and `autoFit`: `false` keeps the file's values and row heights |
| `calc/src/held.rs` (Sheet) | a formula calling an Excel function the engine lacks keeps the value its file holds |
| `ui-egui/src/app/typing_order.rs` (Sheet) | keys typed faster than the editor draws stay in order: input behind a key or click that changes the cell waits for the next pass. Plain typing takes several passes in one frame, so a long queue is worked off in a few frames |
| `gridcraft-web/src/frames.rs` (Sheet) | a timer stands in for the browser's frames when they stop coming, so typed input is worked off in a tab or panel nobody sees. Only a page the browser hides may work on it for half a second at a time; one that shows, however slowly it draws, keeps the short limit |
| `gridcraft-web/src/port_session.rs`, `host_access.rs`, `realtime.rs` (Sheet) | a save, a lock or a remote change lets waiting typed input in first; what a lock cannot wait for is kept unwritten and goes on after the unlock, in the same cell of an unchanged workbook, or is handed to the host as text |
| `gridcraft-web/src/port_session.rs`, `port_host.rs`, `port_protocol.rs` (Sheet) | a host that sends `follow-input` hears of typed input at once, before a frame takes it, and when all of it is in the workbook; `copy-request` gives it the workbook as it is between two frames, with the open cell, and says whether input is missing. Both are new messages, so `lib/mooring/gridcraft-input-builds.ts` lists the patches that know them |
| `gridcraft-web/src/web.rs` (Sheet) | a focused frame gives the keys to the canvas, so typing works again after a question outside the frame |
| `engine`, `ui-egui` (Sheet) | managed read-only access, document custody and managed-mode UI limits |
| `apps/gridcraft-web/src/port_*.rs` (Sheet) | `?host=port`: open, save and access of an xlsx/xlsm over one private `MessagePort` |

### Known failures of the original source

- GridCraft 0.20.0, `ui-egui/tests/arabic_editing.rs`, `caret_after_typing_arabic_is_drawn_at_its_left_end`: fails on
  macOS (ARM64, caret at x = 10 instead of 0) with and without our patch. It passes on Linux in the project's own CI,
  with the same `craft-fonts` commit. The cause on macOS is not known.

## Build

```
python3 scripts/build-craft-components.py --rust-bin /path/to/toolchain/bin
```

The Rust toolchain must be `rust_version` with both `targets` installed
(`rustup target add wasm32-wasip1 wasm32-unknown-unknown`). `wasm-bindgen` and
`wasm-opt` are downloaded at the versions and digests in
`mooring/build-tools.json`. Changing a pin changes the engine and editor digests,
and documents pinned to the previous ones then need the compatibility path in
the PRD (§6) before a release may ship it.

The build stops when a crate's license expression cannot be satisfied by the
permissive allowlist in the script (`ALLOWED_LICENSES`) or when a font license
is not the SIL OFL 1.1. Each package carries `licenses/crates.json` and a
CycloneDX SBOM, `licenses/sbom.cdx.json`; both are covered by the package's pin.
WordCraft records Cargo compiler artifacts separately for its WASI engine and
browser editor. Its inventory uses the artifacts built for those two targets.

## Release

The release workflow builds every package in the recipe after the tag is verified. Then
`scripts/check-craft-packages.sh` requires exactly one package per pin, every
pin a known application once and every manifest the pinned one, before
goreleaser builds the binaries with those pins. `checksums.txt`, which cosign
signs, lists the packages and the accompanying `qualification.json` catalog.
Both are published next to the archives.

The build derives `qualification.json` and `catalog.txt` from the exact same
manifest bytes. Each qualification entry identifies the source commit, patch,
CLI package, engine and editor for one application. The top-level protocol
and engine ABI identify the host interface. Verify the signed checksums
before using the report. The report alone does not change a running host's
pins or grant access to new tools.

A release cannot ship without the packages. If the packages cannot be built
(an unreachable source commit, a font repository or toolchain outage), no
release ships, including an urgent fix. This is deliberate. A binary that
trusts no package would turn Word and Sheet off for every instance that
upgrades. There is no switch to skip the packages; the fix is to repair the
recipe or to release from a tag whose recipe still builds.

Every pull request that changes code checks the packages against the catalog,
runs them through the server and opens the editors through the real host in
Chromium. The server and browser checks run in parallel on the same packages.
A package whose editor does not connect cannot be pinned.

`catalog.txt` here holds the pins this recipe produces. The build fails when it
produces other pins, so a recipe change has to update them visibly
(`--update-catalog`), and a build that is not reproducible stops the release
and the CI jobs.

## Browser gate

A Word or Sheet package may be pinned in `tools/craft-components/catalog.txt` only
when its editor works with the real host (#5362: packages that installed and passed
every server check never connected in a browser). The required CI job
`craft-packages-build` assembles the packages and checks them against the catalog.
Four required jobs then consume the same release set.

- `craft-server` runs the server installation tests and the Word agent profile check.
- `craft-concurrency` runs `sheet-concurrency.spec.ts`.
- `craft-packages` runs the editor suite on two separate servers. The main server
  exercises the live Word upgrade. The foreign-file specs use the current default.
- `craft-demo` walks both halves of the seeded samples on separate servers.

Each browser job compares completed test IDs with its share of the full
Playwright list before reporting success. Without `CRAFT_PACKAGE_SHARD`,
`scripts/ci/craft-package-gate.sh` runs the full package suite.

Each throwaway server has its own data directory, `HOME` and port.
The server trusts exactly the built pins. The packages are installed with `crewship admin instance applications install --file` and turned on,
and `playwright.craft-packages.config.ts` runs `e2e/craft-packages/` in full headed
Chromium under Xvfb with software WebGL. For Word and for Sheet it opens a new
document, takes over editing, types a marker, saves with ctrl+s, reopens it in a
fresh browser context, types a second marker and saves again; the server's head must
hold both markers. A legacy Sheet case starts from native JSON with a populated
cell, converts it in the browser, edits and reopens the workbook, checks the
preserved and edited cells, then downloads and compares the original JSON byte
for byte. Any host refusal ("did not connect safely", "cannot be opened
safely") fails at once. The spec types only once the editor has taken the keyboard
(its canvas or its hidden text input has focus) and saves only once the host shows
the edit: the editor handles keys on its next frame, so on a slow runner keys sent
earlier were lost. The jobs run with every code change: the host, server,
install and route code the gate drives is spread over the tree;
`scripts/ci/test_gates.py` proves that for every host file of the packaged editors
(`test_gate_runs_when_the_host_changes`). Each application is built in a job of its
own (`--application`); **Craft packages build** joins them (`--assemble`) and refuses a
missing or repeated package, a part handed over for another commit and any pin other
than the committed one. The recipe and the pins prove what a package holds; its part's
name does not, since a cached package may come from an earlier commit with the same
inputs. The packages are
cached by the hash of the recipe inputs (this directory, the build scripts,
`mooring/build-tools.json`, `scripts/check-craft-packages.sh` and the Rust pin)
and rebuilt exactly as the release builds them on a cache miss, or when `plan.py`'s
`craft` output reports a change to those inputs or to the CI controls, or a push
whose diff cannot be computed (a new branch, a forced push, a dispatch). A cached
package is still compared with `catalog.txt`, checked against its pin and installed
through the server on every run.

Locally, with a server binary that embeds the UI and a package directory:

```bash
crewship-heavy scripts/ci/craft-package-gate.sh ./crewship build/craft-components/dist "$OUT"
```

`$OUT` holds `server.log`, `seed.log`, `applications.txt`, `report.json` and
`playwright/` (screenshot, trace and browser console of a failed test).
Prefix the script with `taskset -c <one CPU>` to approximate a slow CI runner.

When an editor job fails, CI retains the `editor-actions-<job>-<attempt>`
artifact for one day if trace sanitization succeeds. Each numbered failure
contains a rebuilt `playwright-actions.zip`. Open it with
`pnpm exec playwright show-trace` or read `timeline.json` inside the ZIP.
The timeline lists fixed action names, monotonic start times and durations
in milliseconds. A null duration means the trace ended before the action
returned. Raw traces, screenshots, request data, storage state and action
arguments stay on the runner.

## Nightly builds

A nightly does not rebuild the packages. It publishes the pair of one earlier
release, so the sources and the toolchain are not rebuilt on every run and the
signed files stay the very ones that release published.
`tools/craft-components/nightly-source.json` names the repository, the release
tag, the commit its signing workflow ran for, and the SHA-256 of each package.
The `craft-packages` job of `nightly.yml` downloads those two files with the
release's signed checksums, and `scripts/ci/verify-craft-source.py` fails the
run, with the reason, unless:

- the directory holds exactly the checksums, their signature and certificate, and
  the two packages;
- the checksums are signed by `release.yml` of this repository at that tag and
  commit (Sigstore certificate identity and workflow claims);
- each package's SHA-256 equals the source file and the signed checksums;
- each package's manifest is the one `catalog.txt` pins at the nightly's commit,
  which `scripts/check-craft-packages.sh` then checks again.

The binaries and the image of the nightly are built with that catalog and with
the nightly's own release address, the packages are listed in the nightly's
signed `checksums.txt`, and they are published next to the archives together
with `craft-source.json`, which records where they came from. Nothing is
published when the pair is missing or does not match.

When `catalog.txt` changes, the nightly fails until a release (or a build with
the release recipe) provides the matching pair and `nightly-source.json` names
it. Update the file in the same change as the catalog.

When the Word pin changes, add the replaced pin to `previousWordPackagePins` in
`internal/server/craft_apps.go` in the same change.
`TestEveryReleasedWordPackageKeepsItsDocuments` fails until you do. A Word
document opens only with the package that wrote it, and while one such package
is missing no new Word document can be created.

### Installations without internet access

The two `crewship-craft-*.craftpkg` files are assets of every nightly release,
listed in its signed `checksums.txt`. Copy them to the installation together
with that file, check them with `sha256sum -c --ignore-missing checksums.txt`,
and install each with `crewship admin instance applications install --file`.
The server accepts a package only when its manifest is the one pinned in the
binary, so a copied file that is not the matching one is refused.

## Candidate packages

The Craft candidate packages workflow runs when a pull request changes
`candidate/`, the agent suites, the catalog or worker budget tests, or the workflow itself. Each job builds one pinned application
using the release builder, with separate input pins and output files.
The final job reads the manifests from all five archives and produces
`qualification.json`, `catalog.txt` and SHA-256 checksums. Download the
five `candidate-package-*` artifacts and the matching `candidate-catalog-*`
from the same run. Retention is two days.

These artifacts are unsigned. Use them for qualification only. The workflow
cannot publish a release or change the active pins. Promotion requires
the usual release recipe, reproducibility checks, server and browser gates,
and a verified signed release for the nightly source.

The active release includes Word, Sheet, CAD, FigCraft and PDF. The candidate
recipe is the same until the next application update. Its qualification job
reassembles the five archives, compares both catalogs and package checksums,
runs the server and agent tests, and opens the editors through the browser gate.
The release jobs continue to compare their own packages to the committed pins.

The qualification job extracts each WASI engine and checks its SHA-256 against
the package manifest. To run individual suites with the decompressed modules,
set the corresponding variables to absolute paths and use the same build tags
as [the candidate workflow](../../.github/workflows/craft-candidate.yml).

| Application | Module variable |
| --- | --- |
| CADCraft | `CRAFT_CADCRAFT_ENGINE` |
| FigCraft | `FIGCRAFT_ENGINE_WASM` |
| PdfCraft | `PDFCRAFT_WASM` |
| WordCraft | `WORDCRAFT_AGENT_TEST_WASM` |
| GridCraft | `GRIDCRAFT_ENGINE_WASM` |
| DeckCraft ([preview](preview/README.md)) | `DECKCRAFT_ENGINE_WASM` |

```sh
go test -count=1 -tags real_craft_engines ./internal/craftagent/wordcraft -run '^TestEveryWriteToolKeepsTheRestOfARichDocument$'
go test -count=1 -tags real_craft_engines ./internal/craftagent/wordcraft/wordcrafttest
go test -count=1 -tags real_craft_engines ./internal/server -run '^TestCraftWASIDiscovery$'
# Linux worker RSS requires /proc.
go test -count=1 -tags real_gridcraft_engine ./internal/api -run '^TestHostedGridcraftWorkerBudgetReal$'
```

Discovery requires all four non-workbook modules. Select a single application
with e.g. `-run '^TestCraftWASIDiscovery$/^figcraft$'`. Missing inputs fail the
selected tests. For local adapter tests only, CADCraft also accepts a native
executable, and WordCraft and PdfCraft accept `WORDCRAFT_AGENT_TEST_CLI` and
`PDFCRAFT_CLI` respectively when their WASI variables are unset.
