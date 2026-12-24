# Sample Apps made of blocks

Four Apps described by `app.json`. Crewship draws them; there is no HTML. All
names, numbers and pictures are made up.

| Folder | Shows | Style |
| --- | --- | --- |
| `sales-overview` | metrics, charts, a table and cards on two screens | clean |
| `house-gallery` | a cover picture, a gallery, cards with pictures, tabs, a PDF | editorial |
| `garden` | a page for one customer: a logo, a 3D model, tasks, photos, a price offer and a drawing in PDF, a team diary and a questionnaire | editorial |
| `customer-report` | a monthly report with a chart, next steps and pictures | vivid |

Check a folder without signing in:

```bash
crewship page artifact check examples/app-kit/sales-overview
```

Save one as a private App and fill it with its data:

```bash
cd examples/app-kit/sales-overview
jq -n --rawfile app app.json --rawfile dashboard dashboard.json '{entrypoint: "app.json", files: [
  {path: "app.json", media_type: "application/json", content: $app},
  {path: "dashboard.json", media_type: "application/json", content: $dashboard}]}' > /tmp/manifest.json
crewship page artifact create sales-overview --name "Sales overview" --file /tmp/manifest.json
for file in rows/*.json; do
  crewship page artifact data batch sales-overview "$(basename "$file" .json)" --file "$file"
done
```

The others also show pictures and a PDF. Write the data first, because its
files name version 1. Copy the `photos` and `docs` folders into a folder of the
crew's shared folder, here `house-gallery`, and attach them. Each command makes
one version:

```bash
crewship page artifact files add house-gallery --crew <crew> --base-version 1 --to photos \
  shared/house-gallery/photos/{lake,forest,hill,street,river,yard}.png
crewship page artifact files add house-gallery --crew <crew> --base-version 2 --to docs \
  shared/house-gallery/docs/catalogue.pdf
```

## A page for each garden

`garden` is a template for a company that has a page for every customer. Make one
App per garden: the readers of an App can open everything in it, so two customers
never share one. Create it with its data and files in one step, in the web app under
New artifact, App, From template, or with:

```bash
crewship page artifact create novak-garden --name "Novák garden" --template garden --language cs --time-zone Europe/Prague
```

`cs` holds the Czech texts, rows and documents; the pictures, the logo and the model
are shared by both languages. The dates in the rows are written as if today were
Monday 12 April 2027, and a new App gets them moved to around the day it is made.
Keep the screens and the IDs of the blocks, and replace the texts, the rows and the
files.

The last screen is a questionnaire with `"answers": true`: each person has one set
of answers, which only that person and the people who can edit the App read. A
customer without an account fills it in through a client link. A 3D model has to be a GLB file
without compression; export SKP, STEP, IFC and OBJ files to GLB first.
