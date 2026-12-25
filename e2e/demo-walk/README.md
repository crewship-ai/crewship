# Demo walk

Opens every sample `crewship seed` creates, once as its owner and once as an
ordinary member, and fails when that person would see anything but its content.

- The list comes from `cmd/crewship/seeddata/showcase.go`, so a new sample is walked without a change here.
- Word, Sheet, CAD, FigCraft, PDF and presentations open in their real editor; the test looks at the drawn pixels, since those editors draw on a canvas.
- The walk checks each App screen for content, pictures and rendered 3D models in view. It only clicks a tab when switching screens.
- The demo pages with panels must have data and must not wait for a container.
- A refusal, *Nothing is shared here yet*, a script error or an answer 5xx fails the sample. Each leaves `seen.png` in the output.

CI runs both required shards on one runner. Each starts a fresh server and seeds
its own database. A failed shard publishes `demo-evidence-<shard>-<job>-<attempt>`
for three days.
Each failed sample has a `seen.png` when the browser could take a screenshot.
Open `playwright-actions.zip` with `pnpm exec playwright show-trace` to see action
timings. Use the job log for the error. The export omits request data, page
snapshots, action arguments, source files and logs. Raw traces stay on the runner.

`scripts/ci/craft-package-gate.sh` runs it on a throwaway server, in the check that
guards every merge. Only this part
(on a Mac without the documents, whose applications need a Linux server):

```bash
CRAFT_GATE_ONLY=demo scripts/ci/craft-package-gate.sh <crewship binary> <package folder> <output folder>
```

Against a server that is already seeded, set `DEMO_WALK_ORIGIN`, `DEMO_WALK_WORKSPACE`,
`DEMO_WALK_EMAIL` and `DEMO_WALK_PASSWORD`, and `DEMO_WALK_KINDS` to the applications it has:
`pnpm exec playwright test --config=playwright.demo-walk.config.ts`. It adds one synthetic
member per worker to that workspace.
