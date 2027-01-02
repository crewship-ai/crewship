"use client"

import { useQueryClient } from "@tanstack/react-query"

/**
 * What Try again does when the catalog failed: it reads the catalog again, and
 * asks again whether the open artifact may be read (useArtifactAccess) instead
 * of keeping the last answer, which may be from before the person was removed.
 */
export function useTryAgain(workspaceId: string, refresh: () => void): () => void {
  const queries = useQueryClient()
  return () => { void queries.invalidateQueries({ queryKey: ["artifact-access", workspaceId] }); refresh() }
}
