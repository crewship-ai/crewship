"use client"

import { useCallback, useState } from "react"
import type { OpenDocument } from "./open-document"

type Offer = { scope: string; name: string; doc: OpenDocument; selected: boolean }

/** A hidden document is only a suggestion. Choosing it supplies read context for one composer send. */
export function useDocumentOffer(scope: string, chatId: string | null | undefined, available: boolean) {
  const [last, setLast] = useState<Offer | null>(null)
  const remember = useCallback((chat: string, doc: OpenDocument, name: string) => {
    if (chat === chatId) setLast({ scope, name, doc: { ...doc, view: "viewing" }, selected: false })
  }, [scope, chatId])
  /** The person closed the document: it is no longer offered for the next message. */
  const forget = useCallback(() => setLast(null), [])
  if (last && last.scope !== scope) setLast(null)
  const offer = available && last?.scope === scope ? last : null
  const toggle = () => setLast(current => current && current === offer ? { ...current, selected: !current.selected } : current)
  const chip = offer && <button type="button" aria-pressed={offer.selected}
    aria-label={offer.selected ? `Remove ${offer.name} from this message` : `Attach ${offer.name}`}
    className="max-w-full truncate rounded-md border px-2 py-1 text-xs text-muted-foreground hover:bg-muted coarse:min-h-[44px]"
    onClick={toggle}>{offer.selected ? `${offer.name} ×` : `Attach ${offer.name}`}</button>
  return { remember, forget, chip, selection: offer?.selected ? offer : null, selected: offer?.selected ? offer.doc : null, consume: toggle }
}
