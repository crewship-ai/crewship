"use client"

import * as React from "react"
import { X } from "lucide-react"
import type { LucideIcon } from "lucide-react"

import { cn } from "@/lib/utils"
import { Button } from "@/components/ui/button"

/**
 * App banners (Harbor 2): the state of the whole app, under the top bar.
 * There are three kinds — the realtime connection, the container runtime and
 * an audit record that needs a new segment (#5985) — and at most ONE shows
 * at a time. (An available update was the
 * third until #5552 moved it onto the Crewship sail in the top bar.) A page's own
 * offline banner (`OfflineBanner` in page-state.tsx) joins the same queue, so
 * "Reconnecting…" is never said twice on one screen.
 *
 * Every banner asks for a slot with `useAppBannerSlot(kind, wanted)` and
 * renders only while it holds it. The highest priority wins; two claims of
 * the same priority keep the order they were made in.
 */
export type AppBannerKind = "realtime" | "offline" | "runtime" | "audit"

/**
 * Realtime > a page's offline banner > Runtime > Audit. The app's realtime
 * banner outranks the page's (and the chat's reconnect banner, which claims
 * the "offline" kind): they say the same thing, so the app's one speaks.
 */
export const APP_BANNER_PRIORITY: Record<AppBannerKind, number> = {
  realtime: 4,
  offline: 3,
  runtime: 2,
  // A workspace whose audit record needs a new segment (#5985): it stays
  // until an OWNER acts, so a passing outage may speak over it.
  audit: 1,
}

interface Claim {
  id: string
  kind: AppBannerKind
  order: number
}

interface QueueValue {
  claim: (id: string, kind: AppBannerKind) => void
  release: (id: string) => void
  winner: string | null
}

const Queue = React.createContext<QueueValue | null>(null)

/** Picks the claim that shows: highest priority, then the earliest claim. */
export function pickBanner(claims: readonly Claim[]): string | null {
  let best: Claim | null = null
  for (const c of claims) {
    if (
      !best ||
      APP_BANNER_PRIORITY[c.kind] > APP_BANNER_PRIORITY[best.kind] ||
      (APP_BANNER_PRIORITY[c.kind] === APP_BANNER_PRIORITY[best.kind] && c.order < best.order)
    ) {
      best = c
    }
  }
  return best?.id ?? null
}

export function AppBannerProvider({ children }: { children: React.ReactNode }) {
  const [claims, setClaims] = React.useState<Claim[]>([])
  const order = React.useRef(0)

  const claim = React.useCallback((id: string, kind: AppBannerKind) => {
    setClaims((prev) => {
      const existing = prev.find((c) => c.id === id)
      if (existing?.kind === kind) return prev
      const rest = prev.filter((c) => c.id !== id)
      return [...rest, { id, kind, order: existing?.order ?? order.current++ }]
    })
  }, [])

  const release = React.useCallback((id: string) => {
    setClaims((prev) => (prev.some((c) => c.id === id) ? prev.filter((c) => c.id !== id) : prev))
  }, [])

  const winner = pickBanner(claims)
  const value = React.useMemo(() => ({ claim, release, winner }), [claim, release, winner])
  return <Queue.Provider value={value}>{children}</Queue.Provider>
}

/**
 * Whether this banner may render now. Outside an AppBannerProvider (a unit
 * test, a public page) there is no queue, so a banner that wants to show does.
 */
export function useAppBannerSlot(kind: AppBannerKind, wanted: boolean): boolean {
  const queue = React.useContext(Queue)
  const id = React.useId()
  const claim = queue?.claim
  const release = queue?.release
  React.useLayoutEffect(() => {
    if (!claim || !release) return
    if (wanted) claim(id, kind)
    else release(id)
  }, [claim, release, id, kind, wanted])
  React.useLayoutEffect(() => {
    if (!release) return
    return () => release(id)
  }, [release, id])
  if (!queue) return wanted
  return wanted && queue.winner === id
}

/** `neutral`: the app is coping (Reconnecting…); not a warning colour. */
export type AppBannerTone = "warn" | "ok" | "info" | "neutral" | "bad"

/**
 * The banner's look in a page, without the app slot's inset (COM-03): a
 * page's own state, such as the Inbox's "two sources failed to load". `bad`
 * is an alert; the quiet tones are a status. At most one banner per page
 * (KIT-04).
 */
export function PageBanner({
  tone,
  icon: Icon,
  children,
  action,
  className,
  ...rest
}: {
  tone: AppBannerTone
  icon: LucideIcon
  children: React.ReactNode
  /** One button or link (Retry, Open settings). */
  action?: React.ReactNode
  className?: string
} & Omit<React.ComponentProps<"div">, "children">) {
  return (
    <div
      role={tone === "bad" ? "alert" : "status"}
      data-tone={tone}
      className={cn("page-banner", `page-banner-${tone}`, className)}
      {...rest}
    >
      <Icon className="size-4 shrink-0" aria-hidden />
      <span className="page-banner-text">{children}</span>
      <span className="page-banner-spacer" />
      {action}
    </div>
  )
}

/**
 * The one look of an app banner (v67 `.rt-banner`): tinted strip, icon, a
 * sentence whose first words are bold, then at most one action and an
 * optional ×. On a phone the action wraps under the text.
 */
export function AppBanner({
  tone,
  icon: Icon,
  children,
  action,
  onDismiss,
  live = "polite",
  className,
  ...rest
}: {
  tone: AppBannerTone
  icon: LucideIcon
  children: React.ReactNode
  /** One button or link (Retry now, How to fix, Release notes). */
  action?: React.ReactNode
  onDismiss?: () => void
  live?: "polite" | "off"
  className?: string
} & Omit<React.ComponentProps<"div">, "children">) {
  return (
    <div className="app-banner-slot">
      <div
        role="status"
        aria-live={live}
        aria-atomic="true"
        data-tone={tone}
        className={cn("page-banner", `page-banner-${tone}`, className)}
        {...rest}
      >
        <Icon className="size-4 shrink-0" aria-hidden />
        <span className="page-banner-text">{children}</span>
        <span className="page-banner-spacer" />
        {action}
        {onDismiss && (
          <Button variant="ghost" size="icon-sm" onClick={onDismiss} aria-label="Dismiss" className="page-banner-dismiss">
            <X className="size-3.5" />
          </Button>
        )}
      </div>
    </div>
  )
}
