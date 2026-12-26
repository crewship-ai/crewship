/**
 * Which message box sent what. A refused message is given back by the very box
 * that sent it: only that one still knows the typed words and the files. Any
 * other case (the box is gone, a new one took its place, or the message came
 * from a suggestion) puts the words into the kept draft, where the box on
 * screen, or the next one, picks them up.
 */
export type ComposerToken = object

const mounted = new Map<ComposerToken, string | null>()
const closing = new Map<ComposerToken, Set<() => void>>()
const sending = new Map<string, ComposerToken>()

/** Call while a message box is on screen; the result ends it. */
export function noteOpenComposer(token: ComposerToken, draftKey: string | null): () => void {
  mounted.set(token, draftKey)
  return () => {
    mounted.delete(token)
    const then = closing.get(token)
    closing.delete(token)
    then?.forEach((run) => run())
  }
}

/** Runs once when this box leaves the screen; the result calls it off. */
export function onComposerClosed(token: ComposerToken, run: () => void): () => void {
  const then = closing.get(token) ?? new Set<() => void>()
  closing.set(token, then.add(run))
  return () => { then.delete(run); if (!then.size && closing.get(token) === then) closing.delete(token) }
}

export const isComposerOpen = (token: ComposerToken | undefined): boolean => token !== undefined && mounted.has(token)

/** Whether any box of this chat is on screen. */
export const hasOpenComposer = (draftKey: string): boolean => [...mounted.values()].includes(draftKey)

/** The box hands over what was typed in it; the result ends the hand-over. */
export function noteComposerSends(draftKey: string, token: ComposerToken): () => void {
  sending.set(draftKey, token)
  return () => { if (sending.get(draftKey) === token) sending.delete(draftKey) }
}

/** The box that is handing over a message of this chat right now. */
export const sendingComposer = (draftKey: string): ComposerToken | undefined => sending.get(draftKey)
