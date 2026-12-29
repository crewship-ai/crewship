# Browser acceptance tests

Choose a suite by its server and data prerequisites. The configurations
below serve different purposes; combining them would mix fresh-instance,
authenticated-server and isolated-fixture tests.

## Suite selection

For the fresh installation suite, set `PLAYWRIGHT_BASE_URL` to the disposable
server and `CREWSHIP_SETUP_TOKEN_FILE` to the matching `bootstrap-token` file.
Use the current file after every server restart. The suite reads it only
when submitting the first administrator form. Leave tracing off to keep
the setup code out of test artifacts.

| Configuration | Tests and prerequisites | Caller |
| --- | --- | --- |
| [playwright.wordcraft-ce.config.ts](../playwright.wordcraft-ce.config.ts) | Explicit C-E native WordCraft journeys and latency; owned shared document, two writer identities and real integration observations required; missing inputs fail | [WordCraft C-E acceptance](wordcraft-ce/README.md) |
| [playwright.prd-acceptance.config.ts](../playwright.prd-acceptance.config.ts) | `acceptance/prd/*.acceptance.ts`: PRD acceptance scenarios; quick mode against a running test server, full mode against a deployed origin; accounts only from `PRD_*` variables | `pnpm acceptance:prd`, see [PRD acceptance](../docs/development/prd-acceptance.md) |
| [playwright.config.ts](../playwright.config.ts) | Main local suite with an explicit `testIgnore` list; requires an authenticated test instance | `pnpm test:e2e`, `pnpm test:e2e:ui` |
| [playwright.pr.config.ts](../playwright.pr.config.ts) | `pr-contract.spec.ts`: authenticated desktop workflow and phone contract | [ci.yml](../.github/workflows/ci.yml), `playwright-pr` job |
| [playwright.fresh.config.ts](../playwright.fresh.config.ts) | `onboarding-wizard.spec.ts`; disposable, never-bootstrapped database, no shared login state | `onboarding-journey` in [ci.yml](../.github/workflows/ci.yml), plus the [devcontainer workflow](../.github/workflows/e2e-devcontainer.yml) |
| [playwright.nightly.config.ts](../playwright.nightly.config.ts) | Authenticated seeded instance; workflow selects gate/drift buckets | [nightly-e2e.yml](../.github/workflows/nightly-e2e.yml) |
| [playwright.reveal.config.ts](../playwright.reveal.config.ts) | `credential-reveal.spec.ts`; isolated fixture server on port 3914 | `playwright-pr` in [ci.yml](../.github/workflows/ci.yml) |
| [playwright.pool-ui.config.ts](../playwright.pool-ui.config.ts) | `provider-pools.spec.ts`; isolated fixture server on port 3913, no provider request | `playwright-pr` in [ci.yml](../.github/workflows/ci.yml) |
| [playwright.collab.config.ts](../playwright.collab.config.ts) | `collab-*.manual.ts`: two-identity Docs/Design collaboration acceptance (#5144); throwaway server with its own Docs engine, owner/MEMBER/VIEWER accounts, restarts the server mid-run | `scripts/collab-throwaway.sh`, manual-only configuration; separate from default/nightly discovery |
| [playwright.restricted.config.ts](../playwright.restricted.config.ts) | `restricted-member-shell.spec.ts`; isolated fixture server on port 3912, every API response mocked | `playwright-pr` in [ci.yml](../.github/workflows/ci.yml); gate guarded by [restricted-shell-gate-test.sh](../scripts/restricted-shell-gate-test.sh) |

The three isolated UI suites (reveal, pool UI, restricted) serve the built static export; follow their CI
build prerequisites when reproducing them. Their fixed ports are separate
from the live development slots. The shared server/URL settings for the main,
fresh, PR and nightly suites live in [playwright.shared.ts](../playwright.shared.ts).

## What fails CI

The authoritative nightly membership is `GATE_SPECS` and `DRIFT_SPECS` in the
[nightly workflow](../.github/workflows/nightly-e2e.yml). Do not copy those
changing lists into this README.

- **Gate bucket:** failures fail the workflow. Promote a repaired spec only
  after verifying it with the nightly configuration and concurrency.
- **Drift bucket:** existing outcomes are recorded in
  [e2e-drift-baseline.json](../scripts/ci/e2e-drift-baseline.json). New failures,
  flaky results, skips, unexecuted tests and missing tests fail the workflow;
  this bucket is not unconditionally allowed to fail. The workflow also
  maintains an issue describing outstanding test debt.
- **Coverage guard:** detects unclassified browser specs, subject to the
  workflow's explicit exclusions. Update the relevant bucket when adding or
  renaming a spec.

`visual.spec.ts` is explicitly excluded: its checked-in images target macOS,
while CI runs Linux, and several tested routes need updating. Rewriting the
spec and regenerating the appropriate baselines belong together; exclusion is
not evidence of passing visual coverage. The main local configuration has
additional ignored legacy specs; nightly selection is a separate mechanism.

CI installs browsers through the shared
[setup-playwright-browser action](../.github/actions/setup-playwright-browser/action.yml).
That action handles browser caching and dependency installation; use the same
path when changing workflows rather than adding another installation recipe.

## Running against a development instance

Install dependencies and the browser, then select an already-running disposable
or dedicated test instance:

```bash
pnpm install
pnpm exec playwright install chromium
export PLAYWRIGHT_BASE_URL=http://localhost:3013
export CREWSHIP_INSTANCE_ID=local-dev3
# Set E2E_EMAIL and E2E_PASSWORD to an existing test user's credentials.
pnpm test:e2e --project=chromium
```

The URL above is the dev3 example; choose the instance assigned to your work.
Tests can create, update and delete resources. Do not point them at production
or use a shared database as a fresh-onboarding fixture.

Setting a nonempty `PLAYWRIGHT_BASE_URL` disables automatic Next.js startup.
Without it, shared configuration starts/reuses `pnpm dev` at `NEXT_PORT`
(default 3001); this does not start the Go backend. `pnpm test:e2e:ui` uses the
same main configuration with Playwright's interactive interface.

On a host missing browser libraries, install the required dependencies through
your host provisioning or `pnpm exec playwright install --with-deps chromium`.
The latter changes system packages and may require elevated permissions.

## Live chat during a crew rebuild

This opt-in browser probe uses a real provider and rebuilds the specified test
crew. Run it in an exclusive window against a disposable instance or an assigned
dev slot, with a pre-provisioned fixture crew and an agent the test account can
chat with. Set `E2E_EMAIL` and `E2E_PASSWORD` through the fixture credential
store before invoking it. Remote runs also require `CREWSHIP_E2E_DEV_HOSTS`, a
comma-separated list of exact lowercase hostnames for authorized dev slots.
Remote targets require HTTPS on the default port. With an empty list only
loopback targets are accepted.

```bash
python3 e2e/chat-rebuild-live.py --base-url http://127.0.0.1:8110 \
  --workspace "$FIXTURE_WORKSPACE" --crew "$FIXTURE_CREW" --agent "$FIXTURE_AGENT" \
  --report /tmp/chat-rebuild-live.json
```

The Python Playwright package and Chromium are required, as in the customer
browser fixture. The probe waits for a streamed answer and an active rebuild,
queues a follow-up, and reloads while the original run is active. It checks the
unsent draft, the new WebSocket's run state, durable message order, and a fresh
sign-in. It leaves the completed fixture conversation for inspection. The JSON
report contains stage timings and outcomes.

## Authentication and server fixtures

[global-setup.ts](global-setup.ts) authenticates once using `E2E_EMAIL` and
`E2E_PASSWORD`, then writes state under
`~/.crewship/e2e-auth/crewship-e2e-auth-<instance>.json`. The instance comes from
`CREWSHIP_INSTANCE_ID`, then `NEXT_PORT`, then `default`; set a distinct value
for concurrent targets. The directory is created with mode 0700 and the state
file is tightened to 0600. It contains authenticated cookies and must not be
committed or attached to an issue.

The main, PR and nightly configurations reuse this state. Use
[fixtures/auth.ts](fixtures/auth.ts) for ordinary authenticated feature specs;
repeated per-test logins can hit authentication rate limits. Fresh-onboarding
and isolated UI fixtures intentionally use different setup.

Some PR/nightly scenarios require server-generated inbox or feedback state
that a provider-free test instance would not otherwise produce. CI starts its
server with `CREWSHIP_E2E_FIXTURES=1`; the opt-in handlers in
[internal/api/e2e_fixtures.go](../internal/api/e2e_fixtures.go) create that state
through the intended producer paths. A normally started server does not expose
those fixture routes. Use a dedicated test instance to reproduce these flows;
the fixture flag is not a requirement for ordinary product operation.

## Adding coverage

Place browser specs in `e2e/`, with shared fixtures in `e2e/fixtures/`. Keep
component and frontend logic tests beside their implementation for Vitest.
Choose the correct configuration and CI bucket, state any provider/Docker/data
prerequisites, and use cleanup appropriate to resources the test creates.

Prefer a shallow route smoke check or a focused feature interaction. The PR
contract subset does not stand in for provider-backed chat or agent execution;
those require their own runtime fixtures. A manual probe or a screenshot from
a past run is not a substitute for a reproducible regression test.

## Collaboration acceptance with two identities

The `*.manual.ts` names are intentional: only the dedicated configuration
discovers this suite. The default and nightly `*.spec.ts` suites are unchanged;
no CI exclusion, protected control change or approval exception is required.

`scripts/collab-throwaway.sh --binary ./crewship` starts a throwaway server
(`scripts/throwaway-server.sh run --documents`), runs the Docs engine on that
instance's own sockets, seeds `--offline-demo --with-users` and runs
`playwright.collab.config.ts`. Each scenario creates its own Doc or Design
through the CLI and signs in the owner, a MEMBER with a write grant and a VIEWER
with a comment grant in separate browser contexts; two windows of one account
prove nothing about rights. Set `COLLAB_EVIDENCE_DIR` to keep every video and
screenshot. The binary must embed the web export with Design enabled. The owner
password can be overridden with `COLLAB_OWNER_PASSWORD`; keep it a throwaway
fixture value, because a failed scenario's trace records the sign-in request. On the
shared dev host run the whole script through `crewship-heavy`, and pass the
variables it needs with `CREWSHIP_BATCH_ENV`. Docker is not reachable inside a
`crewship-heavy` job, so the instance's own teardown there cannot list its
containers and exits non-zero after the tests; read the Playwright summary, then
remove the instance from outside the job with
`scripts/throwaway-server.sh stop <name>` (same `CREWSHIP_THROWAWAY_STATE`).

For four people, run `scripts/collab-throwaway.sh --binary ./crewship --four-people docs`.
Select `native` for Word and Sheet on a Linux build with installed Craft packages,
or `all` for both. The script starts the same private Docs service in every mode.
The test refuses an unavailable native profile. A Docs pass covers Docs only.

Set `COLLAB_OWNER_EMAIL` and `COLLAB_OWNER_PASSWORD` for the demo owner, and
`COLLAB_EDITOR1_EMAIL` through `COLLAB_EDITOR3_EMAIL` with their corresponding
`_PASSWORD` variables for the baseline, issue-create and routine-run MEMBER
profiles from the [demo roster](../docs/development/demo-rbac.md). The last two
have one extra capability outside pages. All three must be unable to read the
test page before sharing. The owner password goes to the seed on standard input.
Set `TEST_LEDGER_DIR` to a private directory outside the output tree and
`COLLAB_SCRATCHPAD` to a directory for screenshots and timings. The wrapper
obtains the origin from the throwaway manifest and the workspace from the CLI.
For interrupted runs see [the recovery helper](fixtures/test-page-ledger.ts).
A record without an ID from a successful creation requires manual review.

Docs CO03 marks itself an expected failure only when the known caret defect
(#5162) actually interleaves the typed text: every typed character is still
there and the server holds the same text. A dropped edit fails hard; a clean
run passes normally. Design G06 (an unshared commenter is not told access was
removed) needs #5179 and fails on a build without it.

Presence/carets, Design selection/local undo, stable restart epochs, retained
restore work and historical routes are positive assertions against current main.
The conditional CO03 interleave debt above and Design drag/layout regression
#5283 remain explicitly reported when reproduced. G08 separately edits a real UI
property offline and proves the exact server value and reload after reconnect;
it does not prove offline draft durability or fix the drag defect. The guarded
#5283 case first proves the server received the exact local value, then marks
only the reversed-direction assertion as expected failure when the warning and
wrong local direction actually occurred. Missing delivery fails normally.
An expected failure is not a PASS of that criterion. Historical-link cases use
real known snapshots with different live content, rather than checking URL alone.

## Deterministic routine executions on a live server

`routines-live-contracts.py` runs 50 saved recipes through an authenticated CLI
against a real server, then repeats one recipe 20 times and checks transform
admission. It creates its own workspace and restricted crew, verifies business
outputs against durable run records, writes each result immediately, and deletes
only its generated workspace. The active CLI profile is never changed.

```bash
crewship-heavy python3 e2e/routines-live-contracts.py \
  --binary /path/to/crewship \
  --server http://127.0.0.1:8082 \
  --output /mnt/dev-workspace/tmp/builds/routines-live-new-run
```

The output directory must be new. Use the same server hostname the CLI token was issued for. Pass `--profile`
when running from a worktree outside the configured directory binding. An OWNER account able to create workspaces and
crews is required. Setup or cleanup failures must be investigated; they are not
successful runs. This suite covers deterministic transforms, expr/CEL, ordered
foreach, DAG dependencies and conditions. Fifty recipes and twenty repetitions
are reported separately. Browser flows, models, HTTP credential injection,
integrations, permissions and other API domains belong in additional suites;
this result cannot certify the whole product. No paid model or external service
is called.

Use `--bucket access` to provision one fresh synthetic account and exercise
MEMBER, MANAGER, ADMIN and VIEWER against saved routines and a second workspace.
The account is intentionally retained because the public API cannot delete it;
its memberships and temporary CLI config are removed. No existing account or
password is changed. Add `--browser` to verify that a MEMBER sees both low and
medium notifications addressed to its crew and its workspace in the browser
API and Inbox UI. This requires the installed Playwright dependency and browser.
Credentials reach the browser driver through stdin and are excluded from reports.

Cross-workspace requests explicitly set `workspace_id` to the target workspace:
the CLI injects its selected workspace into query parameters, and the server
resolves that parameter before the path's workspace ID.

### Complex foreach and real queue contention

Select `--bucket workflows` with the same command and a fresh output directory.
It executes five 32-item foreach recipes with two body steps, upstream outputs,
shared inputs and different parallelism limits. It then enqueues 14 co-due
agentless runs, submitting the two high-priority requests last. Short datetime
waits hold the dispatcher slots so the test can observe whether high-priority
requests enter the saturated first wave. Every result is checked for its own
input-derived output, zero cost, durable completion and lack of lost/duplicate
runs. This measures deferred dispatch, not contention on a model agent.

The queue test takes about 35 seconds after setup and needs a test instance with
an otherwise quiet dispatcher. It has a 65-second polling deadline and records
per-run delay after `fire_at`; concurrent completion order is not guaranteed.
An unobservable first wave fails the check rather than silently claiming
priority coverage.

The workflows bucket also verifies state written by a routine, read by its next
run, repaired through the operator API, and removed/cleared. It checks budget
set/clear and negative-value validation with a zero-cost routine; enforcement
against actual paid spend still requires a separate authorized model scenario.

Harness failure-path checks (simulated subprocess/API failures, no real run):

```bash
crewship-heavy env PYTHONDONTWRITEBYTECODE=1 python3 e2e/routines_live_contracts_test.py
```

Cleanup attempts all fixture resources even when cancellation, logout or a
workspace deletion fails. Temporary credential removal runs in `finally`;
the scenario reports cleanup failures after all attempts.

## Notifications and the save bar

`node e2e/save-bar-toasts.browser.mjs` runs the real save bar, notifications and
stylesheet in Chromium on desktop and phone sizes and fails when a notification
covers the bar. It needs no server.

## Proposal component acceptance

`crewship-heavy node e2e/proposal-card.browser.mjs` bundles the real proposal
component against A1 handler fixtures into a temporary directory and serves it
on an OS-selected loopback port. Chromium checks desktop and phone keyboard
controls, independent drafts, reload, identical-key retry and access loss.
It uses no authentication, shared application or live data; install the locked
Playwright Chromium browser first. This is component evidence, not real A2 API
or agent integration acceptance.
