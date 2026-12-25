import { Button } from "@/components/ui/button"
import type { CommentCopies } from "@/lib/artifact-drafts"
import type { CommentDraft } from "@/hooks/use-comment-draft"
import { cn } from "@/lib/utils"

export function CommentCopyPicker({ copies, choose, className }: {
  copies: CommentCopies
  choose: (which: keyof CommentCopies) => void
  className?: string
}) {
  return <section aria-label="Recovered comment drafts" className={cn("grid min-w-0 gap-3 text-sm", className)}>
    <div>
      <h3 className="font-semibold">Two drafts found</h3>
      <p className="mt-1 text-xs text-muted-foreground">Choose one to edit or copy the text. Both originals will stay in this browser.</p>
    </div>
    {(["local", "database"] as const).map((which, index) => <div key={which} className="grid min-w-0 gap-2 rounded-lg border bg-card p-3">
      <textarea readOnly aria-label={`Copy ${index + 1}`} rows={3} value={copies[which]}
        className="w-full resize-y rounded bg-transparent text-sm leading-relaxed focus-visible:outline-ring" />
      <Button type="button" size="sm" variant="outline" className="justify-self-start coarse:min-h-[44px]" onClick={() => choose(which)}>
        Use copy {index + 1}
      </Button>
    </div>)}
  </section>
}

/** Why a comment field is locked or not stored, and what the person can do about it. */
export function CommentDraftNotice({ draft, className }: { draft: CommentDraft; className?: string }) {
  if (draft.copies) return <CommentCopyPicker copies={draft.copies} choose={draft.choose} className={className} />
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
