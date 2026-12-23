# Demo walk

Opens every sample `crewship seed` creates, once as its owner and once as an
ordinary member, and fails when that person would see anything but its content.

- The list comes from `cmd/crewship/seeddata/showcase.go`, so a new sample is walked without a change here.
- Word, Sheet, CAD, FigCraft, PDF and presentations open in their real editor; the test looks at the drawn pixels, since those editors draw on a canvas.
- An App is walked screen by screen: content, pictures, nothing still loading.
- The demo pages with panels must have data and must not wait for a container.
- A refusal, *Nothing is shared here yet*, a script error or an answer 5xx fails the sample. Each leaves `seen.png` in the output.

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
