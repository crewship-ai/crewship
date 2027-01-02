# Script catalog

Run repository commands from the product checkout root. Start with the
entrypoints below; individual scripts document arguments and prerequisites in
their headers or local README. The presence of a script is not a promise that
it is safe against a shared development instance.

## Common entrypoints

| Task | Entrypoint | What it does |
| --- | --- | --- |
| Check a commit before pushing | `python3 scripts/ci/preflight.py [base] [--head revision]` | Defaults to `origin/main...HEAD`. Use a clean checkout, Python 3.11+ with PyYAML, Go, Bash, Node.js and installed pnpm dependencies. Linux also needs ShellCheck. Go runs the actionlint version pinned in the selected workflow and may need to download it. Runs local checks in a disposable clone, including Changelog Guard without PR label or bot exemptions, timestamp, migration and Docker API checks for Go changes, changed Go packages and their direct importers. Changes to TypeScript files (.ts or .tsx) also check test types against the complete project after generating Prisma types. Standalone Go tests that scan other packages run when their source inputs change, outside the package test budget. Package tests share 120 seconds, with changed packages first. Interrupted and pending packages are named as CI. A recorded failure still returns 1. Before generation, changes to the OpenAPI spec, API routers, docs or CLI sources run fast checks for endpoint evidence, response schemas and CLI parity. CI runs the full strict inventory. Production Go changes under `cmd/` or `internal/` run the audit writer guard, and CLI source changes also check JSON/YAML tags. The Shell inventory reads the selected workflow and checks the skip budget before running independent scripts in parallel. Unrecognized steps fail the inventory. GitHub-only checks and Linux-only scripts on other hosts appear as CI with a reason and did not run. Exit 0 means local checks passed, 1 indicates failure or invalid input, 2 means only CI checks remain. GitHub checks remain required. |
| Start development | `./dev.sh start` | Starts the instance's Go/Next.js services; use `status` to inspect first |
| Build a release-style binary | `make build` | Builds and embeds the UI, then builds Go |
| Stage a released agent client | `scripts/stage-agent-cli.sh TARGET BINARY` | GoReleaser post-build hook only: copies the already built Linux CLI beside its artifact as `crewship-agent-cli`; ignores Darwin/Windows targets. Does not install or provision a running container. |
| Mooring dev release assets | `python3 scripts/build-mooring-runtime.py --release-dev EXACT_SHA` | In a clean committed Linux source tree, build the pinned Rust runtime, WASM SDK and isolated WordCraft editor. Requires the pinned Rust/WASM toolchain and frozen pnpm install. Fetches only pinned public source/font inputs and locked WordCraft dependencies; includes licenses. Writes only ignored generated assets; enables no environment or route. Build output requires separate application and authorization acceptance. |
| Mooring build isolation checks | `python3 -m unittest discover -s scripts -p test_build_mooring_runtime.py` | Synthetic owned Git repositories, bounded tool archives and execution of a flat editor package with a real WASM snippet import. Requires Node.js; no network, Rust compiler or live environment. |
| Fast pre-push checks | `bash scripts/verify.sh quick` | CI helper tests, toolchain/build-path checks and workflow lint; not the full test suite |
| Backend pre-push checks | `bash scripts/verify.sh go` | Quick checks plus the Go test wrapper and `go vet` |
| Full pre-push entrypoint | `bash scripts/verify.sh full` | Adds frontend lint, types, coverage and static export build |
| Whole frontend coverage audit | `pnpm test:coverage:full` | Measures handwritten application routes, components, hooks, libraries and stores; writes `coverage/full-frontend/` and fails when any measured file has less than 90% lines or branches. This broader audit is separate from the historical shared-module CI gate and currently reports outstanding coverage debt. |
| CLI subprocess coverage | Set `TEST_CREWSHIP_CLI_COVERAGE_DIR` to an existing absolute output directory when running `go test ./cmd/crewship` | Instruments the shared acceptance-test binary for `cmd/crewship`. Export its counters with `go tool covdata textfmt -i="$TEST_CREWSHIP_CLI_COVERAGE_DIR" -o=cli-subprocess.out`; combine matching statement blocks with the ordinary test profile. The subprocess report alone does not include in-process unit tests. |
| Full Linux installer acceptance | `go run ./scripts/ci/installer-qualification --artifact-dir FULL_RELEASE_DIRECTORY --installer scripts/install.sh --revision FULL_SHA` | Fresh pinned container; unchanged installer, matching full-server/SDK/sidecar/entrypoint, new DB, embedded UI and confirmed owned cleanup. Requires local pinned image; see [scope](ci/installer-qualification/README.md). Release packaging rehearsal prepares the image and full artifacts. |
| Inspect trusted CI control inventory | `python3 -m unittest discover -s scripts/ci -p test_inventory_guard.py` | Tests the main-owned, metadata-only guard; administrator exceptions require a separate exact-head dispatch. See [trust limits and rollout](../docs/runbooks/ci-inventory-guard.md) |
| Profile one API race partition | Manual **API race diagnostics** workflow on protected `main` | One fresh measured migration template and one unchanged partition; CPU and optional allocation stacks from public synthetic tests. No required gate or budget change. The caller pins source/run/attempt and output; `ci/api-race-profile.py` is not a stage/provider profiling command. |
| Mooring native/WASM fixtures | `bash scripts/ci/mooring.sh` | Requires Rust with the WASM target, Node and wasm-bindgen 0.2.129; runs offline native workspace tests, builds the actual WASM client and executes its shared fixture cases through the generated ABI. CI verifies the pinned binding-tool archive before extraction. |
| Public actual Mooring fixtures | `python3 scripts/ci/mooring-actual-fixtures.py --output NEW_ABSOLUTE_DIRECTORY` | Builds the native service, WordCraft WASM SDK and public D1/D3 checkpoints from a clean committed checkout; records source and input byte hashes, with no private prebuilt fixtures. |
| ALL actual Mooring integration cases | `python3 scripts/ci/mooring-actual.py --fixtures FIXTURES_JSON --results NEW_DIRECTORY` | Runs every inventoried Linux `mooring_rust_integration` test individually under the race detector; rejects source/inventory drift, missing tests, skips and failed processes. |
| Actual Mooring test discovery | `go run scripts/ci/mooring-actual-discover/main.go REPOSITORY_ROOT` | Parses tagged Go test declarations and build headers with the standard Go AST; the ALL actual runner compares this complete inventory before executing tests. |
| Actual Mooring execution evidence | `python3 scripts/ci/mooring-actual-results.py --package PACKAGE --test TEST GO_EVENTS_JSONL` | Verifies exact Go run/pass evidence; package success alone and missing, duplicate or skipped results fail. |
| PR throughput evidence | `python3 scripts/ci/pr-throughput.py --since YYYY-MM-DD --output /tmp/throughput.json --raw-output /tmp/throughput-raw.json` | Read-only bounded GitHub queries for merged PR latency, workflow attempts, failures and queue/execution; see [metric definitions and limitations](ci/pr-throughput.md) |
| Plan repository merge policy | `python3 scripts/ci/repository-policy.py --output /tmp/policy-plan.json` | Reads the current main ruleset and prepares a preservation-first queue/CodeQL plan. Every `--apply --plan ...` requires `--analysis-commit ...` for reviewed source already on main and actual PR canary review; queue activation also requires `--documentation-commit ...`. See [the policy runbook](../docs/runbooks/ci-cd-implementation-2026-09-11.md#review-and-apply-repository-policy-2932) |
| Documentation inventory | `make docs-inventory:strict` | Checks documented API/CLI references and writes ignored inventory reports |
| Built chat XLSX worker | `pnpm test:chat-xlsx-worker` after `pnpm build` | Exercises the shipped local XLSX worker in Chromium with synthetic saved formulas, coordinates, corruption, macros and resource bounds |
| Built chat table worker | `pnpm test:chat-worker` after `pnpm build` | Exercises the actual bundled worker in Chromium with synthetic quoted Unicode data, malformed input and resource bounds; requires the Playwright browser |
| Browser tests | See [e2e/README.md](../e2e/README.md) | Selects the appropriate suite and target instance |

The verification script's current Go timeout is 25 minutes. Some full local
runs on the shared development server have exceeded that for one package; a
timeout is an incomplete run, not a pass. Record the command and result when
running the full suite with a deliberately adjusted timeout. Mutation tests
(`make mutation`) are a separate, expensive check scoped by `.gremlins.yaml`.

The Security Gitleaks job also runs
`GITLEAKS_REQUIRED=1 python3 scripts/ci/test_gitleaks_fingerprints.py GitleaksFingerprintTests.test_exact_exception_preserves_other_values_at_the_same_path_and_line -v`
after installing its checksum-verified scanner. It scans generated canaries in an
owned temporary Git repository and proves an exact historical fingerprint
exception cannot hide another value at the same file, rule and line. Other test
discovery can skip this tool-dependent test; Security requires actual execution.

## Build, generated assets and release support

| Script | Responsibility / outputs |
| --- | --- |
| [build-stamp.sh](build-stamp.sh) | Reads Git identity correctly in worktrees; supplies build metadata |
| [WordCraft native source preparation](../tools/wordcraft-mooring-native/README.md) | Copies a fixed public Git revision into a new directory, checks the inventoried dormant seam patch and original/patched hashes; no changes to input tracked files/index, dependency download, service or capability enablement |
| [Separate C1 renderer seam](../tools/wordcraft-c1-browser/README.md) | Prepares the pinned C1 renderer and actual WASM registry/codec harness in new owned directories; no legacy SDK, host authority, service or default build changes |
| [embed-web-out.sh](embed-web-out.sh) | Stages/verifies the static export in `web/out/`; preserves the placeholder |
| [check-chat-table-worker.mjs](check-chat-table-worker.mjs), [check-chat-xlsx-worker.mjs](check-chat-xlsx-worker.mjs) | Chromium acceptance of built `out/chat-workers` bundles with synthetic CSV/XLSX; runs through `pnpm test:chat-worker` / `pnpm test:chat-xlsx-worker` in CI Playwright PR subset; no live server or external parser |
| [prepare-chat-workers.mjs](prepare-chat-workers.mjs) | Bundles chat preview workers as local JavaScript before frontend dev/build; public output is generated and ignored |
| [prepare-mooring-editors.mjs](prepare-mooring-editors.mjs) | Reproducibly bundles the small reference editor and prints its manifest pin; writes reviewed embedded packages in `internal/editororigin/packages/`. See [SDK workflow](../docs/development/mooring-editor-sdk.md). |
| [vendor-mooring-sdk.mjs](vendor-mooring-sdk.mjs) | Copies the committed editor SDK into a supplied GridCraft checkout and records source hashes, compiler version and reproducible native module bytes. See [SDK workflow](../docs/development/mooring-editor-sdk.md). |
| [prepare-pdf-assets.mjs](prepare-pdf-assets.mjs) | Prepares browser PDF assets; invoked by frontend dev/build commands |
| [gen-avatar-fixtures.mjs](gen-avatar-fixtures.mjs) | Regenerates avatar validator test fixtures |
| [generate-team-avatars.mjs](generate-team-avatars.mjs) | Generates demo team portraits; distinct from validator fixtures |
| [gen-notices.sh](gen-notices.sh) | Regenerates third-party notices from Go dependencies; invoked by `make notices` |
| [gen-license-bundle.sh](gen-license-bundle.sh) | Builds `build/licenses/` + flat copy: Go and npm dependency texts with SHA-256 manifests and project legal files; invoked by `make licenses`; consumed by GoReleaser and nfpm; Docker generates its bundle in build stages |
| [gen-frontend-licenses.mjs](gen-frontend-licenses.mjs) | Collects scoped and unscoped npm dependency texts from the installed locked tree; checks coverage and writes a SHA-256 manifest |
| [check-release-artifacts.sh](check-release-artifacts.sh) | Asserts built archives, deb, rpm and the image actually contain the legal files (`--strict` fails on unverifiable channels); run by release/nightly after packaging |
| [entrypoint.sh](entrypoint.sh) | Agent-container startup; distinct from the server entrypoint under `docker/` |
| [ci/](ci/) | CI planning/verdict, test budgets, browser report comparison, release smoke and publishing helpers; callers in `.github/workflows/` define their environment |

`ci/prepare-native-release.sh /absolute/new/context-directory` prepares the
independent native worker release context: authenticated upstream bytes, runner,
recipe and license bundle. It performs downloads and Go builds, never Docker
publication or provider calls. The main-only `Native Worker Release` workflow
owns candidate publication and signing; see the
[release procedure](../docs/guides/restricted-native-codex.mdx#independent-release-candidates).

`ci/prepare-text-release.sh /absolute/new/context-directory` prepares the
`responses_text` runner, pinned image recipe, binary checksum, source identity
and Go/project license bundle. The main-only `Text Worker Release` workflow
publishes and signs candidates only when explicitly dispatched with
`publish=true`, after exact-source CI/Security/CodeQL verification. The separate
PR candidate check runs the actual production text-worker accounting canary
against synthetic TLS data and refuses missing, skipped or failed execution.
See the [runtime contract](../docs/specs/restricted-workflows.md#independent-text-worker-candidates).

Publishing helpers under `ci/` are workflow components, not general local test
commands. They may publish or remove release/package artifacts.

## Static checks and test infrastructure

`crewship-heavy node --test scripts/wordcraft-numgen-node-test.mjs` checks that
the vendored numeric-fixture generator preserves existing output, including a
competing create immediately before its real filesystem open. It uses disposable
files and stops before the large fixture-generation loop.

| Location | Checks |
| --- | --- |
| [agents-invariants/](agents-invariants/) | The machine-checkable repository rules in AGENTS.md |
| [host-paths/](host-paths/) | AST check for independent host filesystem roots; existing exceptions must remain present, and CI prevents allowlist expansion against the PR base |
| [docs-inventory/](docs-inventory/), [docs-surface-check/](docs-surface-check/) | API/CLI documentation and documentation surface/link checks |
| [golangci-shards/](golangci-shards/) | CI lint partitions with canonical settings and unchanged deadlines |
| [ci/document-create-acceptance.py](ci/document-create-acceptance.py) | Require the managed Document creation and durability scenarios to execute through the real CLI |
| [lint-migrations/](lint-migrations/) | Migration ordering and immutability |
| [lint-tsformat/](lint-tsformat/) | Timestamp formatting conventions |
| [deps-drift/](deps-drift/) | Dependency drift checks |
| [docker-api-surface/](docker-api-surface/), [dockerfile-sources/](dockerfile-sources/) | Docker API and build-source contracts |
| [go-toolchain-pin.sh](go-toolchain-pin.sh), [pr-image-build-paths.sh](pr-image-build-paths.sh) | Toolchain version and CI image-path consistency |
| [no-root-binaries.sh](no-root-binaries.sh), [skip-budget.sh](skip-budget.sh) | Root build-output guard and test-skip budget (`skip-budget.txt`) |
| [typecheck-tests.mjs](typecheck-tests.mjs) | Test fixture type checking via `pnpm test:types` |
| [check-control-accessibility.tsx](check-control-accessibility.tsx) | Renders controls in Chromium and writes measurements/screenshots into a fresh private directory under the OS temporary directory (printed on stderr and retained for inspection); requires browser dependencies |
| [cli-command-smoke.sh](cli-command-smoke.sh), [cli-exit-code-contract.sh](cli-exit-code-contract.sh) | Built CLI parser/help and exit-code contracts |
| [test-harness-integrity.sh](test-harness-integrity.sh) | Checks the acceptance harness itself |
| [collab-throwaway.sh](collab-throwaway.sh) | `scripts/collab-throwaway.sh --binary PATH [-- PLAYWRIGHT_ARGS]`: two-identity Docs/Design collaboration acceptance (#5144) on a throwaway server with its own Docs engine and seeded owner/MEMBER/VIEWER accounts; see [e2e/README.md](../e2e/README.md) |
| [ci/cli-subprocess-race.py](ci/cli-subprocess-race.py) | Runs named authentication, conversation and stream boundaries with both the outer tests and shared CLI subprocess instrumented; rejects missing/skipped tests and preserves JSON execution evidence |
| [ci/general-race-shard.py](ci/general-race-shard.py) | `python3 scripts/ci/general-race-shard.py run INDEX COUNT TIMEOUT_SECONDS`: runs a complete package partition under the race detector; checked-in measured costs balance work, while fresh `go list` inventory determines coverage; writes the partition record to `.ci-results/` |
| [ci/api-race-shard.py](ci/api-race-shard.py) | `python3 scripts/ci/api-race-shard.py run INDEX COUNT TIMEOUT_SECONDS`: runs one race partition of `RACE_SHARD_PACKAGE` (default `internal/api`; CI also partitions `cmd/crewship`); `report ARTIFACT_DIRECTORY COUNT BASELINE_SECONDS` validates that the shards cover the full inventory exactly once and summarizes their combined budget; `RACE_COMBINED_ALARM_SECONDS` sets an explicit alarm, otherwise the alarm is 1.6 × baseline. API race workers use adjacent name groups and inventory-checked compact selectors; executed parents must still match the complete selected set exactly |
| [ci/vitest-coverage-inventory.mjs](ci/vitest-coverage-inventory.mjs) | Internal Vitest merge helper: independently discovers the configured uncovered-source baseline through the locked V8 provider, without running tests or cleaning reports; unsupported provider API changes fail closed |

Go checker directories are run with `go run ./scripts/<directory>` unless their
local instructions say otherwise. Companion `*-test.sh`, `*-test.mjs` and
`*_test.go` files test the tooling; consult the file before treating a test
name as proof that it never contacts a server.

## Integration tests, demonstrations and measurements

| Location | Requirements and effects |
| --- | --- |
| [ci/smoke-customer-image.sh](ci/smoke-customer-image.sh) | `bash scripts/ci/smoke-customer-image.sh IMAGE`, disposable GitHub-hosted Linux runner only: starts the image with the unmodified production Compose file and runs a Codex agent with a fake model through a shell command, a customer MCP server, an allowed and a refused address and a version 5 lock. Then a file change that a read-only agent is refused, a crew applied twice from `ci/customer-image/crew.yaml` with its own `jq`, and on x86_64 an App (`ci/customer-image/app.mjs`) that keeps a value on a computer and at phone width; `ci/customer_image_fixture.py` holds the fixtures. It does not cover a real model or what a subscription run costs (`internal/pipeline/subscription_cost_test.go`) |
| [ci/native-runtime.py](ci/native-runtime.md) | Explicitly approved released native GHCR digest and reviewed AppArmor host required; runs the named restricted Codex race acceptance, verifies image/binary identity and removes run-labeled containers/volumes on timeout/cancellation; no paid provider |
| [ci/managed-environments.py](ci/managed-environments.py) | Requires preloaded `alpine:3`, `postgres:16` and `redis:7` on an isolated GitHub-hosted Docker runner. Checks synthetic fixtures for both run and pass events. Uses no provider credentials or global cleanup |
| [api-contract/](api-contract/README.md) | API contract/fuzz checks; use its isolation, authentication and pacing instructions |
| [test-harness/post-update.py](test-harness/post-update.py) | Run isolated post-update checks and emit JSON. Live checks require an explicit external driver. |
| [test-harness/](test-harness/) | CLI-driven acceptance scenarios; may create and delete resources on the selected server |
| [acceptance-macos-sleep-lock.sh](acceptance-macos-sleep-lock.sh) | Word and Sheet edit locks across a real sleep of a Mac; without `--sleep-this-mac` it only rehearses the steps |
| [test-pages-apps.sh](test-pages-apps.sh) | Pages application acceptance checks; inspect required build/runtime setup |
| [demo/](demo/), [setup-shipfast.sh](setup-shipfast.sh) | Creates/configures demo resources; some scenarios run agents and use provider credits |
| [validate-flow.sh](validate-flow.sh) | CLI → API → Docker flow; includes an optional provider-backed agent run and cleanup |
| [e2e-agent-run-test.sh](e2e-agent-run-test.sh), [e2e-devcontainer-test.sh](e2e-devcontainer-test.sh), [e2e-connections.sh](e2e-connections.sh) | Live integration scenarios with server/container prerequisites and resource mutations |
| [e2e-backup-test.sh](e2e-backup-test.sh), [e2e-backup-container-test.sh](e2e-backup-container-test.sh) | Backup tests; the container round-trip deliberately removes/restores a test canary |
| [credentials-canary/](credentials-canary/README.md) | Credentials K-01 canary on a development VM: controlled MCP upstream in the crew container's network namespace, temporary test CA and hosts overlay in that container only, synthetic credentials and crew setting changes through the API, root scan of the container, database, data directory and journal; prints counts only and undoes every change in `cleanup` / `api-undo` |
| [verify-memory-bundle.sh](verify-memory-bundle.sh) | Legacy instance/schema probe using direct SQLite writes inside rollback transactions; not read-only, and not for shared/live databases |
| [verify-sidecar-memory-write.sh](verify-sidecar-memory-write.sh) | Starts a sidecar against temporary storage and exercises writes |
| [memory-retrieval-bench/](memory-retrieval-bench/) | Memory retrieval measurements; requires the `memorybench` build tag; inspect corpus and scale options |
| [walkthrough.sh](walkthrough.sh) | Executable historical demo with resource mutations and provider-backed runs/evaluations; use `demo/` for maintained scenarios |

Confirm the target, credentials, data lifecycle and cost before running any
live scenario. Fresh-onboarding tests require a disposable unbootstrapped
instance; resetting a shared developer database is not test setup.

## Repository administration and installation

| Script | Side effects |
| --- | --- |
| [claim-issue.sh](claim-issue.sh) | Posts issue claims/releases; `--check` and `--list` inspect existing claims |
| [setup-branch-protection.sh](setup-branch-protection.sh) | Changes remote repository protection settings |
| [deploy-dev.sh](deploy-dev.sh) | Can publish a branch and deploy/restart a remote development instance |
| [install.sh](install.sh) | Downloads/installs the product; inspect installation options |
| [install-hooks.sh](install-hooks.sh) | Installs local Git hooks |
| [install-backup-timer.sh](install-backup-timer.sh) | Installs systemd backup/rotation timers |

## Adding or moving a script

Place a reusable helper with the tool or domain that owns it. Keep public build,
test and installation tools here; put private one-off investigations in
[private context](../docs/development/private-context.md). Document callers,
arguments, dependencies, outputs, target selection and side effects. Add an
entry here for a new entrypoint, and test nontrivial executable changes.

Before moving an existing file, update its CI, Makefile, package scripts,
container COPY instructions, imports and documentation together. Duplicate
looking names can have different contracts; do not consolidate on name alone.

`acceptance-restricted-workflow-browser.mjs` runs only against the owned
`TestLiveRestrictedWorkflowBrowser` synthetic fixture and a production static
export. It exercises private routine and declared Page action forms; it must not
be pointed at a shared development instance.

`acceptance-invitation-browser.mjs` runs only through the owned
`TestInvitationBrowser` fixture and a freshly built production static export.
The fixture is Linux-only and excluded from ordinary tests. Existing CI
`go vet -tags conformance ./...` compiles it; that is not browser execution.
An explicit tagged run fails if its prerequisites are missing.
Run `go test -tags invitation_browser ./internal/api -run ^TestInvitationBrowser$` with
`CREWSHIP_INVITATION_BROWSER=1` and provide the installed
Chromium path through `PLAYWRIGHT_BROWSERS_PATH` when required. The fixture
passes a private temporary JSON file with synthetic accounts and invitation
proofs; the script exercises new-account signup and existing-account acceptance
through real browser sessions. It creates no containers or persistent server
and must not target a shared instance. Output contains scenario statuses only.
`acceptance-member-navigation-browser.mjs` is called only by the opt-in
`TestMemberNavigationBrowser` test after `pnpm build`. It serves that static
export through the production Router against a temporary synthetic database,
checks desktop/mobile navigation and foreground revocation, then closes the
owned httptest server. It creates no execution runtime or Docker resources and
must not target a shared instance. Install Playwright Chromium and preserve its
cache path explicitly when the Go test isolates HOME:

```bash
PLAYWRIGHT_BROWSERS_PATH="$HOME/.cache/ms-playwright" CREWSHIP_MEMBER_NAV_BROWSER=1 go test -tags member_navigation_browser ./internal/api -run '^TestMemberNavigationBrowser$' -count=1 -timeout 6m
```

Set `CREWSHIP_ISSUES_MANAGE_BROWSER=1` with the same tagged harness to run
`acceptance-known-project-manage-browser.mjs` instead of the broad navigation
journey. It verifies known-ID metadata/milestone UI with real Router/DB sessions,
two independent clients, Read+Manage without List, reviewed conflicts and access
revocation. It records and rejects catalog, issue collection/count, trusted and
execution requests. No API responses are mocked.

`CREWSHIP_MEMBER_NAV_OUTPUT` optionally selects the report/screenshot directory;
the default is an OS temporary path. The fixture JSON is created with mode 0600
and deleted by the Go test; reports contain synthetic results, not session tokens.

The member-navigation browser harness is compiled only on Linux with
`member_navigation_browser` or `conformance`. The existing required Go CI job
runs `go vet -tags conformance ./...`, which compiles this test but does not
execute Chromium. Executing either tagged test set requires the explicit browser
environment and real static export; missing configuration fails rather than skips.
`go test -tags conformance ./...` therefore also requires those prerequisites.

`ci/native-noatime-fixture.sh IMAGE OUTPUT red|green` is restricted to a
disposable Linux acceptance host with the unchanged native AppArmor policy and
an owned atime fixture on its Docker network-file source directory. It invokes the real production native canary,
rejecting skips; the RED control must exhibit the expected resolver remount
failure. It neither publishes an image nor activates a runtime. Do not run its
fixture setup on a shared development host; use the candidate workflow.

`tools/wordcraft-capabilities/generate.mjs` exports the pinned compiled WordCraft
registry into a shared JSON capability catalog. Its [README](../tools/wordcraft-capabilities/README.md)
documents canonical inputs, qualification scope and drift checks.

`wordcraft-typing-endurance.mjs` creates a new test command document through the
normal authenticated UI for each run, then offers real keyboard input. Set
`WORDCRAFT_ENDURANCE_BASE_URL`, `WORDCRAFT_ENDURANCE_SHA` (the exact deployed
commit), `WORDCRAFT_ENDURANCE_WORKSPACE`, `WORDCRAFT_ENDURANCE_AUTH` (an existing
private regular 0600 Playwright storage-state file), and
`WORDCRAFT_ENDURANCE_OUTPUT` (a **new** directory under an existing parent). Run:

```sh
crewship-heavy node scripts/wordcraft-typing-endurance.mjs
crewship-heavy pnpm exec vitest run scripts/wordcraft-typing-endurance-helpers.test.ts
```

Defaults are three 900-second observation windows with 250ms input pacing; the
optional `WORDCRAFT_ENDURANCE_RUNS`, `WORDCRAFT_ENDURANCE_SECONDS` and
`WORDCRAFT_ENDURANCE_INTERVAL_MS` record any override in the report. Authentication
is checked before the deployed SHA. Each run uses its own private state copy and
carries legitimate refreshed cookies into a new private state for the next run;
the supplied original file is never changed. Output includes authentication
state and synthetic original command files: keep the whole directory private.

Initialization must confirm the newly created Page identity, native host status
and visible canvas before a timed window starts. Startup failures produce fixed
phase codes and screenshot attempts, with zero completed windows. After the first
input/observation failure, input stops and the remaining clock window is still
observed. Commands are never replayed. Unknown or unapplied input skips reload
and retains its available original data for explicit investigation. Conditional
reload requires both confirmed server text and a ready visible renderer. Receipt
and native-text checks establish data evidence; screenshots are review artifacts
and **are not automatic glyph or GPU paint verification**. Passing this harness
does not qualify the wider command catalog or collaborative editing.

`acceptance-trigger-detail-browser.mjs` is invoked by the Linux-only
`TestTriggerDetailLoadErrorBrowser` fixture (`trigger_detail_browser` or
compile-only `conformance`). After building the static export, run it with
`CREWSHIP_TRIGGER_DETAIL_BROWSER=1` and the provisioned Chromium cache through
`PLAYWRIGHT_BROWSERS_PATH`. It uses a migrated synthetic database, authenticated
session and the real Router. Browser interception injects only HTTP/transport
failures; Retry and successful not-found use real API reads. The same scenario
runs in the PR Incoming webhook lifecycle. It creates no containers or execution
runtime. `CREWSHIP_TRIGGER_DETAIL_OUTPUT` selects private reports/screenshots;
fixture session proofs stay in a temporary mode-0600 file removed by the test.
