"use client"

import { Bot } from "lucide-react"
import { readablePeerFill } from "@/components/features/artifacts-design/peer-colors"
import { presentPeople, type PresencePeer } from "@/lib/documents/presence"

const initials = (name: string) => name.split(/\s+/).filter(Boolean).slice(0, 2).map(part => part[0]).join("").toUpperCase() || "?"

const described = (peer: PresencePeer) => peer.editing ? `${peer.name} · editing` : peer.name

/**
 * Who else has this document open (#5166), for the frame header: one mark per
 * person in the colour their caret has in the text, named for assistive
 * technology and on hover. In a Word or Sheet the one who edits comes first
 * with a ring, and an agent has its own icon. Nothing renders while the person
 * is alone.
 */

export function DocsPresence({ peers }: { peers: PresencePeer[] }) {
  const present = presentPeople(peers)
  const people = [...present.filter(peer => peer.editing), ...present.filter(peer => !peer.editing)]
  if (!people.length) return null
  const shown = people.slice(0, 4)
  return <ul aria-label="People on this document" className="flex -space-x-1">
    {shown.map(peer => <li key={peer.userId} data-editing={peer.editing || undefined} aria-label={described(peer)} title={peer.tabs > 1 ? `${described(peer)} · ${peer.tabs} tabs` : described(peer)}
      className={`flex size-6 items-center justify-center rounded-full border-2 border-background text-micro font-medium text-white${peer.editing ? " z-10 ring-2 ring-primary" : ""}`}
      style={{ backgroundColor: readablePeerFill(peer.color) }}>{peer.kind === "agent" ? <Bot aria-hidden className="size-3.5" /> : <span aria-hidden>{initials(peer.name)}</span>}</li>)}
    {people.length > shown.length && <li aria-label={`${people.length - shown.length} more`} title={people.slice(shown.length).map(peer => peer.name).join(", ")}
      className="flex size-6 items-center justify-center rounded-full border-2 border-background bg-muted text-micro"><span aria-hidden>+{people.length - shown.length}</span></li>}
  </ul>
}
