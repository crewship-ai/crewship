# kind: Crew

## What it is

`kind: Crew` is the full-CRUD authoring surface for one crew: Create on
first apply, Update on drift, Unchanged when the declared spec already
matches the server. Where [`CrewTemplate`](/manifest/crew_template) is a
one-shot *deploy* of a server-side blueprint (no in-place updates),
`kind: Crew` owns every field of the crew row directly — runtime image,
devcontainer overlay, mise toolchain, and sidecar services.

Both kinds write to the same `crews` table; the difference is
provenance and lifecycle. An exported workspace round-trips through
`kind: Crew` for crews whose slug doesn't match a known template (the
common case, since operators usually rename on deploy).

A standalone Crew requires `spec.runtime_image`. Author its agents as
[`kind: Agent`](/manifest/agent) documents referencing the crew by `crew_slug`.
Adding any of `spec.agents` (even `[]`), `skills`, `credentials` or `mcp_servers`
selects the bundled crew format used by [Workspace](/manifest/workspace).
Both formats accept the same mise and Codex settings below.

## YAML schema

```yaml
apiVersion: crewship/v1        # required — always crewship/v1 for now
kind: Crew                     # required — the literal string "Crew"
metadata:
  name: Code Review            # required — display name
  slug: code-review            # required — kebab-case, workspace-unique
  description: ""              # optional — mirrored to crews.description
spec:
  description: ""              # optional — alternative to metadata.description
  icon: git-pull-request       # optional — lucide-react slug
  color: "#3B82F6"             # optional — hex #RRGGBB or a palette token ("blue")
  runtime_image: mcr.microsoft.com/devcontainers/javascript-node:22-bookworm  # required
  devcontainer:                # optional — devcontainer.json overlay
    features:
      ghcr.io/devcontainers/features/common-utils:2: {}
    env:
      TZ: UTC
    memory_mb: 4096
    cpus: 2
    post_create_command: npm ci
    raw:                       # escape hatch: any unmodeled devcontainer.json key
      remoteUser: node
  mise:                        # optional — .mise.toml overlay
    tools:
      node: "22"
      python: "3.12"
  services:                    # optional — sidecar containers
    - name: postgres
      image: postgres:16
      env:
        POSTGRES_DB: app
      env_refs: [POSTGRES_PASSWORD]
      ports: ["5432"]
      volumes:
        - { name: pg-data, mount: /var/lib/postgresql/data }
      healthcheck:
        test: ["CMD-SHELL", "pg_isready -U postgres"]
        interval: 5s
        timeout: 3s
        retries: 5
```

### Top-level spec fields

| Field | Type | Required | Notes |
|---|---|---|---|
| `metadata.name` | string | **yes** | Display name. |
| `metadata.slug` | string | **yes** | Kebab-case (`^[a-z0-9][a-z0-9_-]{0,49}$`), workspace-unique. |
| `metadata.description` / `spec.description` | string | no | Mirrored to `crews.description`. When both are set, `metadata.description` wins (the older convention); either lands in the same column. |
| `spec.icon` | string | no | lucide-react slug (e.g. `terminal`, `shield-check`). |
| `spec.color` | string | no | Hex `#RRGGBB` **or** a palette token (`blue`, `green`). A string that starts with `#` but isn't valid hex is rejected. |
| `spec.runtime_image` | string | **yes** | Base image the devcontainer build extends. No sane default exists, so the manifest requires it explicitly. |
| `spec.devcontainer` | object | no | devcontainer.json overlay (see below). |
| `spec.mise` | object | no | `.mise.toml` overlay (see below). |
| `spec.allow_codex_outer_sandbox` | boolean | no | Explicit workspace owner or administrator consent for qualified Codex outer isolation. |
| `spec.services` | []object | no | Sidecar containers (see below). `services: []` clears all sidecars; an absent key leaves them alone. |

### `spec.devcontainer`

Models the subset of `devcontainer.json` operators commonly tweak;
unmodeled keys pass through via `raw:` (typed fields win on collision).

| Field | Type | Notes |
|---|---|---|
| `features` | map | feature-id → feature-config (OCI ref → JSON). Refs may be a tag (`…/common-utils:2`) or a digest (`…/common-utils@sha256:…`) — see *Pinning features* below. |
| `env` | map[string]string | static container env (emitted as `containerEnv`). |
| `memory_mb` | int | container memory; emitted as `hostRequirements.memory` and forwarded to the `container_memory_mb` column. Between 6 and 262144, or omit / set 0 to use the server default (4096). Below 2048 applies with a warning. |
| `cpus` | float | container CPUs; emitted as `hostRequirements.cpus` and forwarded to `container_cpus`. Between 0.01 and 512, or omit / set 0 to use the server default (2.0). Below 0.5 applies with a warning. |
| `post_create_command` | string | shell snippet run once after first build. |
| `raw` | map | passthrough for any unmodeled key (e.g. `remoteUser`, `customizations`). |

### Pinning features

A ref may name a tag or a digest, and the difference decides whether your crew
is reproducible.

```yaml
features:
  ghcr.io/devcontainers/features/common-utils:2: {}                    # floating
  ghcr.io/devcontainers/features/github-cli@sha256:4f8b…: {}           # pinned
```

A tag keeps moving upstream. Crewship's build cache is keyed on the ref **as you
wrote it**, so when `:2` starts pointing at a newer `2.x` the key is unchanged:
the crew keeps the image it already has, and nothing announces that a newer one
exists. That is the right default for stability — a crew does not silently
change under you — but it means the tag alone does not tell you what you are
running.

Every build therefore records what each ref resolved to. Read it back with:

```
crewship crew provision status <crew>
```

```
Features:
  = common-utils     2.5.4      sha256:1e0d9c4a3b2f…
  ~ github-cli       1.0.14     sha256:9b41f0ce77aa…

  1 of 2 refs are floating (~). Pin them with @sha256:… to make
  rebuilds reproducible …
```

`=` is pinned, `~` is floating. The same information appears on the feature
chips in the Builder popover, where a floating feature is tinted and its tooltip
carries the resolved digest.

Two caveats worth knowing:

- A feature's **own** options can float independently. `VERSION: latest` installs
  the newest tool on every rebuild even when the feature ref is pinned to a
  digest — pin the option too if you need the tool version fixed.
- Crews provisioned before version tracking existed report
  `(not recorded — provisioned before version tracking)`. Rebuild to record it.

> `spec.runtime_image` is the canonical image. The legacy
> `spec.devcontainer.image` is the same thing — set **one only**; a
> divergent pair is rejected as a paste mistake.

### `spec.allow_codex_outer_sandbox`

Use the literal boolean `true` to grant consent or `false` to revoke it.
Omission preserves the current setting on update. New crews start with
consent off. Neither a Codex tool pin nor a `CODEX_CLI` agent grants consent.
Exports omit the setting even when enabled.

Changes use the same audited PATCH as `crew update` and require a workspace
owner or administrator. Runtime qualification and preflight still apply.
For a new crew, apply creates it first and sends explicit consent separately
using the returned ID. If the server denies the change or fails to confirm
the requested value, apply reports an error. The crew remains in place.
Retry the same manifest as an authorized user in the default upsert mode.
Apply matches the existing slug and skips writes once the settings match.

### `spec.mise`

```yaml
apiVersion: crewship/v1
kind: Crew
metadata: {slug: demo, name: Demo}
spec:
  runtime_image: node:22
  mise:
    tools:
      node: "22"
    ai_cli_check: required
  allow_codex_outer_sandbox: false
```

Place the native lock bundle under `spec.mise.lock`, with `schema_version: 1`
and a `files` map from paths such as `mise.lock` to complete file contents.
The legacy `spec.devcontainer.mise` accepts a TOML or JSON string. Declaring
both forms fails validation before any writes. Omitting both leaves the
stored configuration unchanged on update.

| Field | Type | Notes |
|---|---|---|
| `tools` | map[string]string | tool → version pin (e.g. `node: "22"`). |
| `raw` | map | passthrough for unmodeled mise config (e.g. `env`, `tasks`). |
| `lock` | object | Complete native mise lock bundle; see [managed tool versions](/guides/devcontainers). |
| `ai_cli_check` | string | `record` (default) or `required`. Required rejects publication without passing image-bound offline AI CLI startup checks; it does not verify provider authentication. |

#### mise or a devcontainer feature?

Both can install the same tool, and for most names both are available —
`node`, `python`, `go`, `rust`, `terraform`, `kubectl` and `aws-cli` are in
each catalogue. The difference is what you can say about the version.

| | `spec.devcontainer.features` | `spec.mise.tools` |
|---|---|---|
| runs | as root, at image build | as the agent, during environment build |
| can | anything — packages, services, `postCreateCommand` | tools at requested versions or selectors |
| version | whatever the feature's tag ships | Exact pins or native mise selectors; a lock records resolved dependency inputs |
| cached | yes, as an image layer | yes, in the environment image; an explicit rebuild bypasses the provisioning cache |
| capped | no | 20 tools |

These are build-time properties. A value such as `22` is a floating selector,
not a full version pin; a locked rebuild retains the native locked resolution.
Image observations do not prove which executable a later name-based invocation
selects from a writable home. See [managed tool versions](/guides/devcontainers)
for resolution, required offline checks and their runtime limits.

**Pin with mise when a version matters** — `node = "22.11.0"`, not just
"Node". **Use a feature for OS packages, services and setup scripts** beyond
a tool installation (a Postgres *server*, not just `psql`). Both approaches
cache their installed contents in the environment image.

A pin takes effect because the image puts mise's shim directory on `PATH`
*ahead* of `/usr/local/bin`, so the shim wins over anything a feature
installed:

```text
PATH=…:/opt/mise/data/shims:/usr/local/sbin:/usr/local/bin:…
```

That ordering is load-bearing. A shim that does not resolve is skipped
silently by `PATH` lookup and the feature's binary answers instead — a pin
that produces the **wrong version** rather than an error. Provisioning
therefore verifies every shim resolves and fails loudly if one does not
(`internal/devcontainer/mise.go`, `verifyMiseShims`).

> Crews provisioned before 2026-08-07 predate the fix in #1787 and may carry
> shims pointing at a path the agent cannot execute. They do not self-heal —
> the symptom is a pinned tool reporting a version you did not ask for.
> Re-provision the crew to rebuild them.

### `spec.services[]`

Each entry is one sidecar on the crew's private bridge network. The
wire shape mirrors the server's `serviceWire`.

| Field | Type | Required | Notes |
|---|---|---|---|
| `name` | string | **yes** | DNS label (lowercase letters/digits/`-`, start with a letter), unique within the crew. Agents reach the service as `name:port`. |
| `image` | string | **yes** | Container image. |
| `command` | []string | no | Override the image entrypoint/cmd. |
| `env` | map[string]string | no | Literal env vars. |
| `env_refs` | []string | no | Credential env-var names the Keeper resolves at start. |
| `ports` | []string | no | Numeric ports (`"5432"` or `"5432/tcp"`). Host:container mappings are rejected — the crew network is private. |
| `volumes` | []object | no | Named volumes `{ name, mount }`. Bind mounts (path-like names) are rejected; mounts must be unique. On a quota-enforced service each volume also takes `quota_bytes` (required) and `generation` (default 1). |
| `quota_enforced` | bool | no | Opt in to [disk quota enforcement](/guides/service-disk-quotas): read-only root, bounded scratch space and fixed-size volumes. |
| `healthcheck` | object | no | Docker healthcheck `{ test, interval, timeout, retries, start_period }`. Duration strings must parse via Go's `time.ParseDuration` ("5s", "1m"); `retries` non-negative. |

#### Private service settings

A service that declares anything beyond `name`, `image`, `ports`,
`env_refs`, `volumes` and `quota_enforced` — that is, `env`, `command` or `healthcheck`
(and, in a Workspace bundle, `auto_credentials` or a catalog image's
sugar defaults) — is **private** once applied. The server never
returns such a configuration on a read, whatever the caller's role:
`services_json` on every crew response is the literal string
`[service configuration withheld: contains private runtime settings]`,
because a literal `env` value or a `command` argument can carry a
password and crew read permission is not permission to reveal one.

Three consequences for manifests:

- **The manifest you applied is the only copy.** `crewship export`
  refuses the crew (`private service configuration cannot be exported;
  use the original manifest`) rather than emitting a redacted
  placeholder that would be applied back as an empty service list.
- **A later `apply` of the same crew must omit `services:` or fail.** The
  differ has nothing trustworthy to compare against, so a document that
  carries a `services:` key (even `[]`) is refused with `private service
  configuration cannot be diffed or replaced from a redacted snapshot`.
  Metadata-only edits (name, description, colour, devcontainer, mise) go
  through. To change the sidecars, delete and re-create the crew from the
  manifest, or edit them where the values are visible.
- **A `PATCH` that would replace them is `409`.** The API refuses any
  `services_json` other than the unchanged plaintext (`Private service
  settings cannot be replaced through crew updates`), so an old client
  that reads the placeholder and writes it back cannot wipe a running
  service's authentication.

The [Postgres example](#with-a-postgres-sidecar) below is private on two
counts (`env`, `healthcheck`). On this top-level `kind: Crew` path there
is no catalog sugar, so a service that names only `env_refs` for its
secrets and leaves the rest to the image stays readable and round-trips;
the same declaration inside a [Workspace bundle](/configuration/manifest-schema#service)
does not.

### `spec.files[]`

Local files (scripts, fixtures, configs) delivered into the crew's **shared
volume** at `crewship apply` time — visible in-container under `/crew/shared`.
This is how a routine's deterministic scripts travel *with* the manifest
instead of a manual `crewship crew files save` after every rebuild. Re-applied
on every `apply` (idempotent PUT through the same `/files/save` endpoint).

| Field | Type | Required | Notes |
|---|---|---|---|
| `src` | string | **yes** | Local path, resolved relative to the manifest file's directory (absolute allowed). Max **1 MiB** per file; directories rejected — list files individually. |
| `dest` | string | no | In-crew path under `shared/` (e.g. `shared/scripts/parse.py`); `/crew/shared/...` spellings normalize. Default: `shared/<basename(src)>`. Traversal and paths outside `shared/` are rejected at validate time. |

```yaml
spec:
  files:
    - src: scripts/parse_vypis.py
      dest: shared/scripts/parse_vypis.py
    - src: scripts/verify.py
      dest: shared/scripts/verify.py
```

A `type: script` routine step (see `docs/manifest/routine.md` "Script steps")
can then run them token-zero: `path: scripts/parse_vypis.py`. A missing or
oversized local file fails the plan (and `--dry-run`), not mid-apply.

Bundled files are written to the crew's `/crew/shared` bind source on the
host, so they are present the moment the crew container comes up — including
crews that have **no agents** and whose container is provisioned lazily on
the first routine run. Inspect them with `crewship crew files list <crew>
--path shared`.

## Examples

### Minimal

```yaml
apiVersion: crewship/v1
kind: Crew
metadata:
  name: Code Review
  slug: code-review
spec:
  runtime_image: mcr.microsoft.com/devcontainers/javascript-node:22-bookworm
```

### With devcontainer sizing + mise toolchain

```yaml
apiVersion: crewship/v1
kind: Crew
metadata:
  name: Data Platform
  slug: data-platform
spec:
  icon: database
  color: "#10B981"
  runtime_image: mcr.microsoft.com/devcontainers/python:3.12
  devcontainer:
    memory_mb: 8192
    cpus: 4
    post_create_command: pip install -r requirements.txt
  mise:
    tools:
      python: "3.12"
      node: "22"
```

### With a Postgres sidecar

```yaml
apiVersion: crewship/v1
kind: Crew
metadata:
  name: Backend
  slug: backend
spec:
  runtime_image: mcr.microsoft.com/devcontainers/javascript-node:22-bookworm
  services:
    - name: postgres
      image: postgres:16
      env:
        POSTGRES_DB: app
        POSTGRES_USER: app
      env_refs: [POSTGRES_PASSWORD]
      ports: ["5432"]
      volumes:
        - { name: pg-data, mount: /var/lib/postgresql/data }
      healthcheck:
        test: ["CMD-SHELL", "pg_isready -U app"]
        interval: 5s
        retries: 5
```

## CLI reference

| Command | Description |
|---|---|
| `crewship crew delete <slug>` | Imperative delete (also used to free a slug before re-deploying a template). |
| `crewship apply --file crew.yaml` | Declarative upsert (Create / Update / Unchanged). |
| `crewship apply --dir ./manifests/` | Walk a directory; crews + agents run before projects/labels in topo order. |
| `crewship export workspace` | Round-trip — emits one `kind: Crew` document per crew (see "Round-trip via export"); refused for a crew with [private service settings](#private-service-settings). |
| `crewship export crew <slug>` | Export just one crew + everything labelled `crew: <slug>`. |

## REST endpoint mapping

How each manifest field maps onto the create/update request body:

| Manifest field | POST/PATCH body field | Notes |
|---|---|---|
| `metadata.name` | `name` | |
| `metadata.slug` | `slug` | |
| `metadata`/`spec.description` | `description` | |
| `spec.color` | `color` | |
| `spec.icon` | `icon` | |
| `spec.runtime_image` | `runtime_image` | |
| `spec.devcontainer` | `devcontainer_config` | JSON string (validated by `devcontainer.ParseBytes` server-side). |
| `spec.devcontainer.memory_mb` | `container_memory_mb` | Also written to the row column. |
| `spec.devcontainer.cpus` | `container_cpus` | Also written to the row column. |
| `spec.mise` | `mise_config` | JSON string. |
| `spec.services` | `services_json` | JSON array of service objects. |

Endpoints used:

| Verb | Path | Action |
|---|---|---|
| `POST` | `/api/v1/crews` | Create |
| `PATCH` | `/api/v1/crews/{crewId}` | Update |
| `DELETE` | `/api/v1/crews/{crewId}` | Delete |
| `GET` | `/api/v1/crews` | List (drift + export) |

## Validation rules

`CrewDocument.Validate` (offline) enforces:

- `apiVersion` / `kind`, when set, equal `crewship/v1` / `Crew`.
- `metadata.name` and `metadata.slug` are non-empty; slug is
  kebab-case.
- `spec.color`, when it starts with `#`, is a valid 6-digit hex code.
- **`spec.runtime_image` is required** (no sane default; the server
  tolerates NULL but falls back to a wrong-for-you built-in image).
- `spec.devcontainer.image`, when set, must equal `spec.runtime_image`.
- `devcontainer.memory_mb` is 6–262144 and `cpus` is 0.01–512 (0 or an
  omitted key means "use the server default" — 4096 MB and 2.0 CPUs).
  These lower bounds are **Docker's own**: a crew configured below them
  is rejected here, at apply time, rather than passing every layer and
  then failing inside the daemon on every wake — which wedges every run
  of that crew. The upper bound on `cpus` cannot be fully checked
  server-side, because the daemon's real limit is the host's core count.

  There is a second, higher floor — the memory one agent actually needs,
  2048 MB by default. A crew between the two applies successfully and
  the **server** returns a warning: the container is created and the
  agent CLI is then OOM-killed (exit 137) on start. `Validate` does not
  enforce it, deliberately. That floor is the
  `runtime.agent_min_memory_mb` / `runtime.agent_min_cpus` instance
  settings, which an operator can move, and offline validation
  (`apply --dry-run` with no server) cannot read them — a compiled-in
  copy would reject manifests the server would accept. See
  [`crewship crew`](/cli/crew) for the settings and their defaults.
- Each service: DNS-label name, unique within the crew, image present,
  numeric ports only, parseable healthcheck durations, named (not
  bind) volumes with unique mounts.

The assembled devcontainer / mise JSON is **not** round-tripped
through the server's parser at Validate time (Validate runs offline);
the server re-validates on every write, so any deeper schema error
surfaces at Apply.

## Apply behavior

### ApplyUpsert (default)

- Remote missing → `ActionCreate`: POST the full body.
- Remote present, fields drift → `ActionUpdate`: a **sparse PATCH** of
  only the drifted fields. Empty declared scalars and nil
  devcontainer/mise/services are skipped — so the manifest never
  overwrites a value the operator set via the UI.
- Remote present, no drift → `ActionUnchanged`.

`devcontainer_config` / `mise_config` / `services_json` are compared
after JSON normalisation, so server-side key reordering doesn't trigger
phantom drift. `services: []` (empty array) clears all sidecars; an
absent `services:` key leaves them alone — and is the only form accepted
once the remote crew's services are [private](#private-service-settings),
since a redacted snapshot cannot be diffed.

## Round-trip via export

`crewship export workspace` calls `ExportCrews`, which renders one
`kind: Crew` per crew (sorted by slug). The devcontainer / mise JSON is
decoded back into the typed sub-fields where possible, with anything
unmodeled stashed under `raw:` so the round-trip stays byte-stable.
Columns the manifest doesn't model (cached_image, config_hash,
container_ttl_hours, network_mode) are dropped.

The round-trip holds only for crews whose services are readable. A crew
with [private service settings](#private-service-settings) — any service
carrying `env`, `command`, `healthcheck` or `auto_credentials`, including
the Postgres example on this page — makes the whole export fail with
`crew "<slug>": private service configuration cannot be exported; use the
original manifest`. Keep the applied manifest under version control; it is
the only complete copy.

## See also

- [Agent](/manifest/agent) — references this crew via `spec.crew_slug`.
- [CrewTemplate](/manifest/crew_template) — one-shot deploy of a server blueprint.
- [Integration](/manifest/integration) — crew-scoped MCP servers.
- [Workspace](/manifest/workspace) — the top-level bundle that nests crews + agents.
- Backend: `internal/api/crews_create.go`, `internal/api/crews_update.go`, `internal/api/crew_services.go`.
- This kind's Go implementation: `internal/manifest/kinds/crew.go`.
