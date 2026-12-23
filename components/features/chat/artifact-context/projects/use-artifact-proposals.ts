"use client"

import { useQuery } from "@tanstack/react-query"
import { useSessionSafe } from "@/hooks/use-auth"
import type { Proposals } from "@/lib/pages/artifact-proposals"
import { fetchProposals } from "./client"

/** Reads with the data of the App, so whatever reads that again also reads this. */
export function useArtifactProposals({ workspaceId, pageId, codeVersion, enabled }: { workspaceId: string; pageId: string; codeVersion: number; enabled: boolean }): Proposals | null {
  const user = useSessionSafe()?.data?.user?.id ?? ""
  const on = enabled && Boolean(user && workspaceId && pageId)
  const { data, error } = useQuery<Proposals>({
    queryKey: ["artifact-dashboard-data", "proposals", user, workspaceId, pageId, codeVersion], enabled: on, retry: false, gcTime: 0, staleTime: 0,
    // Most readers have nothing here and never will while they only read.
    refetchInterval: query => query.state.data?.canDecide || query.state.data?.proposals.length ? 10_000 : false, refetchIntervalInBackground: false,
    queryFn: ({ signal }) => fetchProposals(workspaceId, `@${pageId}`, codeVersion, signal),
  })
  return on && !error && data ? data : null
}
