"use client"

import { type ReactNode, useId, useSyncExternalStore } from "react"
import { Lock } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover"
import { DOCS_URL } from "@/lib/crewship-links"
import { cn } from "@/lib/utils"

export const PRIVATE_CHAT_DOCS_URL = `${DOCS_URL}/guides/chat-sessions#what-a-private-chat-keeps-apart`
const TITLE = "Who can see this chat"

const keyOf = (userId: string) => `crewship.privateChatExplained.v1.${userId}`
/** Read in this visit, also where the browser keeps nothing. */
const read = new Set<string>()
const listeners = new Set<() => void>()
function subscribe(listener: () => void) {
  listeners.add(listener)
  window.addEventListener("storage", listener)
  return () => { listeners.delete(listener); window.removeEventListener("storage", listener) }
}
function explained(userId: string): boolean {
  if (read.has(userId)) return true
  try { return localStorage.getItem(keyOf(userId)) === "1" } catch { return false }
}
function markExplained(userId: string) {
  read.add(userId)
  try { localStorage.setItem(keyOf(userId), "1") } catch { /* Not kept: it is said again on the next visit. */ }
  listeners.forEach(listener => listener())
}

/** `byWhom`: also read by somebody else than the person whose chat it is. */
function Explanation({ byWhom = false }: { byWhom?: boolean }) {
  return <>
    {byWhom && <p>This chat belongs to the person who started it.</p>}
    <p>Other workspace members can’t open this private chat unless they’re an owner, admin or manager. Crewship logs access through these roles.</p>
    <p>The agent shares files with other runs of its crew. Even runs started by someone else may read those files and use them in replies. Don’t share anything the crew must keep separate.</p>
  </>
}
const LearnMore = () => <a href={PRIVATE_CHAT_DOCS_URL} target="_blank" rel="noopener noreferrer" className="inline-flex items-center underline underline-offset-2 coarse:min-h-[44px]">Learn more<span className="sr-only"> about private chats (opens in a new tab)</span></a>

/**
 * Said to each person once in this browser, above the message box of a private chat with an agent, until they press
 * Got it. It holds nothing back: what is written stays, and a message can be sent.
 */
export function PrivateChatNote({ userId, className }: { userId: string | null; className?: string }) {
  const title = useId()
  const known = useSyncExternalStore(subscribe, () => !userId || explained(userId), () => true)
  if (known || !userId) return null
  return <section aria-labelledby={title} data-testid="private-chat-note" className={cn("flex flex-col gap-2 rounded-lg border border-border bg-card p-3 text-label text-foreground", className)}>
    <h2 id={title} className="flex items-center gap-1.5 font-semibold"><Lock aria-hidden className="size-3.5 shrink-0" />{TITLE}</h2>
    <Explanation />
    <div className="flex items-center gap-4">
      <Button type="button" size="sm" className="coarse:min-h-[44px]" onClick={event => {
        // Pressed from the keyboard, the message box is next; a tap must not bring up a phone's keyboard.
        const next = event.detail === 0 ? document.querySelector<HTMLElement>("[data-chat-composer-input], #v5-new-chat-composer") : null
        markExplained(userId)
        next?.focus()
      }}>Got it</Button>
      <LearnMore />
    </div>
  </section>
}

/** What marks a chat as private; pressed, it says the same again at any time. In a low window it scrolls: the note is
 *  hidden there, so all of this text must be within reach. */
export function PrivateChatInfo({ label, className, children, ...rest }: { label: string; className?: string; children: ReactNode; "data-testid"?: string }) {
  const title = useId()
  return <Popover>
    <PopoverTrigger asChild><button type="button" aria-label={label} className={className} {...rest}>{children}</button></PopoverTrigger>
    <PopoverContent align="start" aria-labelledby={title} className="flex max-h-(--radix-popover-content-available-height) w-80 max-w-[calc(100vw-2rem)] flex-col gap-2 overflow-y-auto p-4 text-label">
      <h2 id={title} className="font-semibold">{TITLE}</h2>
      <Explanation byWhom />
      <LearnMore />
    </PopoverContent>
  </Popover>
}
