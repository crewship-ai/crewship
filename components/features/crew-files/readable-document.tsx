"use client"

import { useEffect, useLayoutEffect, useRef, useState } from "react"
import { useQuery } from "@tanstack/react-query"

import { PdfCanvas } from "@/components/features/chat/files/pdf-canvas"
import { parseContentPreview } from "@/hooks/use-content-preview"
import { useSessionSafe } from "@/hooks/use-auth"
import { useLongWait } from "@/hooks/use-long-wait"
import { useRealtimeEventSafe } from "@/hooks/use-realtime"
import { apiFetch } from "@/lib/api-fetch"
import { subscribeAgentVersions } from "@/lib/mooring/native-agent-version"
import { WORDS } from "@/lib/pages/app-kit/language"
import { FILE_WORDS } from "@/lib/pages/file-words"

/** The applications whose panels leave little room for the document beside the chat. */
export const hasReadableView = (applicationId: string) => applicationId === "pdfcraft" || applicationId === "cadcraft" || applicationId === "figcraft" || applicationId === "deckcraft"

/** How long a first view may take before the person is told; without any answer from the server the editor opens. */
export const FIRST_VIEW_MS = 30_000
/** How often an open view confirms that this person may still read it, and that nobody saved another version. */
const RECHECK_MS = 60_000
const RETRY_MS = 5_000

/** The first slide, and how many there are: hidden ones and those past the server's limit are left out. */
type Deck = { slides: number; hidden: number; more: number }
type Shown = { version: string; picture: string; deck?: Deck } | { version: string; pdf: string; bytes: Uint8Array<ArrayBuffer>; missing: [kind: string, count: number][]; unchecked: number }
type Answer = { state: "shown"; shown: Shown } | { state: "pending"; retryMs: number } | { state: "recheck" } | { state: "none" }

/** The server refused: this person may not read the document, or no longer. */
class ViewRefused extends Error {}

const object = (value: unknown): value is Record<string, unknown> => typeof value === "object" && value !== null && !Array.isArray(value)
const viewURL = (workspaceId: string, pageId: string, view: string, more: Record<string, string> = {}) =>
  `/api/v1/pages/${encodeURIComponent(`@${pageId}`)}/${view}?${new URLSearchParams({ workspace_id: workspaceId, ...more })}`
const count = (value: unknown): value is number => Number.isSafeInteger(value) && (value as number) > 0

async function readView(workspaceId: string, pageId: string, applicationId: string, before: Answer | undefined, signal: AbortSignal): Promise<Answer> {
  const slides = applicationId === "deckcraft", pictures = slides || applicationId === "figcraft"
  const get = async (pdf?: string) => {
    const response = await apiFetch(viewURL(workspaceId, pageId, pictures ? "preview" : "craft/view", { ...(pdf && { pdf }), ...(slides && { slide: "1" }) }), { signal })
    // A missing PDF does not tell us whether the document is still available.
    if (pdf && response.status === 404) return null
    if ([401, 403, 404].includes(response.status)) throw new ViewRefused()
    if (!response.ok) throw new Error(`view: ${response.status}`)
    return response
  }
  const body: unknown = await (await get())!.json()
  if (!object(body)) return { state: "none" }
  const version = typeof body.version === "string" ? body.version : ""
  if (pictures) {
    const preview = parseContentPreview(body)
    if (preview.state === "pending") return { state: "pending", retryMs: preview.retryAfterMs }
    if (preview.state !== "ready" || !("picture" in preview)) return { state: "none" }
    const deck = object(body.body) ? body.body : {}
    if (slides && !count(deck.slides)) return { state: "none" }
    return { state: "shown", shown: { version, picture: preview.picture.src,
      ...(slides && { deck: { slides: Number(deck.slides), hidden: count(deck.hidden) ? deck.hidden : 0, more: count(deck.more) ? deck.more : 0 } }) } }
  }
  if (body.state === "pending") return { state: "pending", retryMs: Math.min(Math.max(Number(body.retry_after_ms) || 2000, 1000), 30_000) }
  if (body.state !== "ready" || typeof body.pdf !== "string" || !/^[0-9a-f]{64}$/.test(body.pdf)) return { state: "none" }
  const held = before?.state === "shown" && "pdf" in before.shown && before.shown.pdf === body.pdf ? before.shown.bytes : undefined
  const response = held ? null : await get(body.pdf)
  if (!held && !response) return { state: "recheck" }
  return { state: "shown", shown: { version, pdf: body.pdf, bytes: held ?? new Uint8Array(await response!.arrayBuffer()),
    missing: object(body.missing) ? Object.entries(body.missing).filter((item): item is [string, number] => count(item[1])) : [],
    unchecked: count(body.unchecked_dimensions) ? body.unchecked_dimensions : 0 } }
}

const SLIDE = "block h-auto w-full border bg-white"

/** One slide after the first, as wide as the panel. It is asked for once it is near the screen: the server draws each. */
function ReadableSlide({ scope, workspaceId, pageId, version, number, name, onRefused }: { scope: string; onRefused: () => void; workspaceId: string; pageId: string; version: string; number: number; name: string }) {
  const box = useRef<HTMLLIElement>(null)
  const [near, setNear] = useState(false)
  useEffect(() => {
    if (near || !box.current) return
    if (typeof IntersectionObserver === "undefined") { setNear(true); return }
    const observer = new IntersectionObserver(entries => { if (entries.some(entry => entry.isIntersecting)) setNear(true) }, { rootMargin: "600px" })
    observer.observe(box.current)
    return () => observer.disconnect()
  }, [near])
  const { data, error } = useQuery({
    queryKey: ["readable-slide", workspaceId, pageId, version, number, scope], enabled: near,
    queryFn: async ({ signal }): Promise<{ picture: string } | { retryMs: number } | null> => {
      const response = await apiFetch(viewURL(workspaceId, pageId, "preview", { slide: String(number) }), { signal })
      if ([401, 403, 404].includes(response.status)) throw new ViewRefused()
      if (!response.ok) throw new Error(`slide: ${response.status}`)
      const body: unknown = await response.json()
      // Another version was saved meanwhile; the document around it is about to show that one.
      if (!object(body) || body.version !== version) return { retryMs: RETRY_MS }
      const preview = parseContentPreview(body)
      if (preview.state === "pending") return { retryMs: preview.retryAfterMs }
      return preview.state === "ready" && "picture" in preview ? { picture: preview.picture.src } : null
    },
    retry: false, gcTime: 0, staleTime: Infinity, refetchOnWindowFocus: false, refetchIntervalInBackground: false,
    refetchInterval: ({ state }) => state.status === "error" ? (state.error instanceof ViewRefused ? false : RETRY_MS) : state.data && "retryMs" in state.data ? state.data.retryMs : false,
  })
  useLayoutEffect(() => { if (error instanceof ViewRefused) onRefused() }, [error, onRefused])
  // The slide of the earlier version stays while the new one is drawn.
  const picture = data && "picture" in data ? data.picture : undefined
  const [kept, setKept] = useState<string>()
  useEffect(() => { if (picture) setKept(picture) }, [picture])
  const src = data === null ? undefined : picture ?? kept
  return <li ref={box}>
    {src
      ? <img src={src} alt={`${name}, slide ${number}`} className={SLIDE} />
      : <div className="flex aspect-video w-full items-center justify-center border text-xs text-muted-foreground">{data === null ? `Slide ${number} can’t be shown here. Edit opens it.` : `Slide ${number}`}</div>}
  </li>
}

interface ReadableDocumentProps {
  workspaceId: string; pageId: string; applicationId: string; name: string
  /** Changes when another version may be there; the view then asks at once. */
  revision?: string
  /** The version on the screen. */
  onVersion: (version: string | undefined) => void
  onUnavailable: () => void
}

/**
 * A PDF, a drawing, a design or a presentation to read, beside the chat or on a phone: its last saved version, without the editor. It opens no
 * editing session and takes no edit lease, so an agent never waits for it. A version saved meanwhile replaces it by
 * itself, and until that one is prepared the earlier one stays. `onUnavailable` runs when there is nothing to show;
 * the editor then opens and says what is wrong.
 */
export function ReadableDocument(props: ReadableDocumentProps) {
  const human = useSessionSafe().data?.user?.id
  const scope = JSON.stringify([human, props.workspaceId, props.pageId, props.applicationId])
  return <ReadableDocumentSession key={scope} {...props} scope={scope} />
}

function ReadableDocumentSession({ scope, workspaceId, pageId, applicationId, name, revision, onVersion, onUnavailable }: ReadableDocumentProps & { scope: string }) {
  const query = useQuery({
    queryKey: ["readable-document", workspaceId, pageId, applicationId, scope],
    queryFn: ({ client, queryKey, signal }) => readView(workspaceId, pageId, applicationId, client.getQueryData<Answer>(queryKey), signal),
    retry: false, gcTime: 0, staleTime: 0, refetchOnWindowFocus: "always", refetchIntervalInBackground: false,
    refetchInterval: ({ state }) => state.status === "error" ? (state.error instanceof ViewRefused ? false : RETRY_MS)
      : state.data?.state === "recheck" ? 1000
      : state.data?.state === "pending" ? state.data.retryMs : state.data?.state === "shown" ? RECHECK_MS : false,
  })
  const { data, error, refetch } = query
  // Asks again even while an earlier answer is on its way: that one may be of the version before.
  useEffect(() => subscribeAgentVersions(pageId, () => void refetch()), [pageId, refetch])
  const asked = useRef(revision)
  useEffect(() => { if (asked.current !== revision) { asked.current = revision; void refetch() } }, [revision, refetch])
  useRealtimeEventSafe("realtime.reconnected", () => void refetch())
  useRealtimeEventSafe("page.access_recheck", event => { if (event.payload.page_id === undefined || event.payload.page_id === pageId) void refetch() })

  // The earlier version stays while the next one is prepared.
  const [kept, setKept] = useState<Shown>()
  const answered = data?.state === "shown" ? data.shown : undefined
  useEffect(() => { if (answered) setKept(answered) }, [answered])
  const rechecking = data?.state === "recheck"
  const shown = rechecking ? undefined : answered ?? kept

  const [broken, setBroken] = useState(false)
  const [late, setLate] = useState(false)
  const waiting = !shown
  useEffect(() => {
    if (!waiting) return
    const timer = setTimeout(() => setLate(true), FIRST_VIEW_MS)
    return () => clearTimeout(timer)
  }, [waiting])
  // A drawing the agent still changes is prepared again with each save, so being prepared is no reason to open the
  // editor: the server says itself when it gives up.
  const unavailable = broken || error instanceof ViewRefused || data?.state === "none" || (waiting && (Boolean(error) || (late && data?.state !== "pending")))
  const sinks = useRef({ onVersion, onUnavailable })
  useLayoutEffect(() => { sinks.current = { onVersion, onUnavailable } })
  useEffect(() => { if (unavailable) sinks.current.onUnavailable() }, [unavailable])
  const [painted, setPainted] = useState<Extract<Shown, { pdf: string }>>()
  // Hide both the drawing and its version before paint. Repeated missing
  // responses use the interval above instead of a tight refetch loop.
  useLayoutEffect(() => {
    if (!rechecking) return
    setKept(undefined)
    setPainted(undefined)
    void refetch()
  }, [rechecking, refetch])
  // Equal digests reuse the canvas. Until a different PDF finishes, keep its
  // predecessor’s version and drawing warnings together.
  const visible = shown && "pdf" in shown && painted?.pdf !== shown.pdf ? painted : shown
  const version = unavailable ? undefined : visible?.version
  useLayoutEffect(() => { sinks.current.onVersion(version) }, [version])

  const preparing = useLongWait(waiting)
  const updating = useLongWait(!waiting && !error && data?.state === "pending")
  if (unavailable) return null
  if (!shown) return <p role="status" aria-busy="true" className={preparing ? "p-4 text-sm text-muted-foreground" : "sr-only"}>Preparing the document…{late && " It shows here by itself. To work in it now, choose Edit."}</p>
  const drawing = applicationId === "cadcraft" ? WORDS.en.drawing : null
  const notes = drawing && visible && "pdf" in visible ? [drawing.check,
    visible.missing.length > 0 ? `${drawing.lacks} ${visible.missing.map(([kind, n]) => `${drawing.missing[kind] ?? drawing.missing.other} (${n})`).join(", ")}.` : "",
    visible.unchecked > 0 ? drawing.unsure(String(visible.unchecked)) : ""].filter(Boolean) : []
  const deck = "deck" in shown ? shown.deck : undefined
  if (deck?.hidden) notes.push(deck.hidden === 1 ? "1 hidden slide is not shown here." : `${deck.hidden} hidden slides are not shown here.`)
  if (deck?.more) notes.push(`The first ${deck.slides} slides are shown.`)
  return <div data-testid="readable-document" data-version={version} className="flex min-h-0 flex-1 flex-col">
    {error && version && <p role="status" className="border-b px-3 py-1.5 text-xs text-muted-foreground">Showing version {version}. We couldn’t check for updates. Retrying…</p>}
    {!error && data?.state === "pending" && <p role="status" aria-busy="true" className={updating ? "border-b px-3 py-1.5 text-xs text-muted-foreground" : "sr-only"}>A newer version is being prepared. It shows here by itself.</p>}
    {notes.length > 0 && <p className="border-b px-3 py-1.5 text-xs text-muted-foreground">{notes.join(" ")}</p>}
    {"pdf" in shown
      ? <PdfCanvas bytes={shown.bytes} words={FILE_WORDS} onRendered={() => setPainted(shown)} onFailed={() => setBroken(true)} />
      : deck
      ? <ol aria-label="Slides" className="flex min-h-0 flex-1 flex-col gap-3 overflow-y-auto p-3">
        <li><img src={shown.picture} alt={`${name}, slide 1`} className={SLIDE} onError={() => setBroken(true)} /></li>
        {Array.from({ length: deck.slides - 1 }, (_, i) => <ReadableSlide scope={scope} key={i + 2} workspaceId={workspaceId} pageId={pageId} version={shown.version} number={i + 2} name={name} onRefused={() => setBroken(true)} />)}
      </ol>
      : <div className="flex min-h-0 flex-1 items-center justify-center overflow-auto p-3">
        <img src={shown.picture} alt={name} className="max-h-full max-w-full object-contain" onError={() => setBroken(true)} />
      </div>}
  </div>
}
