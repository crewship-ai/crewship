"use client"

import { toast } from "@/lib/toast"
import { writeClipboard } from "@/lib/clipboard"
import { useEffect, useRef, useState } from "react"
import { Check, Download, Link2, Lock, MoreHorizontal, PanelRight, Pencil, Plus, SquareSlash } from "lucide-react"
import { AgentAvatar } from "@/components/ui/agent-avatar"
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover"
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuShortcut, DropdownMenuTrigger } from "@/components/ui/dropdown-menu"
import { Tooltip, TooltipContent, TooltipProvider, TooltipTrigger } from "@/components/ui/tooltip"
import { cn } from "@/lib/utils"
import { V5AgentCardLive, type V5AgentCardAgent } from "./v5-agent-card"

const HEADER_BUTTON = "inline-flex h-8 items-center justify-center gap-1.5 rounded-md px-2 text-label text-muted-foreground transition-colors hover:bg-accent hover:text-foreground focus-visible:outline-none focus-visible:ring-[3px] focus-visible:ring-ring/50 coarse:min-h-[44px] coarse:min-w-[44px]"

/** Query parameters a session link keeps: the session, its workspace and the Chat v5 preview opt-in. */
const LINK_PARAMS = ["session", "workspace_id"] as const

/**
 * The link Copy link puts on the clipboard (PRD M2): the session's address
 * without what only this tab needs (a handed-over prompt, `new`, a panel or
 * draft parameter), so the person who opens it lands on the conversation and
 * nothing is typed or sent for them. Access is still the server's decision.
 */
export function sessionLink(href: string): string {
  const url = new URL(href)
  const kept = new URLSearchParams()
  for (const name of LINK_PARAMS) {
    const value = url.searchParams.get(name)
    if (value) kept.set(name, value)
  }
  const query = kept.toString()
  return `${url.origin}${url.pathname}${query ? `?${query}` : ""}`
}

function CopyLink() {
  const [copied, setCopied] = useState(false)
  const timer = useRef<ReturnType<typeof setTimeout>>(undefined)
  useEffect(() => () => clearTimeout(timer.current), [])
  return (
    <button
      type="button"
      className={HEADER_BUTTON}
      aria-label="Copy link"
      title="Copy link"
      data-testid="v5-copy-link"
      onClick={() => {
        writeClipboard(sessionLink(window.location.href)).then(() => {
          setCopied(true)
          clearTimeout(timer.current)
          timer.current = setTimeout(() => setCopied(false), 1500)
        }).catch(() => { toast.error("Couldn’t copy the link") })
      }}
    >
      {copied ? <Check className="size-4 text-success" aria-hidden="true" /> : <Link2 className="size-4" aria-hidden="true" />}
      <span className="sr-only" role="status">{copied ? "Link copied" : ""}</span>
    </button>
  )
}

export interface V5ThreadHeaderProps {
  agent: V5AgentCardAgent
  /** The session's name; "New session" for an untitled one. */
  sessionTitle?: string | null
  /** Private sessions get a lock (PRD V2). */
  isPrivate?: boolean
  onNewSession?: () => void
  onRename?: () => void
  onCommands?: () => void
  onExport?: () => void
  /** Whether the right panel exists here (trusted chats). Absent = no toggle. */
  rightPanelOpen?: boolean
  onToggleRightPanel?: () => void
  /** Opens Memory in the right panel from the agent card. */
  onOpenMemory?: () => void
  /** Phone: the back control to the list (owned by the layout, drawn here). */
  leading?: React.ReactNode
  /** The agent is answering in this chat: the status line says Working with a live dot. */
  running?: boolean
  /** A missing credential or a spent budget holds every run (reference 07): the status line says Can't run in red. */
  cannotRun?: boolean
}

/**
 * The thread header (PRD V2, redesigned with the owner on 3 Dec): one title.
 * The session's name is the heading (a button that renames, when offered),
 * with a small labelled "Private" chip; under it a quiet line says who the
 * chat is with ("with Sam · Sales & Shipping", or Working / Can't run while
 * that is true). The agent's avatar opens the agent card (V3). No slash
 * between agent and session. On a phone: the avatar and the title only.
 * Then Copy link, More and the right-panel toggle.
 */
export function V5ThreadHeader({ agent, sessionTitle, isPrivate = false, onNewSession, onRename, onCommands, onExport, rightPanelOpen, onToggleRightPanel, onOpenMemory, leading, running = false, cannotRun = false }: V5ThreadHeaderProps) {
  const blocked = cannotRun && !running
  const [cardOpen, setCardOpen] = useState(false)
  const title = sessionTitle?.trim() || "New session"
  const detail = running ? "Working" : blocked ? "Can’t run" : agent.crew?.name || ""
  return (
    <header data-testid="v5-thread-header" className="flex min-h-[52px] shrink-0 items-center gap-2.5 border-b px-3 py-1.5 md:px-4 [@media(max-height:520px)]:min-h-[44px] [@media(max-height:520px)]:py-0 max-md:in-data-typing:min-h-[44px] max-md:in-data-typing:py-0">
      {leading}
      <Popover open={cardOpen} onOpenChange={setCardOpen}>
        <PopoverTrigger asChild>
          <button type="button" aria-label={`About ${agent.name}`} title={`About ${agent.name}`} data-testid="v5-header-agent"
            className="inline-flex shrink-0 items-center justify-center rounded-md p-0.5 hover:bg-accent focus-visible:outline-none focus-visible:ring-[3px] focus-visible:ring-ring/50 coarse:min-h-[44px] coarse:min-w-[44px]">
            {/* The dot sits on the avatar, also where the button is larger for a finger. */}
            <span className="relative inline-flex">
              <AgentAvatar seed={agent.avatar_seed || agent.slug} style={agent.avatar_style} avatarUrl={agent.avatar_url} alt="" className="size-8 rounded-md" />
              {blocked && <span aria-hidden data-testid="v5-header-blocked-dot" className="absolute -bottom-0.5 -right-0.5 size-2.5 rounded-full bg-destructive ring-2 ring-background" />}
              {running && <span aria-hidden className="agent-active-dot absolute -bottom-0.5 -right-0.5 size-2.5 rounded-full bg-primary ring-2 ring-background motion-reduce:[animation:none]" />}
            </span>
          </button>
        </PopoverTrigger>
        <PopoverContent align="start" className="w-auto p-4">
          <V5AgentCardLive
            agent={agent}
            onOpenMemory={onOpenMemory ? () => { setCardOpen(false); onOpenMemory() } : undefined}
            onNewSession={onNewSession ? () => { setCardOpen(false); onNewSession() } : undefined}
          />
        </PopoverContent>
      </Popover>
      <div className="flex min-w-0 flex-1 basis-0 flex-col justify-center leading-tight">
        <h1 className="flex min-w-0 items-center gap-2 text-body font-semibold text-foreground">
          {onRename
            ? <button type="button" onClick={onRename} title={`${title} · Rename`} className="-mx-1 min-w-0 truncate rounded-md px-1 text-left hover:bg-accent focus-visible:outline-none focus-visible:ring-[3px] focus-visible:ring-ring/50 coarse:min-h-[44px]" data-testid="v5-session-title">{title}</button>
            : <span className="min-w-0 truncate" data-testid="v5-session-title">{title}</span>}
          {isPrivate && (
            <TooltipProvider delayDuration={300}>
              <Tooltip>
                <TooltipTrigger asChild>
                  <span tabIndex={0} data-testid="v5-private-chip" aria-label="Private session: only you and workspace admins can see it"
                    className="inline-flex shrink-0 items-center gap-1 rounded-full border border-border px-1.5 py-px text-micro font-normal text-muted-foreground focus-visible:outline-none focus-visible:ring-[3px] focus-visible:ring-ring/50">
                    <Lock className="size-3" aria-hidden="true" />Private
                  </span>
                </TooltipTrigger>
                <TooltipContent>Private session · only you and workspace admins can see it</TooltipContent>
              </Tooltip>
            </TooltipProvider>
          )}
        </h1>
        <p data-testid="v5-header-status" className={cn("flex min-w-0 items-center gap-1 text-micro max-sm:hidden", blocked ? "text-destructive" : "text-muted-foreground")}>
          {running && <span aria-hidden className="size-1.5 shrink-0 rounded-full bg-primary" />}
          <span className="truncate">with {agent.name}{detail ? ` · ${detail}` : ""}</span>
        </p>
      </div>
      <div className="ml-auto flex shrink-0 items-center gap-0.5">
        <CopyLink />
        <DropdownMenu>
          <DropdownMenuTrigger asChild>
            <button type="button" className={HEADER_BUTTON} aria-label="More">
              <MoreHorizontal className="size-4" aria-hidden="true" />
            </button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="end" className="min-w-52">
            {onNewSession && <DropdownMenuItem onSelect={onNewSession}><Plus aria-hidden="true" />New session</DropdownMenuItem>}
            {onRename && <DropdownMenuItem onSelect={onRename}><Pencil aria-hidden="true" />Rename</DropdownMenuItem>}
            {onCommands && <DropdownMenuItem onSelect={onCommands}><SquareSlash aria-hidden="true" />Commands<DropdownMenuShortcut>⌘/</DropdownMenuShortcut></DropdownMenuItem>}
            {onExport && <DropdownMenuItem onSelect={onExport}><Download aria-hidden="true" />Export as Markdown</DropdownMenuItem>}
          </DropdownMenuContent>
        </DropdownMenu>
        {onToggleRightPanel && (
          <button
            type="button"
            className={cn(HEADER_BUTTON, rightPanelOpen && "bg-accent text-foreground")}
            aria-label={rightPanelOpen ? "Hide side panel" : "Show side panel"}
            aria-pressed={!!rightPanelOpen}
            onClick={onToggleRightPanel}
          >
            <PanelRight className="size-4" aria-hidden="true" />
          </button>
        )}
      </div>
    </header>
  )
}
