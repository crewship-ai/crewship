import { Button } from "@/components/ui/button"

/**
 * Under a message whose answer was lost: it may or may not have been saved, so
 * it is never sent again by itself. The person decides whether to take it back.
 */
export function UnconfirmedNote({ onTakeBack }: { onTakeBack: () => void }) {
  return (
    <div data-testid="unconfirmed-note" role="status" className="flex flex-wrap items-center justify-end gap-2 self-end text-label text-muted-foreground">
      <span title="The connection was lost before the server answered. Check the chat before you send it again.">Not confirmed</span>
      <Button variant="outline" size="xs" onClick={onTakeBack}>Move to message box</Button>
    </div>
  )
}
