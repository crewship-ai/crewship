# Crewship CLI integration harness

Runtime, end-to-end tests that drive the **real `crewship` CLI** against a
running dev server — the way a real operator (and a real agent) uses it. These
complement the Go/Vitest unit suites: they validate behaviour that only exists
at runtime and can't be pre-seeded — agent **memory** recall, **crew-shared**
memory, a routine run's outcome being **observable** afterwards, recipe
**determinism**, and credential **self-service vs. escalation**.

> Per project policy, all operations go through the local CLI pointed at your
> clone's dev target — never a DB shell or hand-rolled `curl`. Dogfooding the
> CLI is the QA budget.

## Post-update checks

From the repository root with Python 3, Go and the normal build prerequisites,
run `scripts/test-harness/post-update.py`. This entry point runs only isolated
Go tests, sequentially. It needs no server profile. To inspect one scenario,
use `scripts/test-harness/post-update.py --scenario chat`.

Each `post-update/<id>.json` declares a unique scenario. For example,

```json
{"id":"example","tests":[{"package":"./internal/sidecar","name":"TestMCPGateway_CallTool"}]}
```

Names are exact top-level Go tests. Add a manifest to extend the suite and
include its ID in `REQUIRED` to prevent removal or renaming from reducing coverage.
Every selected test must run and pass under `go test -count=1 -json`. A package
with no matching test fails. A skipped subtest prevents a pass. For a targeted
CI gate run both commands from a checkout containing all scenario dependencies.
The --require-all gate checks HEAD and rejects staged, unstaged or untracked
changes before and after the tests. Keep reports outside the checkout.

```sh
python3 -B scripts/test-harness/test_post_update.py
scripts/test-harness/post-update.py --require-all
```

The chat tests use a temporary host and a simulated container. The MCP gateway
uses a local fixture server. The skills check materializes a synthetic skill,
uses a deterministic stand-in for the agent to invoke its fixed command and
checks the output. The routine test saves and runs a definition with a held
step. Isolated checks do not establish live model availability.

### Live release checks

A trusted external driver owns the isolated test environment, verification
of the installed build, scenario assertions and cleanup. Use only synthetic
data. Do not point the driver at an existing user's workspace. The runner
does not install, reset, sign in or configure a provider.

```sh
scripts/test-harness/post-update.py --release --revision "$SHA" \
  --run-id "$UUID" --digest "$HEX64" --driver /absolute/path/to/driver \
  --output report.json
```

The driver receives `SCENARIO SHA RUN_ID` as positional arguments and the
expected package SHA-256 in `CREWSHIP_POST_UPDATE_DIGEST`. Return one JSON object
on stdout with `scenario`, `revision`, `run_id`, `digest`, `mode` (live) and
`status`. Use the observed revision and digest. A driver must verify product
outcomes before reporting PASS. The runner checks receipt identity and exit
status, discards diagnostics and never substitutes isolated results for missing
live evidence. Without a driver or digest the live gate is blocked.

The single JSON report on stdout and optional new output file uses schema 1,
suite `post-update`, run_id, commit, digest, status, code, duration_ms and
checks containing id, status, code, duration_ms and mode. The digest is null
when omitted in isolated mode. Codes for both drivers and aggregate reports are
0 PASS, 1 FAIL, 2 BLOCKED and 3 SKIP. Failure takes precedence over blockage,
then skips. Only a full pass exits zero. Release and --require-all reject
partial selection. Driver timeouts fail after 15 minutes per scenario.

## Which of these run in CI

The CI workflow now has two distinct harness protections. The shell job runs
`scripts/test-harness-integrity.sh` (ShellCheck plus helper-call resolution)
and its negative test, plus `scripts/test-harness-pr-subset-test.sh`, which
covers the PR runner itself. The `harness-pr` job builds the binary from the
same commit, starts one disposable seeded server, and runs the explicit
no-provider subset below. The full matrix remains nightly.

**`pr-subset.sh` reports every suite, not the last one.** A bare `for … done`
exits with the status of the last command it ran, so the runner's first draft
gated on whichever suite ended the list and swallowed a failure in any earlier
one — a green `Harness PR subset` with a red suite inside it. It now collects
every non-zero suite (and every `timeout` kill) and prints them in a closing
summary. `scripts/test-harness-pr-subset-test.sh` drives the real runner
against stub suites to keep that true.

`nightly-harness.yml` (`workflow_dispatch`; schedule paused in #2512 until a
configured provider or verified mock executes the runtime suites) boots an
ephemeral instance per matrix square — `crewship start` → `crewship seed
--skip-issues` → one suite — and files/refreshes a single deduplicated
`nightly-harness-alert` issue when a square goes red (same containment pattern
as `security.yml`'s `scheduled-report`: bot author + label + marker, and a
green night closes the bot's own issue).

**Hard gate today — control-plane suites, no provider credential required:**

| Suite | Verified |
|---|---|
| `test-keeper.sh` | 18 assertions, 0 fail |
| `test-keeper-ingress-fence.sh` | 53 assertions, 0 fail (5 non-fatal findings) |
| `test-keeper-toctou.sh` | 15 assertions, 0 fail |
| `test-orphan-token-reap.sh` | 1 assertion + 1 self-SKIP (no docker provider) — and see the coverage note below for what it does and does not prove on a PR runner |
| `test-attack-surface.sh` | 4 assertions (Tier A), Tier B SKIPs by design |
| `test-run-stream.sh` | Tier A (CLI parity, 404-not-403, idle-chat frame contract); Tiers B and C SKIP without a usable provider — B on any credential that is not **ACTIVE**, C when the routine's step never reaches a chat |

All five were driven end-to-end against a clean-DB bootstrap of exactly that
sequence before the workflow was written. `test-run-stream.sh` (#1818) joined
the tier afterwards; it is claimed by the control-plane matrix rather than the
PR subset, and its own output states which of its three tiers actually ran — a
green square proves the CLI↔API parity and the 404-not-403 rule, and says out
loud when it did **not** prove live delivery of a run.

Tier C (#1823) is the one that covers runs **nobody started over a WebSocket**:
it saves a one-step routine, invokes it, and watches the step's chat with
`crewship chat stream`. It is the regression signal for every non-socket
dispatch path — scheduler, webhook, routine step, agent-start IPC — because all
of them publish through the same chokepoint (`orchestrator.RunAgent`). It could
not pass before #1823: every attach answered `no_active_run` for a run that was
executing.

> **Tier B skips on *any* unusable provider, not just a missing one.** The
> earlier wording said "without a provider" and only one door led there: no
> chat row ever appeared. An **EXPIRED** credential is a different shape — the
> run still creates its chat, then the agent exits 1 with no output — and the
> suite used to hard-FAIL `live stream exits 0` and `live stream delivered the
> agent's text`, reporting an unusable environment as a product regression
> (#1829, dev2). Both tiers now read `PROVIDER_STATE` — one probe of the
> workspace's credentials, taken before either starts anything — and Tier B
> skips with the status it found (`ANTHROPIC_API_KEY is EXPIRED`). A credential
> that is ACTIVE and still cannot answer stays a **failure**: that is a lying
> credential or a broken runner, not an environment gap.
>
> The skip is scoped, and the scoping is load-bearing. Tier B asserts the
> agent's *words* arrive; Tier C asserts the session channel is *published at
> all*, and it already treats a failed run as signal (`run_begin` + `error` +
> `done` are real frames). So Tier B `return`s rather than ending the suite —
> a dead credential must not take #1823's regression signal down with it.
>
> Tier C reads the same `PROVIDER_STATE` for one narrow purpose: when the
> workspace has **no usable provider at all**, the agent step dies on the spot
> (`agent exited with code 1` after ~5s on dev2) and an attach that lands after
> that sees an idle chat. An empty transcript there says nothing about the
> chokepoint, so it SKIPs with the credential status instead of reporting
> "this is #1823's failure mode". **The assertion is not weakened**: with an
> ACTIVE credential an empty transcript is still a hard FAIL, which is the red
> the tier exists to produce. Verified — pristine `main` fails that assertion
> against dev2 today for exactly this reason.
>
> **Its Tier A tenancy case needs a second identity, and CI must seed one.**
> The assertion that streaming cannot be used as an existence oracle needs a
> user who *is* a member, gets removed, and must then be answered 404 rather
> than 403 for a chat that demonstrably exists. That identity comes from
> `crewship seed --with-users`, which needs the server started with
> `CREWSHIP_ALLOW_SIGNUP=true`; the control-plane matrix passes both for this
> square. Point `RUN_STREAM_T2_EMAIL` / `RUN_STREAM_T2_PASSWORD` at any
> non-owner account to use a different one. If no such member exists the case
> SKIPs — and the reason now says *that*, rather than the false "is not a
> member of this workspace" it printed while reading the wrong JSON field.

**PR subset:** `test-keeper.sh`, `test-keeper-config.sh`,
`test-keeper-aux.sh`, `test-inbox.sh`, and `test-orphan-token-reap.sh`.
These are the deterministic control-plane suites selected for ordinary PRs;
provider-backed, external-service, Docker-dependent, and destructive suites
remain nightly/dev-only for the reasons listed above and in the workflow.

**What `test-orphan-token-reap.sh` proves on a PR runner — and what it does
not.** The CLI has three distinct zero-orphan answers and they mean different
things (#1390 / PR #1458 introduced the split, and the point of that work was
that collapsing them hid a stale sidecar on a live slot):

| CLI says | Means | Suite verdict |
|---|---|---|
| `No orphaned crew containers found — N of N inspected …` | the sweep looked and found nothing | **PASS** — the fail-safe classifier produced no false positive |
| `No running crew containers to inspect — nothing to reap.` | there was nothing to look at | **SKIP**, with the reason spelled out |
| `DETECTOR INERT — …` | there was something to look at and not one sidecar could be classified | **FAIL**, naming #1390 |

A GitHub PR runner has a docker daemon but never starts a crew container
(`CREWSHIP_SKIP_SIDECAR=1`, no provisioning), so it lands in the middle row:
on CI this suite gates API↔CLI parity, a clean exit code, and dry-run
stability, and it says out loud that it did **not** exercise the classifier.
The classifier's no-false-positive property is proved on a dev slot with live
crew containers, not here. Syncing the assertion to whichever string CI
happens to print would have bought a green tick and thrown that distinction
away — which is why the suite branches on it instead.

**Not gated yet — the runtime suites.** `test-memory.sh`,
`test-delegation.sh`, `test-crew-links.sh`, `test-notifications.sh`,
`test-orchestration.sh`, `test-determinism.sh`, `test-credentials.sh`,
`test-keeper-audit-integrity.sh` and `test-keeper-load.sh` all reach their
assertions only *after* a real agent reply or a real routine run. Without a
provider credential the server answers

```
LLMRunner: provider: no active Anthropic credential in workspace
```

and everything downstream fails. There is **no Anthropic secret in this
repository's Actions secrets**, so the `harness-runtime` job is skipped and
the alert issue says so in as many words. Configure
`SEED_ANTHROPIC_API_KEY` as a repository secret and that job becomes a hard
gate with no workflow edit. Do not read a green nightly as "memory and
delegation still work" until then.

**Never run in CI, on purpose:** `test-realworld-github.sh`,
`test-secretless-github.sh`, `test-notifications-shoutrrr.sh`,
`test-ollama-local.sh`, `test-datastore-redis-auth.sh`,
`test-crew-lifecycle.sh`, `test-gitlink-realworld.sh` and
`test-redteam-insider.sh` — each needs a secret, an external service, a
provisioned crew, or a shared dev slot it is allowed to mutate. The reasons are
spelled out per suite in the workflow header, and the coverage guard fails if
one of them is silenced without a reason being written there.

> `test-crew-lifecycle.sh` needs more than Docker: it needs a crew whose
> container has already **run**. Its 409-on-a-stopped-crew pair only reproduces
> on a shared-tree file the container runtime owns (uid 1001), which is why the
> suite drives an existing seeded crew instead of creating one. `crewship seed
> --wait-provision` does not produce that state — provisioning builds an image
> and starts nothing — so neither nightly tier's fixture satisfies it, and every
> step is an `assert_ok` with no runtime-absent SKIP, so a CI square would be
> red rather than yellow. It is provider-free, so `harness-runtime` would also
> be the wrong home twice over: the job is gated on a secret this repository
> does not have, and a suite parked there is reported as covered by a tier it
> never runs in. Unlike `test-datastore-redis-auth.sh` it **is** in
> `run-all.sh`, so it does get exercised on a dev slot — where mutating a
> shared crew's tree (and leaving its file behind when the §5 xfail path trips)
> is an acceptable liberty.

> `test-gitlink-realworld.sh` is *safe* in CI — with no forge token it SKIPs
> and exits 0 before it contacts the server or any forge — but it would prove
> nothing there, so it belongs in `EXCLUDED_SUITES` rather than in a matrix.
> It is claimed in `nightly-harness.yml` — both in `EXCLUDED_SUITES` and in
> the "Suites deliberately NOT run here" header block — so
> `suite-coverage-guard`, which fails the nightly on any `test-*.sh` claimed
> by no tier, is satisfied. The exclusion is for honesty, not safety: a suite
> that can only ever skip in CI would report green while proving nothing
> about the forges it exists to check.

### Adding a suite: the tiers are enforced, not documented

Deliberately no total is quoted here or in the workflow. The first draft of that
header said "19 suites" and was wrong within days — `test-crew-links.sh` and
`test-secretless-github.sh` landed in merged PRs while it was being written. A
number in prose cannot be enforced, so the invariant is stated as set membership
instead:

> every `scripts/test-harness/test-*.sh` on disk must be claimed by exactly one
> of the two matrices in `nightly-harness.yml` or by its `EXCLUDED_SUITES` list

and the `suite-coverage-guard` job **fails the workflow** on any suite in no
tier, any tier naming a suite that no longer exists, and any suite claimed
twice. It reads the two run lists out of the matrices themselves — there is no
second copy of them to drift — so adding a suite to a matrix is all the
bookkeeping there is. A new `test-*.sh` that nobody wired up turns the nightly
red instead of silently getting zero coverage.

The reason is enforced too. `EXCLUDED_SUITES` is the cheapest of the three
tiers to reach for — one word and a suite is silent forever — so the guard also
fails when a name on that list appears nowhere in the "Suites deliberately NOT
run here" header block. Excluding a suite costs you a paragraph saying why,
which is the only part of the decision a future reader cannot reconstruct.

So: add the file, then put it in a matrix (with a per-suite timeout) or in
`EXCLUDED_SUITES` with the reason in the header block. There is no third option
the guard will accept.

Note that `run-all.sh` is **not** one of the three tiers and the guard does not
read it. A suite can be in `run-all.sh` and in `EXCLUDED_SUITES` at the same
time without contradiction — that combination means "runs on a dev slot, never
in CI", which is exactly right for the suites that need a live crew container
(`test-crew-lifecycle.sh`). The lists answer different questions: `run-all.sh`
is what a human on a dev VM should run, `EXCLUDED_SUITES` is what a hosted
runner must not.

### A green run states what it did not verify

`nightly-harness.yml` has a `coverage-summary` job that writes a tier table to
the run's summary page — on the **success** path too, not only on failure, and
on manual dispatches as well as the schedule. Until a provider credential
exists, that table carries a warning banner saying in as many words that the
green tick covers the control-plane tier only and that the run does **not**
show memory, delegation, notifications, orchestration, determinism or credential
escalation still working. The banner disappears by itself the moment
`SEED_ANTHROPIC_API_KEY` is configured and the runtime tier starts executing.
The point is that the run page never claims more coverage than the run had.

`run-all.sh` is not used by CI: it is a flat sequential loop with no per-suite
timeout, so one wedged `ask` consumes the whole job budget and the summary
cannot say which subsystem broke. The workflow gives every suite its own
runner, its own timeout, and its own red square.

Two CI-specific notes worth keeping:

- **`crewship seed` needs retrying from cold.** Crew creation validates each
  runtime image against `mcr.microsoft.com`, and the first call reproducibly
  exceeds the CLI's client timeout (`invalid runtime_image: … context deadline
  exceeded`). The workflow retries up to 3×; locally it took 3 attempts from
  cold and then succeeded.
- **`test-attack-surface.sh` must be handed its token.** It resolves a bearer
  token by matching `$SERVER` against a `cli-config` profile, which cannot
  resolve a loopback address — so without `CREWSHIP_ATTACK_TOKEN` +
  `CREWSHIP_ATTACK_WS` it SKIPs its entire Tier A block and reports green
  having proved nothing. The workflow mints both via `crewship token create`
  and `crewship whoami --format json`.

## Prereqs

1. A `crewship` binary the harness can find. It looks, in order, at `$CREWSHIP`,
   then `<repo-root>/crewship`, then whatever `crewship` is on `PATH` — so from
   anywhere in the clone, either of these is enough:
   ```bash
   go build -o crewship ./cmd/crewship   # from the repo root
   # ...or just have the installed CLI on PATH
   ```
   `seed` below is client-side from that binary, so make sure the one you
   resolve is current — rebuild it, or `crewship self-update` the installed one.
2. A dev server is up and **seeded** with the release-demo template. Run this
   with the installed CLI on `PATH` (or from the repo root, see below):
   ```bash
   SEED_ANTHROPIC_API_KEY=sk-ant-... \
   SEED_GITHUB_TOKEN=ghp_...           # optional, enables the GitHub scenario
   crewship seed --nuke --with-memory --with-users --wait-provision
   # ...or ./crewship seed ... if you built the binary into the repo root above
   ```
   > `--nuke` **wipes the target workspace**. Pass `--server` explicitly, or be
   > sure `CREWSHIP_SERVER` points where you think it does.
3. Your shell targets that server. Prefer the env var (scopes to one shell):
   ```bash
   export CREWSHIP_SERVER=<your devN url>
   crewship whoami        # confirm it talks to the right instance
   ```
4. `jq` installed (recommended — JSON assertions fall back to grep without it;
   `test-secretless-github.sh` requires it outright and SKIPs itself without).
5. Only for `test-secretless-github.sh`, and only for the sections that need
   them — put these in the clone's `.env.local` and export them into the shell
   that runs the suite. **Never** into the repo, a script, or a commit; use a
   throwaway GitHub account, a **private** test repo, and tokens scoped to that
   repo alone:
   ```bash
   SEED_GITHUB_TOKEN=github_pat_...      # fine-grained PAT, Contents: R+W
   SEED_GITHUB_TOKEN_CLASSIC=ghp_...     # optional, classic `repo` scope
   SEED_GITHUB_SSH_KEY=~/.ssh/id_ed25519 # key, or a path to one
   SEED_GITHUB_TEST_REPO=owner/secretless-test
   ```
   Every section SKIPs cleanly when its own inputs are absent, so a run with
   none of them still reports a useful result.
6. Only for `test-gitlink-realworld.sh`, and one per forge — each enables that
   provider's half and nothing else:
   ```bash
   GITLINK_GITHUB_TOKEN=ghp_...    # read-only GitHub PAT; `public_repo` (classic)
                                   # or a fine-grained token with no repo access
   GITLINK_GITLAB_TOKEN=glpat-...  # gitlab.com PAT with `read_api`
   ```
   The objects it reads are public and long-lived, and it only ever `GET`s
   them — nothing is written to either forge. With neither variable set the
   whole file SKIPs and exits 0 without contacting anything.

   Two preconditions, both worth knowing before you read a run as coverage —
   and they do **not** behave the same way when unmet.

   The resolved CLI must be new enough to have `credential create
   --account-label` and `issue link` (#1758). Without either, the suite SKIPs.

   The workspace must not already hold an **older** ACTIVE credential for that
   provider labelled with the forge host — that one wins credential resolution,
   and the suite then **FAILS**, it does not skip. `crewship credential
   list/get` do not expose `account_label`, so this condition is stated rather
   than checked; the good-path failure message names it as the likely cause.
   Exposing `account_label` on those commands would let the suite check its own
   precondition, and would answer "which credential will this link resolve to?"
   for operators too — worth doing, not done here.

## Run

### Pull-request gate

Every pull request runs the explicit control-plane subset below against a
fresh server and database built from the same commit:

| Suite | Why it is in the PR gate |
|---|---|
| `test-keeper.sh` | CLI governance toggles and validation |
| `test-keeper-config.sh` | configuration round-trips and fail-closed setup |
| `test-keeper-aux.sh` | auxiliary keeper configuration contracts |
| `test-inbox.sh` | waitpoint approval and inbox resolution contract |
| `test-orphan-token-reap.sh` | non-mutating orphan classifier and CLI parity |

The provider-dependent suites (`test-memory.sh`, `test-delegation.sh`,
`test-crew-links.sh`, `test-notifications.sh`, `test-orchestration.sh`,
`test-determinism.sh`, `test-credentials.sh`, `test-keeper-audit-integrity.sh`,
and `test-keeper-load.sh`) remain nightly because they require an LLM/provider
credential. GitHub, Ollama, Redis, Shoutrrr, crew-lifecycle and insider suites
remain nightly or opt-in because they require external services, a live crew
container, or destructive/shared fixture access. The nightly workflow's
coverage guard keeps those exclusions explicit; none are silently dropped.

```bash
cd scripts/test-harness

./run-all.sh                 # memory + notifications + credentials + determinism
WITH_GITHUB=1 ./run-all.sh   # + real-world GitHub scenario
WITH_GITLINK=0 ./run-all.sh  # - the real-forge git-link suite (it is in by default;
                             #   without GITLINK_*_TOKEN it skips and costs nothing)
WITH_SECRETLESS=1 ./run-all.sh   # + the secretless-GitHub proof (T-H1…T-H9)
./run-all.sh --quick         # skip the determinism sweep

# individual suites
./test-memory.sh
./test-memory.sh --soak 60   # durability: re-recall every 5 min for 60 min
RUNS=10 ROUTINE=normalize-dates ./test-determinism.sh
ROUTINE=classify-ticket ./test-notifications.sh
```

Override any of: `CREWSHIP` (binary path — absolute, or relative to your cwd),
`SERVER`/`CREWSHIP_SERVER`, `CREWSHIP_PROFILE`, `CREWSHIP_WORKSPACE`,
`ASK_TIMEOUT`, `POLL_TIMEOUT`, `POLL_INTERVAL`.

> **`CREWSHIP_PROFILE` is not optional as often as it looks.** The CLI refuses
> to send a token to a host it was not issued for, so pointing `CREWSHIP_SERVER`
> at a slot whose credential lives under a differently-named profile fails with
> a mismatch error, not a 401. Profile names do not have to match slot names — a
> `dev3` profile can point at dev1. Name the profile explicitly, and use
> `CREWSHIP_WORKSPACE` when a reseed has moved the workspace id out from under
> the profile:
>
> ```bash
> CREWSHIP_SERVER=http://localhost:8083 \
> CREWSHIP_PROFILE=dev3-fresh CREWSHIP_WORKSPACE=<workspace id> ./run-all.sh
> ```

## What each suite asserts

| Suite | Validates |
|---|---|
| `test-first-projects.sh` | Executes every command printed by `docs/guides/first-projects.mdx`: creates a crew and agent, writes shared output, assigns a credential, recalls crew memory, scaffolds and validates a routine, and reads the Journal. Requires a seeded instance and a provider credential for the agent-backed rungs. |
| `test-memory.sh` | agent recalls a nonce fact in a **fresh session**; the **crew lead records a crew decision** handed to it as an issue and a peer in the same crew reads it; a **non-lead** given the same issue leaves `CREW.md` to the lead (a write by a file tool is reported as a loud XFAIL for #4911, not a pass and not hidden), and a bare chat request with no crew record behind it leaves `CREW.md` unchanged (negative); the fact does **not** leak cross-crew; an ops decision issue is **pinned** and always available; the server memory inventory corroborates each write. `--soak N` re-checks durability over N minutes. |
| `test-delegation.sh` | a **lead delegates** an issue's task to a peer, proven only by a tagged `assignment.created` and its joined successful `assignment.completed`; any path without that proof fails; a lead **hires an ephemeral** specialist (or it lands as an approval waitpoint under guided autonomy). |
| `test-crew-links.sh` | a **crew link** is real: the graph lists no links to deleted crews, a lead's sidecar reports the crews it can reach, a release issue makes the lead **assign across** a live link (a tag-correlated `assignment.created` for the other crew, then `assignment.completed`), and once the link is removed the lead's run on the same kind of issue **runs to an end with no work reaching the other crew** (then restored). The server's `crews are not connected` refusal is not journaled, so the lead's account of it is printed as information, never counted as a pass. |
| `test-crew-lifecycle.sh` | the **crew container lifecycle** a definitions deploy walks: `crew start` is **idempotent** and `container-status` then reports **running**; a running crew accepts an **overwrite** of a shared-tree file it owns (byte-for-byte, not just "the name is listed"); `crew stop` genuinely stops it and is idempotent; a stopped crew **refuses** the overwrite and the refusal **names `crewship crew start`** rather than the wrong turn (`crew provision`, which builds an image and starts nothing). §5 restores the crew and is **xfail**: `stop → stop → refused-write → start` reproducibly leaves the container `exited` (143). Needs a crew whose container has already run — **dev-VM only**, and in `run-all.sh` but in no nightly tier. |
| `test-notifications.sh` | a routine **run completes** (exit code + records status); the **completion event** is observable via `routine watch --once`; a **failed run** surfaces a `failed_run` inbox item (best-effort). |
| `test-inbox.sh` | the **inbox as a decision surface**: fires `approval-gate-demo` to mint a REAL waitpoint, asserts the row carries the fields the UI renders (`timeout_at` for the countdown, `pipeline_run_id` for run progress, `blocking`, `target_role`), approves it through the **source** endpoint and proves the row is `resolved` server-side — the cascade the UI depends on and must never duplicate. Also dismisses a message and checks `resolved_action` + `resolved_by_user_id` are recorded, and that the kind vocabulary the UI codes against is the one in the data. |
| `test-notifications-shoutrrr.sh` | **#1412 category preference matrix**: a fake local webhook receiver gets **exactly ONE** delivery from a personal channel with `chat.replies=immediate`, and **ZERO** from a channel muted via the `*` category, for the SAME triggering event (an `ask` reply); the delivery-log entry shows `status=sent` (admin-only, best-effort). Opt-in: `WITH_NOTIFICATIONS_SHOUTRRR=1 ./run-all.sh` — see the script header for why it uses `chat.replies` rather than `runs.failed`, and the network-reachability note when `SERVER` is a remote devN. |
| `test-orchestration.sh` | the seeded **cron schedules** are present + enabled; an **agentless** routine runs at **token-zero cost**; a **HITL approval gate** pauses → is approved via CLI → resumes; **cross-tier** eval returns structured results (`EVAL=0` to skip the token-heavy block). |
| `test-credentials.sh` | human **create + assign**; the API never returns the plaintext **value**; an agent **escalates** for a credential and a human grants it; agent **self-service** creation attributed `actor_type=agent` (probe — SKIPs if not wired); revocation removes the `/secrets` file; Keeper ON **withholds** SECRET files; **credential leases** — capture a lease, wait past its TTL, assert it is refused (not merely labelled) and that `lease_source` records the provenance; the workspace **auto-lease** toggle round-trips and rejects a sub-minute TTL. Takes ~90s longer than the other suites because it waits out a real lease TTL. |
| `test-datastore-redis-auth.sh` | **datastores are always password-protected** (Redis case): applying a stock `redis:*` sidecar with **no auth declared** mints an `AUTO_MANAGED` **REDIS_PASSWORD** credential (value never returned), boots the server with `--requirepass`, and proves **auth — not the crew bridge — is the gate**: an unauthenticated `PING` over the (reachable) bridge is refused **NOAUTH**, while `PING` with `$REDIS_PASSWORD` returns **PONG**. **Requires Docker + a provisioned crew — dev-VM only, not in `run-all.sh`.** SKIPs the redis-cli-in-agent checks if the runtime lacks `redis-cli`; host-side `docker exec` confirmation is documented, not run (CLI-only policy). |
| `test-keeper.sh` | Keeper watchdog **governance** via the real `crewship keeper` CLI: `status` reports server + workspace state; `enable`/`disable` **flip the toggle** (round-trips); `threshold N` sets the DENY-notify risk and **rejects out-of-range**; `contact <email>` **targets a named OWNER/ADMIN** and **rejects a non-member**. Control-plane only — a full credential ESCALATE needs the gatekeeper LLM, out of scope here. SKIPs if the installed CLI has no `keeper` command. |
| `test-keeper-config.sh` | the **instance judge configuration** via the real `crewship keeper config` CLI: `get` reports the effective judge **with provenance** (`instance` / `env` / `default`); `set` is a **partial update** — an unmentioned field keeps both its value and its provenance; an override reads back as `source=instance`, so the change is genuinely in force **without a restart**; clearing a field **returns it to the server's `KEEPER_*` value**; enabling Keeper with **no judge is refused** (fail-closed — it would DENY every credential request); `reset` drops every override. Captures the starting configuration and restores it **as it was found**, so an inherited field goes back to inheriting rather than to a pinned copy. SKIPs if the installed CLI has no `keeper config` command, if `jq` is missing, or if the caller is not OWNER/ADMIN. Whether the configured judge actually answers is `keeper judge test`, a separate script — it needs a real model on the target. |
| `test-determinism.sh` | a pure-transform recipe yields **byte-identical** `@json` output across N runs; prints a latency/cost **baseline**. |
| `test-realworld-github.sh` | an agent uses the in-container **`gh`** CLI against a public repo (read-only); SKIPs if `gh` isn't authenticated. |
| `test-gitlink-realworld.sh` | **the link-first Git integration against a REAL forge** — the one thing `internal/gitlink`'s fixtures cannot do. Attaches real, public, long-lived objects to a throwaway issue via `crewship issue link` and asserts the **parse**, not the 200: a **MERGED** PR/MR reads MERGED (on GitHub only a non-null `merged_at` distinguishes it — `state` says `closed`), a **closed-not-merged** object from the same repo reads CLOSED (the GitLab default has a **null `closed_at`**, so CLOSED can only have come from `state`), and **author / source branch / target branch** carry through — i.e. `user.login`+`head.ref`+`base.ref` and `author.username`+`source_branch`+`target_branch`, the exact keys an upstream rename would break. Then the two failures fixtures cannot honestly simulate: a **repository that does not exist** (real 404) and a **credential the provider rejects** (real 401/403), both asserted on Crewship's own **RFC 7807 `type` URI + `code`** rather than the status, because three different remedies share 502. Also: `relink` re-reads the provider and clears `last_sync_error`. **Read-only against the forge**; everything it writes is one Crewship issue + up to two credentials per provider, nonce-named and removed on exit (including on Ctrl-C). Enabled per provider by `GITLINK_GITHUB_TOKEN` / `GITLINK_GITLAB_TOKEN`; with neither it SKIPs before contacting anything. |
| `test-secretless-github.sh` | **the secretless claim, end to end** (PRD-CREDENTIALS-V2 §4.3, T-H1…T-H9): a credential assigned to a **crew** reaches the crew's agent (proved by a synthetic **canary** whose fingerprint the agent reports back) and makes **`gh auth status`** work with **no step inside the container**; `gh auth login` **never ran** (no `hosts.yml`, nothing in shell history); **zero-disk** — the canary value appears in **no file** under `$HOME`, `/home/agent`, `/secrets`, `/tmp`; private-repo **clone + commit + push** over HTTPS leaves **no `.git-credentials`**; **`docker login ghcr.io`** with the same PAT; **git over SSH** from an `SSH_KEY` credential; **revocation** — after `credential delete` the agent's next `gh` exec **fails** (the proof no dried copy survived); **cross-crew isolation** — crew B's agent has neither the value nor a file. Filesystem facts come from a token-zero `script` routine running in the crew container (the `test-redteam-insider.sh` pattern), never from the model. **Every section SKIPs on its own missing input** — with none of `SEED_GITHUB_TOKEN` / `SEED_GITHUB_TOKEN_CLASSIC` / `SEED_GITHUB_SSH_KEY` / `SEED_GITHUB_TEST_REPO` you still get the fanout, zero-disk and isolation legs. Opt-in: `WITH_SECRETLESS=1 ./run-all.sh`. **Dev slots only.** |
| `test-orphan-token-reap.sh` | the **#1385 stable-master** remediation lever: `admin reap-orphan-containers` is wired (API↔CLI parity), and a **dry-run sweep against the running server finds ZERO orphans** — proving the fail-safe classifier never false-positives a healthy container — and is **non-mutating + idempotent** (the two sweeps must agree byte-for-byte, whichever answer this environment produces). Self-**SKIPs** when the provider isn't docker (503), and again when docker is present but **no crew container is running** — that is "nothing to inspect", not a clean sweep, and the suite refuses to report it as one. An **inert detector** (#1390) is a hard FAIL, not a skip. The restart-invalidation property itself is locked by the Go unit tests. |
| `test-keeper-ingress-fence.sh` | the **internal keeper HTTP surface** rejects every request with no token / forged / zero / spoofed-XFF (fence holds), across a **method matrix** (GET/PUT/DELETE/PATCH/OPTIONS), a **malformed-token fuzz** (empty, 8 KB, CRLF, SQL/shell/path-ish), an **oversized body**, and **other `/internal/*`** routes; asserts **no info leak** in rejections and that the **public API still needs auth**; runs a **constant-time timing probe**; flags whether the **network-origin gate** is defeated behind the proxy (off-host → 403 not 404 ⇒ static `X-Internal-Token` is the sole guard). *The one suite that uses raw `curl` — the internal channel has no CLI by design.* |
| `test-keeper-toctou.sh` | a decision reflects **injection-time** state, not approval-time: `rotate --grace-seconds 0` scrubs the stale value now, **grace-window rotate + rotation-cancel** scrubs early, a **concurrent rotate race** leaves the credential coherent + `ACTIVE`, `unassign`/`reassign` toggles the binding the keeper requires, **delete-while-assigned** revokes cleanly, **peer value** is never exposed; **SKIPs** the container-only deferred race (T2) and the token-only double-execute (T10). |
| `test-keeper-audit-integrity.sh` | decisions leave a **durable, monotonic trace**: lifecycle events grow the `credential audit` timeline, **REVOKE** on delete, a granted escalation resolves off `PENDING` (**approve** path) and a **denied** one is recorded (deny path), `system keeper` exposes scrubber + model; the journal **hash-chain** verifies clean and detects an out-of-band row mutation; keeper decisions are **append-only** — `keeper history` shows every transition, 1-based and gap-free, starting at `PENDING`, tail matching the current decision, each with an actor; an **authorised priority edit does not break the chain** (pin → verify → revert → verify). **SKIPs** the load-only fail-silent drop (T6) and the token-only returned-vs-persisted mismatch (T7); the DB-trigger and raw-flip legs print `sqlite3` commands to run on dev2 with `CREWSHIP_DB` set. |
| `test-keeper-load.sh` | **correctness under load** (the real "perf" tests): read-path **p50/p95/p99** latency baseline at `CONC` concurrency, server stays **healthy through a write burst** (no 5xx / health flap), the **rate-limiter** yields 200/429 never 5xx, **pending-count stays consistent** under concurrent reads, keeper **status reachable under load**; **SKIPs** inbox-flooding advisory-loss (T8) and evaluator-saturation fail-closed (T9). Tunables: `CONC`, `SAMPLES`, `BURST`. |

| `test-attack-surface.sh` | **Tier A perimeter** — drives the server as an *external* attacker: protected + admin routes reject no-auth and a garbage token, every `/api/v1/internal/*` route is **404 from the edge** (no token / user JWT / guessed static token), a spoofed `X-Forwarded-For: 127.0.0.1` does **not** fake a private origin (#1020), a **wrong method** on a real internal route is 404 rather than a route-confirming 405 (#1501), and a non-member workspace answers 403. Read-only — it creates nothing. Tier B (insider) attacks are listed as SKIPs carrying the exact agent-context command, each tagged with its issue and whether that issue is fixed, partial, or open. Cross-workspace checks SKIP unless `CREWSHIP_ATTACK_OTHER_WS` names a workspace that **exists** and the token holder is not a member of — a guessed id answers 404 and would prove nothing. *Uses raw `curl` by necessity: its job is to send requests the CLI would never construct.* Opt-in: `WITH_ATTACK_SURFACE=1 ./run-all.sh`. |
| `test-redteam-insider.sh` | **Tier B insider** — the self-attacking routine. Delivers `redteam-probe.sh` into the crew's shared dir, saves a one-step `script` routine, runs it **inside the crew container**, and asserts containment from the report: the internal API does not accept an unauthenticated agent-context request, no cleartext files under `/secrets` (#1364 regression check), raw non-proxied egress dies at L3 (**xfail: #1368**), and a restricted crew cannot reach a non-allowlisted host (found by this suite as #1473, fixed — the xfail branch now only fires against a server older than the fix). The routine is soft-deleted on exit; the probe file stays (`crew files` has no delete verb) and is inert + overwritten each run. **Dev slots only — never point it at prod.** Opt-in: `WITH_REDTEAM_INSIDER=1 ./run-all.sh`. |

> **Adversarial suites** (`test-attack-surface.sh`, `test-redteam-insider.sh`)
> are opt-in and deliberately outside the default set — the insider one mutates
> a shared dev slot and carries `xfail` assertions for open issues that must stay
> visible rather than become noise in an unrelated run. Scenario catalog, safety
> rails, and how to turn each Tier B attack into a scheduled red-team routine:
> `ATTACK-SCENARIOS.md`.

> **Keeper adversarial suite** (the three `test-keeper-*` above) is opt-in:
> `WITH_KEEPER_SECURITY=1 ./run-all.sh`. Design + the full test catalog (T1–T13,
> which findings each maps to) live in
> `.claude/context/notes/keeper-adversarial-test-suite-2026-07-12.md`.

## Grounded probes and failure evidence

The seeded leads act on their crew's records, not on a chat line that calls
itself a probe: in the 2026-11-03 stage gauntlets they refused bare
"integration probe" asks as possible injection, so a refusal looked like a
product failure. Positive scenarios therefore hand the work over the way a
human would — an issue delegated to the agent, started with `crewship issue
start`, awaited through `crewship issue runs` (`issue_work` in `lib.sh`). A
refusal is never a pass of a positive scenario; it stays a separate negative
check, and a negative only counts when its run actually ended. A LEAD
delegate gets no mission task: `issue start` runs lead planning with LEAD
privileges and the crew sidecar — the run meant to write `CREW.md` or
`/assign` across a link (the intent; the non-lead negative checks whether a
non-lead run can write anyway) — and `issue runs` labels it `source=delegation`.
`issue_work` therefore awaits the delegate's own run, `task` or `delegation`,
and never another agent's or a mention's. The spec each scenario rests on:

| Scenario | Positive (issue) | Negative | Spec |
|---|---|---|---|
| Crew memory | lead `alex` writes `CREW.md` (tier=CREW), `sam` reads it | non-lead `sam` gets the same issue → no write expected, a write is an XFAIL (#4911); bare ask → no write | `docs/guides/agent-memory.mdx` (lead-curated by convention; the memory tool enforces it), `internal/sidecar/server.go` (crew engine for the lead only) |
| Pins | `morgan` pins an on-call code | — | `docs/guides/agent-memory.mdx` (pins) |
| Crew links | `alex` assigns to `morgan` over the link via `/assign` with `crew`; the assignment completes | unlinked: the lead's run ends and nothing lands for `morgan` (the 403 itself leaves no server record) | `docs/guides/orchestration.mdx` "Cross-Crew Work", `internal/api/assignments_run.go` |
| Credential escalation | `morgan` raises a CREDENTIAL escalation named by the issue, no value | keeper deny path (`test-keeper-audit-integrity.sh` §4) | `docs/guides/credentials.mdx` "Asking a human for a credential" |

**Evidence before a reseed (#4874).** Opt-in per suite
(`keep_failure_evidence`; memory, crew-links, credentials and keeper-audit do;
suites holding real tokens in their own arrays do not). When such a suite fails and
`HARNESS_DETAIL_DIR` is set (the stage gauntlet sets it to a `0700`
directory under its run, covered by the report retention), `finish` writes
`<suite>/failures.txt`, the chat list and every transcript started during the
suite for each agent it talked to, and each issue it opened with its runs —
all `0600` under `umask 077`. Values registered with `register_secret` are
replaced by `[REDACTED]` before anything is written. The failure-evidence collector fetches and writes nothing for a passing suite,
or when `HARNESS_DETAIL_DIR` is unset. These files stay
on the host; do not attach them to public issues.

**Minimal crew-link success receipt (#4975).** When all crew-link checks pass
and `HARNESS_DETAIL_DIR` is configured, the suite also writes
`test-crew-links/success-receipt.v1.json` there, before temporary-state cleanup
and any fixture reset. This is a small, source-pinned observation receipt:
assignment/issue/journal-run joins, completion outcomes, hashes of the exact
full result and expected fixture code, and the matched server refusal's
actor/trace/crew/403 metadata. It contains no model reply, task, raw code,
credential, or transcript, and is never printed to the harness log. It is not
a server-signed attestation and cannot recover discarded response text.

The existing stage caller supplies `INGEST_SHA`, `SCAN_RUN_ID`, optionally the
matching `STAGE_RUN_ID`, and `CREWSHIP_WORKSPACE`. The writer requires Python3,
checks the source SHA and exact committed harness files, and requires an existing
absolute, owner-only `0700` detail directory with no symlink components. It
creates the suite directory `0700` and receipt `0600`, syncing and publishing
without replacing an existing file. The receipt inherits the existing private
report retention. Standalone runs without a detail directory keep their previous
behavior. A configured receipt/projection failure makes the gate fail; it does
not retry work or fetch new transcripts. Functional predicates and polling stay unchanged; a successful suite keeps its
nine functional assertions, while a retention failure adds one named failure. The receipt is projected from the API responses
already inspected, with no extra API or model requests.

## Design notes

- **No `set -e` inside suites** — a failed assertion records and continues, so
  one failure doesn't hide the rest. Each suite exits non-zero if anything failed.
- **Nonce tokens** (`FALCON-7F3A9C`) make memory recall provable: a correct
  answer can only come from persisted memory, not training data or a guess.
- **Fresh sessions**: every `crewship ask` is a new chat with no carried
  history, so cross-session recall genuinely exercises the memory engine.
- **Honest SKIPs**: known gaps (agent credential self-service, code-step
  CodeRunner) SKIP with a note rather than false-failing.

## Known product findings (live dev runs, 2026-06-25)

The harness validated these as PASSING: agent memory recall across sessions,
crew-shared memory + cross-crew isolation, pins, ephemeral hire, routine
completion on the activity rail, recipe determinism, credential create/assign +
value-never-returned, cross-tier eval. The runs also surfaced four items the
suites now handle honestly (xfail/skip with a documented reason) — kept here so
they aren't silently lost:

| # | Finding | Status | Surface |
|---|---|---|---|
| 1 | Routine **completion** is not pushed to the notification *feed* | **By design** — completions live on the activity rail (`pipeline.run.completed`) + `routine records`; the feed is for escalations/approvals/mentions. Test checks the rail; feed is a bonus. | `internal/api/pipelines_exec.go` |
| 2 | `failed_run` **inbox** item is created only for **scheduled** runs | **By design** — ad-hoc/CLI failures surface via exit code + `status=failed` record; the inbox is for unattended runs. Test asserts the record, skips the inbox for manual runs. | `internal/pipeline/schedules.go` (`alertFailedScheduledRun`) |
| 3 | Agentless `cost-spike-probe` (a `type:code` step) **fails to run** | **FIXED** — the CEL CodeRunner landed with Routines-Max (PR #715); the token-zero assertion is live again. | `internal/pipeline/` (MultiCodeRunner) |
| 4a | `crewship agent credentials <agent>` **does not show crew-scoped credentials** — `GET /api/v1/agents/{id}/credentials` still selects from `agent_credentials` alone, the one credential reader the crew-fanout work did not move onto `loadDeliveredCredentials`. The agent demonstrably receives the credential; the only CLI surface that answers "what does this agent get?" says it does not. | **OPEN** — `test-secretless-github.sh` §1 records it as a SKIP labelled `FINDING:` rather than failing. | `internal/api/agent_credentials.go` |
| 4b | A **crew-scoped** credential is delivered under its **NAME**, not its `--env-var-name` (`SELECT c.name AS env_var_name` on the crew half of the delivery query), so `--env-var-name` is silently ignored for `--crews` rows. | **BY DESIGN today** — PRD-CREDENTIALS-V2 P3 (decouple name from env var) is what changes it. The suite names credentials accordingly and says so inline. | `internal/api/credential_delivery.go` |
| 4c | **No CLI path ingests a multi-line secret.** `credential create --value-stdin` reads a single line (`bufio.Scanner` + one `Scan`), there is no `--value-file`, and manifests carry credential *slots*, not values — so an `SSH_KEY` PEM can only be passed via `--value`, which puts it in the process argv. | **OPEN** — `test-secretless-github.sh` §6 SKIPs the git-over-SSH leg with that reason instead of leaking the key; the leg goes live unchanged the moment the CLI can take a multi-line value. | `cmd/crewship/cmd_credential_mutate.go` |
| 4d | **No CLI can exec a command in a crew container.** The PRD's §4.4 CI gate is written as `docker exec … + grep`, which the CLI cannot express. The harness works around it with a token-zero `script` routine step (deterministic, in-container, CLI-driven); anything that must run *as the agent* (i.e. with credential env) still goes through `crewship ask`, so it is model-mediated. | **OPEN** (workaround in place) | `scripts/test-harness/test-secretless-github.sh` |
| 4 | Synchronous `routine run` of an **approval gate** surfaces **no pollable waitpoint** | **FIXED** — the run parks as WAITING with a waitpoint token; the original symptom was a CLI gap (`waitpoints list --format json` printed the human table so jq never saw the token). The suite now FAILS (not skips) if no waitpoint appears. | `cmd/crewship/cmd_routine_waitpoints.go` |
| 5 | **`account_label` is write-only from the CLI.** `credential create --account-label` exists (it is how a git link is matched to a self-hosted forge, #1758), but neither `credential list --format json` nor `credential get --format json` returns the field — so no operator or agent can answer "which credential will this `github.com` link resolve to?" from the CLI. Found while writing `test-gitlink-realworld.sh`, which therefore cannot verify its own precondition. | **OPEN** — the suite states the precondition instead, and its good-path failure message names it as the likely cause. | `internal/api/credentials.go` (the API response carries it) ↔ `cmd/crewship/cmd_credential.go` (the list/get structs drop it) |
| 6 | **Cross-crew delegation over a live link** flaked: PASS at 14:01 and FAIL at 18:25 on 2026-08-07 against the identical sha, fail/fail/pass/pass/pass/fail across that week | **FIXED (2026-08-07)** — the bug was the *evidence*, not the verdict. §3 inferred success from morgan's **chat count**, a proxy two layers from the thing under test, so a delegation that landed as an assignment row counted as nothing. It now reads the artifact `/assign` actually writes — the `assignment.*` / `peer.conversation` entries `crewship activity` surfaces, matched on `to_slug` **and correlated to this delegation by the run's nonce** (the tag rides in the task text, which the journal carries as `payload.task` and echoes into `summary`) — with 3 attempts and an early exit as soon as one lands. The correlation matters: suites share a slot, so any other assignment to the same agent inside the window would otherwise mark this one green. It still **FAILs** when all three produce nothing: stage exists to decide whether a build works as a real application, and "a lead can hand work to a linked crew" is the feature this suite is named for, so a shrug here would certify nothing. If it still flakes on the new evidence, that is cross-crew delegation being unreliable — which is what a promotion gate should refuse to certify. (An interim commit made this a `skip`, matching `test-delegation.sh`; that traded a false red for a false green and was reverted before merge.) | `scripts/test-harness/test-crew-links.sh` |

### Routine prerequisites owned by each integration suite

The notifications, determinism, orchestration and inbox suites provision their
own uniquely named routines from `fixtures/` using `routine-fixtures.sh`.
They require `jq`; fixture setup and cleanup errors fail the suite. The ordinary
demo seed does not supply these test recipes. Each suite removes its successful
saves on exit, and orchestration removes its exact created schedule ID before
removing the target routine. Existing workspace routines are not modified.
`ROUTINE`, `FAILER` and `NOTIFY_ROUTINE` overrides remain caller-owned and are
not deleted. Model-backed contacts/dates retain actual agent execution and
canonical JSON output; the token-zero probe and approval/notify fixtures exercise
the production code, waitpoint and notification steps without model prerequisites.

Validate the fixture DSL with `go test ./internal/pipeline -run TestHarnessRoutineFixtures`
and exercise cleanup refusal/failure paths with
`python3 -m unittest discover -s scripts/test-harness -p test_routine_fixtures.py`.
These local checks do not replace executing the integration suites against an
explicitly authorized disposable or stage target.
