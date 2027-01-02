# Preview recipe

Craft applications being prepared. They are in neither the release nor the
candidate recipe and in no catalog, so no server offers them. The `presentation`
job of [the candidate workflow](../../../.github/workflows/craft-candidate.yml)
builds DeckCraft when a change concerns it and runs the agent's presentation
tools on the packaged engine. It publishes no package.

DeckCraft links 16 `symphonia` 0.5.5 crates under MPL-2.0. The build admits them,
and `colored` 2.2.0 and `option-ext` 0.2.0 if a WebAssembly target links them, by
exact version and checksum, for DeckCraft only; the package carries their license
and where the source is (`notices/`). Any other license outside the shared list,
CDLA and NCSA included, stops the build.

| File | Change |
|---|---|
| `engine/src/io.rs`, `engine/src/cmd/{file,design,review}.rs` | file I/O and the clock are the browser's only on `wasm32-unknown-unknown`, not on every `wasm32`; no `process::id()` on WASI |
| `engine/src/recovery.rs`, `engine/Cargo.toml` | the clock comes from `std` on WASI, not `js-sys` |
| `fonts/build.rs` | WebAssembly builds also embed Carlito, Caladea and Liberation, the stand-ins for Calibri, Cambria, Arial, Times New Roman and Courier New |
| `ui-egui/src/app/files.rs`, `ui-egui/src/backstage.rs`, `ui-egui/src/backstage/{info,print}.rs`, `apps/deckcraft-web/src/host.rs` | in a page that keeps the files, only Save of the presentation the page sent is a version (`saveAs` false); Save As, exports, prints and other open presentations are copies (`saveAs` true) and leave that presentation unsaved and in place; `.deckcraft` is not offered |
| `apps/deckcraft-web/index.html` | no icon link, as in the other file applications |

Upstream tests that describe the replaced saving (`host_save_tests.rs` and the
backstage tests of Save As in a page) don't fit this patch and are not run here.

`deckcraft-show.js` is Crewship's own script in the DeckCraft bundle only. It starts
and ends the slide show over a port of its own, with the page API DeckCraft already has.

Known limits on WASI: the engine's own `--automation-*-root` options are not
expected to work (they need `canonicalize`), so the host's single mounted folder is what
confines it. Date fields keep the text saved in the file.

Build, on a Linux build host only:

```
python3 scripts/build-craft-components.py --preview-app deckcraft --rust-bin /path/to/toolchain/bin
```

The package goes to `build/craft-preview/deckcraft/`.
