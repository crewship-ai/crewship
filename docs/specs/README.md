# Specs — current contracts

**Purpose.** Current contracts and implementation references. New specifications
describe shipped behaviour. The Pages reference retains technical design sections; its presence here
does not certify that every original proposal shipped. Internal research and
execution diaries are maintained in private context.

`go run ./scripts/docs-inventory -strict` scans supported executable-looking
contexts for commands, flags, public routes and manifest kinds, subject to its
documented exclusions and explicit ignore annotations. It checks those
references, not every behavioural claim in a document. A passing gate is not
an implementation-status audit.

**Rule for a new file.** Add a document here when (a) the behaviour is
implemented, (b) the document describes what *is*, not what should be, and
(c) you are willing to keep it true. Design rationale may live inside a spec
as clearly-marked sections; if the rationale outgrows the contract, split the
rationale into an appropriate public design record, or keep internal research
in [private context](../development/private-context.md) while preserving the
public contract here. Superseded a spec? Move it to
[`docs/archive/`](../archive/README.md) with a link to its replacement.

[Documentation map](../README.md) · [Design context](../prd/README.md)

## Runtime, authority and budgets

- [Routine version authority identity](routine-version-authority.md): immutable content/authority storage with preserved history and integer pins; no publication activation.

- [Publication grant provenance](routine-publication-grant-bindings.md): host-only exact selected-grant and issuer membership bindings; no publication or execution activation.

- [Crew files](crew-files.md): places and storage keys, who writes run records,
  uploads into an idle crew and the open runtime boundary.
- [Restricted context](restricted-context.md): scoped chat, CLI execution, memory,
  files, profiles and content-free attempt records.
- [Member resource policy](member-resource-policy.md): the administration API/CLI
  for restricted member authority; does not itself enable model execution.
- [Shared Issues management](issues-manage.md): bounded project and milestone
  administration, separate destructive rights, live authority and conflicts.
- [Credentials vault](credentials-vault.md): credential types, storage and
  mounting conventions, with implementation provenance.
- [Trusted provider budgets](trusted-llm-hard-budgets.md): reservations before
  provider calls and admission rules for legacy sidecar traffic.

## Work and dispatch

- [Routine authority bindings](routine-origin-binding.md): chat origin inheritance,
  schedule binding policy and audited operator recovery.

- [Chat entity references](chat-entity-references.md): authorized, bounded Issue
  reference snapshots, operation projections, revision reads and API/CLI fixtures.
- [E2 card projections](chat-e2-card-contract.md): A1 typed proposal/decision
  transport and handler fixtures; source storage and public route integration follow separately.

- [Restricted workflows](restricted-workflows.md): private routine admission,
  filtered catalogs, receipts, Page polling and bounded delegated execution.
- [Private issue preflight](private-issue-preflight.md): atomic claims,
  budget/capacity checks, deduplication and recovery.

## Artifacts

- [Mooring implementation profiles](mooring-profiles.md): current SDK/client entrypoints, distinct concurrency and recovery guarantees, activation and qualification limits.
- [Artifact version store](artifacts-version-store.md): immutable versions with
  `base_version` compare-and-swap, durability, quotas, retention, restore and share.
- [Design Yjs authority](artifacts-design-yjs.md): server-held live Yjs canvas,
  websocket sync, operations versus snapshots, conflicts and limits.
- [Native Craft human sessions and edit leases](craft-native.md): separate default-off whole-native profile admission, named holders and requested handoff.

## Pages and project files

- [Craft lease generations](craft-lease-generation.md): session-bound handoff,
  generation fencing, expiry and restart boundaries.
- [Mooring session transport](mooring-session-transport.md): default-off Rust session HTTP/WS contracts and current qualification limits.
- [Mooring pilot JSON profile](mooring-pilot.md): manifest-driven personal documents, typed commands, durable receipts and isolated editors.
- [Pages](pages.md): panel schemas, freshness, permissions, data model and
  API/CLI surface. Code references its section anchors; preserve them.
  Explicit historical design sections are not claims of current implementation.
- [Pages Apps](pages-apps.md): custom applications, browser/isolation boundaries
  and remaining acceptance limits.
- [Project files](project-files.md): immutable, explicitly selected files and
  read-only restricted native mounts.

- [Managed CLI launch](managed-cli-launch.md): explicit static native pilot, executable hashes and lock-bound admission.
- [Codex outer isolation](codex-outer-sandbox.md): default-off crew consent, actual runtime controls, trusted launcher enforcement and qualification limits.

## Storage and lifecycle

- [Backup read budgets](backup-read-budgets.md): metadata-only inspection, bounded restore work and operator settings.

- [Installation paths](installation-paths.md): explicit path precedence, data-preserving startup checks, dev layout and seed target isolation.
- [Offline reset](offline-reset.md): explicit targets, lifetime locks, retained identity and management state, label-scoped Docker cleanup and interrupted-reset recovery.
- [Quota service backup](quota-service-backup.md): offline fixed-ext4 snapshots
  and the explicit restore/recovery release boundary.
- [Container cleanup](container-cleanup.md): installation labels, cleanup after
  crew deletion, retries and durable diagnostics.

## API documentation contracts

- [Response shapes](response-shape-contract.md): how generated OpenAPI responses
  are graded; consumed by `cmd/gen-openapi` and `scripts/api-contract`.

- [Agent human inbox](agent-human-inbox.md) — workspace rollout, source authority and read receipts.
