"use client"

import { useCallback, useEffect, useRef, useState } from "react"
import { Button } from "@/components/ui/button"
import type { TurnPart } from "@/hooks/use-chat"
import { answerContentRequest, ContentError, readContentRequest, type ContentPage, type ContentRequest } from "@/lib/pages/artifact-content"
import { isTool } from "../../v5/cards/tool-part"
import { unwrapToolText } from "../projects/tool-result"

const REQUEST_ID = /^acr_[A-Za-z0-9_-]{1,80}$/
const toolName = (p: TurnPart): string => p.activity?.name || (typeof p.metadata?.tool_name === "string" ? p.metadata.tool_name : "") || p.content || ""

/** The ID of the request an artifact_content_request step made, or undefined. Nothing else is read from the agent's side. */
export function contentRequestOfTool(call: TurnPart, result?: TurnPart): string | undefined {
  if (!isTool(toolName(call), "artifact_content_request")) return undefined
  const output = result ? result.content : call.activity?.output
  if (typeof output !== "string") return undefined
  try {
    const body: unknown = JSON.parse(unwrapToolText(output).text)
    const id = body && typeof body === "object" ? (body as Record<string, unknown>).request_id : undefined
    return typeof id === "string" && REQUEST_ID.test(id) ? id : undefined
  } catch {
    return undefined
  }
}

/** What became of the question, in one text a screen reader reads whole. */
function outcome(request: ContentRequest): string {
  if (request.state === "declined") return "Not now. Nothing was changed."
  const where = request.page ? `: ${request.page.name}` : ""
  if (!request.active) return `You allowed this${where}. The permission has ended.`
  return `Allowed${where}. It stays until you remove it in Share.${request.continues ? "" : " Ask the agent again to continue."}`
}

/**
 * Asks the person to let an agent add content to one of their pages. The
 * server writes the card and shows it only to the person it asks; it reads the
 * state first, so a reload shows the answer that was given.
 */
export function ContentRequestCard({ requestId, workspaceId, agentId, chatId }: { requestId: string; workspaceId: string; agentId: string; chatId: string }) {
  const [request, setRequest] = useState<ContentRequest>()
  const [failed, setFailed] = useState(false)
  const [chosen, setChosen] = useState("")
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState("")
  const status = useRef<HTMLParagraphElement>(null)
  const answered = useRef(false)

  const load = useCallback((signal?: AbortSignal) => readContentRequest({ workspaceId, agentId, chatId, requestId }, signal)
    .then(next => { setRequest(next); setFailed(false) })
    // Not the person asked: nothing to show. Anything else can be tried again.
    .catch(problem => { if (!signal?.aborted) setFailed(!(problem instanceof ContentError && [401, 403, 404].includes(problem.status))) }),
  [workspaceId, agentId, chatId, requestId])
  useEffect(() => {
    const control = new AbortController()
    void load(control.signal)
    return () => control.abort()
  }, [load])

  // The buttons go away with the answer, so the keyboard continues at the
  // outcome. A card that only loaded takes no focus.
  const settled = request !== undefined && request.state !== "pending"
  useEffect(() => {
    if (settled && answered.current) status.current?.focus()
  }, [settled])

  const answer = async (page: ContentPage | null) => {
    if (busy) return
    answered.current = true
    setBusy(true); setError("")
    try {
      setRequest(await answerContentRequest({ workspaceId, agentId, chatId, requestId }, page))
    } catch (problem) {
      setError(problem instanceof ContentError && problem.status < 500 && problem.message || "Your answer was not saved. Try again.")
      // Answered in another window, or the page changed.
      if (problem instanceof ContentError && problem.status === 409) { setChosen(""); await load() }
    } finally {
      setBusy(false)
    }
  }

  if (failed && !request) return <div className="my-2 flex items-center gap-2 text-sm text-muted-foreground">
    <p role="alert">A question from the agent could not be loaded.</p>
    <Button size="sm" variant="ghost" onClick={() => void load()}>Try again</Button>
  </div>
  if (!request) return null

  const page = request.pages.find(item => item.id === chosen) ?? (request.pages.length === 1 ? request.pages[0] : undefined)
  const open = request.state === "pending" && !request.blocked && request.pages.length > 0
  return <div role="group" aria-label={request.title} className="my-2 rounded-md border bg-card p-3 text-sm">
    <p className="font-medium [overflow-wrap:anywhere]">{request.title}</p>
    {request.state === "pending" && <p className="mt-1 text-muted-foreground [overflow-wrap:anywhere]">{request.blocked || (open ? request.text : "You have no page this agent could add to.")}</p>}
    {open && <>
      {request.pages.length === 1
        ? <p className="mt-2 font-medium [overflow-wrap:anywhere]">{request.pages[0].name}</p>
        : <select aria-label="Page" className="mt-2 h-9 w-full min-w-0 rounded-md border bg-transparent px-2 text-base coarse:h-[44px] sm:text-sm" value={page?.id ?? ""} disabled={busy} onChange={event => setChosen(event.target.value)}>
          <option value="">Choose a page…</option>
          {request.pages.map(item => <option key={item.id} value={item.id}>{item.name}</option>)}
        </select>}
      {page && <p className="mt-1 text-muted-foreground [overflow-wrap:anywhere]">Adds to: {page.collections.map(item => item.label).join(", ")}</p>}
      {/* aria-disabled while saving: a disabled button would drop the keyboard's place. */}
      <div className="mt-3 flex flex-wrap gap-2">
        <Button size="sm" className="coarse:min-h-[44px]" disabled={!page} aria-disabled={busy || undefined} onClick={() => page && void answer(page)}>Allow</Button>
        <Button size="sm" className="coarse:min-h-[44px]" variant="outline" aria-disabled={busy || undefined} onClick={() => void answer(null)}>Not now</Button>
      </div>
    </>}
    {/* Always here, so a screen reader reads what changes in it. */}
    <p ref={status} role="status" tabIndex={-1} className="text-muted-foreground outline-none [overflow-wrap:anywhere] not-empty:mt-1">{settled ? outcome(request) : ""}</p>
    {error && <p role="alert" className="mt-2 text-destructive">{error}</p>}
  </div>
}
