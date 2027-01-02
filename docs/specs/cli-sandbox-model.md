# CLI sandbox model

The crew container is the isolation boundary for every agent CLI. Claude Code
runs with `--dangerously-skip-permissions`. Codex with the CODING or FULL tool
profile runs with `--sandbox danger-full-access` and `approval_policy=never`.
Codex with MINIMAL stays `read-only` and has no working shell by design.

Codex's own nested sandbox needs a user namespace. An unprivileged crew
container does not grant one, and Crewship does not weaken the host seccomp,
AppArmor or SELinux policy to provide it. Tool-enabled Codex therefore runs
without the nested sandbox on every supported server: the default Docker
Compose server (UID 1001), the managed Docker overlay (UID 1003), native
installations, and rootful or rootless Podman. No crew consent, server UID or
launcher attestation is required, and no operator step is needed.

## What protects the host

The crew container applies the same controls to every adapter. A default
Docker or Podman crew runs as UID 1001 with a read-only root filesystem, all
capabilities dropped, no-new-privileges, private PID, IPC and network
namespaces, only the crew's own writable mounts and read-only runtime
binaries. Egress goes through the sidecar proxy and the crew network policy.
Server data and the database are never mounted into a crew container.

Two configurations are weaker, for every adapter alike. A crew whose
devcontainer requests privileged mode (for example docker-in-docker) runs
privileged, without the read-only root and without no-new-privileges; on a
rootful runtime it can reach the host. It starts only when the server sets
`CREWSHIP_ALLOW_PRIVILEGED_CREWS=true` and the workspace allows privileged
crews, both checked on every start, and only the workspace OWNER or an
instance administrator can turn it on for a crew. The Apple containers
provider does not yet apply the Docker capability and security options, and
its restricted egress holds only for tools that use the sidecar proxy. Codex
in such a crew has the same reach as Claude Code there.

All agents of one crew share UID 1001 in one container, so the trust boundary
is the whole crew, not a single agent. This applies equally to every adapter.

## Logging

Once the exec gate admits a tool-enabled Codex run, the server logs
`codex run uses the crew container boundary` with run, crew, agent and image
IDs. There is no separate per-run audit record, as for other adapters.

## Compatibility

The crew field `allow_codex_outer_sandbox` and the CLI flag
`--allow-codex-outer-sandbox` are deprecated. They are still accepted and
stored, and have no effect. The former global Codex sandbox override is no
longer read.
`codex_readiness` on the crew read reports `state: supported`. Clients keep
handling `blocked` from servers released before this change.

The managed launch pilot (`CREWSHIP_MANAGED_LAUNCH_CREWS`) is a separate
opt-in and keeps its own contract in [managed-cli-launch.md](managed-cli-launch.md).

## Regression acceptance

`TestCodexAdapterContainerBoundary` covers the selected sandbox for each
profile. The release Docker fixture runs a real static Codex artifact in an
ordinary crew runtime against a local Responses fixture and requires the shell
command to complete, without crew consent or launcher attestation:

```bash
go test -tags integration ./internal/orchestrator \
  -run '^TestCodexOuterActualNativeDocker$' -count=1 -v \
  -args -codex-outer-native-artifact=/absolute/path/to/native/codex
```

An absent artifact fails the fixture. A model response or COMPLETED run state
alone is not proof of a shell execution.
