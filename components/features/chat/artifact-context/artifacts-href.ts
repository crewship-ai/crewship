/** One saved item's own address in Artifacts, opened in the workspace it belongs to. */
export function artifactsItemHref(workspaceId: string | null, pageId: string): string {
  return `/artifacts/${encodeURIComponent(pageId)}${workspaceId ? `?${new URLSearchParams({ workspace_id: workspaceId })}` : ""}`
}

/**
 * A saved item addressed by its Pages reference: `@<id>` opens at its ID
 * address, a slug at `/artifacts?item=<slug>`, which moves to the ID once the
 * slug resolves.
 */
export function artifactsRefHref(workspaceId: string | null | undefined, reference: string): string {
  if (reference.startsWith("@")) return artifactsItemHref(workspaceId ?? null, reference.slice(1))
  const query = new URLSearchParams({ item: reference })
  if (workspaceId) query.set("workspace_id", workspaceId)
  return `/artifacts?${query}`
}

/**
 * The editor of a saved item inside its Artifacts frame, `/artifacts/<id>?edit=1`:
 * the App source editor or the panel editor, with the permission checks they
 * always had.
 */
export function artifactsEditHref(workspaceId: string, pageId: string): string {
  return `/artifacts/${encodeURIComponent(pageId)}?${new URLSearchParams({ workspace_id: workspaceId, edit: "1" })}`
}
