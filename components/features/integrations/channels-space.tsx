"use client"

import * as React from "react"
import { AlertTriangle, Clock, Mail, Send, Webhook } from "lucide-react"

import { PageEmpty, PageError, PageLoading, PageNoAccess, PageNoResults } from "@/components/layout/page-state"
import { StatusPill } from "@/components/ui/status-pill"
import type { NotificationDelivery } from "@/hooks/use-notification-deliveries"
import { NOTIFICATION_CATEGORY_GROUPS } from "@/lib/notification-categories"
import { formatRelativeShort } from "@/lib/time"
import type { StatusTone } from "@/lib/format-status"
import { ProviderMark } from "./provider-marks"
import type { ConnectionKind, ConnectionRow } from "./connection-model"
import { HealthStrip, ResponsiveList, RowActions, RowFacts, SpaceHead, type HealthItem, type ListItem } from "./integrations-ui"
import { QuietList, QuietRow, useQuietOpen, type QuietTone } from "@/components/layout/quiet-row"
import { Button } from "@/components/ui/button"
import { cn } from "@/lib/utils"

/**
 * Channels and Webhooks — two spaces over one backend (notification channels):
 * chat apps, email, push and incident tools reach people; a `webhook` channel
 * sends signed JSON to a system. Same list anatomy, different columns.
 */

export type ChannelsView = "all" | "failing" | "paused" | "mine"
export type ChannelKindFilter = Exclude<ConnectionKind, "webhook" | "tools">
export type WhoseFilter = "workspace" | "personal" | null

export const CHANNEL_KINDS: { key: ChannelKindFilter; label: string }[] = [
  { key: "chat", label: "Chat apps" },
  { key: "email", label: "Email" },
  { key: "push", label: "Push" },
  { key: "incident", label: "Incident tools" },
]

const CATEGORY_LABEL = new Map(NOTIFICATION_CATEGORY_GROUPS.flatMap((g) => g.categories.map((c) => [c.key, c.label] as const)))

/** "routines.failed, agents.error +2"; empty = every category. */
export function eventsSummary(categories: string[]): string {
  if (categories.length === 0) return "Every event"
  return categories.length > 2 ? `${categories.slice(0, 2).join(", ")} +${categories.length - 2}` : categories.join(", ")
}

export function categoryLabel(key: string): string {
  return CATEGORY_LABEL.get(key) ?? key
}

const PRIORITY_LABEL: Record<string, string> = { low: "Low", medium: "Normal", high: "High", urgent: "Urgent" }
export function priorityLabel(p: string | undefined): string {
  return PRIORITY_LABEL[p ?? "low"] ?? p ?? "Low"
}

const STATE: Record<ConnectionRow["status"], { label: string; tone: StatusTone }> = {
  delivering: { label: "Delivering", tone: "success" },
  failing: { label: "Failing", tone: "danger" },
  disabled: { label: "Paused", tone: "muted" },
  never_used: { label: "Never used", tone: "muted" },
  unknown: { label: "Not checked", tone: "muted" },
}

export function ChannelState({ row, size = "sm" }: { row: ConnectionRow; size?: "sm" | "md" }) {
  const s = STATE[row.status]
  return <StatusPill tone={s.tone} label={s.label} size={size} live={row.status === "delivering"} />
}

export function ChannelMark({ row, size = 28 }: { row: ConnectionRow; size?: 16 | 24 | 28 | 30 | 52 }) {
  // Email and webhook are Crewship's own kinds, not a third-party brand: a
  // neutral glyph, never a coloured category tile (Harbor 4, rule 5).
  const Own = row.provider === "webhook" ? Webhook : row.provider === "email" ? Mail : null
  if (size === 16) {
    // In a quiet row or a panel level: the bare logo.
    return (
      <span className="inline-grid size-4 shrink-0 place-items-center text-muted-foreground" aria-hidden>
        {Own ? <Own className="size-3.5" /> : <ProviderMark provider={row.provider} label={row.providerLabel} bare neutral />}
      </span>
    )
  }
  const cls = size === 52 ? "size-[52px]" : size === 30 ? "size-[30px]" : size === 28 ? "size-7" : "size-6"
  if (Own)
    return (
      <span className={cn("inline-grid shrink-0 place-items-center rounded-md border border-border bg-card text-muted-foreground", cls)} data-provider-mark={row.provider} aria-hidden>
        <Own className={size === 52 ? "size-6" : "size-3.5"} />
      </span>
    )
  return <ProviderMark provider={row.provider} label={row.providerLabel} className={cls} />
}

/** The state dot: a failing channel is a problem, a delivering one is fine, the rest are quiet. */
export function channelTone(r: ConnectionRow): QuietTone {
  if (r.status === "failing") return "bad"
  return r.status === "delivering" ? "good" : "neutral"
}

export function channelReason(r: ConnectionRow): string {
  if (r.status === "failing") return "Last delivery failed"
  if (!r.enabled) return "Paused · not sending"
  return eventsSummary(r.categories)
}

export function whoseLabel(row: ConnectionRow, currentUserId: string | null): string {
  if (row.scope === "workspace") return "Workspace"
  if (row.readOnly) return "Another member's"
  return row.channel?.owner_user_id && row.channel.owner_user_id !== currentUserId ? "Personal" : "Yours"
}

function isToday(iso: string): boolean {
  const d = new Date(iso)
  const now = new Date()
  return d.getFullYear() === now.getFullYear() && d.getMonth() === now.getMonth() && d.getDate() === now.getDate()
}

export function matchesView(row: ConnectionRow, view: ChannelsView, currentUserId: string | null): boolean {
  if (view === "failing") return row.status === "failing"
  if (view === "paused") return !row.enabled
  if (view === "mine") return row.scope === "personal" && !row.readOnly && (!row.channel?.owner_user_id || row.channel.owner_user_id === currentUserId)
  return true
}

const VIEW_TITLE: Record<ChannelsView, string> = { all: "Channels", failing: "Failing", paused: "Paused", mine: "My channels" }

export function ChannelsList({
  webhooks,
  rows,
  allRows,
  view,
  kind,
  whose,
  search,
  deliveries,
  canSeeDeliveries,
  currentUserId,
  loading,
  error,
  onRetry,
  onOpen,
  onAdd,
  onView,
  onClearFilters,
  canManage = false,
  onTest,
  onOpenPane,
}: {
  /** true = the Webhooks space. */
  webhooks: boolean
  /** Already filtered by view, kind, whose and search. */
  rows: ConnectionRow[]
  /** Every row of this space, for the health strip. */
  allRows: ConnectionRow[]
  view: ChannelsView
  kind: ChannelKindFilter | null
  whose: WhoseFilter
  search: string
  deliveries: NotificationDelivery[]
  canSeeDeliveries: boolean
  currentUserId: string | null
  loading: boolean
  error: string | null
  onRetry: () => void
  onOpen: (id: string) => void
  onAdd: () => void
  onView: (view: ChannelsView) => void
  onClearFilters: () => void
  /** Workspace admins edit workspace channels; anyone edits their own. */
  canManage?: boolean
  onTest?: (row: ConnectionRow) => Promise<void> | void
  /** Opens the channel on one of its sections (Events, Deliveries). */
  onOpenPane?: (id: string, pane: "events" | "deliveries") => void
}) {
  const quiet = useQuietOpen()
  const ids = React.useMemo(() => new Set(allRows.map((r) => r.id)), [allRows])
  const today = React.useMemo(() => deliveries.filter((d) => ids.has(d.channel_id) && isToday(d.created_at)), [deliveries, ids])
  const failedToday = today.filter((d) => d.status === "failed").length
  const lastSent = React.useMemo(() => {
    const m = new Map<string, string>()
    for (const d of deliveries) if (d.status === "sent" && (m.get(d.channel_id) ?? "") < d.created_at) m.set(d.channel_id, d.created_at)
    return m
  }, [deliveries])

  const filtered = view !== "all" || kind !== null || whose !== null || search.trim() !== ""

  const health: HealthItem[] = [
    { key: "failed", tone: "bad", icon: AlertTriangle, label: "Failed today", value: failedToday, sub: "after 3 tries", onClick: () => onView("failing") },
  ]

  const title = webhooks ? (view === "all" ? "Webhooks" : VIEW_TITLE[view]) : kind ? CHANNEL_KINDS.find((k) => k.key === kind)!.label : VIEW_TITLE[view]
  let body: React.ReactNode
  if (loading && allRows.length === 0) body = <PageLoading rows={5} />
  else if (error && allRows.length === 0)
    body = <PageError title={webhooks ? "Webhooks could not load" : "Channels could not load"} description="Triggers and Tools are not affected." onRetry={onRetry} detail={error} />
  else if (allRows.length === 0)
    body = webhooks ? (
      <PageEmpty
        icon={Webhook}
        title="No webhooks yet"
        description="Send signed JSON to your own systems when a run finishes, an issue moves or an agent needs approval."
        primary={{ label: "Add webhook", onClick: onAdd }}
        cli="crewship notifychannel add --type webhook --url https://…"
      />
    ) : (
      <PageEmpty
        icon={Send}
        title="No channels yet"
        description="Add Slack, email or a phone so Crewship can reach people."
        primary={{ label: "Add channel", onClick: onAdd }}
        cli="crewship notifychannel add"
      />
    )
  else if (rows.length === 0)
    body = (
      <PageNoResults
        filters={[view !== "all" && VIEW_TITLE[view], kind && CHANNEL_KINDS.find((k) => k.key === kind)?.label, whose && (whose === "workspace" ? "Whose: Workspace" : "Whose: Personal"), search.trim() && `“${search.trim()}”`].filter(Boolean).join(" · ")}
        onClear={onClearFilters}
      />
    )
  else
    body = (
      <QuietList label={webhooks ? "Webhooks" : "Channels"}>
        {rows.map((r) => {
          const last = lastSent.get(r.id)
          const canEdit = !r.readOnly && (r.scope === "personal" || canManage)
          const sentToday = today.filter((d) => d.channel_id === r.id && d.status === "sent").length
          return (
            <QuietRow
              key={r.id}
              id={r.id}
              tone={channelTone(r)}
              title={
                <span className="inline-flex min-w-0 items-center gap-2">
                  <ChannelMark row={r} size={16} />
                  <span className={cn("truncate", webhooks && "font-mono text-label")}>{r.name}</span>
                </span>
              }
              label={r.name}
              reason={channelReason(r)}
              who={webhooks ? undefined : whoseLabel(r, currentUserId)}
              time={canSeeDeliveries && last ? formatRelativeShort(last) : undefined}
              open={quiet.isOpen(r.id)}
              onToggle={() => quiet.toggle(r.id)}
            >
              <RowFacts
                facts={[
                  ...(webhooks ? [] : ([["Service", r.providerLabel]] as [string, React.ReactNode][])),
                  [webhooks ? "Sends" : "What goes there", eventsSummary(r.categories)],
                  ["Priority", `${priorityLabel(r.channel?.min_priority)} and up`],
                  ["Whose", whoseLabel(r, currentUserId)],
                  ["State", STATE[r.status].label],
                  ...(canSeeDeliveries ? ([["Sent today", String(sentToday)], ["Last sent", last ? formatRelativeShort(last) : "Never"]] as [string, React.ReactNode][]) : []),
                ]}
              />
              <RowActions>
                <Button size="sm" onClick={() => onOpen(r.id)}>Open</Button>
                {canEdit && onTest && (
                  <Button size="sm" variant="outline" onClick={() => void onTest(r)}><Send className="size-3.5" aria-hidden />Send test</Button>
                )}
                {onOpenPane && (
                  <Button size="sm" variant="outline" onClick={() => onOpenPane(r.id, "events")}>Events</Button>
                )}
                {onOpenPane && canSeeDeliveries && (
                  <Button size="sm" variant="outline" onClick={() => onOpenPane(r.id, "deliveries")}><Clock className="size-3.5" aria-hidden />Deliveries</Button>
                )}
              </RowActions>
            </QuietRow>
          )
        })}
      </QuietList>
    )

  return (
    <div className="grid min-w-0 gap-3.5">
      <SpaceHead title={title} />
      {/* Only what is wrong; the counts are on the panel's views (rule 1). */}
      {!filtered && canSeeDeliveries && failedToday > 0 && <HealthStrip items={health} label={webhooks ? "Webhooks at a glance" : "Channels at a glance"} />}
      {error && allRows.length > 0 && <PageError title="Some channels may be out of date" onRetry={onRetry} detail={error} />}
      {body}
    </div>
  )
}

/** Why a delivery did or did not arrive, in words. */
export function reasonFor(d: NotificationDelivery): string {
  if (d.error) return d.error
  switch (d.status) {
    case "sent":
      return "Delivered"
    case "pending":
      return d.attempts > 0 ? `Retrying — attempt ${d.attempts}` : "Queued"
    case "dropped_pref":
      return "The recipient has this kind of event muted"
    case "dropped_rate":
      return "Rate limit — folded into a digest"
    case "failed":
      return "The destination refused it after 3 tries"
    default:
      return d.status
  }
}

export function DeliveryRows({ deliveries, channelName, onOpenChannel, caption }: { deliveries: NotificationDelivery[]; channelName?: (id: string) => string; onOpenChannel?: (id: string) => void; caption: string }) {
  const items: ListItem[] = deliveries.map((d) => {
    const pill = <StatusPill status={d.status} />
    const channel = channelName?.(d.channel_id)
    return {
      id: d.id,
      label: `${d.category} ${formatRelativeShort(d.created_at)}${channel ? ` to ${channel}` : ""}`,
      lead: <Clock className="size-4 shrink-0 text-muted-foreground" aria-hidden />,
      title: d.title || d.category,
      sub: `${formatRelativeShort(d.created_at)} · ${d.category}${channel ? ` · ${channel}` : ""}`,
      meta: reasonFor(d),
      state: pill,
      cells: [
        <span key="t" className="whitespace-nowrap font-mono text-label text-muted-foreground">{formatRelativeShort(d.created_at)}</span>,
        <span key="e" className="font-mono text-label text-foreground">{d.category}</span>,
        ...(channelName ? [<span key="c" className="block max-w-[14rem] truncate text-label text-muted-foreground">{channel}</span>] : []),
        pill,
        <span key="a" className="font-mono text-label text-muted-foreground">{d.attempts}</span>,
        <span key="w" className="block max-w-[22rem] truncate text-label text-muted-foreground" title={reasonFor(d)}>{reasonFor(d)}</span>,
      ],
    }
  })
  return (
    <ResponsiveList
      caption={caption}
      columns={[
        { key: "t", label: "Sent" },
        { key: "e", label: "Event" },
        ...(channelName ? [{ key: "c", label: "Channel" }] : []),
        { key: "r", label: "Result" },
        { key: "a", label: "Tries" },
        { key: "w", label: "Why" },
      ]}
      items={items}
      onOpen={(id) => {
        const d = deliveries.find((x) => x.id === id)
        if (d && onOpenChannel) onOpenChannel(d.channel_id)
      }}
    />
  )
}

/** Channels › Deliveries: the workspace log, ADMIN/OWNER only. */
export function DeliveriesLog({
  deliveries,
  rows,
  loading,
  error,
  forbidden,
  onRetry,
  onOpenChannel,
}: {
  deliveries: NotificationDelivery[]
  rows: ConnectionRow[]
  loading: boolean
  error: string | null
  forbidden: boolean
  onRetry: () => void
  onOpenChannel: (id: string) => void
}) {
  const names = React.useMemo(() => new Map(rows.map((r) => [r.id, r.name])), [rows])
  let body: React.ReactNode
  if (forbidden)
    body = (
      <>
        <PageNoAccess area="the delivery log" needed="Admin" />
        <p className="text-center text-label text-muted-foreground">The delivery log is admin-only: it spans every recipient in this workspace. Your own channels and notifications are in the other views.</p>
      </>
    )
  else if (loading && deliveries.length === 0) body = <PageLoading rows={6} />
  else if (error && deliveries.length === 0) body = <PageError title="Deliveries could not load" onRetry={onRetry} detail={error} />
  else if (deliveries.length === 0)
    body = (
      <PageEmpty
        icon={Clock}
        title="Nothing sent yet"
        description="Every send lands here, including the muted and throttled ones, so a quiet channel can be told apart from a broken one."
        cli="crewship notifychannel deliveries"
      />
    )
  else body = <DeliveryRows deliveries={deliveries} channelName={(id) => names.get(id) ?? id} onOpenChannel={onOpenChannel} caption="Deliveries" />
  return (
    <div className="grid min-w-0 gap-3.5">
      <SpaceHead title="Deliveries" description="Why a notification did or did not arrive. Crewship tries each one up to 3 times." />
      {body}
    </div>
  )
}
