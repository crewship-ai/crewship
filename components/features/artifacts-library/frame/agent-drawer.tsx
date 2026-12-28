"use client"

import * as React from "react"
import { MessageSquare, Send, ShieldCheck } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Segmented } from "@/components/ui/segmented"
import { Textarea } from "@/components/ui/textarea"
import { cn } from "@/lib/utils"
import { randomUUIDv4 } from "@/lib/random-id"
import { Combobox } from "@/components/ui/combobox"
import type { AgentMode, AgentSupport, AskAdvice } from "./types"

const MODE_TEXT: Record<AgentMode, { label: string; hint: string }> = {
  ask: { label: "Ask", hint: "Answers in chat. Nothing changes." },
  propose: { label: "Propose", hint: "Changes wait for your review. The file stays as it is." },
  edit: { label: "Edit", hint: "The agent works directly. Every change is a new version you can undo." },
}

/** Which modes this instance offers: a mode the backend lacks is left out; one that needs edit access stays, disabled. */
export function agentModes(support: AgentSupport, registered: { propose: boolean; edit: boolean }): AgentMode[] {
  const modes: AgentMode[] = []
  if (support.ask) modes.push("ask")
  if (support.propose || registered.propose) modes.push("propose")
  if (support.edit || registered.edit) modes.push("edit")
  return modes
}

type AskState = { state: "ready"; advice: AskAdvice | null } | { state: "checking" } | { state: "failed" }

/** The server's answer on who can read the artifact, read when the drawer opens and again on retry. */
function useAskAdvice(load: ((signal: AbortSignal) => Promise<AskAdvice>) | undefined, open: boolean): AskState & { retry: () => void } {
  const latest = React.useRef(load)
  latest.current = load
  const known = !load
  const [attempt, setAttempt] = React.useState(0)
  const [state, setState] = React.useState<AskState>({ state: "checking" })
  React.useEffect(() => {
    if (known || !open || !latest.current) return
    const controller = new AbortController()
    setState({ state: "checking" })
    latest.current(controller.signal).then(
      advice => { if (!controller.signal.aborted) setState({ state: "ready", advice }) },
      () => { if (!controller.signal.aborted) setState({ state: "failed" }) })
    return () => controller.abort()
  }, [known, open, attempt])
  return { ...(known ? { state: "ready" as const, advice: null } : state), retry: () => setAttempt(n => n + 1) }
}

/**
 * One agent model for every kind (Harbor 2 v87 `agentDrawer`): Ask changes
 * nothing, Propose waits for review, Edit changes directly. Each mode sends
 * through an existing backend path only: Ask opens a new chat with the
 * artifact as context; Propose and Edit are the kind's own path (a send, or a
 * form it mounts with <ArtifactAgentMode>).
 */
export function AgentDrawer({ open, support, canEdit, kindNoun, registered, modeTarget }: {
  /** The person is looking at it: only then is the server asked who can read the artifact. */
  open: boolean
  support: AgentSupport
  canEdit: boolean
  /** The kind in a sentence, lower case (kinds.ts `noun`): "document", "sheet". */
  kindNoun: string
  registered: { propose: boolean; edit: boolean }
  /** Where a registered mode's form, or the kind's note under the modes, renders. */
  modeTarget: (mode: "propose" | "edit" | "note") => (node: HTMLDivElement | null) => void
}) {
  const modes = agentModes(support, registered)
  const permitted = (mode: AgentMode) => mode === "ask" || canEdit
  const first = modes.find(permitted) ?? modes[0]
  const [chosen, setMode] = React.useState<AgentMode | undefined>(first)
  // A mode whose backend withdrew while open falls back to the first one left.
  const mode = chosen && modes.includes(chosen) && permitted(chosen) ? chosen : first
  const scopes = support.scopes ?? [{ id: "all", label: `Whole ${kindNoun}` }]
  const [scope, setScope] = React.useState(scopes[0].id)
  const [prompt, setPrompt] = React.useState("")
  const [draftKey, setDraftKey] = React.useState(randomUUIDv4)
  const [sending, setSending] = React.useState(false)
  const [result, setResult] = React.useState<string>()
  const asking = useAskAdvice(support.ask?.advice, open)
  const [picked, setPicked] = React.useState<string>()
  const askLink = React.useRef<HTMLAnchorElement>(null)
  const [notKept, setNotKept] = React.useState(false)
  const question = prompt.trim()
  const keepDraft = React.useRef(support.ask?.keepDraft)
  keepDraft.current = support.ask?.keepDraft
  // On window, before a document with unsaved work asks and leaves by itself (use-navigation-guard): the question is
  // kept however the link is followed, in this tab or a new one. A browser that cannot keep it does not leave.
  React.useEffect(() => {
    setNotKept(false)
    if (!question) return
    const follow = (event: MouseEvent) => {
      if (!(event.target instanceof Node) || !askLink.current?.contains(event.target)) return
      // Each opening gets its own key, even if the question has not changed.
      // Update the actual link before the browser or navigation guard reads it.
      if (event.type === "auxclick" && event.button !== 1) return
      const key = randomUUIDv4()
      const kept = keepDraft.current?.(key, question) !== false
      if (kept) {
        const url = new URL(askLink.current.href)
        url.searchParams.set("ask", key)
        askLink.current.href = url.href
        setDraftKey(key)
      }
      setNotKept(!kept)
      if (!kept) { event.preventDefault(); event.stopPropagation() }
    }
    const ways = ["click", "auxclick", "contextmenu"] as const
    ways.forEach(way => window.addEventListener(way, follow, true))
    return () => ways.forEach(way => window.removeEventListener(way, follow, true))
  }, [question])
  if (!mode) return null
  const advice = asking.state === "ready" ? asking.advice : null
  const askAgent = advice?.agents.find(agent => agent.slug === picked) ?? advice?.agents[0]
  const askRefused = mode === "ask" && advice !== null && !askAgent
  const askReady = asking.state === "ready" && !askRefused
  const send = mode === "propose" ? support.propose : mode === "edit" ? support.edit : undefined
  const form = mode !== "ask" && !send
  const submit = async () => {
    if (!send || !prompt.trim()) return
    setSending(true); setResult(undefined)
    try {
      const ok = await send.send(prompt.trim(), scope)
      setResult(ok ? "Sent to the agent." : "Not sent. Nothing changed; try again.")
      if (ok) setPrompt(now => now === prompt ? "" : now)
    } catch {
      setResult("Not sent. Nothing changed; try again.")
    } finally { setSending(false) }
  }
  return <div className="grid content-start gap-3 p-3.5" data-agent-mode={mode}>
    {modes.length > 1 && <Segmented<AgentMode> ariaLabel="Agent mode" fill value={mode} onChange={setMode}
      options={modes.map(value => ({ value, label: MODE_TEXT[value].label, disabled: !permitted(value), title: permitted(value) ? MODE_TEXT[value].hint : "Needs edit access" }))} />}
    <p className="text-xs text-muted-foreground">{MODE_TEXT[mode].hint}</p>
    {askRefused && <p role="status" className="text-sm">{advice?.refusal ?? "No agent can read this artifact for you."}</p>}
    {!form && !askRefused && <>
      {scopes.length > 1 && <div className="flex flex-wrap items-center gap-1.5" role="group" aria-label="Scope">
        <span className="mr-1 text-xs font-medium text-muted-foreground">Scope</span>
        {scopes.map(entry => <button key={entry.id} type="button" aria-pressed={scope === entry.id} onClick={() => setScope(entry.id)}
          className={cn("rounded-full border px-2.5 py-0.5 text-xs transition-colors coarse:min-h-[44px]", scope === entry.id ? "border-primary/40 bg-primary/12 text-primary-hover" : "hover:bg-accent")}>{entry.label}</button>)}
      </div>}
      <Textarea aria-label="What should the agent do?" placeholder={mode === "ask" ? `Ask about this ${kindNoun}…` : "What should the agent change?"}
        value={prompt} onChange={event => setPrompt(event.target.value)} className="min-h-20 text-sm" />
      {support.suggestions && support.suggestions.length > 0 && <div className="flex flex-wrap gap-1.5" aria-label="Suggestions">
        {support.suggestions.map(text => <button key={text} type="button" onClick={() => setPrompt(text)}
          className="rounded-full border px-2.5 py-0.5 text-xs text-muted-foreground hover:bg-accent hover:text-foreground coarse:min-h-[44px]">{text}</button>)}
      </div>}
      {mode === "ask" && advice && advice.agents.length > 1 && <Combobox ariaLabel="Agent to ask" searchPlaceholder="Search agents…" className="coarse:h-[44px]"
        value={askAgent?.slug ?? null} onChange={setPicked} options={advice.agents.map(agent => ({ value: agent.slug, label: agent.name }))} />}
      {mode === "ask" && asking.state === "failed" && <p role="status" className="text-xs text-muted-foreground">
        Which agents can read this could not be checked. <button type="button" className="underline coarse:min-h-[44px]" onClick={asking.retry}>Try again</button>
      </p>}
      {mode === "ask" && notKept && <p role="alert" className="text-xs text-destructive">This browser could not keep your question, so the chat was not opened. Copy the question, open a new chat and paste it there.</p>}
      <div className="flex items-center justify-end gap-2">
        {mode === "ask" && askAgent && <span className="min-w-0 flex-1 text-xs text-muted-foreground">Review your question in a new chat, then send it to {askAgent.name}.</span>}
        {mode === "ask" && support.ask
          ? askReady
            ? <Button asChild size="sm"><a href={support.ask.chatHref(askAgent?.slug, question ? draftKey : undefined)} ref={askLink}><MessageSquare aria-hidden />Ask in chat</a></Button>
            : <Button type="button" size="sm" disabled><MessageSquare aria-hidden />{asking.state === "checking" ? "Checking access…" : "Ask in chat"}</Button>
          : <Button type="button" size="sm" disabled={!prompt.trim() || sending} onClick={() => void submit()}>
            <Send aria-hidden />{mode === "propose" ? "Ask for a proposal" : "Start editing"}
          </Button>}
      </div>
      {result && <p role="status" className="text-xs text-muted-foreground">{result}</p>}
    </>}
    {/* A kind's own form for this mode (its existing backend path). */}
    <div ref={modeTarget("propose")} hidden={mode !== "propose" || !registered.propose} data-agent-form="propose" />
    <div ref={modeTarget("edit")} hidden={mode !== "edit" || !registered.edit} data-agent-form="edit" />
    <div ref={modeTarget("note")} className="empty:hidden" data-agent-note />
    {support.permission && (mode !== "ask" || askReady) && <p className="flex items-start gap-2 rounded-lg bg-muted/60 px-2.5 py-2 text-xs text-muted-foreground">
      <ShieldCheck aria-hidden className="mt-px size-3.5 shrink-0" /><span>{support.permission}</span>
    </p>}
  </div>
}
