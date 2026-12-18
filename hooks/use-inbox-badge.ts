"use client"

import { inboxBadge } from "@/components/features/inbox/inbox-bell-new"
import type { BarMenuBadgeTone } from "@/components/layout/bar-menu"
import { useInbox } from "@/hooks/use-inbox"

export interface InboxBadge {
  count: number
  tone: BarMenuBadgeTone
  /** Read out with the count: "3 awaiting a decision" or "5 unread". */
  label: string
}

/**
 * The Inbox's one number, the same everywhere it shows (Harbor 4: badges
 * match). The top-bar bell counts the ACTIVE list — decisions waiting first,
 * else unread — and the sidebar row, the phone tab dot and the More tile used
 * to read the server's raw unread count instead, so with two decisions and
 * five unread updates the bell said 2 and the sidebar said 5. All four now read
 * the same list (one shared React Query entry with the bell) and the same rule
 * (`inboxBadge`).
 */
export function useInboxBadge(workspaceId: string | null | undefined): InboxBadge {
  // Polls every 30 s as well: when the WebSocket gives up for good the badge is the only sign a decision waits.
  const { items, decisionCount, unreadCount } = useInbox(workspaceId, "active", { poll: true })
  // The server's counts, exact past the first page; the page only stands in for a server without them.
  const { count, tone } = workspaceId ? inboxBadge(items, { decisionCount, unreadCount }) : { count: 0, tone: "active" as const }
  const label = tone === "urgent" ? `${count} awaiting a decision` : `${count} unread`
  return { count, tone, label }
}
