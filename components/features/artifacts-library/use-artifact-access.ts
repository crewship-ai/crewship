"use client"

import { useQuery } from "@tanstack/react-query"
import { useSessionSafe } from "@/hooks/use-auth"
import { apiFetch } from "@/lib/api-fetch"
import type { FrameAccess } from "./frame"

export type ArtifactAccessProbe = FrameAccess | "loading" | "unknown" | "chatfile"

/**
 * Why an address the library does not list cannot open: signed out, no
 * access (403) or nothing there (404). One read of the Page's metadata, only
 * for an address the catalog did not have; it never fetches content. A
 * readable answer means the catalog is behind (a just-made artifact), not a
 * gate, except for a file attached to a chat: the library never lists those.
 * When the catalog itself failed (`catalogFailed`), it is not behind: the
 * answer is then "ok" and the library reports its own failure.
 */
export function useArtifactAccess(workspaceId: string, reference: string | null, enabled: boolean, catalogFailed = false): ArtifactAccessProbe {
  const session = useSessionSafe()
  const signedOut = session?.status === "unauthenticated"
  const probe = useQuery({
    queryKey: ["artifact-access", workspaceId, reference],
    enabled: enabled && !signedOut && Boolean(reference),
    retry: false,
    gcTime: 0,
    queryFn: async ({ signal }) => {
      const response = await apiFetch(`/api/v1/pages/${encodeURIComponent(reference!)}?${new URLSearchParams({ workspace_id: workspaceId })}`, { signal, cache: "no-store" })
      if (!response.ok) return { status: response.status, chatFile: false }
      const page = await response.json().catch(() => null) as { slug?: unknown } | null
      return { status: response.status, chatFile: typeof page?.slug === "string" && page.slug.startsWith("chat-") }
    },
  })
  if (!enabled) return "ok"
  if (signedOut) return "signedout"
  if (probe.isLoading) return "loading"
  const status = probe.data?.status
  if (status === 401) return "signedout"
  if (status === 403) return "denied"
  if (status === 404) return "missing"
  if (probe.data?.chatFile) return "chatfile"
  if (status !== undefined && status >= 200 && status < 300) return catalogFailed ? "ok" : "loading"
  return "unknown"
}
