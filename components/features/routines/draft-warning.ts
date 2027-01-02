import { toast } from "@/lib/toast"
import type { RoutineDraft } from "@/lib/routine-drafts"

/** Says right after a save that the draft could not be published as it is. */
export function warnAboutDraft(draft: Pick<RoutineDraft, "warning">) {
  if (draft.warning) toast.warning("The draft is saved, but it cannot be published yet", { description: draft.warning })
}
