"use client"

import { writeClipboard } from "@/lib/clipboard"
import * as React from "react"
import Link from "next/link"
import { toast } from "@/lib/toast"
import {
  Archive, Cloud, FlaskConical, History, KeyRound, ListChecks, ListTodo, MapPin, PauseCircle, ShieldCheck, Terminal, TriangleAlert, CircleCheck, Users,
} from "lucide-react"

import { cn } from "@/lib/utils"
import { SettingsCard, SettingsEmpty, SettingsRow, SettingsSegmented, settingsControl } from "@/components/features/settings/shared"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Textarea } from "@/components/ui/textarea"
import { StatusPill } from "@/components/ui/status-pill"
import { Switch } from "@/components/ui/switch"
import { useShowMore } from "@/hooks/use-show-more"
import { ShowMore } from "@/components/ui/show-more"

type StatusTone = NonNullable<React.ComponentProps<typeof StatusPill>["tone"]>
import { ConfirmDialog } from "@/components/ui/confirm-dialog"
import { BackupsTable, Gate, ProofSteps, Unavailable, type TableColumn } from "./backups-kit"
import { ImageAgeCheck } from "./backups-image-age"
import {
  formatSize, formatSourceDate, formatWhen, runPlanLabel, shortDate,
  type BackupRun, type OffsiteCopy, type RestoreChecks, type RestoreRecord, type RestoreTarget,
} from "./backups-model"
import { checksFixture, dryRunFixture, restorePhasesFixture } from "./__fixtures__/backups"
import { useBackupRuns, workspaceFor } from "./use-backup-runs"
import {
  bringBackCrewFiles, fetchAndWait, restore, restoreChecks, resumeHold, useHolds, useOffsiteCopies, useRestores,
  type RestoreOutcome, type WizardTarget,
} from "./use-backup-recovery"
import { saveBackupSettings, useBackupSettings, useDestinations, useVaultKeys } from "./use-backup-settings"
import { perform } from "./use-backups-data"
import type { SectionCtx } from "./backups-scope"

import { BackupsUpload, type UploadReceipt } from "./backups-upload"

type Sub = "new" | "history" | "drills"
/** Steps of an online restore; a "What" step (part of an archive) comes with the server's restore plan. */
const STEPS = ["Backup", "Where", "Keys", "Checks", "Restore"] as const
/** An instance archive restores offline, where the key is: the command after the checks, then what stays held. */
const CLI_STEPS = ["Backup", "Where", "Keys", "Checks", "Command line", "Resume"] as const

/** The file an admin keeps the private backup key in; the server never has it. */
export const KEY_FILE_PLACEHOLDER = "<key-file>"

/** Quote a path for a POSIX shell when it needs it. */
export function shellQuote(s: string): string {
  return /^[A-Za-z0-9_@%+=:,./-]+$/.test(s) ? s : `'${s.replace(/'/g, `'\\''`)}'`
}

/**
 * The offline command for an instance target: `crewship recover` onto an empty
 * server, or `crewship backup drill … --post` for an isolated test restore
 * that records its result on this server.
 */
export function offlineCommand(target: RestoreTarget, bundle: string | null): string {
  const b = bundle ? shellQuote(bundle) : "<bundle>"
  return target === "isolated"
    ? `crewship backup drill --bundle ${b} --identity ${KEY_FILE_PLACEHOLDER} --post`
    : `crewship recover --bundle ${b} --identity ${KEY_FILE_PLACEHOLDER} --data-dir /var/lib/crewship`
}

/**
 * What kind of archive a backup is. It decides where it may go: the server
 * restores an instance archive only offline, refuses --replace from a partial
 * (custom) archive and anything but a workspace archive, and --as-crew on
 * anything but a crew archive (internal/backup/runner_restore.go). "unknown"
 * is a bundle whose kind this page cannot read (a path handed over without its
 * run); it keeps the full workspace choice and the checks decide.
 */
export type ArchiveKind = "instance" | "workspace" | "crew" | "custom" | "unknown"

export function archiveKind(r: Pick<BackupRun, "scope" | "kind" | "legacy" | "workspace_name">): ArchiveKind {
  if (r.scope === "instance") return "instance"
  // The legacy bundle list names a crew bundle "<workspace> · crew" (legacyRun).
  if (r.legacy && /· crew$/.test(r.workspace_name ?? "")) return "crew"
  if (r.kind === "custom") return "custom"
  return "workspace"
}

interface TargetOption { key: WizardTarget; label: string; about: React.ReactNode; named?: "workspace" | "crew" }

const IN_PLACE: TargetOption = { key: "in_place", label: "The workspace it was made of", about: "Adds what is missing there. What changed since the backup stays as it is today." }

const TARGETS: Record<ArchiveKind, TargetOption[]> = {
  instance: [
    { key: "empty_server", label: "Empty server", about: <>The whole instance, from the command line on the new server: <code className="font-mono text-xs">crewship recover --bundle … --identity ops-2026.key</code></> },
    { key: "isolated", label: "Isolated instance", about: "The same restore into a throwaway instance, to prove the backup." },
  ],
  // The server refuses "new_workspace", "crew" and "replace" in this version.
  workspace: [IN_PLACE],
  custom: [IN_PLACE],
  crew: [{ ...IN_PLACE, label: "The crew where it was" }],
  unknown: [IN_PLACE],
}

const RESULT_TONE: Record<string, StatusTone> = { ok: "success", partial: "warn", failed: "danger" }

/**
 * Backups › Recovery: a guided restore — pick a backup, where it goes, the
 * keys; checks and a dry run before anything changes, then the server's own
 * verdict and what is left to finish. Plus every restore so far, and drills.
 * On the nested page the side panel picks the tab.
 */
export function BackupsRecovery({ ctx }: { ctx: SectionCtx }) {
  const [own, setOwn] = React.useState<Sub>("new")
  const sub: Sub = ctx.inDrill ? ctx.recoveryView ?? "new" : own
  return (
    <>
      {!ctx.inDrill && (
        <SettingsSegmented<Sub> label="Restore" value={sub} onChange={setOwn}
          options={[{ value: "new", label: "New restore" }, { value: "history", label: "History" }, { value: "drills", label: "Drills" }]} />
      )}
      {sub === "new" && <RestoreWizard ctx={ctx} />}
      {sub === "history" && <RestoreHistory />}
      {sub === "drills" && <Drills ctx={ctx} />}
    </>
  )
}

interface Source { path: string; kind: ArchiveKind }

/** Step 1's table: the backups of the scope, newest first. */
function pickColumns(now: Date): TableColumn<BackupRun>[] {
  return [
    { key: "started", header: "Started", cell: (r) => formatWhen(r.started_at, now) },
    { key: "scope", header: "Scope", cell: (r) => (r.scope === "instance" ? "Whole instance" : r.workspace_name ?? "—") },
    { key: "plan", header: "Plan", cell: (r) => runPlanLabel(r) },
    { key: "size", header: "Size", cell: (r) => formatSize(r.size_bytes) },
    { key: "proof", header: "Checked to", cell: (r) => <ProofSteps level={r.proof_level} partial={!!r.drill_result && r.drill_result !== "ok"} /> },
  ]
}

export function RestoreWizard({ ctx, now = new Date() }: { ctx: SectionCtx; now?: Date }) {
  const runs = useBackupRuns(ctx.scope, ctx.selected, ctx.workspaces)
  const vault = useVaultKeys()
  const instance = ctx.scope === "instance"
  const pool = (runs.data ?? []).filter((r) => r.bundle_path && (runs.source === "legacy" || (instance ? r.scope === "instance" : r.scope === "workspaces")))
  const pickPage = useShowMore(pool, { step: 25, resetKey: `${ctx.scope}|${[...ctx.selected].length}` })
  const kindOfPath = (p: string): ArchiveKind => {
    const r = pool.find((x) => x.bundle_path === p)
    return r ? archiveKind(r) : instance ? "instance" : "unknown"
  }
  const [step, setStep] = React.useState(ctx.focusPath ? 2 : 1)
  const [source, setSource] = React.useState<Source | null>(ctx.focusPath ? { path: ctx.focusPath, kind: kindOfPath(ctx.focusPath) } : null)
  // A focused path whose run arrives after the first render takes its kind then.
  const kind = source ? (source.kind === "unknown" || (source.kind === "instance" && ctx.focusPath === source.path) ? kindOfPath(source.path) : source.kind) : "unknown"
  const options = TARGETS[kind]
  const [chosen, setChosen] = React.useState<WizardTarget | null>(null)
  const target: WizardTarget = chosen && options.some((o) => o.key === chosen) ? chosen : options[0].key
  const option = options.find((o) => o.key === target)!
  const [asName, setAsName] = React.useState("")
  const [identity, setIdentity] = React.useState("")
  const [passphrase, setPassphrase] = React.useState("")
  const [checks, setChecks] = React.useState<RestoreChecks | "unavailable" | null>(null)
  const [report, setReport] = React.useState<RestoreOutcome | null>(null)
  const [outcome, setOutcome] = React.useState<RestoreOutcome | null>(null)
  const [busy, setBusy] = React.useState(false)
  const [confirm, setConfirm] = React.useState(false)
  const [offsite, setOffsite] = React.useState(false)
  const [uploaded, setUploaded] = React.useState<UploadReceipt | null>(null)
  const [held, setHeld] = React.useState(false)
  // What the server accepts on an online restore beside the target; never
  // sent to the checks, and discarding workbooks only goes with Replace.
  const [recoverServices, setRecoverServices] = React.useState(false)
  const [discardWorkbooks, setDiscardWorkbooks] = React.useState(false)
  const path = source?.path ?? null
  const cliOnly = target === "empty_server" || target === "isolated"
  const key = { identity: identity.trim() || undefined, passphrase: passphrase || undefined }
  const req = {
    path: path ?? "", target, ...key,
    as_workspace: option.named === "workspace" ? asName : undefined,
    as_crew: option.named === "crew" ? asName : undefined,
  }
  const switches = { recover_services: recoverServices || undefined, discard_workbooks: target === "replace" && discardWorkbooks ? true : undefined }
  const picked = pool.find((r) => r.bundle_path === path) ?? null
  // The workspace a workspace/crew restore acts on, named explicitly.
  const restoreWs = workspaceFor(ctx, picked?.workspace_id)
  // What a Replace asks to be typed back: the slug of the workspace it
  // overwrites, or its id when the list does not name it.
  const replaceSlug = ctx.workspaces.find((w) => w.id === restoreWs)?.slug ?? restoreWs ?? "replace"
  const steps = cliOnly ? CLI_STEPS : STEPS
  const current = cliOnly && held ? 6 : step

  const pick = (s: Source) => { setSource(s); setChosen(null); setStep(2) }

  const runChecks = async () => {
    setBusy(true)
    if (ctx.demo) setChecks(checksFixture(ctx.scope))
    else {
      const r = await restoreChecks(req)
      if (!r.ok && !r.unavailable) {
        setBusy(false)
        toast.error(`The checks could not run: ${r.error}`)
        return
      }
      setChecks(r.ok ? r.data : "unavailable")
    }
    setBusy(false)
    // An instance archive has no online dry run (there is no instance restore
    // route): straight on to the offline instructions.
    setStep(cliOnly ? 5 : 4)
  }
  const dryRun = async () => {
    setBusy(true)
    const out = ctx.demo ? dryRunFixture(ctx.scope) : await perform(false, () => restore({ ...req, dry_run: true, ...switches }, restoreWs), "", "The dry run failed")
    setBusy(false)
    if (out) setReport(out)
  }
  const doRestore = async () => {
    const out = ctx.demo ? restorePhasesFixture() : await perform(false, () => restore({ ...req, dry_run: false, ...switches, confirm_people: report?.confirmPeople }, restoreWs), "", "The restore failed")
    if (!out) throw new Error("restore failed")
    setOutcome(out)
    setStep(5)
  }
  const reset = () => { setStep(1); setSource(null); setChecks(null); setReport(null); setOutcome(null); setHeld(false); setChosen(null); setRecoverServices(false); setDiscardWorkbooks(false) }

  return (
    <>
      <ol className="flex flex-wrap gap-1.5" aria-label="Restore steps">
        {steps.map((label, i) => (
          <li key={label} aria-current={i + 1 === current ? "step" : undefined}
            className={cn("rounded-full border px-2.5 py-1 text-xs", i + 1 === current ? "border-primary bg-primary/[0.14] text-foreground" : i + 1 < current ? "border-border text-foreground" : "border-border text-muted-foreground")}>
            {i + 1}. {label}
          </li>
        ))}
      </ol>

      {step === 1 && offsite && (
        <OffsitePicker demo={ctx.demo} onClose={() => setOffsite(false)}
          onPicked={(p, copyScope) => { setOffsite(false); pick({ path: p, kind: copyScope === "instance" ? "instance" : "unknown" }) }} />
      )}

      {step === 1 && !offsite && (
        <SettingsCard icon={Archive} title="Pick a backup" description="Newest first; the kind of archive decides where it can go" actions={<>
          <Button size="sm" variant="outline" className="h-7 text-xs" onClick={() => setOffsite(true)}><Cloud />From off-site storage…</Button>
          <BackupsUpload disabled={ctx.demo} onUploaded={(receipt) => { setUploaded(receipt); runs.reload() }} />
        </>}>
          {uploaded && (
            <SettingsRow label="Archive uploaded" description={<>
              Checksum verified; contents and restore have not been checked.
              {uploaded.conversion_required && " This legacy archive requires conversion before recovery."}
              {(instance ? uploaded.scope !== "instance" : uploaded.scope === "instance") && " Switch to the archive’s scope to restore it."}
            </>}>
              {!uploaded.conversion_required && (instance ? uploaded.scope === "instance" : uploaded.scope !== "instance") &&
                <Button size="sm" variant="outline" className="h-7 text-xs" onClick={() => pick({ path: uploaded.path, kind: uploaded.scope === "crew" ? "crew" : uploaded.scope === "instance" ? "instance" : "workspace" })}>Use uploaded backup</Button>}
            </SettingsRow>
          )}
          <Gate resource={runs} what="Backups">
            {() => pool.length === 0 ? <SettingsEmpty>No backup in this scope yet.</SettingsEmpty> : (
              <>
                <BackupsTable rows={pickPage.shown} rowKey={(r) => r.id} label="Backups" columns={pickColumns(now)}
                  onOpen={(r) => pick({ path: r.bundle_path!, kind: archiveKind(r) })}
                  stack={(r) => ({ title: formatWhen(r.started_at, now), sub: `${r.scope === "instance" ? "Whole instance" : r.workspace_name ?? "—"} · ${formatSize(r.size_bytes)}`, end: <ProofSteps level={r.proof_level} word={false} partial={!!r.drill_result && r.drill_result !== "ok"} /> })} />
                <ShowMore shown={pickPage.shown.length} total={pickPage.total} nextCount={pickPage.nextCount} onMore={pickPage.showMore} noun="backups" paged={pickPage.paged} />
              </>
            )}
          </Gate>
        </SettingsCard>
      )}

      {step >= 2 && picked && <p className="text-xs text-muted-foreground">From {runPlanLabel(picked)} · {formatWhen(picked.started_at, now)} · {formatSize(picked.size_bytes)}</p>}

      {step === 2 && (
        <>
          <SettingsCard icon={MapPin} title="Where to" description={KIND_NOTE[kind]}>
            <div role="radiogroup" aria-label="Restore into">
              {options.map((t) => (
                <button key={t.key} type="button" role="radio" aria-checked={target === t.key} aria-label={t.label} onClick={() => setChosen(t.key)}
                  className="flex w-full items-start gap-3 border-b border-border px-4 py-2.5 text-left last:border-b-0 hover:bg-accent">
                  <span aria-hidden className={cn("mt-0.5 h-3.5 w-3.5 shrink-0 rounded-full border", target === t.key ? "border-[4px] border-primary" : "border-control-border")} />
                  <span className="min-w-0 flex-1">
                    <span className="block text-control text-foreground">{t.label}</span>
                    <span className="mt-0.5 block text-label leading-snug text-muted-foreground">{t.about}</span>
                  </span>
                </button>
              ))}
            </div>
            {option.named && (
              <SettingsRow label={<label htmlFor="restore-as-name">{option.named === "crew" ? "Crew name" : "New workspace name"}</label>}>
                <Input id="restore-as-name" value={asName} onChange={(e) => setAsName(e.target.value)} className={settingsControl} />
              </SettingsRow>
            )}
            {kind !== "instance" && (
              <SettingsRow label="Going back, a deleted workspace or another server" description={<>These need a backup of the whole instance, restored with <code className="font-mono text-xs">crewship recover</code>.</>}>{null}</SettingsRow>
            )}
          </SettingsCard>
          <div><Button size="sm" className="h-7 text-xs" onClick={() => setStep(3)} disabled={!!option.named && !asName.trim()}>Next</Button></div>
        </>
      )}

      {step === 3 && (
        <>
          <SettingsCard icon={KeyRound} title="Keys" description="Used for this restore only, never stored">
            <SettingsRow label="Backup key (AGE)" description="A key file, the key pasted, or the passphrase of an older bundle">
              <span className="flex w-full flex-col gap-1.5 sm:w-64">
                <label className="inline-flex w-fit">
                  <span className="sr-only">Choose identity file</span>
                  <input type="file" className="text-xs file:mr-2 file:h-7 file:rounded-md file:border file:border-control-border file:bg-card file:px-2.5 file:text-xs"
                    onChange={async (e) => { const f = e.target.files?.[0]; if (f) setIdentity(await f.text()) }} />
                </label>
                <Textarea aria-label="AGE identity" rows={2} value={identity} onChange={(e) => setIdentity(e.target.value)} placeholder="AGE-SECRET-KEY-1…" spellCheck={false} className="font-mono" />
                <Input aria-label="Passphrase (older bundles)" type="password" placeholder="or passphrase (older bundles)" value={passphrase} onChange={(e) => setPassphrase(e.target.value)} className={settingsControl} />
              </span>
            </SettingsRow>
            <SettingsRow label="Vault keys" description="Unlock credentials inside the restored data">
              {kind === "instance"
                ? vault.data?.recovery_kit.enabled
                  ? <StatusPill tone="success" label={`${vault.data.versions.map((v) => v.version).join(" and ")} in the recovery kit`} />
                  : <StatusPill tone="warn" label="not in this backup · credentials must be entered again" />
                : <StatusPill tone="success" label="secrets re-wrapped for this backup" />}
            </SettingsRow>
          </SettingsCard>
          <div><Button size="sm" className="h-7 text-xs" onClick={runChecks} disabled={busy || (!ctx.demo && !identity.trim() && !passphrase)}>{busy ? "Checking…" : "Run the checks"}</Button></div>
        </>
      )}

      {step === 4 && !cliOnly && (
        <>
          <ChecksCard checks={checks} workspaceId={ctx.demo ? null : (restoreWs ?? ctx.currentWorkspaceId)} />
          <SettingsCard icon={ListTodo} title="Also" description="Asked of the server with the restore, and with its dry run">
            <SettingsRow label="Retry interrupted quota service maintenance" description="Use only after the previous writer has stopped. Ordinary service volumes need a separate export and restore.">
              <Switch checked={recoverServices} onCheckedChange={setRecoverServices} aria-label="Retry interrupted quota service maintenance" />
            </SettingsRow>
            {target === "replace" && (
              <SettingsRow label="Discard open workbooks" description="Replacing a workspace deletes its workbooks, which no backup holds. Without this the restore is refused when it has some.">
                <Switch checked={discardWorkbooks} onCheckedChange={setDiscardWorkbooks} aria-label="Discard open workbooks" />
              </SettingsRow>
            )}
          </SettingsCard>
          {!report && <div><Button size="sm" className="h-7 text-xs" onClick={dryRun} disabled={busy}>{busy ? "Running…" : "Run the dry run"}</Button></div>}
          {report && (
            <>
              <ReportCard icon={FlaskConical} title="Dry run" report={report} />
              {!!report.peopleToConfirm?.length && (
                <SettingsCard icon={Users} title="Are these the same people?" description="Check each of them outside this backup. Their work is joined to the account here; no role or access from the backup comes with it.">
                  {report.peopleToConfirm.map((p) => (
                    <SettingsRow key={p.bundle_id} label={`${p.bundle_email} (${p.bundle_id}) in the backup`} description={p.roles?.length ? `Not restored: ${p.roles.join(", ")}` : undefined}>
                      <span className="text-xs text-muted-foreground">{p.server_email} ({p.server_id}) here</span>
                    </SettingsRow>
                  ))}
                </SettingsCard>
              )}
              <div><Button size="sm" variant="destructive" className="h-7 text-xs" onClick={() => setConfirm(true)}>Restore…</Button></div>
              <ConfirmDialog open={confirm} onOpenChange={setConfirm} destructive title={target === "replace" ? "Replace the workspace?" : "Restore this backup?"}
                description="The restore runs now and can take minutes; keep this page open until it finishes."
                consequences={[
                  ...(target === "replace" ? [{ tone: "lost" as const, text: "Everything in the workspace now is replaced by the backup." }] : []),
                  ...(report.peopleToConfirm?.length ? [{ tone: "warn" as const, text: `You confirm that the ${report.peopleToConfirm.length} listed people are the same as the accounts here.` }] : []),
                  ...report.warnings.map((w) => ({ tone: "warn" as const, text: w })),
                  ...(target !== "replace" ? [{ tone: "kept" as const, text: "Nothing that exists on this server is overwritten." }] : []),
                ]}
                // The most destructive restore: the workspace's slug typed back (POP-02).
                typeToConfirm={target === "replace" ? replaceSlug : undefined}
                confirmLabel="Restore" onConfirm={doRestore} />
            </>
          )}
        </>
      )}

      {step === 5 && cliOnly && !held && (
        <>
          <ChecksCard checks={checks} workspaceId={ctx.demo ? null : (restoreWs ?? ctx.currentWorkspaceId)} />
          <OfflineCard target={target as RestoreTarget} bundle={path} onNext={() => setHeld(true)} />
        </>
      )}

      {cliOnly && held && <HeldCard ctx={ctx} onReset={reset} />}

      {step === 5 && !cliOnly && outcome && (
        <ResultView outcome={outcome} demo={ctx.demo} req={req} workspaceId={outcome.restoredWorkspaceId ?? restoreWs} onReset={reset} />
      )}
    </>
  )
}

const KIND_NOTE: Record<ArchiveKind, string> = {
  instance: "An instance archive restores offline on an empty server, or opens as an isolated drill",
  workspace: "A workspace archive restores only into the workspace it was made of",
  custom: "A partial archive restores only into the workspace it was made of",
  crew: "A crew archive restores only into the workspace it was made of",
  unknown: "Where this backup can go is confirmed by the checks",
}

/** A report from the server: its verdict, what did not land, and notes. */
function ReportCard({ icon, title, report }: { icon: typeof Archive; title: string; report: RestoreOutcome }) {
  return (
    <SettingsCard icon={icon} title={title} description={report.summary !== title ? report.summary : undefined}
      tint={report.result === "ok" ? "var(--success)" : report.result === "partial" ? "var(--warn)" : "var(--destructive)"}
      actions={<StatusPill tone={RESULT_TONE[report.result] ?? "muted"} label={report.result} />}>
      {report.warnings.length === 0 && report.notes.length === 0 && <SettingsEmpty>Nothing to report.</SettingsEmpty>}
      {report.warnings.map((w) => <SettingsRow key={w} label={w}><StatusPill tone="warn" label="gap" /></SettingsRow>)}
      {report.notes.map((n) => <SettingsRow key={n} label={<span className="text-muted-foreground">{n}</span>}>{null}</SettingsRow>)}
    </SettingsCard>
  )
}

/**
 * After an online restore: the server's verdict as it is, then what is left
 * when the data landed but some crews' files did not: files go into a running
 * container, and a crew the restore brought back has none yet.
 */
function ResultView({ outcome, demo, req, workspaceId, onReset }: {
  outcome: RestoreOutcome
  demo: boolean
  req: { path: string; identity?: string; passphrase?: string }
  workspaceId: string | null
  onReset: () => void
}) {
  const [files, setFiles] = React.useState<"todo" | "busy" | "done">("todo")
  const pending = outcome.crewFilesPending || outcome.environmentsPending
  if ((outcome.phases ?? []).length > 0) {
    return (
      <SettingsCard icon={History} title="Restoring" description="Phases of this restore">
        {(outcome.phases ?? []).map((p, i) => (
          <SettingsRow key={p.name} label={`${i + 1} · ${p.name}`} description={p.detail ?? undefined}>
            <StatusPill tone={p.status === "done" ? "success" : p.status === "failed" ? "danger" : "muted"} label={p.status} />
          </SettingsRow>
        ))}
      </SettingsCard>
    )
  }
  const title = outcome.crewFilesPending ? "Data restored · environments still to finish"
    : outcome.result === "ok" ? "Restore finished" : outcome.result === "partial" ? "Restored with gaps" : "Restore failed"
  const bringBack = async () => {
    if (!workspaceId) { toast.error("The restored workspace is not known; bring the files back from the CLI"); return }
    setFiles("busy")
    const out = await perform(demo, () => bringBackCrewFiles(req, workspaceId), "Crew files are back", "The crew files could not be brought back")
    setFiles(out ? "done" : "todo")
  }
  return (
    <>
      <ReportCard icon={outcome.result === "ok" && !pending ? CircleCheck : TriangleAlert} title={title} report={outcome} />
      {pending && (
        <SettingsCard icon={ListTodo} title="To finish" description="The data is in; these steps bring the crews back to work">
          {outcome.crewFilesPending && (
            <>
              <SettingsRow label="Start each crew once" description="The crews listed above, so their containers exist">
                <StatusPill tone="muted" label="to do" />
              </SettingsRow>
              <SettingsRow label="Bring back crew files" description="Adds the files that are missing; those that are here stay as they are">
                {files === "done"
                  ? <StatusPill tone="success" label="done" />
                  : <Button size="sm" variant="outline" className="h-7 text-xs" disabled={files === "busy"} onClick={() => void bringBack()}>{files === "busy" ? "Copying…" : "Bring back crew files"}</Button>}
              </SettingsRow>
            </>
          )}
          {outcome.environmentsPending && (
            <SettingsRow label="Complete environments" description="Environments rebuilt or skipped are listed above; finish them from each crew">
              <StatusPill tone="warn" label="to check" />
            </SettingsRow>
          )}
        </SettingsCard>
      )}
      <div><Button size="sm" variant="outline" className="h-7 text-xs" onClick={onReset}>Start over</Button></div>
    </>
  )
}

/**
 * Recovery step 1 from an off-site copy: pick a destination, see the bundles
 * it holds, fetch one back (a server job, followed here) or use the copy this
 * server already has, then carry on with that bundle.
 */
function OffsitePicker({ demo, onPicked, onClose }: { demo: boolean; onPicked: (path: string, scope: "instance" | "workspace") => void; onClose: () => void }) {
  const dests = useDestinations()
  const [chosen, setChosen] = React.useState<string | null>(null)
  const destId = chosen ?? dests.data?.[0]?.id ?? null
  const copies = useOffsiteCopies(destId)
  const [fetching, setFetching] = React.useState<string | null>(null)
  const follow = React.useRef<AbortController | null>(null)
  React.useEffect(() => () => follow.current?.abort(), [])

  const fetchOne = async (key: string, scope: "instance" | "workspace") => {
    if (!destId) return
    if (demo) { toast.message("Demo data · nothing was sent"); return }
    setFetching(key)
    follow.current = new AbortController()
    const r = await fetchAndWait(destId, key, { signal: follow.current.signal })
    setFetching(null)
    if (r.ok) {
      toast.success("Fetched · the bundle is on this server now")
      onPicked(r.data, scope)
    } else if (!follow.current.signal.aborted) {
      toast.error(`The copy could not be fetched: ${r.error}`)
    }
  }

  return (
    <SettingsCard icon={Cloud} title="From off-site storage" description="Fetched back to this server, verified, then restored like any other"
      actions={<Button size="sm" variant="outline" className="h-7 text-xs" onClick={onClose}>Back to this server's backups</Button>}>
      <Gate resource={dests} what="Off-site destinations">
        {(list) => list.length === 0 ? (
          <SettingsEmpty>No off-site destination is set up. Add one in Storage.</SettingsEmpty>
        ) : (
          <>
            {list.length > 1 && (
              <div className="border-b border-border px-4 py-2.5">
                <SettingsSegmented<string> label="Destination" value={destId ?? ""} onChange={setChosen}
                  options={list.map((d) => ({ value: d.id, label: d.name }))} />
              </div>
            )}
            <Gate resource={copies} what="Off-site copies">
              {(data) => data.copies.length === 0 ? (
                <SettingsEmpty>No bundle at {data.destination_name}.</SettingsEmpty>
              ) : (
                <CopiesTable copies={data.copies} fetching={fetching}
                  onUse={(c) => onPicked(c.local_path!, c.scope)} onFetch={(c) => void fetchOne(c.key, c.scope)} />
              )}
            </Gate>
          </>
        )}
      </Gate>
    </SettingsCard>
  )
}

/** The bundles a destination holds, a page at a time; a copy already here is Used, else Fetched. */
function CopiesTable({ copies, fetching, onUse, onFetch }: { copies: OffsiteCopy[]; fetching: string | null; onUse: (c: OffsiteCopy) => void; onFetch: (c: OffsiteCopy) => void }) {
  const page = useShowMore(copies, { step: 25 })
  const action = (c: OffsiteCopy) => (c.local && c.local_path
    ? <Button size="sm" variant="outline" className="h-7 text-xs coarse:h-[44px]" onClick={() => onUse(c)} title={`Already on this server: ${c.local_path}`}>Use</Button>
    : <Button size="sm" className="h-7 text-xs coarse:h-[44px]" disabled={fetching !== null} onClick={() => onFetch(c)}>{fetching === c.key ? "Fetching…" : "Fetch"}</Button>)
  return (
    <>
      <BackupsTable rows={page.shown} rowKey={(c) => c.key} label="Off-site bundles"
        columns={[
          { key: "key", header: "Bundle", cell: (c) => <span className="font-mono">{c.key}</span> },
          { key: "scope", header: "Scope", cell: (c) => (c.scope === "instance" ? "Whole instance" : `Workspace ${c.workspace_id ?? ""}`) },
          { key: "size", header: "Size", cell: (c) => formatSize(c.size) },
          { key: "copied", header: "Copied", cell: (c) => shortDate(new Date(c.modified)) },
          { key: "act", header: "", right: true, cell: action },
        ]}
        stack={(c) => ({ title: <span className="font-mono text-label">{c.key}</span>, sub: `${c.scope === "instance" ? "Whole instance" : "Workspace"} · ${formatSize(c.size)} · ${shortDate(new Date(c.modified))}`, end: action(c) })} />
      <ShowMore shown={page.shown.length} total={page.total} nextCount={page.nextCount} onMore={page.showMore} noun="bundles" paged={page.paged} />
    </>
  )
}

function Check({ ok }: { ok: boolean }) {
  return <StatusPill tone={ok ? "success" : "danger"} label={ok ? "ok" : "no"} />
}

function ChecksCard({ checks, workspaceId }: { checks: RestoreChecks | "unavailable" | null; workspaceId?: string | null }) {
  if (checks === "unavailable" || checks === null) return <Unavailable what="checks before a restore" />
  return (
    <SettingsCard icon={ListChecks} title="Before anything changes">
      <SettingsRow label="Space" description={`${formatSize(checks.space.need_bytes)} needed, ${formatSize(checks.space.free_bytes)} free`}><Check ok={checks.space.ok} /></SettingsRow>
      <SettingsRow label="Format" description={`v${checks.format.version}, ${checks.format.converter ? "through a converter; the original stays untouched" : "restorable directly"}`}><Check ok={checks.format.ok} /></SettingsRow>
      <SettingsRow label="Runtime" description={[checks.runtime.detail, ...checks.runtime.warnings].filter(Boolean).join(" · ")}><Check ok={checks.runtime.ok} /></SettingsRow>
      {checks.unsafe.length > 0 && (
        <SettingsRow label="Not carried over for safety" description={checks.unsafe.join(" · ")}><StatusPill tone="warn" label="off" /></SettingsRow>
      )}
      <SettingsRow label="Conflicts" description={checks.conflicts.detail}>{checks.conflicts.ok ? <Check ok /> : <StatusPill tone="warn" label="review" />}</SettingsRow>
      {/* The archive's own images are compared by the server when it pinned
          them; only otherwise the crews on this server stand in. */}
      {(checks.runtime.images_checked ?? 0) > 0 ? (
        <SettingsRow
          label="Crew images"
          description={`${checks.runtime.images_older ?? 0} of ${checks.runtime.images_checked} crews in the archive were built on an older image than this server's`}
        ><StatusPill tone={(checks.runtime.images_older ?? 0) > 0 ? "warn" : "success"} label={(checks.runtime.images_older ?? 0) > 0 ? "older" : "ok"} /></SettingsRow>
      ) : workspaceId && <ImageAgeCheck workspaceId={workspaceId} />}
    </SettingsCard>
  )
}

/**
 * Where an instance restore really happens: on the machine that holds the
 * private key. The exact command for the bundle picked, with the key file as
 * a placeholder, and a Copy button.
 */
function OfflineCard({ target, bundle, onNext }: { target: RestoreTarget; bundle: string | null; onNext: () => void }) {
  const cmd = offlineCommand(target, bundle)
  const copy = async () => {
    try {
      await writeClipboard(cmd)
      toast.success("Command copied")
    } catch {
      toast.error("Could not copy; select the command and copy it by hand")
    }
  }
  return (
    <SettingsCard icon={Terminal} title={target === "isolated" ? "Run the drill from the command line" : "Restore from the command line"}
      description="The server keeps no private key, so this restore runs where the key is"
      actions={<Button size="sm" variant="outline" className="h-7 text-xs" onClick={() => void copy()}>Copy</Button>}>
      <pre className="overflow-x-auto whitespace-pre-wrap break-all px-4 py-3 font-mono text-xs">{cmd}</pre>
      <p className="border-t border-border px-4 py-2.5 text-xs text-muted-foreground">
        Replace <code className="font-mono">{KEY_FILE_PLACEHOLDER}</code> with the file that holds the private backup key (AGE-SECRET-KEY-1…).{" "}
        {target === "isolated"
          ? "The drill restores into a throwaway directory, checks attachments, credentials, memory and the journal, and --post records the result on this server."
          : "Run it on the new server with an empty data directory, then start Crewship there; routines, webhooks and the queue stay held and container files wait in staging until you release them."}
      </p>
      <div className="border-t border-border px-4 py-2.5"><Button size="sm" variant="outline" className="h-7 text-xs" onClick={onNext}>After the restore: what is held</Button></div>
    </SettingsCard>
  )
}

/** After an offline instance restore: what stayed held until an admin resumes it. */
function HeldCard({ ctx, onReset }: { ctx: SectionCtx; onReset: () => void }) {
  const holds = useHolds()
  return (
    <>
      <SettingsCard icon={PauseCircle} title="Held after the restore" description="Nothing runs, and nothing comes in, until you say so">
        <Gate resource={holds} what="Held work">
          {(list) => list.length === 0 ? <SettingsEmpty>Nothing is held.</SettingsEmpty> : <>{list.map((h) => (
            <SettingsRow key={h.key} label={`${h.count} ${h.key === "routines" ? "routines" : h.key === "webhooks" ? "webhook endpoints" : "queued and external operations"}`} description={h.detail}>
              {h.key === "webhooks"
                ? <Button size="sm" variant="outline" className="h-7 text-xs" onClick={async () => { if (await perform(ctx.demo, () => resumeHold(h.key), "Webhooks resumed", "Could not resume")) holds.reload() }}>Resume</Button>
                : <Button size="sm" variant="outline" className="h-7 text-xs" asChild><Link href={h.key === "routines" ? "/routines" : "/inbox"}>Review…</Link></Button>}
            </SettingsRow>
          ))}</>}
        </Gate>
      </SettingsCard>
      <div><Button size="sm" variant="outline" className="h-7 text-xs" onClick={onReset}>Start over</Button></div>
    </>
  )
}

export function RestoreHistory({ now = new Date() }: { now?: Date }) {
  const res = useRestores()
  return (
    <Gate resource={res} what="Restore history">
      {(rows) => <RestoreTable rows={rows} now={now} />}
    </Gate>
  )
}

function RestoreTable({ rows, now }: { rows: RestoreRecord[]; now: Date }) {
  const page = useShowMore(rows, { step: 25 })
  const result = (r: RestoreRecord) => (
    <span className="inline-flex items-center gap-2">
      <StatusPill tone={RESULT_TONE[r.result] ?? "muted"} label={r.result === "ok" ? "done" : r.result} />
      <span className="text-muted-foreground">{r.result === "partial" ? "report kept" : r.warnings ? `${r.warnings} warning${r.warnings === 1 ? "" : "s"}` : ""}</span>
    </span>
  )
  const from = (r: RestoreRecord) => `${r.source_scope === "instance" ? "Whole instance" : r.source_name} · ${formatSourceDate(r.source_date)}`
  const into = (r: RestoreRecord) => `${r.target}${r.kind === "dry_run" ? " · dry run" : ""}`
  const columns: TableColumn<RestoreRecord>[] = [
    { key: "when", header: "When", cell: (r) => formatWhen(r.created_at, now) },
    { key: "who", header: "Who", cell: (r) => r.actor },
    { key: "from", header: "From", cell: from },
    { key: "into", header: "Into", cell: into },
    { key: "result", header: "Result", cell: result },
  ]
  return (
    <SettingsCard icon={History} title="Restore history" description="Every restore and dry run on this server">
      {rows.length === 0 ? <SettingsEmpty>No restore yet.</SettingsEmpty> : (
        <>
          <BackupsTable rows={page.shown} rowKey={(r) => r.id} columns={columns} label="Restore history"
            stack={(r) => ({ title: into(r), sub: `${formatWhen(r.created_at, now)} · ${r.actor}`, end: result(r) })} />
          <ShowMore shown={page.shown.length} total={page.total} nextCount={page.nextCount} onMore={page.showMore} noun="restores" paged={page.paged} />
        </>
      )}
    </SettingsCard>
  )
}

function Drills({ ctx }: { ctx: SectionCtx }) {
  const settings = useBackupSettings()
  const [remind, setRemind] = React.useState<"weekly" | "monthly" | "off" | null>(null)
  const value = remind ?? settings.data?.drill_reminder ?? "monthly"
  return (
    <SettingsCard icon={ShieldCheck} title="Drills" description="A test restore, by hand, into an isolated instance">
      <SettingsRow label="Remind me">
        <SettingsSegmented<"weekly" | "monthly" | "off"> label="Remind me" value={value}
          disabled={settings.status !== "ready"}
          onChange={async (v) => { setRemind(v); await perform(ctx.demo, () => saveBackupSettings({ drill_reminder: v }), "Reminder saved", "The reminder could not be saved") }}
          options={[{ value: "weekly", label: "Weekly" }, { value: "monthly", label: "Monthly" }, { value: "off", label: "Off" }]} />
      </SettingsRow>
      <SettingsRow label="How" description="Automatic drills come later, in a separate recovery environment with its own key">
        <code className="font-mono text-xs">crewship backup drill --bundle … --identity …</code>
      </SettingsRow>
      <SettingsRow label="During a drill" description="no message is sent, no webhook called, no model run paid for; restored credentials are unusable inside the drill">{null}</SettingsRow>
      <SettingsRow label="Passes when" description="attachments open · memory loads · credentials unlock · the journal verifies · routines resume only by hand">{null}</SettingsRow>
    </SettingsCard>
  )
}
