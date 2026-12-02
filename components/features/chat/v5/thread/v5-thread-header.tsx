"use client"

import { useEffect, useRef, useState } from "react"
import { Check, Download, Link2, Lock, MoreHorizontal, PanelRight, Pencil, Plus, SquareSlash } from "lucide-react"
import { AgentAvatar } from "@/components/ui/agent-avatar"
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover"
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuShortcut, DropdownMenuTrigger } from "@/components/ui/dropdown-menu"
import { cn } from "@/lib/utils"
import { V5AgentCard, type V5AgentCardAgent } from "./v5-agent-card"

const HEADER_BUTTON = "inline-flex h-8 items-center justify-center gap-1.5 rounded-md px-2 text-label text-muted-foreground transition-colors hover:bg-accent hover:text-foreground focus-visible:outline-none focus-visible:ring-[3px] focus-visible:ring-ring/50 coarse:min-h-[44px] coarse:min-w-[44px]"

function CopyLink() {
  const [copied, setCopied] = useState(false)
  const timer = useRef<ReturnType<typeof setTimeout>>(undefined)
  useEffect(() => () => clearTimeout(timer.current), [])
  return (
    <button
      type="button"
      className={HEADER_BUTTON}
      aria-label="Copy link to this session"
      title="Copy link to this session"
      onClick={() => {
        navigator.clipboard?.writeText(window.location.href).then(() => {
          setCopied(true)
          clearTimeout(timer.current)
          timer.current = setTimeout(() => setCopied(false), 1500)
        }).catch(() => {})
      }}
    >
      {copied ? <Check className="size-4 text-success" aria-hidden="true" /> : <Link2 className="size-4" aria-hidden="true" />}
      <span className="hidden lg:inline">{copied ? "Copied" : "Copy link"}</span>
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
}

/**
 * The thread header (PRD V2): the agent's face and name (a button that opens
 * the agent card, V3), its crew, the session name with a lock for a private
 * session, then Copy link, More and the right-panel toggle.
 */
export function V5ThreadHeader({ agent, sessionTitle, isPrivate = false, onNewSession, onRename, onCommands, onExport, rightPanelOpen, onToggleRightPanel, onOpenMemory, leading }: V5ThreadHeaderProps) {
  const [cardOpen, setCardOpen] = useState(false)
  const title = sessionTitle?.trim() || "New session"
  return (
    <header data-testid="v5-thread-header" className="flex min-h-[52px] shrink-0 items-center gap-2 border-b px-3 py-1.5 md:px-4">
      {leading}
      {/* The agent outranks the session title: the title truncates first (it
          grows from zero), the agent keeps its width up to 45% of the header,
          and inside it the crew gives way before the name. */}
      <Popover open={cardOpen} onOpenChange={setCardOpen}>
        <PopoverTrigger asChild>
          <button type="button" aria-label={`About ${agent.name}`} data-testid="v5-header-agent" className="flex min-w-0 max-w-[45%] shrink-0 items-center gap-2 rounded-md px-1 py-1 text-left hover:bg-accent focus-visible:outline-none focus-visible:ring-[3px] focus-visible:ring-ring/50 max-sm:max-w-none max-sm:shrink coarse:min-h-[44px]">
            <AgentAvatar seed={agent.avatar_seed || agent.slug} style={agent.avatar_style} avatarUrl={agent.avatar_url} alt="" className="size-6 shrink-0 rounded-md" />
            <span className="min-w-[2.5rem] truncate text-body font-semibold text-foreground">{agent.name}</span>
            {agent.crew?.name && <span className="hidden min-w-0 shrink-[4] truncate text-label text-muted-foreground sm:inline">{agent.crew.name}</span>}
          </button>
        </PopoverTrigger>
        <PopoverContent align="start" className="w-auto p-4">
          <V5AgentCard
            agent={agent}
            onOpenMemory={onOpenMemory ? () => { setCardOpen(false); onOpenMemory() } : undefined}
            onNewSession={onNewSession ? () => { setCardOpen(false); onNewSession() } : undefined}
          />
        </PopoverContent>
      </Popover>
      <span className="text-muted-foreground-soft max-sm:hidden" aria-hidden="true">/</span>
      <h1 className="flex min-w-0 flex-1 basis-0 items-center gap-1.5 text-body text-foreground max-sm:sr-only">
        <span className="truncate" data-testid="v5-session-title">{title}</span>
        {isPrivate && (
          <span className="inline-flex shrink-0 items-center text-muted-foreground" title="Private session">
            <Lock className="size-3.5" aria-hidden="true" />
            <span className="sr-only">Private session</span>
          </span>
        )}
      </h1>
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
