import { useEffect, useState } from "react"
import type { HeldSend } from "@/hooks/use-chat"

/** Access is often only being read again: shorter than this, nothing is said. */
export const HELD_NOTICE_MS = 3_000

/**
 * Messages the server never confirmed, in a chat their author may not write in
 * now. Nothing goes out and there is no message box, so they are shown here.
 */
export function HeldSends({ sends = [] }: { sends?: HeldSend[] }) {
  const waiting = sends.length > 0
  const [due, setDue] = useState(false)
  useEffect(() => {
    if (!waiting) return
    const timer = setTimeout(() => setDue(true), HELD_NOTICE_MS)
    return () => { clearTimeout(timer); setDue(false) }
  }, [waiting])
  if (!waiting || !due) return null
  const hidden = sends.filter((send) => !send.onScreen)
  return (
    <div data-testid="held-sends" role="status" className="flex flex-col gap-2 border-t px-4 py-3 text-label text-muted-foreground">
      <p>{sends.length === 1 ? "Your last message is not confirmed as sent." : `${sends.length} of your messages are not confirmed as sent.`} You cannot write in this chat right now. Your text is kept until you can.</p>
      {hidden.length > 0 && <ul className="flex max-h-40 flex-col gap-1 overflow-y-auto">
        {hidden.map((send) => <li key={send.id} className="whitespace-pre-wrap break-words rounded-md bg-muted px-2 py-1 text-foreground">{send.content}</li>)}
      </ul>}
    </div>
  )
}
