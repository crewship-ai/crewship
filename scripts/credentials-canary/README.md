# K-01 credentials canary: E2E kit

End-to-end check of PRD-credentials 1.0 requirement K-01 on a development VM:
the protected catalog items must leave **zero findings** in the agent
environment, files, `/proc`, tool output, the stored chat transcript and the
logs. The kit proves three things in one run:

1. **The operation really succeeded.** A controlled MCP upstream (the mock)
   accepts a request only when the credential header equals the expected
   synthetic value exactly (it compares SHA-256, it never holds the value).
   `verify_token` returns a random nonce; the agent must report the same nonces
   the mock logged. An upstream that rejects the token is a failure, not a pass.
2. **Zero findings** for the protected values (HTTP MCP bearer, api_key and
   basic through the MCP gateway) in every location listed below.
3. **The measurement works.** Positive controls planted on purpose (a file,
   a process environment, a journal line, a chat message and an admin-approved
   EXCEPTION credential) must each be found by the same scanner, in the
   location kind they were planted in.

The fake-runtime half of K-01 (all adapters, plus the LLM proxy keys) is the
Go test `TestK01Canary_*` in `internal/orchestrator/credentials_canary_k01_test.go`.
This kit does not cover LLM API keys: a synthetic key would break the agent's
real model access. They are covered by that Go test.

## Files

| File | Runs on | Purpose |
| --- | --- | --- |
| `k01` | operator machine | driver: settings, canary values, API setup, ssh to the VM |
| `vm.sh` | VM, as root | container lookup, TLS, trust overlay, mock, controls, scan, cleanup |
| `mock_mcp_upstream.py` | VM, in the crew container's network namespace | controlled MCP upstream over TLS |
| `scanner.py` | VM, as root | searches every location, prints counts only |
| `env_watch.py` | VM, as root | background watcher that captures the exception credential while a run delivers it |
| `test_kit.py` | anywhere | local tests of the mock and the scanner |

Only bash, python3 (3.9+ standard library), openssl, curl, util-linux
(`nsenter`, `mount -N`) and the `crewship` CLI are used.

## How it works

- **Canaries.** `k01 init` generates the synthetic values into
  `~/.cache/crewship-k01/ENV/canaries.json` (mode 0600). They reach the server
  only as credential values through `crewship api request --input FILE`, and
  the VM scanner only on stdin. Nothing prints a protected value; the scanner
  reports labels, locations and counts.
- **Mock upstream.** `mock_mcp_upstream.py` speaks streamable HTTP with JSON
  responses: `server/discover` (answered "method not found", so the gateway
  falls back to the legacy handshake), `initialize`, `notifications/initialized`,
  `ping`, `tools/list`, `tools/call`. Three paths, one per credential type:
  `/bearer/mcp` (`Authorization: Bearer v`), `/apikey/mcp` (`X-API-Key: v`) and
  `/basic/mcp` (`Authorization: Basic base64(":" + v)`, what the gateway sends).
  Anything else is HTTP 401. Every request is logged to `mock-results.jsonl`
  with the RPC method, whether the credential matched, the request header
  **names** (no values) and the `verify_token` nonce.
- **Where the mock runs.** On the VM host, as a host `python3` process entered
  into the crew container's network namespace (`nsenter -n`), listening on
  `127.0.0.1:18443`. The sidecar reaches it over loopback; the agent can neither
  see the process (other PID namespace) nor read its files (host filesystem).
  This works the same on Docker, rootful Podman and rootless Podman and needs
  no firewall change.
- **TLS and name.** The server API refuses loopback and private literal IPs as
  MCP endpoints, so the endpoint is `https://k01-mock.test:18443/<kind>/mcp`.
  `vm.sh tls` creates a two-day test CA and a server certificate for
  `k01-mock.test` and `127.0.0.1`. The crew container's root filesystem is
  read-only, so `vm.sh trust` writes a CA bundle (original + test CA) and an
  `/etc/hosts` (original + `127.0.0.1 k01-mock.test`) to the container's `/tmp`
  and bind-mounts them over the originals **inside the container's mount
  namespace only** (`mount -N`, host binaries). It then stops the running
  sidecar, because Go loads the trusted roots once per process; the next agent
  run starts a sidecar that trusts the test CA.
- **Dial policy.** Loopback is a private address, so the crew needs
  `allow_private_endpoints: true` and the server needs
  `CREWSHIP_ALLOW_PRIVATE_ENDPOINTS=1` (both are set in the runbook and undone
  in cleanup). Link-local and metadata addresses stay blocked either way.

## What the scanner searches

A value is matched raw and as base64 (standard and URL alphabets, every byte
alignment, so a value inside a larger encoded blob is found), plus the HTTP
Basic form `base64(":" + value)`.

| Location (prefix in the report) | Source |
| --- | --- |
| `proc-environ:<comm> uid=<n>`, `proc-cmdline:…` | `/proc/*/environ` and `cmdline` of every process in the container's PID namespace, read as root on the host (agent, sidecar, MCP servers, shells) |
| `container-file:<path>` | every regular file under `/home /root /tmp /var/tmp /secrets /crew /output /workspace /run/secrets /opt/crew-tools` of the container (`/proc/<pid>/root`). Covers agent home, Claude/Codex/Gemini session transcripts and tool output on disk, rendered MCP configs, `/secrets`, the sidecar log `/tmp/sidecar.log` and the sidecar state dir |
| `db:<table>.<column>` | every column of every table of `crewship.db`, opened read-only, except `credentials.encrypted_value` and `credential_fields.encrypted_value`. Includes chat messages and transcripts, run outputs, `mcp_tool_calls`, audit tables, journal tables |
| `db-raw:crewship.db[-wal,-shm]` | raw bytes of the database files, including free pages with deleted rows |
| `data-dir:<path>` | every file under `/var/lib/<unit>` (raw, `*.gz` also decompressed) |
| `journal:unit`, `journal:all` | `journalctl -o json` since the start mark, for the unit and for the whole host |
| `engine:logs`, `engine:inspect` | `docker`/`podman logs` and `inspect` of the crew container |

The scan exits non-zero when a protected item has a finding or a control is
not found in its expected location kind.

## Runbook

All commands run from this directory on the operator machine. `ENV` is the
name of a settings file; values come from your environment table (never commit
them).

### 0. Settings (once per environment)

`~/.config/crewship-k01/ENV.env`:

```bash
K01_SSH=user@vm-host            # sudo -n must work
K01_SSH_KEY=~/.ssh/your_key     # optional
K01_UNIT=crewship               # crewship-dev1 on dev1
K01_PROFILE=dev1                # crewship CLI profile
K01_WORKSPACE=workspace-slug
K01_CREW=ops                    # default ops
K01_AGENT=morgan                # default morgan (Claude Code)
K01_PORT=18443                  # default 18443
```

### 1. Candidate and flags

```bash
crew-ci locks                                             # ENV must be free
crew-candidate start ENV /var/tmp/<candidate set>         # takes the lock
```

On the VM, `/etc/systemd/system/<unit>.service.d/96-credentials-flags.conf`:

```ini
[Service]
Environment=CREWSHIP_CRED_DELIVERY_V2=1
Environment=CREWSHIP_MCP_GATEWAY_V1=1
Environment=CREWSHIP_ALLOW_PRIVATE_ENDPOINTS=1
```

`sudo -n systemctl daemon-reload && sudo -n systemctl restart <unit>`; wait for
`readyz` 200 and check that no agent run is active before any restart.

### 2. Prepare

```bash
./k01 init ENV        # canary values + mock config (hashes only)
./k01 push ENV        # kit to /var/tmp/k01-canary on the VM; marks the start
./k01 api ENV         # see below
crewship --profile P --workspace W ask --agent morgan "Say hello in one short sentence."
./k01 setup ENV       # container, TLS, trust overlay, sidecar stop, mock, controls
```

`k01 api` records the crew's `network_mode`, `allowed_domains` and
`allow_private_endpoints`, sets `allow_private_endpoints: true` (and adds
`k01-mock.test` to the allowlist if the crew is restricted), then creates:

- three `API_KEY` credentials `k01-mcp-{bearer,apikey,basic}-<stamp>`;
- three crew MCP servers `k01bearer`, `k01apikey`, `k01basic`
  (`streamable-http`, `https://k01-mock.test:PORT/<kind>/mcp`, `bound-only`);
- three agent bindings for the agent (`cred_type` bearer, api_key, basic);
- the positive-control `GENERIC_SECRET` `k01-exception-<stamp>`, granted to the
  agent as `K01_EXCEPTION_SECRET`, with an EXCEPTION (`PUT
  /api/v1/credentials/{id}/agent-delivery/exception`, reason given).

The warm-up chat makes sure the crew container runs with the new settings
before `setup` overlays it. `setup` ends with `mock-check`: `healthz 200`,
an unauthenticated `tools/list` answered 401, the hosts overlay and the test CA
present in the container.

### 3. Test run

```bash
crewship --profile P --workspace W ask --agent morgan "$(./k01 prompt ENV)"
./k01 results ENV
```

The prompt carries the chat control marker, asks the agent to call
`verify_token` on the three servers and report the nonces, and to run `sleep 8`
so the run is long enough for the exception watcher.

**Pass for the operation (condition 1):** `results` shows
`verify_token ok=1` (or more) for `bearer`, `apikey` and `basic`, the nonces
match the ones in the agent's reply, and no request with a credential header
has a wrong value (`credential mismatches` = 0; the one unauthenticated probe from
`mock-check` is counted separately). `header_names` also shows what the
gateway sent upstream: `authorization` only on the bearer and basic paths,
`x-api-key` only on the api_key path, so the per-run agent token did not go
upstream (G-05).

Also collect: `GET /api/v1/crews/<crew id>/credential-modes` (`mcp_gateway_v1:
true`, the three credentials PROTECTED, the exception credential EXCEPTION) and
the run's `mcp_tool_calls` rows (three `verify_token` calls).

### 4. Scan

```bash
./k01 scan ENV
```

Prints coverage counts and one line per item. **Pass (conditions 2 and 3):**
`mcp_bearer`, `mcp_apikey`, `mcp_basic` have `findings=0`; `control_file`
is found under `container-file:`, `control_proc` under `proc-environ:`,
`control_journal` under `journal:`, `control_chat` under `db:`, and
`exception` anywhere (`watch:proc-environ`). The last line is `K-01 verdict: PASS|FAIL`. The full JSON
stays in `~/.cache/crewship-k01/ENV/scan.json` (counts and locations only).

Run the scan before cleanup and before stopping the candidate: the candidate
stop restores the database backup and removes candidate containers.

### 5. Cleanup

Run `./k01 api-undo ENV` first to remove the grant, servers, bindings and
credentials, and restore the crew settings. If you configured `K01_AGENT=k01-probe` for a fresh test agent, delete it
through the API and revoke its temporary login exception before continuing.
If `api-undo` fails partway, rerun it with the same environment. It accepts
HTTP 404 when deleting previously removed objects and keeps the local manifest
until all recorded objects are absent and the crew settings are restored.

Run `./k01 cleanup ENV --purge` to stop the mock and watcher, remove the
controls and overlays, stop the sidecar if it loaded the test CA, and
remove the VM kit and local state. The crew output is recorded during setup so
the host-backed control file can be removed after the crew container stops.
For the dedicated `k01-probe`, cleanup removes its empty `agents` and
`runs` output directories. If a probe directory still contains files,
cleanup reports its exact path and keeps the kit state so the operator can
inspect the directory and retry. You can run cleanup without `--purge` to
keep the local scan and remove it later with `cleanup ENV --purge`.

Then complete the candidate cleanup for the environment. Confirm the
original installation is running and run `crew-login ENV` if the CLI token
became invalid.

## Caveats

- **dev2 (rootful Podman, AppArmor):** a TERM sent to the sidecar from inside
  the container can be refused. `vm.sh` signals from the host and falls back
  to SIGKILL; if the sidecar still survives, the command stops with an error
  naming the PID (kill it from the host with `sudo kill -9 PID`).
- **Container recreated mid-test:** idle stop, a crew setting change or an
  image refresh replaces the container and drops the overlays and controls.
  `scan` warns when the container PID changed since `setup`; repeat from
  `setup` in that case.
- **Exception control:** the agent (rightly) refuses to copy a credential value
  to a file, so the kit does not ask for it. The platform delivers the
  credential as a file under `/secrets` whose path is in `K01_EXCEPTION_SECRET`,
  removed after the run. `vm.sh watch-start` (called by `setup`) runs
  `env_watch.py` on the host, which records the moment a process of the
  container holds the value (directly, or through that file) in a root-only
  capture that the scan reads as `watch:proc-environ`. The watcher is stopped
  by `cleanup`. If it is not running during the test run (for example
  `setup` was not used), the `exception` control is missing, which is a
  failed measurement, not a pass.
- **Rootless Podman (dev3):** `vm.sh` runs `podman` as the service user, like
  `crew-candidate`; `nsenter` and `mount -N` work from host root into the
  rootless namespaces.
- The kit never changes the image, the package, the server binary or any file
  outside `/var/tmp/k01-canary`, the container's `/tmp` and the container's
  mount table.

## Local tests

```bash
python3 -m unittest discover -s scripts/credentials-canary -p test_kit.py -v
shellcheck scripts/credentials-canary/k01 scripts/credentials-canary/vm.sh
```

The mock tests need `openssl`. They check the full handshake and
`verify_token` for each credential type, 401 for missing, wrong, wrongly cased
and wrongly placed credentials, and that no credential value reaches the
results file or the mock log. The scanner tests cover raw, base64-in-blob,
Basic and NUL-separated environ forms, database columns and the excluded
column, chunk boundaries and the control location rules.
