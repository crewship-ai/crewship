"use client"

import { WifiOff } from "lucide-react"
import { Button } from "@/components/ui/button"
import { realtimeOutage, useAnnouncedOutage } from "@/components/layout/realtime-outage"
import { useAppBannerSlot } from "@/components/layout/app-banners"
import type { WSReason } from "@/hooks/use-websocket"

/**
 * The connection is lost (state "Spojení ztraceno"): one bar above the
 * composer, "Connection lost. Reconnecting…" and Retry now. It replaces
 * ReconnectBanner under v5 and goes away by itself when the socket is back.
 * Like the banner it waits out the first seconds of a drop, so a blip shows
 * nothing.
 */
export function V5ConnectionLostBar({ onRetry }: { onRetry?: () => void }) {
  return (
    <div role="status" aria-live="polite" data-testid="v5-connection-lost"
      className="flex items-center gap-2 rounded-lg border border-warn/30 bg-chip-warn-bg px-3 py-1.5 text-label text-chip-warn-fg">
      <WifiOff className="size-3.5 shrink-0" aria-hidden="true" />
      <span className="min-w-0 flex-1">Connection lost. Reconnecting…</span>
      {onRetry && <Button size="sm" variant="outline" className="h-7 px-2 coarse:min-h-[44px]" onClick={onRetry}>Retry now</Button>}
    </div>
  )
}

/** The bar, shown from the socket state after the grace period. */
export function V5ConnectionLost({ status, reason = null, onRetry }: { status: string; reason?: WSReason | null; onRetry?: () => void }) {
  const outage = useAnnouncedOutage(realtimeOutage(status, reason))
  // Joins the app banner queue the way ReconnectBanner does: when the app's own
  // realtime banner already says this, the thread does not say it twice.
  const slot = useAppBannerSlot("offline", outage !== null)
  if (!outage || !slot) return null
  return <V5ConnectionLostBar onRetry={onRetry} />
}
