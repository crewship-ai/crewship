import { apiFetch } from "@/lib/api-fetch"

// Only for resources whose detail GET and DELETE share the same scoped URL.
// A missing resource may also mean lost access. Never replay a destructive write.
export async function deleteResult(url: string) {
  const response = await apiFetch(url, { method: "DELETE" }).catch(() => null)
  if (response?.ok) return { kind: "deleted" } as const
  if (response?.status === 404) return { kind: "unavailable" } as const
  if (response && response.status >= 400 && response.status < 500 && response.status !== 408) {
    return { kind: "refused", response } as const
  }
  const check = await apiFetch(url, { method: "GET", cache: "no-store" }).catch(() => null)
  return { kind: check?.status === 404 ? "unavailable" : "unknown" } as const
}
