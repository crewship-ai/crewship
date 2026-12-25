import { Button } from "@/components/ui/button"
import type { CommentDraft } from "@/hooks/use-comment-draft"
import { cn } from "@/lib/utils"

/** Why a comment field is locked or not stored, and what the person can do about it. */
export function CommentDraftNotice({ draft, className }: { draft: CommentDraft; className?: string }) {
  if (draft.status === "revoked") return <p role="alert" className={cn("text-sm", className)}>Page read access was removed. The local draft has been deleted where this browser could reach it.</p>
  if (draft.status === "unsaved") return <p role="status" className={cn("text-xs text-muted-foreground", className)}>Not saved in this browser: this text is gone when you close or leave this page. Your stored drafts stay as they were.</p>
  if (draft.status !== "failed") return null
  return <div role="alert" className={cn("grid gap-2 text-sm", className)}>
    <p>You can&apos;t write a comment here yet: this browser did not open its stored drafts. Crewship did not change them.</p>
    <div className="flex flex-wrap gap-2">
      <Button type="button" size="sm" variant="outline" className="coarse:min-h-[44px]" onClick={draft.retry}>Try again</Button>
      <Button type="button" size="sm" variant="ghost" className="coarse:min-h-[44px]" onClick={draft.writeWithoutSaving}>Write without saving here</Button>
    </div>
  </div>
}
