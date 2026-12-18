"use client"

/**
 * The Vault's Secrets list (Harbor 4): quiet rows — state dot · name · what is
 * wrong or what it is · who holds it · last used — with the detail UNDER the
 * row, one open at a time (rules 4 and 6). The detail carries the main
 * actions: Open, Replace value, Give to agents and Test.
 *
 * Nothing here holds or renders a stored value. The actions are offered only
 * after the server answers `access/me` for that one secret (the same gate the
 * secret's page uses), so opening a row never shows a button the server would
 * refuse. Delete stays on the secret's page (Settings) and in the bulk bar,
 * behind their confirmation dialogs.
 *
 * 50 rows at a time with "Load 50 more", optional grouping by type, selection
 * through the row's checkbox when the page offers a bulk action.
 */

import * as React from "react"
import { Bot, ChevronDown, FlaskConical, RefreshCw } from "lucide-react"

import { QuietList, QuietRow, useQuietOpen, type QuietTone } from "@/components/layout/quiet-row"
import { AgentAvatar } from "@/components/ui/agent-avatar"
import { Button } from "@/components/ui/button"
import { Spinner } from "@/components/ui/spinner"
import { useAccessMe } from "@/hooks/use-access-me"
import type { CredentialCrewRef } from "@/hooks/use-credential-readiness"
import { apiFetch } from "@/lib/api-fetch"
import { getBrand } from "@/lib/credential-providers/registry"
import { classificationOf, daysUntilExpiry, deriveSecretState } from "@/lib/credentials/facets"
import { credentialTypeLabel } from "@/lib/credentials/item-types"
import { tierLabel, tierOf } from "@/lib/credentials/tiers"
import type { VaultGroup } from "@/lib/credentials/vault-url-state"
import { formatRelativeTime } from "@/lib/time"
import { cn } from "@/lib/utils"
import { GiveToAgentsDialog } from "./give-to-agents-dialog"
import { VAULT_PAGE_SIZE, type VaultSecret } from "./secrets-table"

export interface QuietSecret extends VaultSecret {
  last_error?: string | null
  testable?: boolean
}

/** The dot: colour only for what needs a person (rule 5). */
export function secretTone(c: QuietSecret, now = Date.now()): QuietTone {
  const s = deriveSecretState(c, now).key
  if (s === "rejected") return "bad"
  if (s === "expiring" || s === "pending" || c.replace_due) return "attention"
  return "neutral"
}

/** The short reason: the problem when there is one, otherwise what it is. */
export function secretReason(c: QuietSecret, now = Date.now()): string {
  const s = deriveSecretState(c, now)
  const what = `${credentialTypeLabel(c.type)} · ${getBrand(c.provider).label}`
  if (s.key === "rejected") return c.last_error ? `Rejected · ${c.last_error}` : `Rejected · ${what}`
  if (s.key === "expiring") {
    const d = daysUntilExpiry(c)
    return `${d != null && d <= 0 ? "Expires today" : d != null ? `Expires in ${d} day${d === 1 ? "" : "s"}` : "Expires soon"} · ${what}`
  }
  if (s.key === "pending") return `Waiting for approval · ${what}`
  if (c.replace_due) return `Due to be replaced · ${what}`
  return what
}

function whoHolds(c: QuietSecret): string {
  const names = c.agent_names ?? []
  if (names.length === 0) return "No one"
  if (names.length <= 2) return names.join(", ")
  return `${names.slice(0, 2).join(", ")} +${names.length - 2}`
}

export function SecretsQuietList({
  rows,
  group,
  onGroupChange,
  selectable,
  selectedIds,
  onToggle,
  onSelectMany,
  onOpen,
  onReplace,
  onChanged,
  workspaceId,
  crewsById = {},
  folderName,
  now = Date.now(),
}: {
  rows: QuietSecret[]
  group: VaultGroup
  onGroupChange: (g: VaultGroup) => void
  selectable: boolean
  selectedIds: ReadonlySet<string>
  onToggle: (id: string) => void
  /** Adds (`checked`) or removes several rows at once: Select all shown, and Shift+click for a range. */
  onSelectMany?: (ids: string[], checked: boolean) => void
  onOpen: (id: string) => void
  /** Opens the Replace value dialog: "rotate" keeps a grace period, "patch" replaces at once. */
  onReplace: (row: QuietSecret, mode: "rotate" | "patch") => void
  /** After a change made from a row (Give to agents). */
  onChanged: () => void
  workspaceId: string | null
  crewsById?: Record<string, CredentialCrewRef>
  /** The folder a secret is filed in, by id; absent = unfiled. */
  folderName?: (id: string) => string | undefined
  now?: number
}) {
  const [limit, setLimit] = React.useState(VAULT_PAGE_SIZE)
  const quiet = useQuietOpen()
  // Reset pagination before the list becomes interactive. A passive reset
  // can overwrite a Load more click made immediately after the list appears.
  const key = rows.map((r) => r.id).join(",")
  const { setOpenId } = quiet
  React.useLayoutEffect(() => {
    setLimit(VAULT_PAGE_SIZE)
  }, [key])
  React.useEffect(() => {
    setOpenId((cur) => (cur && rows.some((r) => r.id === cur) ? cur : null))
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [key])

  const groups = React.useMemo(() => {
    if (group !== "type") return null
    const by = new Map<string, QuietSecret[]>()
    for (const r of rows) {
      const k = credentialTypeLabel(r.type)
      by.set(k, [...(by.get(k) ?? []), r])
    }
    return [...by.entries()].sort((a, b) => b[1].length - a[1].length || a[0].localeCompare(b[0]))
  }, [rows, group])

  // A group shows five rows until "Show all"; which groups are opened is kept here so
  // "Select all shown" and a Shift+click range mean the rows on screen.
  const [expanded, setExpanded] = React.useState<ReadonlySet<string>>(new Set())
  const shownRows = React.useMemo(
    () => (groups ? groups.flatMap(([label, items]) => (expanded.has(label) ? items : items.slice(0, 5))) : rows.slice(0, limit)),
    [groups, expanded, rows, limit],
  )
  const anchor = React.useRef<string | null>(null)
  const toggleRow = (id: string, range: boolean) => {
    const order = shownRows.map((r) => r.id)
    if (range && onSelectMany && anchor.current && anchor.current !== id && order.includes(anchor.current) && order.includes(id)) {
      const [a, b] = [order.indexOf(anchor.current), order.indexOf(id)].sort((x, y) => x - y)
      onSelectMany(order.slice(a, b + 1), true)
    } else onToggle(id)
    anchor.current = id
  }
  const allShownSelected = shownRows.length > 0 && shownRows.every((r) => selectedIds.has(r.id))

  const anySelected = selectedIds.size > 0
  const row = (c: QuietSecret) => (
    <QuietRow
      key={c.id}
      id={c.id}
      tone={secretTone(c, now)}
      title={c.name}
      reason={secretReason(c, now)}
      who={whoHolds(c)}
      time={c.last_used_at ? formatRelativeTime(c.last_used_at) : "never"}
      open={quiet.isOpen(c.id)}
      onToggle={() => quiet.toggle(c.id)}
      select={selectable ? { checked: selectedIds.has(c.id), shown: anySelected, label: `Select ${c.name}`, onToggle: (range) => toggleRow(c.id, range) } : undefined}
    >
      <SecretRowDetail
        c={c}
        workspaceId={workspaceId}
        crewsById={crewsById}
        folder={c.folder_id ? folderName?.(c.folder_id) : undefined}
        onOpen={() => onOpen(c.id)}
        onReplace={(mode) => onReplace(c, mode)}
        onChanged={onChanged}
      />
    </QuietRow>
  )

  return (
    <div className="flex flex-col gap-3" data-slot="secrets-list">
      <div className="flex flex-wrap items-center gap-2">
        {selectable && onSelectMany && shownRows.length > 0 && (
          <label className="kit-tap inline-flex items-center gap-1.5 text-label text-muted-foreground">
            <input
              type="checkbox"
              className="size-3.5 accent-primary"
              checked={allShownSelected}
              onChange={() => onSelectMany(shownRows.map((r) => r.id), !allShownSelected)}
              aria-label={allShownSelected ? "Clear the selection of the secrets shown" : `Select all ${shownRows.length} shown`}
            />
            <span aria-hidden>All shown</span>
          </label>
        )}
        <span className="text-label text-muted-foreground" aria-live="polite">
          {rows.length} secret{rows.length === 1 ? "" : "s"}
        </span>
        <span className="flex-1" />
        <span className="text-label text-muted-foreground" id="vault-group-label">Group</span>
        <div role="radiogroup" aria-labelledby="vault-group-label" className="inline-flex rounded-md border border-border bg-muted/40 p-0.5">
          {(["none", "type"] as const).map((g) => (
            <button
              key={g}
              type="button"
              role="radio"
              aria-checked={group === g}
              onClick={() => onGroupChange(g)}
              className={cn(
                "kit-tap h-6 rounded px-2 text-label transition-colors",
                group === g ? "bg-card font-medium text-foreground shadow-xs" : "text-muted-foreground hover:text-foreground",
              )}
            >
              {g === "none" ? "None" : "Type"}
            </button>
          ))}
        </div>
      </div>

      {groups ? (
        groups.map(([label, items]) => (
          <Group
            key={label}
            label={label}
            items={items}
            row={row}
            all={expanded.has(label)}
            onShowAll={() => setExpanded((cur) => new Set(cur).add(label))}
          />
        ))
      ) : (
        <>
          <QuietList label="Secrets">{rows.slice(0, limit).map(row)}</QuietList>
          <div className="flex items-center gap-3 px-1">
            {rows.length > limit && (
              <Button variant="outline" size="sm" onClick={() => setLimit((n) => n + VAULT_PAGE_SIZE)}>
                <ChevronDown className="size-3.5" aria-hidden />
                Load 50 more
              </Button>
            )}
            <span className="text-label text-muted-foreground">
              Showing {Math.min(limit, rows.length)} of {rows.length}
            </span>
          </div>
        </>
      )}
    </div>
  )
}

function Group({
  label,
  items,
  row,
  all,
  onShowAll,
}: {
  label: string
  items: QuietSecret[]
  row: (c: QuietSecret) => React.ReactNode
  all: boolean
  onShowAll: () => void
}) {
  const shown = all ? items : items.slice(0, 5)
  return (
    <section aria-label={`${label} · ${items.length}`} className="flex flex-col gap-1.5">
      <div className="flex items-center gap-1.5 px-1">
        <span className="type-group-head text-muted-foreground-soft">{label}</span>
        <span className="type-group-head tabular-nums text-muted-foreground-soft">{items.length}</span>
        {items.length > 5 && !all && (
          <button type="button" onClick={onShowAll} className="kit-tap ml-auto rounded px-1 text-label font-medium text-primary-hover hover:underline">
            Show all {items.length} ›
          </button>
        )}
      </div>
      <QuietList label={label}>{shown.map(row)}</QuietList>
    </section>
  )
}

/**
 * What opens under a row: the facts a person checks before acting, who holds
 * the secret, and the actions. The value itself is never here.
 */
function SecretRowDetail({
  c,
  workspaceId,
  crewsById,
  folder,
  onOpen,
  onReplace,
  onChanged,
}: {
  c: QuietSecret
  workspaceId: string | null
  crewsById: Record<string, CredentialCrewRef>
  folder?: string
  onOpen: () => void
  onReplace: (mode: "rotate" | "patch") => void
  onChanged: () => void
}) {
  const ws = workspaceId ? encodeURIComponent(workspaceId) : null
  const { access, loading: accessLoading } = useAccessMe(ws ? `/api/v1/credentials/${encodeURIComponent(c.id)}/access/me?workspace_id=${ws}` : undefined)
  const can = (k: string) => {
    const s = access?.actions[k]?.state
    return s === "allowed" || s === "conditional"
  }
  const canUpdate = can("edit")
  const canRotate = can("rotate")
  const canReplace = canRotate || canUpdate
  const canBind = can("manage_bindings")
  const [giveOpen, setGiveOpen] = React.useState(false)
  const [testing, setTesting] = React.useState(false)
  const [test, setTest] = React.useState<{ text: string; ok: boolean } | null>(null)

  const runTest = async () => {
    if (!ws) return
    setTesting(true)
    setTest(null)
    try {
      const res = await apiFetch(`/api/v1/credentials/${encodeURIComponent(c.id)}/test?workspace_id=${ws}`, { method: "POST" })
      if (!res.ok) { setTest({ ok: false, text: "Test request failed" }); return }
      const data = (await res.json()) as { valid?: boolean; supported?: boolean; error?: string }
      // A "valid" without proof that a probe ran is never shown as a pass.
      if (data.supported !== true) setTest({ ok: false, text: "This service has no test; nothing was checked" })
      else if (data.valid) setTest({ ok: true, text: "Test passed" })
      else setTest({ ok: false, text: `Test failed${data.error ? ` · ${data.error}` : ""}` })
    } catch {
      setTest({ ok: false, text: "Network error" })
    } finally {
      setTesting(false)
    }
  }

  const tier = tierOf(c)
  const cls = classificationOf(c)
  const names = c.agent_names ?? []
  const ids = c.agent_ids ?? []
  const crews = (c.crew_ids ?? []).map((id) => crewsById[id]?.name ?? null).filter((n): n is string => Boolean(n))
  const facts: [string, string][] = [
    ["Type", credentialTypeLabel(c.type)],
    ["Service", getBrand(c.provider).label],
    ["Keeper tier", tierLabel(tier)],
    ["Classification", cls[0] + cls.slice(1).toLowerCase()],
    ["Scope", c.scope === "CREW" ? (crews.length ? `Crews · ${crews.join(", ")}` : "Selected crews") : "Workspace"],
    ...(folder ? [["Folder", folder] as [string, string]] : []),
  ]

  return (
    <div className="flex flex-col gap-2.5 pt-1" data-slot="secret-row-detail">
      {c.description && <p className="text-body text-foreground/85">{c.description}</p>}
      <dl className="grid grid-cols-[auto_1fr] gap-x-4 gap-y-1 text-label sm:grid-cols-[auto_1fr_auto_1fr]">
        {facts.map(([k, v]) => (
          <React.Fragment key={k}>
            <dt className="text-muted-foreground">{k}</dt>
            <dd className="min-w-0 truncate text-foreground">{v}</dd>
          </React.Fragment>
        ))}
      </dl>
      <div className="flex min-w-0 flex-wrap items-center gap-1.5 text-label">
        <span className="text-muted-foreground">Who gets it</span>
        {names.length === 0 ? (
          <span className="text-muted-foreground-soft">No agent yet</span>
        ) : (
          names.slice(0, 6).map((n, i) => (
            <span key={`${ids[i] ?? n}-${i}`} className="inline-flex items-center gap-1 rounded-full border border-border py-0.5 pl-0.5 pr-2">
              <AgentAvatar seed={ids[i] ?? n} alt="" className="size-4 rounded-full" />
              {n}
            </span>
          ))
        )}
        {names.length > 6 && <span className="text-muted-foreground">+{names.length - 6}</span>}
      </div>
      <div className="flex flex-wrap items-center gap-1.5" data-slot="secret-row-actions">
        <Button size="sm" onClick={onOpen}>Open</Button>
        {accessLoading && !access && <Spinner className="size-3.5 text-muted-foreground" aria-label="Checking what you can do" />}
        {canReplace && (
          <Button size="sm" variant="outline" onClick={() => onReplace(canRotate ? "rotate" : "patch")}>
            <RefreshCw className="size-3.5" aria-hidden /> Replace value
          </Button>
        )}
        {canBind && (
          <Button size="sm" variant="outline" onClick={() => setGiveOpen(true)}>
            <Bot className="size-3.5" aria-hidden /> Give to agents
          </Button>
        )}
        {c.testable && canUpdate && (
          <Button size="sm" variant="ghost" onClick={runTest} disabled={testing}>
            {testing ? <Spinner className="size-3.5" /> : <FlaskConical className="size-3.5" aria-hidden />} Test
          </Button>
        )}
        {test && (
          <span role="status" className={cn("text-label", test.ok ? "text-foreground" : "text-destructive")}>
            {test.text}
          </span>
        )}
      </div>
      {canBind && workspaceId && (
        <GiveToAgentsDialog
          workspaceId={workspaceId}
          credential={c}
          open={giveOpen}
          onOpenChange={setGiveOpen}
          crewsById={crewsById}
          onGiven={onChanged}
        />
      )}
    </div>
  )
}
