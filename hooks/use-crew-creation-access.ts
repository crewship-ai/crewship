"use client"

import { useQuery } from "@tanstack/react-query"

import { useAbilities } from "@/hooks/use-abilities"
import { useAccessMode } from "@/hooks/use-access-mode"
import { useAuth } from "@/hooks/use-auth"
import { apiFetch } from "@/lib/api-fetch"
import { requireApiPathSegment } from "@/lib/api-path-segment"
import { isManagerTier } from "@/lib/permissions/tiers"

export interface CrewCreationAccess {
  /** POST /crews, and building a crew's image: the workspace role decides. */
  canCreateCrew: boolean
  /** POST /agents into the given crew: a crew role can raise the workspace role there. */
  canCreateAgent: boolean
  /** Not known yet; both answers are false until it is. */
  loading: boolean
}

/**
 * Whether to offer New crew and New agent. A hint only: the server checks
 * every request. A Member who is a manager of one crew may add agents to that
 * crew, so their own row in the crew's member list is read too.
 */
export function useCrewCreationAccess(workspaceId: string, crewId: string | null | undefined): CrewCreationAccess {
  const { session, status } = useAuth()
  const { role, loading: roleLoading } = useAbilities()
  const mode = useAccessMode()
  const userId = session?.user.id
  const trusted = status === "authenticated" && !roleLoading && mode === "trusted"
  const canCreateCrew = trusted && isManagerTier(role)
  const askCrew = trusted && !!role && !canCreateCrew && !!userId && !!workspaceId && !!crewId
  const own = useQuery({
    queryKey: ["crew-own-role", workspaceId, crewId, userId],
    enabled: askCrew,
    retry: false,
    staleTime: 30_000,
    queryFn: async ({ signal }) => {
      const res = await apiFetch(`/api/v1/crews/${requireApiPathSegment(crewId!)}/members?workspace_id=${encodeURIComponent(workspaceId)}`, { signal })
      if (!res.ok) throw new Error("Crew role unavailable")
      const rows: unknown = await res.json()
      if (!Array.isArray(rows)) throw new Error("Crew role unavailable")
      return (rows as { user_id?: string; role?: string | null }[]).find((m) => m.user_id === userId)?.role ?? null
    },
  })
  return {
    canCreateCrew,
    canCreateAgent: canCreateCrew || (askCrew && own.isSuccess && isManagerTier(own.data)),
    loading: status === "loading" || roleLoading || mode === "loading" || (askCrew && own.isPending),
  }
}
