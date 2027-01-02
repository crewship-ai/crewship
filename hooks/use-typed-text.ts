"use client"

import { useCallback, useEffect, useRef, useState, type FocusEvent } from "react"

/** How long a field nobody is in waits for the answer to its last text. */
const ANSWER_MS = 1000

/**
 * The text of a field whose value also lives in the address, which answers late.
 *
 * Drawn straight from the address, the field gets its old text back until the
 * new address arrives. That ends a letter being composed (a dead key, an input
 * method) and can drop fast typing. So the field owns its text, and the address
 * replaces it only when
 *
 *  - the person goes Back or Forward,
 *  - another part of the address changes and this page did not ask for it, or
 *  - the field has no focus, so nobody is typing in it. A change that came
 *    while somebody was is taken over when they leave, unless the address still
 *    owes the answer to the last text. An answer another navigation replaced
 *    never comes, so after a moment the text in the address bar is taken.
 *
 * `rest` is the address without this text; `read` gives the text the address
 * bar holds now. Everything on the page that changes the address calls `write`
 * (typing, Clear, another filter). Spread `field` on an element around the input.
 */
export function useTypedText<Box extends HTMLElement>(value: string, rest: string, read: () => string) {
  const [text, setText] = useState(value)
  const box = useRef<Box>(null)
  const seen = useRef({ value, rest })
  const asked = useRef<string | null>(null)
  const sent = useRef<string | null>(null)
  const latestRead = useRef(read)
  useEffect(() => { latestRead.current = read })
  const giveUp = useRef<ReturnType<typeof setTimeout>>(undefined)
  useEffect(() => () => clearTimeout(giveUp.current), [])
  const awaitAnswer = useCallback(() => {
    clearTimeout(giveUp.current)
    giveUp.current = setTimeout(() => {
      if (sent.current === null) return
      sent.current = null
      setText(latestRead.current())
    }, ANSWER_MS)
  }, [])

  useEffect(() => {
    const onPop = () => { asked.current = null; sent.current = null; setText(latestRead.current()) }
    window.addEventListener("popstate", onPop)
    return () => window.removeEventListener("popstate", onPop)
  }, [])

  useEffect(() => {
    const was = seen.current
    seen.current = { value, rest }
    if (was.value === value && was.rest === rest) return
    const navigated = was.rest !== rest && asked.current !== rest
    if (was.rest !== rest) asked.current = null
    if (navigated || value === sent.current) sent.current = null
    if (navigated || !box.current?.contains(document.activeElement)) setText(value)
  }, [value, rest])

  const write = useCallback((next: string, nextRest: string) => {
    asked.current = nextRest === seen.current.rest ? null : nextRest
    sent.current = next === seen.current.value ? null : next
    setText(next)
    clearTimeout(giveUp.current)
    if (sent.current !== null && !box.current?.contains(document.activeElement)) awaitAnswer()
  }, [awaitAnswer])
  const onFocus = useCallback(() => clearTimeout(giveUp.current), [])
  const onBlur = useCallback((event: FocusEvent<Box>) => {
    if (event.currentTarget.contains(event.relatedTarget)) return
    if (sent.current === null) setText(seen.current.value)
    else awaitAnswer()
  }, [awaitAnswer])
  return { text, write, field: { ref: box, onFocus, onBlur } }
}
