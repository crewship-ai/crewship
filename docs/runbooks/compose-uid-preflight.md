# Inspect an existing Compose installation before separating server ownership

The production image runs the server as 1001:1001. Agents also use 1001.
The [managed overlay](../guides/install.mdx#managed-launch-in-docker) runs the
server as 1003:1003 and replaces the volume list. Applying it to an existing
project can present an empty installation. Keep the original Compose project
and its stopped container intact.

**This procedure ends at inspection.** No migration command or automatic
first enrollment exists. A successful check alone cannot authorize cutover.

## 1. Inventory the source and budget downtime

Record the current image digest, Compose project, overrides, effective data
root, database URL, networks, port bindings, volume IDs, mount sources and
destinations, and each crew's container, image revision and volume bindings.
Include anonymous volumes and external storage. Record the installation ID
from an independently verified `crewship.instance-id` label and, when already
enrolled, the managed sidecar health `ipc_fingerprint`. Resolve disagreements
before proceeding. Keep credentials and full inspection output out of logs.

Read the effective settings before stopping. The default Compose file sets
neither `CREWSHIP_HOME` nor `CREWSHIP_DATA_DIR`. With no override the bootstrap
root is `$HOME/.crewship`, typically in the container's writable layer. The
working directory `/data` alone does not move it. Removing or recreating the
container can lose the only copy of installation records and key material.

Measure the cold copy, restore, verification and fallback times on a rehearsal
copy. Reserve their sum plus drain and restart time. Budget space for the
untouched source, encrypted backup, validation copy and independent target,
including inodes and temporary database files. Do not start a maintenance
window without a verified rollback point and an operator responsible for it.

## 2. Make and rehearse a consistent backup

Block ingress, scheduled work, webhooks and new runs. Drain running jobs,
open terminals and detached work. Stop all writers including crews and the
server. Prevent automatic restarts. Confirm there are no other volume users.
Keep this fence until the original service resumes or a separately approved
cutover completes. Never run two writers or give a rehearsal copy access to
the original Docker daemon, credentials for external effects or live traffic.

Preserve a consistent encrypted snapshot of the stopped container layer,
all volumes, files, owners, modes, ACLs, extended attributes and binding map.
Keep SQLite and any WAL, SHM or journal together, bbolt, output, memory, audit
keyring and pending rotations, installation records, TLS roots, crew data and
logs. Escrow exact versions of `ENCRYPTION_KEY`, `NEXTAUTH_SECRET`,
`secrets.env`, any external key sources and configuration separately. Rotation
during the move can make existing data unreadable. Verify backup digests and
restore to isolated storage. An archive inventory cannot prove decryptability.

Prepare a **second** offline inspection copy from the restored snapshot.
Use a consistent SQLite backup of the recovered database if a checkpoint
is needed. Never delete sidecars to satisfy this check. Preserve numeric
owners. Use a single private, immutable, read-only Linux mount with no
nested mounts, alternate writers or untrusted ancestors. Supply only these
directories at its root.

| Directory | Source |
|---|---|
| `data` | `crewship-db` mounted at `/data`, with `crewship.db` and `state.db` |
| `storage` | `crewship-data` mounted at `/var/lib/crewship` |
| `logs` | `crewship-logs` mounted at `/var/log/crewship` |
| `bootstrap` | Entire separate bootstrap root. Omit only if the source already used `/data` for bootstrap. |

## 3. Check the inspection copy

Build the helper from the reviewed checkout away from the copy. Run it on
Linux with read access to the copy and no Docker socket. The two expected
values are identifiers from trusted source records, never keys.

```sh
go build -o compose-uid-preflight ./scripts/compose-uid-preflight
./compose-uid-preflight -snapshot "$SNAPSHOT" \
  -instance-id "$INSTALLATION_ID" -ipc-fingerprint "$IPC_FINGERPRINT"
```

Exit zero means the limited checks below passed. Any other outcome stops
the procedure. Preserve the originals and investigate the cause.

- The mount must be read-only and support mount IDs. The walk rejects links,
  special files, privileged mode bits and nested mounts. Server roots and
  data outside the storage payload must belong to 1001:1001 without group
  or world write access. Storage descendants require a separate ownership
  map because numeric UID alone cannot distinguish agent and server files.
- SQLite opens read-only and immutable after sidecar checks. The helper
  rejects orphan sidecars in either root, runs a quick check and requires one
  row with ID 1 in the ordinary installation table. Its nonce must match the private
  `installations/<nonce>` ID and its `.db` location record for
  `file:/data/crewship.db`. A changed canonical location can re-key the
  installation. An existing nonce lock must be a regular 0600 file. The
  helper also checks bbolt can open read-only, the presence and
  permissions of local secret and audit files, and recovery/reset markers.
- The existing `managed-ipc/identity.pem` must be a private, matching key
  and valid installation CA with the expected fingerprint. A legacy server
  that never used managed IPC will stop here. Distinguish that case from lost
  trust using independent enrollment records. Restore lost trust from the
  matching backup. A first enrollment needs a separate reviewed offline
  procedure. Never start against an empty database to manufacture a root.

## 4. Conditions for a future cutover and rollback

The helper does not validate the contents of secrets, external stores, crew
bindings, host policy or the availability of the destination. Require a
separate verified restore and approval before any conversion.

1. Reconcile all source paths and identities against the backup. Stop on
   duplicate or conflicting records, unknown ownership, missing mounts,
   unresolved ACLs, secrets, audit rotations, or an incomplete restore.
   Verify database integrity, decrypt an existing protected record without
   logging it, and verify an existing audit chain. Compare user, workspace,
   crew and revision IDs, bbolt state and volume contents with the source.
2. Require exclusive 1003:1003 on a dedicated rootful Linux host without
   user namespace remapping. Check trusted ancestors, the proxy allowlist,
   AppArmor, and the exclusive `crewship-agents` network with the server at
   `172.30.245.2:9443`. Refuse conflicting routes or an occupied target.
3. Stage only into new private roots under `/srv/crewship-managed` with
   mode 0700 and owner 1003:1003. Map verified server records from bootstrap
   and data to the target `/data` without collisions. Preserve the database
   location, identity pair and keys. Bind storage at its identical canonical
   host and server path. Re-stage trusted launch artifacts from the verified
   release. Preserve agent 1001 and sidecar 1002 ownership and each crew's
   original volume associations. Never recursively change ownership.
4. Keep startup checks enabled. Before admitting work verify readiness,
   login, decryption, audit continuity, the original installation label,
   managed TLS fingerprint, launcher hashes and crew mounts in isolation.
   Confirm no changes were made to source volumes.
5. On failure before accepting writes, stop and isolate the target. Restore
   the original network and bindings, original image and stopped container,
   source volumes, bootstrap layer, configuration and exact secret versions.
   Verify health, identity, decryption and bindings before releasing the
   fence. Once the target accepts writes, freeze both sides and reconcile
   those writes before recovery. Reverting to a stale snapshot loses data.

## Proposed first enrollment gate

The current preflight still refuses missing managed IPC trust. There is no
apply command or permission to start a server to see what it creates.
An independent reviewer must establish the following facts before any
future migration can consider a separate first issuance.

| Evidence | Decision |
| --- | --- |
| Missing original home, installation pair, secrets, audit keyring or historical decryption key | Stop and recover the consistent source set from custody. A database alone cannot establish identity. |
| Previously pinned CA and matching valid certificate and private key | Preserve the pair byte for byte and verify the external pin on the restored copy. |
| Prior pin, issued credential, client trust record or pending issuance with absent or unusable keys | Stop and recover that exact identity. Loss requires a separate incident and trust recovery decision. |
| Conflicting records, partial TLS directory, missing periods of history or unverified provenance | Stop. File absence, an old image tag or a current disabled setting proves nothing about prior use. |
| Complete independent evidence that no enrollment ever occurred, intact bootstrap and no contrary evidence | Eligible only for explicit first issuance review. |

Require an independently retained deployment ledger from provisioning through
the write fence, including every image digest, effective configuration,
home location, clone, restore and rollback. Verify that every release and
startup path used was incapable of issuing managed trust or demonstrably
never invoked it. Reconcile all issuance records, client pins and protected
backup inventories against the same installation ID, database nonce and
database location. If the records cannot establish continuous coverage,
the installation remains blocked.

1. Rehearse a full original-layout restore and rollback on isolated copies
   first. Record archive digest, identity, key versions, successful decryption
   counts, binding checks and elapsed times without plaintext. Budget downtime
   from the write fence through cold backup, restore, verification, staging
   and acceptance, reserving the measured rollback time before the deadline.
2. Require independent review of the exact implementation and operator
   approval bound to the reviewed image, source identity, archive digest
   and empty target. Record approval consumption durably outside both trees
   before issuance. Concurrent attempts must fail. A crash at this point
   requires investigation even if no key can be found.
3. Issue once in separate protected custody. Back up the pair encrypted,
   independently restore it and verify its external fingerprint and key
   match before staging. Keep incomplete targets fenced. After interruption
   quarantine the partial copy and restart only from verified backups with
   the same issued pair. Never regenerate on retry.
4. Apply the migration gates above to the staged layout. On rollback retain
   the issuance record and escrow even if the original layout had no TLS.
   Reverting files cannot revoke issued trust or authorize another issuance.

### Synthetic rehearsal

Run from the repository root on Linux or macOS with no installation mounted.

```sh
go test ./scripts/compose-uid-preflight -count=1 -v -run '^TestCompose(EnrollmentEvidence|FirstEnrollmentRehearsal|RestoreAndRollback|RestoreRefusals|RestoreExtraID|StartupTriggers)$'
```

The tests use temporary directories, an age-encrypted fixture archive and
separate in-memory credential keys. They verify two encrypted values through
the product reader, a synthetic bbolt binding and payload, installation
records, trust continuity and byte equality of the restored source files.
They inject interruptions after database and TLS copies and before release.
Only an empty test directory can receive a new test identity.

History and authorization are simulated. The fixture does not exercise a
product backup bundle, real secret loading, durable escrow, filesystem crash
durability, UID translation, live mounts or server startup. A passing test
cannot authorize a real migration.

SQLite EXPLAIN only compiles the installation insert. On a disposable
synthetic database the rehearsal runs the actual statement in a transaction
and rejects an aborting trigger or unexpected row changes before discarding
the copy. This narrow probe cannot establish that arbitrary triggers are safe.
Keep untrusted databases out of the rehearsal.

### Linux CLI fixture

```sh
go test ./scripts/compose-uid-preflight -count=1 -v -run '^TestComposeCLI1001$'
```

The test builds the CLI from this checkout. It requires a Linux runner with
unprivileged user and mount namespaces, a nested user namespace, private
bind mounts with read-only remounts, statx mount IDs and executable temporary
storage. The helper maps only the test user. Inside the CLI namespace the
process and synthetic server files have UID and GID 1001. The test also
requires rejection of a writable source, ownership mapped to 1001:1003,
1003:1001 or 1003:1003, a wrong installation ID, a wrong trust pin and a
nested read-only storage mount. Only the initial namespace probe can skip
on EPERM or ENOSPC. After that, mapping, mount and launch errors fail.
TestComposeCLIDecisions checks the mappings and error handling without
creating namespaces.
A skip gives no execution evidence. Require explicit RUN and PASS for this
test independently of the helper-level TestComposeReadOnlyBind result.
