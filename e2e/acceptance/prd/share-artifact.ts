import type { APIRequestContext, APIResponse } from "@playwright/test"

/** Shares a version the way a person does: a private artifact first says who gets in, and that list is confirmed. */
export async function shareArtifact(api: APIRequestContext, workspaceId: string, slug: string, base: number, version: number): Promise<APIResponse> {
  const url = `/api/v1/pages/${encodeURIComponent(slug)}/artifact/share?${new URLSearchParams({ workspace_id: workspaceId })}`
  const data = { base_version: base, version }
  const read = await api.post(url, { data: { ...data, dry_run: true } })
  if (!read.ok()) return read
  const list = (await read.json()) as { ends_private: boolean; review_token?: string }
  return api.post(url, { data: list.ends_private ? { ...data, confirm: true, review_token: list.review_token } : data })
}
