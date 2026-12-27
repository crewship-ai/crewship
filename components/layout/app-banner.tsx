"use client"

import * as React from "react"
import { X } from "lucide-react"
import type { LucideIcon } from "lucide-react"

import { cn } from "@/lib/utils"
import { Button } from "@/components/ui/button"
import type { AppBannerTone } from "@/components/layout/app-banners"
import { textOf, useShortNotice } from "@/components/layout/short-room-notices"

// Apart from the queue in app-banners.tsx: the error pages import that one, and
// they are part of every page, the sign-in too.

/**
 * The one look of an app banner (v67 `.rt-banner`): tinted strip, icon, a
 * sentence whose first words are bold, then at most one action and an
 * optional ×. On a phone the action wraps under the text. Around a chat with
 * little room it is one line (short-room-notices.tsx).
 */
export function AppBanner({
  tone,
  icon: Icon,
  children,
  action,
  onDismiss,
  live = "polite",
  leads = false,
  first = false,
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
  /** Without its cause solved no agent runs: beside a chat with little room it speaks before the chat's own notice. */
  leads?: boolean
  /** It came with its source's first answer (useFirstAnswer), so it is no news to somebody who opens a chat. */
  first?: boolean
  className?: string
} & Omit<React.ComponentProps<"div">, "children">) {
  const { closed, covered, line, toggle } = useShortNotice({ kind: "banner", leads, first, quiet: tone === "neutral", name: textOf(children) })
  if (covered) return null
  return (
    <div className={cn("app-banner-slot", toggle && "flex items-start gap-1", closed && "items-center pt-1!")} {...line}>
      <div
        role="status"
        aria-live={live}
        aria-atomic="true"
        data-tone={tone}
        className={cn("page-banner", `page-banner-${tone}`, toggle && "min-w-0 flex-1", closed && "flex-nowrap! py-1.5!", className)}
        {...rest}
      >
        <Icon className="size-4 shrink-0" aria-hidden />
        <span className={cn("page-banner-text", closed && "truncate")}>{children}</span>
        <span className="page-banner-spacer" />
        {!closed && action}
        {!closed && onDismiss && (
          <Button variant="ghost" size="icon-sm" onClick={onDismiss} aria-label="Dismiss" className="page-banner-dismiss">
            <X className="size-3.5" />
          </Button>
        )}
      </div>
      {toggle}
    </div>
  )
}
