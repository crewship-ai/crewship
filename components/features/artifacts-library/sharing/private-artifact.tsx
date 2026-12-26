"use client"

import type { ReactNode } from "react"
import { useQuery } from "@tanstack/react-query"
import { useSessionSafe } from "@/hooks/use-auth"
import { apiFetch } from "@/lib/api-fetch"

/**
 * Whether the artifact is private now, also one with a version marked as shared: nobody else opens that until a
 * version is shared again. `known` is false when the server did not say.
 */
export function usePrivateArtifact(workspaceId: string, slug: string): { isPrivate: boolean; known: boolean; asking: boolean } {
  const userId = useSessionSafe()?.data?.user?.id ?? ""
  const query = useQuery({
    // Under "pages", which sharing a version reads again.
    queryKey: ["pages", workspaceId, "private-audience", userId, slug],
    retry: false, gcTime: 0,
    queryFn: async ({ signal }) => {
      const response = await apiFetch(`/api/v1/pages/${encodeURIComponent(slug)}?${new URLSearchParams({ workspace_id: workspaceId })}`, { signal })
      const page: unknown = response?.ok ? await response.json() : null
      const value = page && typeof page === "object" && "private_audience" in page ? page.private_audience : null
      return typeof value === "boolean" ? value : null
    },
  })
  const value = query.isError ? null : query.data ?? null
  return { isPrivate: value === true, known: value !== null, asking: query.isPending }
}

/** Shows Share for the version already marked as shared, once the server says that the artifact is private: only sharing again opens it to others. */
export function WhilePrivate({ workspaceId, slug, children }: { workspaceId: string; slug: string; children: ReactNode }) {
  return usePrivateArtifact(workspaceId, slug).isPrivate ? children : null
}
