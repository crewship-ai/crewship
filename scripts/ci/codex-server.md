# Default Docker server refuses a tool-enabled Codex agent

This manual Crewship 1.0 check depends on the save-time contract from
[#5963](https://github.com/crewship-ai/crewship/pull/5963) at `5ca1cb0378`.
Use a signed image containing that change. Older images without the
readiness response fail preflight before the probe writes.

By default the runner requires the `release.yml` signature. For a nightly,
take the official image and digest from the published nightly's
`image-manifest.json` and check its SHA. Before starting Compose, verify
the digest as in [Nightly Smoke](../../.github/workflows/nightly-smoke.yml)
with GitHub's OIDC issuer `https://token.actions.githubusercontent.com` and
the exact identity `https://github.com/crewship-ai/crewship/.github/workflows/nightly.yml@refs/heads/main`.
Append `--nightly` to the Python command below only for that case. Neither
mode falls back to the other. The report records the selected `channel`.

Use an isolated, disposable Linux Docker host with a trusted local daemon,
Compose supporting `!reset`, cosign and Python 3.11+. Follow the
[installation guide](../../docs/guides/install.mdx) for production Compose
secrets and signature verification. Set `CREWSHIP_SERVER_IMAGE` to the verified
`ghcr.io/crewship-ai/crewship@sha256:…` digest. The test override selects
the verified image and removes port publication. Keep the default user,
named volumes, socket proxy and networks. Before sending the owner token,
the runner requires project `codex-acceptance`, the Docker, localfs and bbolt
providers, and no sandbox override. Both internal bridge networks must
belong to this project. Keep other containers off them during the check.
Only the server and its stock socket proxy share `crewship-internal`.
The proxy must have the default API permissions and read-only socket bind.

```bash
docker compose -p codex-acceptance -f docker/docker-compose.prod.yml \
  -f scripts/ci/codex-server.compose.yml up -d --no-build --wait
docker inspect --format '{{(index .NetworkSettings.Networks "crewship-agents").IPAddress}}' crewship
```

Open the server on the Docker host at `http://<printed-IPv4>:8080` directly,
with proxies disabled. The runner requires a single private IPv4 subnet on
`crewship-agents` with its gateway on this host and only the server attached.
It checks the address against the network membership, binds to the bridge
gateway and verifies the connected peer, container ID, start time, network
and endpoint before each authenticated request. It follows no redirects.

On a fresh server, follow [first-run setup](../../docs/quickstart.mdx)
with a unique disposable owner and the private one-time setup code.
Keep the password and token out of logs, command arguments and artifacts.
For unattended setup, capture the bootstrap response privately. The
`crewship init` command prints the bearer to stderr.

Use a small, idle test workspace with a crew and room for one more agent.
In that crew, have the owner create a control agent through the regular
agent form. Keep it idle and wait for provisioning and journal writes to
finish before running the check. Its existing creation receipt proves that the
workspace journal is readable. Use fewer than 500 journal rows and at most
500 agents. Supply a short-lived workspace owner token in `CREWSHIP_TOKEN`
outside the checkout. Use full workspace and crew IDs and a fresh report
path in an owner-only directory outside the checkout.

```bash
python3 scripts/ci/codex_server.py --image "$CREWSHIP_SERVER_IMAGE" \
  --workspace "$WORKSPACE_ID" --crew "$CREW_ID" --output "$EVIDENCE/refusal.json"
```

The check verifies the selected signature and compares PID 1 with a clean
binary copied from a stopped reference container. It checks UID and GID
1001 and reads crew readiness. Before the write it allows up to 15 polls
for provisioning to stop and two identical roster and journal reads one
second apart. A failed build is terminal here. This checks only save-time
policy. The runner sends one new `CODEX_CLI` / `CODING`
agent to the public create endpoint. Success requires HTTP 409,
`codex_shell_blocked`, the Docker-specific reason and actionable alternatives.
The complete roster and journal must stay unchanged across both subsequent
reads. The refusal precedes the agent insert and its creation audit. It
does not generate a completion receipt. An empty or partial journal, any
new activity, an unexpected response or a changed server fails the check.

Only exit 0 with `passed: true` and `phase: save-refused` verifies this case.
The runner creates a private report (0600) in a 0700 directory. It never
starts an agent. If the server unexpectedly accepts the save, inspect the
reported slug on the disposable host before retiring the fixture.

After inspection, revoke the token and retire the entire disposable host
including the control agent and its volumes. Keep only the private report.

Run `python3 -B scripts/ci/test_codex_server.py` for offline checks.
The fixture uses the Docker Compose CLI to render the files without a daemon.
Offline tests do not verify a published image.
