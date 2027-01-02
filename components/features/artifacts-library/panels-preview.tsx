"use client"

import { useQuery } from "@tanstack/react-query"
import type { ReactNode } from "react"
import { PanelRenderer } from "@/components/features/pages/panels"
import { PanelLookProvider } from "@/components/features/pages/panels/panel-look"
import { spanClass } from "@/components/features/pages/page-view"
import { normalizePage, toPageView } from "@/hooks/use-pages"
import { useRealtimeEventSafe } from "@/hooks/use-realtime"
import { apiFetch } from "@/lib/api-fetch"
import { cn } from "@/lib/utils"

/** More than this is below the edge of the card. */
const SHOWN = 6
const RECHECK_MS = 60_000

/**
 * The first panels of a Page inside a card, scaled down, with the values its
 * reader would see on opening it. It asks the same address as the Page, so
 * access is decided there; without an answer the card keeps the kind's drawing.
 * No actions provider is mounted, so nothing here can become a button.
 */
export default function PanelsPreview({ workspaceId, pageRef, revision, fallback }: { workspaceId: string; pageRef: string; revision?: string; fallback: ReactNode }) {
  const query = useQuery({
    queryKey: ["panels-preview", workspaceId, pageRef, revision ?? ""],
    queryFn: async ({ signal }) => {
      const response = await apiFetch(`/api/v1/pages/${encodeURIComponent(pageRef)}?${new URLSearchParams({ workspace_id: workspaceId })}`, { signal })
      if (!response.ok) throw new Error(`panels preview: ${response.status}`)
      const page = normalizePage(await response.json())
      return page ? toPageView(page) : null
    },
    retry: false,
    // Like every preview: nothing outlives the card that shows it.
    gcTime: 0,
    staleTime: 0,
    refetchOnWindowFocus: "always",
    refetchInterval: RECHECK_MS,
  })
  const { refetch } = query
  useRealtimeEventSafe("page.access_recheck", event => {
    const id = event.payload.page_id
    if (id === undefined || !pageRef.startsWith("@") || pageRef === `@${id}`) void refetch()
  })
  useRealtimeEventSafe("realtime.reconnected", () => void refetch())
  const panels = query.isError ? [] : (query.data?.panels ?? []).slice(0, SHOWN)
  if (panels.length === 0) return fallback
  // Laid out at four times the card's width and scaled back, so the page keeps its desktop look.
  return <div inert data-panels-preview="" className="pointer-events-none absolute left-0 top-0 h-[400%] w-[400%] origin-top-left scale-25 overflow-hidden bg-background p-10 text-left">
    <PanelLookProvider value="page">
      <div className="grid grid-cols-1 gap-x-12 gap-y-10 md:grid-cols-12">
        {panels.map(panel => <div key={panel.spec.id} className={cn("@container/panel min-w-0 self-start", spanClass(panel.spec.span))}>
          <PanelRenderer panel={panel.spec} data={panel.snapshot} />
        </div>)}
      </div>
    </PanelLookProvider>
  </div>
}
