"use client"

import { useEffect, useId, useState, useSyncExternalStore } from "react"
import Link from "next/link"
import { usePathname } from "next/navigation"
import { Loader2, ShieldAlert } from "lucide-react"

import { apiFetch } from "@/lib/api-fetch"
import { useWorkspace } from "@/hooks/use-workspace"
import { isAdminTier } from "@/lib/permissions/tiers"
import { Button } from "@/components/ui/button"
import { Checkbox } from "@/components/ui/checkbox"
import { Textarea } from "@/components/ui/textarea"
import { AppBanner } from "@/components/layout/app-banner"
import { useAppBannerSlot } from "@/components/layout/app-banners"
import { useFirstAnswer } from "@/components/layout/short-room-notices"
import { CreateSurface, CreateSurfaceBody, CreateSurfaceField, CreateSurfaceFooter, CreateSurfaceHeader, CreateSurfaceNotice } from "@/components/layout/create-surface"
import { SettingsCard } from "../shared"

/**
 * An audit chain that needs a new segment (#5985).
 *
 * After an upgrade a workspace's audit chain can end in an entry the server
 * can no longer verify: signed with a key it no longer has, or failing its
 * own check. Until a workspace OWNER attests to the tail and starts a new
 * segment, agent runs and audited changes in the workspace are refused. This
 * was `crewship audit head` + `crewship audit reseal` on the command line;
 * here it is one deliberate action.
 *
 * GET /api/v1/audit/reseal-status (any member) says whether either chain
 * needs it and whether the caller may attest. The dialog reads the tail from
 * GET /api/v1/admin/audit/head at open and POSTs exactly that tail to
 * /api/v1/admin/audit/reseal, so a tail that moved in between is refused
 * (409) rather than sealed blind. The instance chain goes first when both
 * need it.
 */

export type ResealReason = "signing_key_unavailable" | "chain_integrity"

export interface ChainResealStatus {
  needs_reseal: boolean
  reason?: ResealReason | string
  tail_seq?: number
  tail_at?: string
  can_reseal?: boolean
}

export interface ResealStatus {
  workspace_id: string
  workspace_name?: string
  workspace: ChainResealStatus
  /** Present only for the instance authority. */
  instance?: ChainResealStatus
}

export type ResealScope = "instance" | "workspace"

/** The audit settings page; the banner links here. */
export const AUDIT_SETTINGS_PATH = "/settings/audit"

// ── Status: one fetch per workspace, shared by the banner and the page ──

type Entry = { status: ResealStatus | null; inflight: Promise<void> | null }
const cache = new Map<string, Entry>()
const listeners = new Set<() => void>()
const emit = () => { for (const l of listeners) l() }

/** Tests only: forget every workspace's status. */
export function resetAuditResealStatusCache() {
  cache.clear()
  emit()
}

async function load(workspaceId: string, force = false): Promise<void> {
  const held = cache.get(workspaceId)
  if (held?.inflight) return held.inflight
  if (held && !force) return
  const inflight = (async () => {
    let status: ResealStatus | null = null
    try {
      const res = await apiFetch(`/api/v1/audit/reseal-status?workspace_id=${encodeURIComponent(workspaceId)}`)
      if (res.ok) status = (await res.json().catch(() => null)) as ResealStatus | null
    } catch {
      // An older server, a network blip: no notice is the quiet answer.
    }
    cache.set(workspaceId, { status, inflight: null })
    emit()
  })()
  cache.set(workspaceId, { status: held?.status ?? null, inflight })
  return inflight
}

const subscribe = (l: () => void) => { listeners.add(l); return () => { listeners.delete(l) } }

/** The workspace's reseal status, fetched once on mount; `refresh` after a reseal. */
export function useAuditResealStatus(workspaceId: string | null | undefined) {
  const status = useSyncExternalStore(
    subscribe,
    () => (workspaceId ? cache.get(workspaceId)?.status ?? null : null),
    () => null,
  )
  useEffect(() => {
    if (workspaceId) void load(workspaceId)
  }, [workspaceId])
  return { status, refresh: () => (workspaceId ? load(workspaceId, true) : Promise.resolve()) }
}

// ── Words ──

const REASON_WORDS: Record<ResealReason, string> = {
  signing_key_unavailable:
    "The last entry was signed with a key this server no longer has. This happens when the audit keyring was lost, for example when the server data moved into a volume after an upgrade from the old Docker Compose file.",
  chain_integrity: "The last entry does not verify against the entries before it.",
}

export function reasonWords(reason: string | undefined): string {
  return (reason && REASON_WORDS[reason as ResealReason]) || "The last entry cannot be verified."
}

function when(at: string | undefined): string {
  if (!at) return "time unknown"
  const d = new Date(at)
  if (Number.isNaN(d.getTime())) return at
  return d.toLocaleString("en-GB", { day: "numeric", month: "short", year: "numeric", hour: "2-digit", minute: "2-digit", hour12: false })
}

const shortHash = (h: string) => (h.length > 16 ? `${h.slice(0, 12)}…${h.slice(-4)}` : h)

function needs(status: ResealStatus | null): boolean {
  return !!status && (status.workspace?.needs_reseal || !!status.instance?.needs_reseal)
}

/** The chains this caller can reseal, instance first. */
function stepsFor(status: ResealStatus): ResealScope[] {
  const steps: ResealScope[] = []
  if (status.instance?.needs_reseal && status.instance.can_reseal) steps.push("instance")
  if (status.workspace.needs_reseal && status.workspace.can_reseal) steps.push("workspace")
  return steps
}

// ── The notice ──

/**
 * What stays refused until the new segment starts. A workspace chain refuses
 * that workspace's agent runs and audited changes; the instance chain refuses
 * chained instance records (a new CLI token, instance administration).
 */
function consequence(status: ResealStatus, name: string): string {
  const workspace = status.workspace.needs_reseal
  const instance = !!status.instance?.needs_reseal
  if (workspace && instance) return `Until new segments start, agent runs and audited changes in ${name} are refused, and so are instance records such as new CLI tokens and instance administration changes.`
  if (workspace) return `Until a new segment starts, agent runs and audited changes in ${name} are refused.`
  return "Until a new segment starts, instance records such as new CLI tokens and instance administration changes are refused."
}

function ChainBlock({ scope, chain, workspaceName }: { scope: ResealScope; chain: ChainResealStatus; workspaceName: string }) {
  const seq = chain.tail_seq
  return (
    <div data-slot="audit-reseal-chain" data-scope={scope} className="flex flex-col gap-1 text-control">
      <p className="font-medium text-foreground">
        {scope === "workspace" ? <>Workspace record · {workspaceName}</> : <>Instance record</>}
      </p>
      <p className="text-muted-foreground">
        Last entry <span className="font-mono text-foreground">#{seq ?? "?"}</span> · {when(chain.tail_at)}
      </p>
      <p className="text-muted-foreground">{reasonWords(chain.reason)}</p>
      <p className="text-muted-foreground">
        Starting a new segment continues the record after entry #{seq ?? "?"}. Earlier entries stay stored but are not verified again.
      </p>
      {!chain.can_reseal && (
        <p className="text-muted-foreground">
          {scope === "workspace"
            ? "A workspace OWNER can start the new segment in Settings › Audit log."
            : "The instance owner can start the new segment, or an instance administrator when the server names no owner."}
        </p>
      )}
    </div>
  )
}

/**
 * Settings › Audit log: what needs a new segment and why, and for an OWNER
 * the button that starts it. Renders nothing when both chains are healthy.
 */
export function AuditResealNotice({ workspaceId }: { workspaceId: string | null | undefined }) {
  const { status, refresh } = useAuditResealStatus(workspaceId)
  const [open, setOpen] = useState(false)
  if (!status || !needs(status)) return null
  const name = status.workspace_name || "this workspace"
  const steps = stepsFor(status)
  return (
    <>
      <SettingsCard
        title="Audit record needs a new segment"
        icon={ShieldAlert}
        tint="var(--warn)"
        padded
        footer={steps.length > 0 ? (
          <>
            <span>You confirm the last entry; the record continues from there.</span>
            <Button size="sm" onClick={() => setOpen(true)} className="coarse:min-h-[44px]">Start a new audit segment</Button>
          </>
        ) : undefined}
      >
        <div data-slot="audit-reseal-notice" className="flex flex-col gap-3">
          <p role="alert" className="text-control text-foreground">
            {consequence(status, name)}
          </p>
          {status.instance?.needs_reseal && <ChainBlock scope="instance" chain={status.instance} workspaceName={name} />}
          {status.workspace.needs_reseal && <ChainBlock scope="workspace" chain={status.workspace} workspaceName={name} />}
        </div>
      </SettingsCard>
      {open && (
        <AuditResealDialog
          workspaceId={status.workspace_id || (workspaceId ?? "")}
          workspaceName={name}
          steps={steps}
          onOpenChange={(o) => { if (!o) { setOpen(false); void refresh() } }}
          onDone={() => { setOpen(false); void refresh() }}
        />
      )}
    </>
  )
}

/**
 * The app banner: agents will not start in this workspace until the record
 * gets a new segment. Shares the app's one banner slot; hidden on the audit
 * page itself, which shows the whole notice.
 */
export function AuditResealBanner({ workspaceId }: { workspaceId: string | null | undefined }) {
  const { status } = useAuditResealStatus(workspaceId)
  const { role } = useWorkspace()
  const pathname = usePathname()
  const onAuditPage = pathname === AUDIT_SETTINGS_PATH
  const wanted = needs(status) && !onAuditPage
  const first = useFirstAnswer(!!status, needs(status))
  const slot = useAppBannerSlot("audit", wanted)
  if (!slot || !status) return null
  const name = status.workspace_name || "this workspace"
  const canAct = stepsFor(status).length > 0
  // The audit page is ADMIN+; below that the link would only say "no access".
  const canOpen = canAct || isAdminTier(role)
  return (
    <AppBanner
      tone="warn"
      icon={ShieldAlert}
      data-state="audit-reseal"
      first={first}
      action={canOpen ? (
        <Button asChild size="sm" variant="outline" className="page-banner-action">
          <Link href={AUDIT_SETTINGS_PATH}>{canAct ? "Review and fix" : "Open audit log"}</Link>
        </Button>
      ) : undefined}
    >
      <b>{status.workspace.needs_reseal ? `The audit record of ${name} needs a new segment.` : "The instance audit record needs a new segment."}</b> {consequence(status, name)}
      {!canAct && " A workspace OWNER can start it in Settings › Audit log."}
    </AppBanner>
  )
}

// ── The dialog ──

type Head = { tail_seq: number; tail_hash: string }
type HeadState = { kind: "loading" } | { kind: "ready"; head: Head } | { kind: "error"; message: string }

const errorText = async (res: Response) => {
  const body = (await res.json().catch(() => null)) as { error?: unknown } | null
  return typeof body?.error === "string" ? body.error : `Request failed (${res.status})`
}

export const RESEAL_REASON_MIN = 8
export const RESEAL_REASON_MAX = 512

export function AuditResealDialog({
  workspaceId,
  workspaceName,
  steps,
  onOpenChange,
  onDone,
}: {
  workspaceId: string
  workspaceName: string
  steps: ResealScope[]
  onOpenChange: (open: boolean) => void
  onDone: () => void
}) {
  const [index, setIndex] = useState(0)
  const [head, setHead] = useState<HeadState>({ kind: "loading" })
  const [reason, setReason] = useState("")
  const [confirmed, setConfirmed] = useState(false)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const [readCount, setReadCount] = useState(0)
  const reasonId = useId()
  const confirmId = useId()
  const scope = steps[index]

  // Each step reads its own tail; a 409 reads it again.
  useEffect(() => {
    if (!scope) return
    let live = true
    setHead({ kind: "loading" })
    const q = scope === "workspace" ? `scope=workspace&workspace_id=${encodeURIComponent(workspaceId)}` : "scope=instance"
    void (async () => {
      try {
        const res = await apiFetch(`/api/v1/admin/audit/head?${q}`)
        if (!live) return
        if (!res.ok) { setHead({ kind: "error", message: await errorText(res) }); return }
        const body = (await res.json().catch(() => null)) as Head | null
        if (!live) return
        if (!body || typeof body.tail_seq !== "number" || typeof body.tail_hash !== "string") {
          setHead({ kind: "error", message: "The server did not return the last entry." })
          return
        }
        setHead({ kind: "ready", head: body })
      } catch {
        if (live) setHead({ kind: "error", message: "The server could not be reached." })
      }
    })()
    return () => { live = false }
  }, [scope, workspaceId, readCount])

  const trimmed = reason.trim()
  const reasonOk = trimmed.length >= RESEAL_REASON_MIN && trimmed.length <= RESEAL_REASON_MAX
  const ready = head.kind === "ready"
  const canSubmit = ready && reasonOk && confirmed && !busy

  async function submit() {
    if (!canSubmit || head.kind !== "ready" || !scope) return
    setBusy(true)
    setError(null)
    const body: Record<string, unknown> = { scope }
    if (scope === "workspace") body.workspace_id = workspaceId
    body.expected_tail_seq = head.head.tail_seq
    body.expected_tail_hash = head.head.tail_hash
    body.reason = trimmed
    try {
      const res = await apiFetch("/api/v1/admin/audit/reseal", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(body),
      })
      if (res.ok) {
        setConfirmed(false)
        if (index + 1 < steps.length) setIndex(index + 1)
        else onDone()
        return
      }
      setConfirmed(false)
      if (res.status === 409) {
        setError("The audit record changed since you opened this. Review the last entry again before you confirm.")
        setReadCount((c) => c + 1)
        return
      }
      setError(await errorText(res))
    } catch {
      setError("The server could not be reached.")
    } finally {
      setBusy(false)
    }
  }

  const multi = steps.length > 1
  const scopeLabel = scope === "instance" ? "Instance record" : `Workspace record · ${workspaceName}`
  const seq = head.kind === "ready" ? head.head.tail_seq : undefined

  return (
    <CreateSurface open onOpenChange={onOpenChange} size="md" ariaLabel="Start a new audit segment" onSubmit={() => void submit()} dirty={reason.trim().length > 0 && !busy}>
      <CreateSurfaceHeader
        icon={ShieldAlert}
        title="Start a new audit segment"
        description={multi ? `Step ${index + 1} of ${steps.length} · ${scopeLabel}` : scopeLabel}
        onClose={() => onOpenChange(false)}
      />
      <CreateSurfaceBody className="flex flex-col gap-3" data-slot="audit-reseal-dialog" data-scope={scope}>
        {multi && index === 0 && (
          <p className="text-label text-muted-foreground">The instance record needs a new segment too. It goes first, then this workspace.</p>
        )}
        {head.kind === "loading" && (
          <p role="status" className="flex items-center gap-2 text-control text-muted-foreground">
            <Loader2 className="h-4 w-4 animate-spin" aria-hidden /> Reading the last entry…
          </p>
        )}
        {head.kind === "error" && <CreateSurfaceNotice tone="error">{head.message}</CreateSurfaceNotice>}
        {head.kind === "ready" && (
          <dl data-slot="audit-reseal-head" className="grid grid-cols-[auto_1fr] gap-x-4 gap-y-1 text-control">
            <dt className="text-muted-foreground">Last entry</dt>
            <dd className="font-mono">#{head.head.tail_seq}</dd>
            <dt className="text-muted-foreground">Hash</dt>
            <dd className="font-mono" title={head.head.tail_hash}>{shortHash(head.head.tail_hash)}</dd>
          </dl>
        )}
        {error && <CreateSurfaceNotice tone="error">{error}</CreateSurfaceNotice>}
        <CreateSurfaceField
          label="Reason"
          htmlFor={reasonId}
          required
          hint={`Recorded with the new segment. ${RESEAL_REASON_MIN}–${RESEAL_REASON_MAX} characters.`}
        >
          <Textarea
            id={reasonId}
            value={reason}
            maxLength={RESEAL_REASON_MAX}
            onChange={(e) => setReason(e.target.value)}
            placeholder="For example: audit keyring lost when the server data moved into a volume"
            disabled={busy}
          />
        </CreateSurfaceField>
        <div className="flex items-start gap-2">
          <Checkbox
            id={confirmId}
            checked={confirmed}
            onCheckedChange={(v) => setConfirmed(v === true)}
            disabled={!ready || busy}
            className="mt-0.5"
          />
          <label htmlFor={confirmId} className="text-control">
            I confirm that a new segment starts after entry #{seq ?? "?"}. Earlier entries stay stored but are not verified again.
          </label>
        </div>
      </CreateSurfaceBody>
      <CreateSurfaceFooter
        hint={<span className="font-mono">crewship audit reseal --scope {scope}</span>}
        onCancel={() => onOpenChange(false)}
        primaryLabel={multi && index + 1 < steps.length ? "Start new segment and continue" : "Start new segment"}
        onPrimary={() => void submit()}
        primaryDisabled={!canSubmit}
        busy={busy}
      />
    </CreateSurface>
  )
}
