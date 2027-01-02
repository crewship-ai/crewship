import { changedSince } from "@/hooks/use-late-edits"

// The bar saves a sparse PATCH. Keep only later edits, including the other
// half of a picker value when two people have the same kind or display name.
export function remainingEdits(sent: Record<string, unknown>, now: Record<string, unknown>) {
  const keep = new Set(changedSince(sent, now))
  for (const [id, companion] of [["assignee_id", "assignee_type"], ["owner_user_id", "owner_name"], ["lead_id", "lead_type"]]) {
    if (keep.has(id) || keep.has(companion)) {
      keep.add(id)
      keep.add(companion)
    }
  }
  return Object.fromEntries(Object.entries(now).filter(([key]) => keep.has(key)))
}
