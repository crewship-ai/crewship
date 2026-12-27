"use client"

import { Children, isValidElement, useId, useLayoutEffect, useState, useSyncExternalStore, type ReactNode, type RefObject } from "react"
import { ChevronDown } from "lucide-react"
import { create } from "zustand"
import { Button } from "@/components/ui/button"
import { matchesLayoutBand, watchLayoutBands } from "@/hooks/use-layout-breakpoint"
import { cn } from "@/lib/utils"

/**
 * Notices around a chat with little room (a low window, a phone while a
 * message is written). The app banner and the block above the message box
 * together left no room for the messages, so there they share ONE line and a
 * button that opens everything. A notice alone gets smaller only when the
 * newest turn would not fit whole beside it.
 *
 * What keeps the agent from answering is never lost: it speaks before a
 * banner that stops nothing, a notice that arrives once the chat has loaded
 * opens the line, and the button's name says what the line leaves out. What
 * the chat loaded with starts closed, so its messages are seen first. Writing
 * a message closes the line.
 * With enough room every notice looks as it always did.
 */
export interface Notice {
  kind: "banner" | "block"
  /** A banner without whose cause no agent runs (Docker): it speaks before the chat's own notice. */
  leads?: boolean
  /** The app is coping by itself (Reconnecting…): arriving does not open the line. */
  quiet?: boolean
  /** It is what its source said first (useFirstAnswer): part of loading, not news. */
  first?: boolean
  /** Said in the button's name when another notice has the line. */
  name: string
  /** What the block says. When it changes (a message was kept), that is news too. */
  text?: string
}
interface ShortNotices {
  /** Open chats; without one the app banner never gets smaller. */
  chats: number
  /** The open chat has read its history and whether its agent can run. Until then no notice is news. */
  loaded: boolean
  /** On screen now: at most one app banner and the chat's own block. */
  notices: (Notice & { id: string })[]
  /** Beside the one notice there was no room for the newest turn. Kept until the room or the chat changes, so nothing jumps while an answer grows. */
  tight: boolean
  open: boolean
}

export const useShortNotices = create<ShortNotices>()(() => ({ chats: 0, loaded: false, notices: [], tight: false, open: false }))
export const closeShortNotices = () => { if (useShortNotices.getState().open) useShortNotices.setState({ open: false }) }

/** The words of a notice, for a name or a comparison. */
export function textOf(node: ReactNode): string {
  const read = (part: ReactNode): string => Children.toArray(part).map((child) =>
    isValidElement<{ children?: ReactNode }>(child) ? ` ${read(child.props.children)} ` : String(child)).join("")
  return read(node).replace(/\s+/g, " ").trim()
}

/** Who has the line: what stops every agent, then what stops this one, then the rest. */
const rank = (notice: Notice) => notice.kind === "block" ? 1 : notice.leads ? 2 : 0
const speaker = (notices: ShortNotices["notices"]) => notices.reduce<ShortNotices["notices"][number] | null>((best, n) => !best || rank(n) > rank(best) ? n : best, null)

/** On a line that shares: focus there must not take the line away (it ends `data-typing`). */
const LINE = "data-short-notices"
/** On every notice that can share the line, also with enough room. */
const NOTICE = "data-room-notice"
const TOGGLE = "data-short-notices-toggle"

/** The focus is on a control of the line, or was when that control went away. */
let lineHadFocus = false

const readShort = () => matchesLayoutBand("low")
  || (matchesLayoutBand("phone") && (document.documentElement.hasAttribute("data-typing") || !!document.activeElement?.closest(`[${LINE}]`)))

function subscribeShort(changed: () => void) {
  const unwatch = watchLayoutBands(["low", "phone"], changed)
  const typing = new MutationObserver(changed)
  typing.observe(document.documentElement, { attributes: true, attributeFilter: ["data-typing"] })
  // Between two controls of the line the focus is nowhere for a moment: look once it settled.
  const settled = (event: FocusEvent) => {
    const left = event.target as Element
    window.setTimeout(() => {
      if (left.isConnected && !document.activeElement?.closest(`[${LINE}]`)) lineHadFocus = false
      changed()
    }, 0)
  }
  const focused = (event: FocusEvent) => { lineHadFocus = !!(event.target as Element).closest?.(`[${LINE}]`) }
  document.addEventListener("focusin", focused)
  document.addEventListener("focusout", settled)
  return () => {
    unwatch()
    typing.disconnect()
    document.removeEventListener("focusin", focused)
    document.removeEventListener("focusout", settled)
  }
}

const useShortRoom = () => useSyncExternalStore(subscribeShort, readShort, () => false)

/** A control of the line went away with the focus on it (the notices changed, the window turned): the nearest one gets it. */
function keepFocus() {
  if (!lineHadFocus || (document.activeElement && document.activeElement !== document.body)) return
  const next = document.querySelector<HTMLElement>(`[${TOGGLE}]`)
    ?? document.querySelector<HTMLElement>(`[${NOTICE}] :is(a[href], button:not(:disabled))`)
    ?? document.querySelector<HTMLElement>("[data-chat-composer-input]")
  next?.focus()
}

/** Whether the newest turn can be seen whole in what the header and the message box leave of the column. */
function newestTurnFits(column: HTMLElement): boolean {
  const transcript = column.querySelector<HTMLElement>('[data-slot="chat-transcript"]')
  const turns = transcript?.querySelectorAll<HTMLElement>("[data-turn-id]")
  const newest = turns?.[turns.length - 1]
  if (!transcript?.parentElement || !newest) return true
  const box = transcript.getBoundingClientRect()
  // The column scrolls from its end: what is under the transcript is in view first.
  const under = transcript.parentElement.getBoundingClientRect().bottom - box.bottom
  const room = Math.min(box.height, column.clientHeight - under)
  // 8 px: the room under the last turn (pb-2).
  return newest.getBoundingClientRect().height + 8 <= room
}

/** The chat's side: it is there, notices start closed each time the room gets short, and it measures the room for one alone. */
export function useChatShortRoom(column: RefObject<HTMLElement | null>, chatKey?: string, loaded = true) {
  const short = useShortRoom()
  useLayoutEffect(() => {
    useShortNotices.setState((s) => ({ chats: s.chats + 1 }))
    return () => useShortNotices.setState((s) => ({ chats: s.chats - 1 }))
  }, [])
  useLayoutEffect(() => {
    useShortNotices.setState({ tight: false, open: false })
    return () => useShortNotices.setState({ tight: false, open: false })
  }, [short, chatKey])
  // After the notices' own effects: what comes in the same render as the end of the loading belongs to it.
  useLayoutEffect(() => {
    useShortNotices.setState({ loaded })
    return () => useShortNotices.setState({ loaded: false })
  }, [loaded, chatKey])
  const { notices, tight, open } = useShortNotices()
  const alone = notices.length === 1 && !tight
  useLayoutEffect(keepFocus, [short, notices, tight, open])
  useLayoutEffect(() => {
    const el = column.current
    if (!short || !alone || !el) return
    const measure = () => { if (!newestTurnFits(el)) useShortNotices.setState({ tight: true }) }
    measure()
    // The box gets shorter, turns come later (history, a new answer) or the newest one grows.
    let watched: Element | undefined
    const sizes = typeof ResizeObserver === "undefined" ? null : new ResizeObserver(measure)
    const watch = () => {
      const turns = el.querySelectorAll("[data-turn-id]")
      const newest = turns[turns.length - 1]
      if (newest === watched) return
      if (watched) sizes?.unobserve(watched)
      if (newest) sizes?.observe(newest)
      watched = newest
      measure()
    }
    sizes?.observe(el)
    watch()
    const added = new MutationObserver(watch)
    added.observe(el, { childList: true, subtree: true })
    return () => { sizes?.disconnect(); added.disconnect() }
  }, [short, alone, column, chatKey])
}

export interface ShortNotice {
  /** Draw the one line only. */
  closed: boolean
  /** Another notice has the line: draw nothing. */
  covered: boolean
  /** Put on the element around the notice and the button. */
  line: Record<string, "">
  /** The button beside the notice, outside its live region. */
  toggle: ReactNode
}

/**
 * Whether a banner still shows what its source answered first. `answered`: the
 * first request is over, also when it failed; `shown`: the banner is wanted.
 */
export function useFirstAnswer(answered: boolean, shown: boolean): boolean {
  const [first, setFirst] = useState<boolean | null>(null)
  const [changed, setChanged] = useState(false)
  if (answered && first === null) setFirst(shown)
  else if (first !== null && first !== shown && !changed) setChanged(true)
  return !changed && (first === null || first === shown)
}

/** How a notice is drawn now; null: not one that shares the line. */
export function useShortNotice(notice: Notice | null): ShortNotice {
  const id = useId()
  const short = useShortRoom()
  const { chats, notices, tight, open } = useShortNotices()
  const { kind, leads = false, quiet = false, first = false, name = "", text = "" } = notice ?? {}
  useLayoutEffect(() => {
    if (!kind) return
    // A banner may count seconds in its text: only the block's words are news.
    const news = kind === "block" ? `${name} ${text}` : ""
    useShortNotices.setState((s) => {
      const known = s.notices.find((n) => n.id === id)
      const isNew = !known || (kind === "block" && news !== `${known.name} ${known.text}`)
      return { notices: [...s.notices.filter((n) => n.id !== id), { id, kind, leads, quiet, first, name, text }], open: s.open || (isNew && s.loaded && !quiet && !first) }
    })
  }, [id, kind, leads, quiet, first, name, text])
  useLayoutEffect(() => {
    if (!kind) return
    return () => useShortNotices.setState((s) => ({ notices: s.notices.filter((n) => n.id !== id) }))
  }, [id, kind])

  if (!kind) return { closed: false, covered: false, line: {}, toggle: null }
  if (!short || chats === 0 || (notices.length < 2 && !tight)) return { closed: false, covered: false, line: { [NOTICE]: "" }, toggle: null }
  const speaks = speaker(notices)?.id === id
  const others = notices.filter((n) => n.id !== id).map((n) => n.name).filter(Boolean).join("; ")
  return {
    closed: !open,
    covered: !open && !speaks,
    line: { [NOTICE]: "", [LINE]: "" },
    toggle: speaks ? <ShortNoticesToggle count={notices.length} others={others} open={open} /> : null,
  }
}

function ShortNoticesToggle({ count, others, open }: { count: number; others: string; open: boolean }) {
  const label = count > 1 ? `${count} notices` : "Details"
  return (
    <Button
      type="button"
      size="sm"
      variant="ghost"
      aria-expanded={open}
      aria-label={others ? `${label}: ${others}` : undefined}
      onClick={() => useShortNotices.setState({ open: !open })}
      className="shrink-0 gap-1 coarse:min-h-[44px]"
      {...{ [TOGGLE]: "" }}
    >
      {label}
      <ChevronDown aria-hidden className={cn("size-3.5", open && "rotate-180")} />
    </Button>
  )
}
