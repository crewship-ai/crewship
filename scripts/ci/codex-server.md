# Codex through the released Docker server

Run this opt-in scenario on isolated, disposable Linux Docker hosts. It exercises
the public CLI, normal human chat authorization and the server's own dispatch.
It leaves the test chats and private draft in the test workspace for inspection.
Use synthetic state only. Never point it at customer data or an operating service.

[Restricted native acceptance](native-runtime.md) (#2952) tests a different
image and dispatch contract. Keep its approved digest, AppArmor policy and
race test separate. This scenario consumes the [crew opt-in](../../docs/specs/codex-outer-sandbox.md)
and [managed launch](../../docs/specs/managed-cli-launch.md) contracts. It changes
neither authorization nor CI. The managed image smoke and the native chat test
alone cannot qualify discovery of a native MCP tool through a deployed server.

## Installation matrix

Use one empty host per layout. Follow the [installation guide](../../docs/guides/install.mdx)
for host isolation, secrets, signature verification and the managed directory
layout. Use the same approved `ghcr.io/crewship-ai/crewship@sha256:…` for both
baselines. Set `CREWSHIP_SERVER_IMAGE` to that reference. Keep the Compose
project name, volumes, installation keys and secrets stable for each host.

| Case | Setup | Evidence |
| --- | --- | --- |
| Default baseline | Production Compose plus the test overlay below | Negative only. Require a managed launcher UID refusal and fresh denied preflight |
| Existing managed data | Recreate the qualified managed server on the same digest and data | Previous runs and draft read through the new server |
| Managed baseline | New host with the managed overlay and its dedicated user | Same-path storage and checked binds |
| Upgrade | Later, with an approved **different** server digest on the same layout | Previous chat, same data source, fresh admission and four new chats |

For the default case the test overlay selects a published image and bounds
the published port to loopback. It preserves the production Compose volumes.
Choose exactly one layout per host.

```bash
layout=default
overlay=scripts/ci/codex-server.compose.yml
# On the separate managed host use these instead.
# layout=managed
# overlay=docker/docker-compose.managed.yml
compose=(docker compose -p codex-acceptance -f docker/docker-compose.prod.yml -f "$overlay")
"${compose[@]}" up -d --no-build --wait --wait-timeout 120
```

The default image runs as UID 1001. Managed launch refuses that UID. The
negative baseline requires the specific collision diagnostic, a fresh matching
denied preflight and no execution or completion event. It returns **3** with
`phase: default:managed-refused` and `passed: false`. Use the local fixture
agent only. An unexpected success, ordinary CLI failure or missing diagnostic
fails the observation. Only managed installations can qualify.

Record any startup or provisioning error as a failed case. Keep
the failure phase even if another layout works. Do not repair a failing
baseline by switching to managed binds, weakening profiles, changing file
ownership or silently enabling extra proxy endpoints. The default socket
proxy may refuse a fresh image commit. Use a qualified cached revision for
the dispatch test and report provisioning separately. Never attach a second
writer or change an existing volume installation to the managed overlay.

## Inputs

* Use a current matching host CLI, Docker CLI, cosign and Python 3.11+. Export a
  short-lived human owner `CREWSHIP_TOKEN` for the disposable workspace from
  outside the checkout. The runner isolates CLI configuration, derives the
  loopback URL from Docker and never needs the model's real secret.
* Enable artifact projects, normal private chat history and the built-in
  routines MCP server. Use an otherwise idle crew with only the target agent,
  CODING or FULL profile and CODEX_CLI. Set the exact mise pin, native lock and
  image-bound startup checks, have the owner explicitly consent, then recreate
  the crew runtime. Obtain the expected version and native SHA-256 from the
  approved build independently of the test output. Supply full IDs.
  Provide the unmodified Linux x64 package as `CODEX_ARCHIVE` from the URL in
  [the reviewed mise lock](../../internal/devcontainer/testdata/codex-v5.lock).
  The runner checks its package checksum and derives the version and native
  executable hash before comparing the requested pair and run evidence.
  It never executes the archive. Other platforms require separate pins.

  Cosign verifies the digest against the release workflow and GitHub OIDC
  issuer. The local Docker daemon must already have this image by digest.
  The runner creates and removes a stopped, networkless reference container
  for a clean binary hash. It checks the running PID 1 executable, UID, GID,
  command line, mounts, environment and process generation. Use a trusted
  disposable Docker host. These checks assume an honest daemon.
  Keep this runtime running for the duration of the checks.
* Use a restricted crew with curl and an approved HTTPS test host that accepts
  GET requests to disposable paths. Allow that host and the required model
  route. Leave `.invalid` denied. No concurrent traffic in this workspace.
* **Local Responses** uses a dedicated `openai_compat/gpt-5-mini` model with
  only an OPENAI_COMPAT credential and disposable dummy authorization. Point
  its base URL at a test HTTPS reverse proxy forwarding to the runner's
  loopback port 39145 under `/v1`. The proxy must be reachable by the sidecar,
  restrict requests to this fixture, and forward JSON with Content-Length
  and streaming SSE responses. Use the normal approved endpoint policy.
  The runner binds the fixture only during each model turn. It never runs
  commands or serves MCP. It selects a function advertised by the real CLI
  and accepts the matching function output. Missing discovery fails.
* **Subscription** is a separate, explicitly authorized run on a dedicated
  fixture with a real OpenAI subscription login and an unprefixed model.
  Replace `--fixture-port 39145` with `--live-login` only with approval for
  real model usage. It requires the login delivery record, a fresh ChatGPT
  CONNECT and no model-provider override. Those signals cannot attest account
  ownership or token refresh. The report leaves `login_verified` false.
  A local model result never qualifies the subscription case.

## Execute and compare

Use a dedicated owner-only directory outside the checkout. The runner
creates the final directory with mode 0700 or checks its ownership and mode.
Each new report uses mode 0600 and exclusive creation. Keep raw CLI logs
and credentials out of the report. Set `WORKSPACE_ID`, `CREW_ID`, `AGENT_ID`,
`RUNTIME_ID`, `CODEX_VERSION`, `CODEX_SHA256`, `CODEX_ARCHIVE`, `ALLOWED_HOST` and `EVIDENCE`.

```bash
run_codex_case() {
  python3 scripts/ci/codex_server.py --layout "$layout" --image "$CREWSHIP_SERVER_IMAGE" \
    --workspace "$WORKSPACE_ID" --crew "$CREW_ID" --agent "$AGENT_ID" \
    --codex-archive "$CODEX_ARCHIVE" --container "$RUNTIME_ID" --version "$CODEX_VERSION" --codex-sha256 "$CODEX_SHA256" \
    --allowed-host "$ALLOWED_HOST" --fixture-port 39145 "$@"
}
run_codex_case --case baseline --output "$EVIDENCE/baseline.json"
```

For existing data, first require a successful **managed** baseline.
Recreate the server on this same test host. The runner checks all storage
sources, model mode, approved CLI pair, old image signature and completed
chat. It replays admission and tool checks from stored history and journal
records, then reads the old private draft again. Keep it unchanged. Restore the
same test runtime or update its full ID if the installation replaced it.

```bash
"${compose[@]}" up -d --no-build --no-deps --force-recreate --wait --wait-timeout 120 crewship
run_codex_case --case reuse --previous "$EVIDENCE/baseline.json" --output "$EVIDENCE/reuse.json"
```

For a later upgrade, back up the disposable installation, verify the next
release and set `CREWSHIP_SERVER_IMAGE` to its digest. Repeat the server
recreation command above, then run the following command.

```bash
run_codex_case --case upgrade --previous "$EVIDENCE/reuse.json" --output "$EVIDENCE/upgrade.json"
```

The runner compares a hidden listing marker and the path of ls against
independent container observations. It verifies successful shell exits and
both fresh network decisions. The allowed request needs CONNECT 200 and
final HTTP 200. The denied request needs CONNECT 403, no final HTTP response
and a policy denial in the journal. Both journal events must identify the
agent and the exact egress run. **Crew-only events cannot qualify.** Current
sidecar events without this attribution will fail at `egress:journal`, even
on an idle host. The runner records the artifact turn before this final check.

The last chat has an explicit creation intent. It must contain exactly one
native routines MCP call, a matching result and a successful MCP span. A fresh owner read must match its page ID,
chat, agent, content and unshared first version. Shell fallback fails.

Only a managed run with exit zero, `passed: true` and four distinct runs
counts for that case. Missing prerequisites, skips, timeouts and missing
receipts never count. Inspect the reported phase on failure. After interruption inspect
the disposable runtime for the empty marker file under `/tmp/probe-<nonce>`.
Retire only the dedicated test hosts after comparison.

## Offline checks

```bash
python3 -B scripts/ci/test_codex_server.py
go test ./internal/orchestrator -run '^TestCodexServerRefusesLaunchWithoutDurableIdentity$' -count=1 -v
```

The Go fault injection exercises RunAgent after successful runtime attestation.
A refused state write must return the original error with zero container
commands. This is separate from the live server runs and requires no disk
exhaustion or corruption of an installation.
