"use client"

import { apiFetch } from "@/lib/api-fetch"
import { holdsFixture, restoresFixture } from "./__fixtures__/backups"
import type { EnvironmentOutcome, InstanceHold, OffsiteCopyList, OffsiteFetch, RestoreChecks, RestoreRecord, RestoreReport, RestoreTarget } from "./backups-model"
import { INSTANCE_BACKUPS, isUnavailableStatus, listOf, readError, send, useResource, type SendResult } from "./use-backups-data"

/** GET /admin/instance/backups/restores — every restore, dry run and drill. */
export function useRestores() {
  return useResource<RestoreRecord[]>(`${INSTANCE_BACKUPS}/restores?limit=500`, () => restoresFixture(new Date()), listOf)
}

/** GET /admin/instance/backups/drills */
export function useDrills() {
  return useResource<RestoreRecord[]>(`${INSTANCE_BACKUPS}/drills`, () => restoresFixture(new Date()).filter((r) => r.kind === "drill"), listOf)
}

/** GET /admin/instance/holds — what an instance restore left held. */
export function useHolds() {
  return useResource<InstanceHold[]>("/api/v1/admin/instance/holds", () => holdsFixture(new Date()), listOf)
}

export function resumeHold(key: string): Promise<SendResult<unknown>> {
  return send("/api/v1/admin/instance/holds/resume", "POST", { key })
}

/** GET /admin/instance/backups/copies?destination= — the bundles a destination holds. */
export function useOffsiteCopies(destinationId: string | null) {
  return useResource<OffsiteCopyList>(destinationId ? `${INSTANCE_BACKUPS}/copies?destination=${encodeURIComponent(destinationId)}` : null, () => ({
    destination_id: destinationId ?? "", destination_name: "r2",
    copies: [{ key: "instance/crewship-instance-20260929T010000Z.tar.zst", size: 538_181_632, modified: "2026-09-29T01:04:10Z", scope: "instance", workspace_id: null, local: false, local_path: null }],
  }))
}

/** POST /admin/instance/backups/copies/fetch — starts the download as a server job (202). */
export function fetchOffsiteCopy(destinationId: string, key: string): Promise<SendResult<OffsiteFetch>> {
  return send(`${INSTANCE_BACKUPS}/copies/fetch`, "POST", { destination_id: destinationId, key })
}

/** GET /admin/instance/backups/copies/fetch/{id} — follow a fetch. */
export function offsiteFetchStatus(id: string): Promise<SendResult<OffsiteFetch>> {
  return send(`${INSTANCE_BACKUPS}/copies/fetch/${encodeURIComponent(id)}`, "GET")
}

/**
 * Start a fetch and follow it until it ends. Resolves with the local bundle
 * path, or an error saying why. `signal` stops following (the server job
 * carries on and is still reachable by id).
 */
export async function fetchAndWait(destinationId: string, key: string, opts: { intervalMs?: number; signal?: AbortSignal } = {}): Promise<SendResult<string>> {
  const started = await fetchOffsiteCopy(destinationId, key)
  if (!started.ok) return started
  let job = started.data
  while (job.status === "running") {
    await new Promise((r) => setTimeout(r, opts.intervalMs ?? 1500))
    if (opts.signal?.aborted) return { ok: false, unavailable: false, error: "stopped following the fetch; it carries on on the server" }
    const next = await offsiteFetchStatus(job.id)
    if (!next.ok) return next
    job = next.data
  }
  if (job.status === "failed" || !job.path) return { ok: false, unavailable: false, error: job.error ?? "the fetch failed" }
  return { ok: true, data: job.path }
}

/**
 * Where the wizard restores to. "in_place" is the workspace the archive was made
 * of, under its own names; the only place this version restores one to.
 */
export type WizardTarget = RestoreTarget | "in_place"

export interface RestoreRequest {
  path: string
  target: WizardTarget
  identity?: string
  passphrase?: string
  as_workspace?: string
  as_crew?: string
  dry_run: boolean
  /** Also bring back the data of crew services (databases, caches). */
  recover_services?: boolean
  /** Replace only: acknowledge that the target's open workbooks are discarded. */
  discard_workbooks?: boolean
  /** The code of the dry run whose list of people was confirmed. */
  confirm_people?: string
}

/** Someone in the archive whom the restore takes for an account here. */
export interface PersonMatch {
  bundle_id: string
  bundle_email: string
  server_id: string
  server_email: string
  roles: string[] | null
}

/** POST …/restore/checks — space, format, runtime, unsafe settings, conflicts. */
export function restoreChecks(req: Omit<RestoreRequest, "dry_run">): Promise<SendResult<RestoreChecks>> {
  return send(`${INSTANCE_BACKUPS}/restore/checks`, "POST", { ...req, as_crew: req.target === "crew" ? req.as_crew : undefined })
}

/** One line of backup.RestoreChange (internal/backup/restore_consents.go). */
interface RestoreChange { what: string; state: "not_restored" | "off" | "restricted"; count: number; names?: string[] | null; next: string }

const changeLine = ({ what, state, count, names, next }: RestoreChange) =>
  `${what}: ${count} ${state.replace("_", " ")}${names?.length ? ` (${names.join(", ")}${count > names.length ? ", …" : ""})` : ""}. ${next}`

interface RowCountMismatch { table: string; recorded: number; actual: number }

/**
 * What POST /admin/backups/restore answers (backupRestoreResponse in
 * internal/api/backup.go). `result` is the server's own verdict
 * (backup.ClassifyRestore); the rest names what did not land. A failed restore
 * answers with an error status instead, handled by the caller.
 */
interface LegacyRestoreReport {
  dry_run?: boolean
  result?: "ok" | "partial" | "failed"
  attachments_missing?: number
  attachments_conflicts?: number
  dropped_crew_filesystems?: string[] | null
  rows_inserted_shortfalls?: RowCountMismatch[] | null
  payload_row_count_mismatches?: RowCountMismatch[] | null
  incomplete?: { kind: string; detail: string; count: number; workspace?: string }[] | null
  security_level_clamps?: { credential_id: string; name?: string; from: string; to: number }[] | null
  dropped_columns?: { table: string; column: string; rows: number }[] | null
  /** The crews' files were not copied into containers (a restore under a new name). */
  docker_phase_skipped?: boolean
  /** Per crew: files that were missing, and files that are here and stay. */
  crew_files?: { crew: string; added: number; kept: number; memory_added: number; memory_files: string[] }[] | null
  /** Rows, per table, that are here and stay. */
  rows_here?: Record<string, number> | null
  /** People of the archive with no account here: added suspended, without a password. */
  users_created?: number
  /** Per table, rows that were revoked here after the backup and stay so. */
  revoked_rows_kept?: Record<string, number> | null
  /** Per table, memberships and grants of the archive that were left out. */
  rights_not_restored?: Record<string, number> | null
  /** Of those members, how many wait for an instance administrator. */
  invitations_waiting?: number
  /** Schedules, webhooks and automations that came back switched off. */
  switched_off?: number
  /** Runs, missions and queued tasks that were under way and are not continued. */
  work_ended?: number
  /** Artifacts that are here and stay whole, and those that got a new name. */
  artifacts_kept?: number
  artifacts_renamed?: string[] | null
  /** What of the archive does not come back as it was, and where to turn it on. */
  changes?: RestoreChange[] | null
  warnings?: string[]
  /** Short addresses of artifacts that stayed with their own workspace. */
  addresses_kept_out?: string[] | null
  /** Complete container environments: restored, rebuilt or skipped. */
  environments?: EnvironmentOutcome[] | null
  [k: string]: unknown
}

export function legacyReport(r: LegacyRestoreReport): RestoreReport {
  const envs = r.environments ?? []
  const notRestored = envs.filter((e) => e.result !== "restored")
  const crews = r.dropped_crew_filesystems ?? []
  const warnings = [
    ...(r.warnings ?? []),
    ...(r.attachments_missing ? [`${r.attachments_missing} attachment file${r.attachments_missing === 1 ? "" : "s"} missing`] : []),
    ...(r.attachments_conflicts ? [`${r.attachments_conflicts} attachment file${r.attachments_conflicts === 1 ? "" : "s"} conflict with existing ones`] : []),
    ...(crews.length ? [`crew files not added yet, start the crew first: ${crews.join(", ")}`] : []),
    ...(r.rows_inserted_shortfalls ?? []).map((m) => `${m.table}: ${m.actual} of ${m.recorded} rows landed`),
    ...(r.payload_row_count_mismatches ?? []).map((m) => `${m.table}: archive holds ${m.actual} rows, its manifest says ${m.recorded}`),
    ...(r.incomplete ?? []).map((i) => i.detail || `${i.count} × ${i.kind}`),
    ...(r.security_level_clamps ?? []).map((c) => `credential ${c.name || c.credential_id} clamped to security level ${c.to}`),
    ...notRestored.map((e) => `environment ${e.crew} ${e.result === "rebuilt" ? "rebuilt instead of restored" : "skipped"}${e.reason ? `: ${e.reason}` : ""}`),
  ]
  const unsafe = [...new Set(envs.flatMap((e) => e.unsafe ?? []))]
  const addresses = r.addresses_kept_out ?? []
  const rowsHere = Object.values(r.rows_here ?? {}).reduce((sum, n) => sum + n, 0)
  const members = r.rights_not_restored?.workspace_members ?? 0
  const waiting = r.invitations_waiting ?? 0
  const membership = r.dry_run
    ? `The archive lists ${members} members. The number of invitations awaiting approval is determined during restore`
    : `${waiting} of the archive's ${members} members wait for an instance administrator to approve them`
  const revoked = Object.values(r.revoked_rows_kept ?? {}).reduce((sum, n) => sum + n, 0)
  const notes = [
    ...(r.crew_files ?? []).map((f) => `Crew ${f.crew}: ${f.added} missing files ${r.dry_run ? "would be added" : "added"}, also those deleted since the backup; ${f.kept} that are here stay as they are`),
    ...(r.crew_files ?? []).filter((f) => f.memory_added > 0).map((f) => `Agent memory of crew ${f.crew} that ${r.dry_run ? "would come" : "came"} back (${f.memory_added}): ${f.memory_files.join(", ")}${f.memory_added > f.memory_files.length ? ", …" : ""}`),
    ...(rowsHere ? [`${rowsHere} rows are here already and stay as they are today`] : []),
    ...(r.artifacts_kept ? [`${r.artifacts_kept} artifact${r.artifacts_kept === 1 ? " is here already and stays as it is" : "s are here already and stay as they are"}; nothing from the backup ${r.dry_run ? "would be" : "was"} added to ${r.artifacts_kept === 1 ? "it" : "them"}`] : []),
    ...(r.artifacts_renamed?.length ? [`Another artifact has the name now, so these ${r.dry_run ? "would come" : "came"} back under a new name: ${r.artifacts_renamed.join(", ")}`] : []),
    ...(r.users_created ? [`People with no account here: ${r.users_created}. They ${r.dry_run ? "would be" : "were"} added suspended and without a password, so that their work keeps its author; an instance administrator checks each of them before letting them in`] : []),
    ...(revoked ? [`Revoked here after the backup, so not restored: ${revoked} row${revoked === 1 ? "" : "s"}`] : []),
    ...(members || waiting ? [`Memberships, roles and grants are not taken from a backup: who is a member here keeps today's role. ${membership}`] : []),
    ...(r.switched_off ? [`Schedules, webhooks and automations that ${r.dry_run ? "would come" : "came"} back switched off: ${r.switched_off}.${r.dry_run ? "" : " Turn on those that should run"}`] : []),
    ...(r.work_ended ? [`Runs, missions and queued tasks that were under way when the backup was made: ${r.work_ended}. They ${r.dry_run ? "would not be continued" : "were not continued; start again those that are still needed"}`] : []),
    ...(r.changes ?? []).map((change) => changeLine(r.dry_run && change.next ? { ...change, next: `After restore: ${change.next}` } : change)),
    ...(addresses.length ? [`Short addresses not restored: ${addresses.join(", ")}`] : []),
    ...(r.dropped_columns ?? []).map((c) => `column dropped: ${c.table}.${c.column} (${c.rows} row${c.rows === 1 ? "" : "s"})`),
    ...(r.docker_phase_skipped ? ["Crew files are not in the containers yet: start each crew, then bring back its files"] : []),
    ...(envs.length ? ["Processes start fresh; what was only in memory is not restored"] : []),
    ...(r.dry_run ? ["A dry run records an audit event without restoring workspace data. The restore checks once more that nothing here is lost, and stops if something would be"] : []),
    ...(unsafe.length ? [`Not carried over for safety: ${unsafe.join(" · ")}`] : []),
  ]
  // The server's verdict wins; a reason found here can only make it worse.
  const result = r.result === "failed" ? "failed" : r.result === "partial" || warnings.length ? "partial" : "ok"
  return { result, summary: r.dry_run ? "Dry run finished" : "Restore finished", warnings, notes }
}

/**
 * A workspace or crew restore (and its dry run), through the per-workspace
 * POST /admin/backups/restore, which restores, forks and dry-runs. The
 * workspace is always named: an instance admin may restore one they are not a
 * member of. A whole-instance target is never sent — the server has no
 * instance restore route; that restore runs offline with `crewship recover`.
 */
/** A restore's report plus what the wizard still has to offer after it. */
export interface RestoreOutcome extends RestoreReport {
  /** The workspace the data landed in (a new one under a new name). */
  restoredWorkspaceId?: string | null
  /** Files of some crews are not in their containers yet: add them (files_only). */
  crewFilesPending?: boolean
  /** A complete environment was rebuilt or skipped instead of restored. */
  environmentsPending?: boolean
  /** A dry run's list of people, and the code that confirms exactly these. */
  peopleToConfirm?: PersonMatch[]
  confirmPeople?: string
}

export async function restore(req: RestoreRequest, workspaceId: string | null): Promise<SendResult<RestoreOutcome>> {
  if (req.target === "empty_server" || req.target === "isolated") {
    return { ok: false, unavailable: false, error: "A whole-instance restore runs from the command line (crewship recover)" }
  }
  if (!workspaceId) return { ok: false, unavailable: false, error: "Choose the workspace to restore in the bar above" }
  try {
    const res = await apiFetch(`/api/v1/admin/backups/restore?workspace_id=${encodeURIComponent(workspaceId)}`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        path: req.path, passphrase: req.passphrase, identity: req.identity, dry_run: req.dry_run,
        as_workspace: req.target === "new_workspace" ? req.as_workspace : undefined,
        as_crew: req.target === "crew" ? req.as_crew : undefined,
        replace: req.target === "replace" ? true : undefined,
        recover_services: req.recover_services ? true : undefined,
        discard_workbooks: req.target === "replace" && req.discard_workbooks ? true : undefined,
        confirm_people: req.confirm_people || undefined,
      }),
    })
    if (!res.ok) return { ok: false, unavailable: isUnavailableStatus(res.status), error: await readError(res, `HTTP ${res.status}`) }
    const body = (await res.json().catch(() => ({}))) as LegacyRestoreReport & { restored_workspace_id?: string; people_to_confirm?: PersonMatch[] | null; confirm_people?: string }
    return {
      ok: true,
      data: {
        ...legacyReport({ dry_run: req.dry_run, ...body }),
        restoredWorkspaceId: body.restored_workspace_id || null,
        crewFilesPending: !req.dry_run && (body.docker_phase_skipped === true || !!body.dropped_crew_filesystems?.length),
        peopleToConfirm: body.people_to_confirm ?? [],
        confirmPeople: body.confirm_people || undefined,
        environmentsPending: (body.environments ?? []).some((e) => e.result !== "restored"),
      },
    }
  } catch (e) {
    return { ok: false, unavailable: false, error: e instanceof Error ? e.message : "Network error" }
  }
}

/**
 * The last step of a restore that brought back a crew: add its missing files
 * once its container runs (POST /admin/backups/restore with files_only).
 */
export async function bringBackCrewFiles(req: Pick<RestoreRequest, "path" | "identity" | "passphrase">, workspaceId: string): Promise<SendResult<RestoreReport>> {
  try {
    const res = await apiFetch(`/api/v1/admin/backups/restore?workspace_id=${encodeURIComponent(workspaceId)}`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ path: req.path, identity: req.identity, passphrase: req.passphrase, files_only: true }),
    })
    if (!res.ok) return { ok: false, unavailable: isUnavailableStatus(res.status), error: await readError(res, `HTTP ${res.status}`) }
    return { ok: true, data: legacyReport((await res.json().catch(() => ({}))) as LegacyRestoreReport) }
  } catch (e) {
    return { ok: false, unavailable: false, error: e instanceof Error ? e.message : "Network error" }
  }
}
