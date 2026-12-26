"use client"
import { useMutation, useQuery, useQueryClient, type UseMutationResult, type UseQueryResult } from "@tanstack/react-query"
import { uncertainWrite } from "@/lib/uncertain-write"
import { useSessionSafe } from "@/hooks/use-auth"
import {
  createArtifactComment, fetchArtifactAvailability, fetchArtifactProject, restoreArtifactVersion, shareArtifactVersion, type ShareArtifactBody,
  type ArtifactAvailability, ArtifactRequestError,
} from "./client"
import type { ArtifactComment, ArtifactProjectSnapshot, CreateArtifactCommentBody } from "./types"

/**
 * Every key carries the workspace and the signed-in user, so a cached snapshot
 * of one identity is never served to another after a sign-in switch.
 */
const ROOT = "artifact-project"
const useUserKey = () => useSessionSafe().data?.user.id ?? ""

export const artifactProjectKeys = {
  availability: (workspaceId: string, userId: string) => [ROOT, "availability", workspaceId, userId] as const,
  snapshots: (workspaceId: string, userId: string, slug: string) => [ROOT, "snapshot", workspaceId, userId, slug] as const,
  snapshot: (workspaceId: string, userId: string, slug: string, version?: number) => [ROOT, "snapshot", workspaceId, userId, slug, version ?? "latest"] as const,
}

const OFF: ArtifactAvailability = { enabled: false, dashboards: false }

/** What the server serves in this workspace. All off while loading, on error or without a workspace: a surface appears only once the server says it works. */
export function useArtifactAvailability(workspaceId: string | null | undefined): ArtifactAvailability {
  const userId = useUserKey()
  const query = useQuery({
    queryKey: artifactProjectKeys.availability(workspaceId ?? "", userId),
    enabled: Boolean(workspaceId),
    queryFn: ({ signal }) => fetchArtifactAvailability(workspaceId!, signal),
    staleTime: 60_000, retry: false,
  })
  return (workspaceId && query.data) || OFF
}

export function useArtifactProjectsAvailable(workspaceId: string | null | undefined): boolean {
  return useArtifactAvailability(workspaceId).enabled
}

export function useArtifactProjectSnapshot(workspaceId: string, slug: string | null, version?: number): UseQueryResult<ArtifactProjectSnapshot, ArtifactRequestError> {
  const userId = useUserKey()
  return useQuery<ArtifactProjectSnapshot, ArtifactRequestError>({
    queryKey: artifactProjectKeys.snapshot(workspaceId, userId, slug ?? "", version),
    enabled: Boolean(workspaceId && slug),
    queryFn: async ({ signal, client, queryKey }) => {
      try {
        return await fetchArtifactProject(workspaceId, slug!, version, signal)
      } catch (error) {
        if (!signal.aborted && error instanceof ArtifactRequestError && [401, 403, 404].includes(error.status)) {
          // A later transient error replaces the refusal in Query. Erase the
          // cached content now so it cannot return until a fresh read succeeds.
          client.getQueryCache().find({ queryKey, exact: true })?.setState({ data: undefined })
        }
        throw error
      }
    },
    retry: false, gcTime: 30_000,
    // The agent publishes new versions and answers comments while the card is open; a pinned version never changes,
    // but the right to read it may end.
    refetchInterval: 5_000,
    refetchIntervalInBackground: false,
  })
}

type VersionBody = { base_version: number; version: number }

export function useArtifactProjectMutations(workspaceId: string, slug: string): {
  restore: UseMutationResult<{ version: number; actor?: string }, ArtifactRequestError, VersionBody>
  share: UseMutationResult<{ shared_version: number; url?: string }, ArtifactRequestError, ShareArtifactBody>
  comment: UseMutationResult<ArtifactComment, ArtifactRequestError, CreateArtifactCommentBody>
} {
  const client = useQueryClient()
  const userId = useUserKey()
  // A conflict keeps the snapshot for review until the person reloads.
  const onSuccess = () => client.invalidateQueries({ queryKey: artifactProjectKeys.snapshots(workspaceId, userId, slug) })
  const restore = useMutation<{ version: number; actor?: string }, ArtifactRequestError, VersionBody>({ mutationFn: body => restoreArtifactVersion(workspaceId, slug, body), onSuccess })
  const share = useMutation<{ shared_version: number; url?: string }, ArtifactRequestError, ShareArtifactBody>({
    mutationFn: body => shareArtifactVersion(workspaceId, slug, body),
    // The same project may be open under its slug and under @<page id>; both must show what readers now see.
    onSettled: (_data, error) => {
      if (error && !uncertainWrite(error)) return
      return Promise.all([
        client.invalidateQueries({ queryKey: [ROOT, "snapshot", workspaceId, userId] }),
        client.invalidateQueries({ queryKey: ["pages", workspaceId] }),
      ])
    },
  })
  const comment = useMutation<ArtifactComment, ArtifactRequestError, CreateArtifactCommentBody>({ mutationFn: body => createArtifactComment(workspaceId, slug, body), onSuccess })
  return { restore, share, comment }
}
