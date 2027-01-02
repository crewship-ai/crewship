# Seed showcase content

Files posted by the `crewship seed` showcase phase
(`cmd/crewship/cmd_seed_showcase.go`, catalogue in `../showcase.go`). All
samples look like www.crewship.ai (`source/look.py`, App style `crewship`). Some
tell how a weekly report becomes a routine; the others are sets for six lines of
work: jobs for a client, accounting, manufacturing, an agency, IT services and an
online shop. Files of one set use the same numbers, so change them together. Every number, person and company is made up. Text
about Crewship must be true for the release it ships with.

| Files | What | Posted to |
| --- | --- | --- |
| `app/<slug>/app.json`, `dashboard.json` | an App made of blocks | `POST /api/v1/pages/artifacts` |
| `app/<slug>/rows/<collection>.json` | its rows; dates are moved to around today | `POST /api/v1/pages/{slug}/artifact/data/{collection}` |
| `app/<slug>/` other files | pictures, model, drawing, PDF | `POST /api/v1/pages/{slug}/artifact/files` |
| `word/*.json` | native WordCraft | `POST /api/v1/pages/{slug}/craft/initialize` |
| `sheet/*.xlsx` | workbooks with stored results | same |
| `file/*` | PDF, DXF, FigCraft and PowerPoint files | same |

`sheet/*.json` are the native GridCraft documents that
`TestShowcaseSheetsStoreFormulaResults` compares the workbooks with. They are
not embedded, and neither are `source/`, `word/02-zapis-z-porady.*` (a fixture of
`e2e/craft-packages`) and `mirror/` (fixtures of web tests).

## Regenerating

The scripts in `source/` need Python with `ezdxf`, `numpy`, `openpyxl`,
`fonttools`, `brotli`, `pillow`, `python-docx` and `reportlab`, and Node.

| Script | Makes |
| --- | --- |
| `apps.py <app dir>` | `app.json`, `dashboard.json` and the rows of Meet Crewship, Crew at work and Harbour office |
| `kits.py <app dir>` | the same for the other Apps; what Crewship, explained says must match `docs/features.mdx` |
| `models.mjs <checkout with node_modules> <showcase dir>` | their 3D models and product pictures, from `models.html` |
| `logo.mjs <checkout with node_modules> <showcase dir>` | the Crewship logo as pictures; every sample shows it |
| `bracket.py <showcase dir>` | the drawing of the motor bracket |
| `kit_pdfs.py <showcase dir>` | the quote, the data sheet, the month summary and the catalogue |
| `kit_docs.py <out dir>` | the other Word documents; then `wordcraft-cli convert` to `.json` |
| `kit_sheets.py <out dir>` | the other workbooks; then `gridcraft-cli convert` to `.xlsx` and `.json` |
| `kit_decks.py <showcase dir>` | the campaign pitch and the quarter in IT |
| `hero.py`, `scenes.html`, `scenes.mjs` | pictures of Meet Crewship; the ship comes from `docs/assets/readme/banner-day.png` |
| `plan.py <out dir>` | the floor plan as DXF and as three GLB models, from one list of walls |
| `render.html`, `render.mjs` | pictures of Harbour office, from the models |
| `pdfs.py <showcase dir>` | the offer and Crewship on one page |
| `quote.py <out.xlsx>` | the price quote; then the same as `cost.py` |
| `cost.py <out.xlsx>` | the cost plan; then `gridcraft-cli convert` to `.xlsx` (stores the results) and `.json` |
| `week.py <ship.jpg> <out.docx>` | the first week; then `wordcraft-cli convert` to `.json` |
| `deck.py <showcase dir>` | the presentation Meet Crewship, from the pictures and text of the App; needs only Python |
| `fig.py <out.figcraft>`, `fig_banners.py <out.figcraft>` | the designs; then `fig_run.py`, which places the logo, opens it in FigCraft and saves it with its thumbnail |

`eng.mjs` runs the WASI engine of an unpacked Craft package in Node, for a
computer without the command-line tools.

After regenerating, run `go test ./cmd/crewship/ -run 'TestShowcase|TestSeedShowcase'`,
then a seed against a dev server and open each item. Changing a slug changes
what an already-seeded workspace considers "already present".
