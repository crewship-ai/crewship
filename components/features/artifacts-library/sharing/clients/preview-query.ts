import { queryOptions } from "@tanstack/react-query"
import { previewRelease, type AppPlace, type ClientChoice } from "@/lib/pages/client-links"

/** What clients would get with this choice. Share and the preview read the same answer. */
export const previewQuery = (at: AppPlace, version: number, choice: ClientChoice) => queryOptions({
  queryKey: ["artifact-client-preview", at.workspaceId, at.slug, version, choice], retry: false, gcTime: 0, staleTime: Infinity, refetchOnWindowFocus: false,
  queryFn: ({ signal }) => previewRelease(at, version, choice, signal),
})
