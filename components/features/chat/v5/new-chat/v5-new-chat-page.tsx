"use client"

import { useEffect, useId, useMemo, useRef, useState } from "react"
import { ArrowRight, Bot, Check, ChevronDown, FileSpreadsheet, Hash, Loader2, Lock, Paperclip, User, Users, X } from "lucide-react"
import Link from "next/link"
import { AgentAvatar } from "@/components/ui/agent-avatar"
import { Combobox } from "@/components/ui/combobox"
import { Command, CommandEmpty, CommandGroup, CommandInput, CommandItem, CommandList } from "@/components/ui/command"
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover"
import { getModelLabel } from "@/lib/cli-adapters"

import { Input } from "@/components/ui/input"
import { Segmented } from "@/components/ui/segmented"
import { useSessionSafe } from "@/hooks/use-auth"
import { useRealtimeEventSafe } from "@/hooks/use-realtime"
import { useIssuePeople } from "@/hooks/use-issue-people"
import { parseSuggestedPrompts } from "@/lib/agent-suggestions"
import { cn } from "@/lib/utils"
import type { ChatTreeAgent } from "@/components/features/chat/chat-tree-data"
import { AGENT_WITHOUT_CREW } from "@/components/features/chat/composer/attachment-audience"
import { isWorkbookName } from "@/components/features/chat/artifact-context/sheet/workbook-file"

import { FirstSend, firstSendFailure, type FirstSendResult, type WorkbookImporter } from "./first-send"
import { leaveInRoomBox } from "@/components/features/conversations/room-draft"
import { forgetNewChatDraft, newChatDraftKey, readNewChatDraft, writeNewChatDraft } from "./new-chat-draft"
import { encodeApiPathSegment } from "@/lib/api-path-segment"
import { loadChatHistory } from "@/hooks/use-chat-history"
import { composerDraftKey, useComposerStore } from "@/stores/composer-store"
import { toast } from "@/lib/toast"
import { ChatStartError } from "@/lib/chat-v5-api"
import { greetingFor, helpLine } from "./greeting"
import { RoomSend, mentionedChannelAgents, roomTargetValid, type RoomTarget } from "./room-send"
import { SailsMark } from "./sails-mark"
import { PrivateChatInfo, PrivateChatNote } from "../private-chat-note"
import { useNewChatTools } from "./v5-new-chat-tools"
import { COMPOSER_MODES } from "../composer/v5-modes"
import { V5DropOverlay } from "../composer/v5-drop-overlay"
import { MentionAutocomplete, type CrewMember } from "../../composer/mention-autocomplete"

export type V5Recipient = "agent" | "person" | "group" | "channel"

/** The roster row the page needs: the list's row plus the agent's own suggestions and crew. */
export type V5NewChatAgent = ChatTreeAgent & { suggested_prompts?: string | null; crew?: { name: string } | null; llm_model?: string | null }

export interface V5Person { id: string; name: string }

export interface V5NewChatPageProps {
  canCreateAgent?: boolean
  workspaceId: string
  agents: V5NewChatAgent[]
  /** `?agent=<slug|id>` or the agent card's "New session" (N8). */
  initialAgentId?: string | null
  initialRecipient?: V5Recipient
  /** Defaults to the signed-in person's name. */
  userName?: string | null
  /** Defaults to the signed-in person's id; they are left out of the people pickers. */
  currentUserId?: string | null
  /** Defaults to the workspace's members. */
  people?: V5Person[]
  /** Makes a Sheet from a workbook picked before the first message (N5a). Without it the workbook is a plain attachment. */
  importWorkbook?: WorkbookImporter | null
  /** The agent chat exists and its first message is saved: open it. */
  onStarted: (result: FirstSendResult & { agentId: string }) => void
  /** A direct message, group or channel exists: open it in today's room thread. */
  onOpenRoom: (roomId: string) => void
  /**
   * The server refused the one-step start for a restricted member (403
   * `restricted_member`). With this the host takes the message down today's
   * path instead (a draft session); without it the page says why it cannot
   * start. Picked files come along: the host keeps them, with the text, in
   * that chat's composer (N5a) rather than dropping them.
   */
  onRestrictedMember?: (draft: { agentId: string; text: string; files: File[] }) => void
  /** For the note when the agent the URL names is not in this workspace. */
  workspaceName?: string | null
  /** Injected by tests so the greeting is not at the mercy of the clock. */
  now?: Date
  className?: string
}

const RECIPIENTS = [
  { value: "agent" as const, label: "Agent", icon: Bot },
  { value: "person" as const, label: "Person", icon: User },
  { value: "group" as const, label: "Group", icon: Users },
  { value: "channel" as const, label: "Channel", icon: Hash },
]

const MAX_FILES = 8

const SUGGESTION = "kit-tap min-h-8 coarse:min-h-[44px] max-w-full truncate rounded-lg border border-border bg-card px-3 text-label text-foreground hover:bg-accent focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"

const carriesFiles = (e: React.DragEvent) => Array.from(e.dataTransfer?.types ?? []).includes("Files")

function Token({ label, onRemove }: { label: string; onRemove: () => void }) {
  return <span className="inline-flex items-center gap-1 rounded-full bg-muted py-0.5 pl-2.5 pr-0.5 text-label text-foreground">
    {label}
    <button type="button" onClick={onRemove} aria-label={`Remove ${label}`} className="kit-tap inline-flex size-6 coarse:size-[44px] items-center justify-center rounded-full text-muted-foreground hover:bg-accent hover:text-foreground"><X aria-hidden className="size-3" /></button>
  </span>
}

/** N2: a searchable picker (the kit's Combobox). `value` shows the current pick; add-pickers leave it empty. */
function Picker({ label, placeholder, options, onPick, disabledReason, value = null }: { label: string; placeholder: string; options: { id: string; name: string; description?: string }[]; onPick: (id: string) => void; disabledReason?: string; value?: string | null }) {
  const reasonId = useId()
  return <div className="flex min-w-0 flex-1 flex-col gap-1">
    <Combobox ariaLabel={label} placeholder={placeholder} searchPlaceholder={/agent/i.test(label) ? "Search agents…" : "Search people…"}
      value={value} onChange={onPick} disabled={!!disabledReason} ariaDescribedBy={disabledReason ? reasonId : undefined}
      options={options.map((o) => ({ value: o.id, label: o.name, description: o.description }))} className="coarse:h-[44px]" />
    {disabledReason && <span id={reasonId} className="text-micro text-muted-foreground">{disabledReason}</span>}
  </div>
}

/** The roster by crew, crews in first-seen order; agents without a crew last. */
function byCrew(roster: V5NewChatAgent[]): { crew: string; agents: V5NewChatAgent[] }[] {
  const groups = new Map<string, V5NewChatAgent[]>()
  for (const a of roster) {
    const crew = a.crew?.name?.trim() || ""
    groups.set(crew, [...(groups.get(crew) ?? []), a])
  }
  const named = [...groups.entries()].filter(([crew]) => crew).map(([crew, agents]) => ({ crew, agents }))
  const loose = groups.get("")
  return loose ? [...named, { crew: named.length ? "Other agents" : "Agents", agents: loose }] : named
}

/**
 * The agent chip under the composer, on the right (08): avatar, name, model
 * and a menu of the agents this person can chat with.
 */
function AgentChip({ agent, roster, onPick }: { agent: V5NewChatAgent | null; roster: V5NewChatAgent[]; onPick: (id: string) => void }) {
  const model = agent?.llm_model ? getModelLabel(agent.llm_model) : null
  const [open, setOpen] = useState(false)
  return <Popover open={open} onOpenChange={setOpen}>
    <PopoverTrigger asChild>
      <button type="button" data-testid="agent-chip" aria-label={agent ? `Agent: ${agent.name}${model ? `, ${model}` : ""}. Change agent` : "Choose an agent"}
        className="kit-tap inline-flex min-w-0 max-w-[60%] items-center gap-1.5 rounded-md px-2 py-1 text-label text-foreground hover:bg-accent focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring coarse:min-h-[44px]">
        {agent && <AgentAvatar seed={agent.avatar_seed || agent.slug} style={agent.avatar_style} avatarUrl={agent.avatar_url} alt="" className="size-5 shrink-0 rounded" />}
        <span className="truncate font-medium">{agent ? agent.name : "Choose an agent"}</span>
        {model && <span className="shrink-0 text-muted-foreground">{model}</span>}
        <ChevronDown aria-hidden className="size-3.5 shrink-0 text-muted-foreground" />
      </button>
    </PopoverTrigger>
    <PopoverContent align="end" side="top" className="w-[min(320px,calc(100vw-24px))] p-0">
      <Command label="Search agents">
        <CommandInput placeholder="Search agents…" aria-label="Search agents" className="h-9 text-control" />
        <CommandList className="max-h-[min(320px,50dvh)]">
          <CommandEmpty>No matching agents.</CommandEmpty>
          {byCrew(roster).map((g) => <CommandGroup key={g.crew} heading={g.crew}>
            {g.agents.map((a) => <CommandItem key={a.id} value={`${a.name} ${a.id}`} keywords={[a.slug, g.crew]} data-testid={`agent-option-${a.slug}`}
              onSelect={() => { onPick(a.id); setOpen(false) }} className="min-h-9 gap-2 coarse:min-h-[44px]">
              <AgentAvatar seed={a.avatar_seed || a.slug} style={a.avatar_style} avatarUrl={a.avatar_url} alt="" className="size-5 rounded" />
              <span className="min-w-0 flex-1 truncate text-control text-foreground">{a.name}</span>
              {a.id === agent?.id && <Check aria-hidden className="size-3.5 shrink-0 text-primary-hover" />}
            </CommandItem>)}
          </CommandGroup>)}
        </CommandList>
      </Command>
    </PopoverContent>
  </Popover>
}

/** Whether the chat's saved message holds this text, or begins with it when only its beginning was kept. False also when it could not be read. */
async function savedAs(workspaceId: string, chatId: string, messageId: string, text: string, beginning: boolean): Promise<boolean> {
  const sessionSegment = encodeApiPathSegment(chatId)
  if (!messageId || !sessionSegment) return false
  const read = await loadChatHistory({ sessionSegment, workspaceId, sourceWasConfirmed: () => true, isCancelled: () => false, attempts: 1 })
  const saved = read?.kind === "ok" ? read.messages.find((m) => m.id === messageId)?.content : undefined
  // Attached files follow the text after a blank line.
  return saved === text.trim() || !!saved?.startsWith(beginning ? text.trim() : `${text.trim()}\n\n`)
}

/**
 * The New chat page (PRD 6.3, N1–N8). Nothing is created until Send; Send
 * does the whole first step and keeps the text and files on failure.
 */
export function V5NewChatPage(props: V5NewChatPageProps) {
  const { workspaceId, agents, onStarted, onOpenRoom, importWorkbook = null } = props
  const session = useSessionSafe()
  const userName = props.userName ?? session.data?.user?.name ?? null
  const me = props.currentUserId ?? session.data?.user?.id ?? null
  const fetched = useIssuePeople(workspaceId, props.people === undefined)
  const people = useMemo(() => (props.people ?? fetched.people).filter((p) => p.id !== me), [props.people, fetched.people, me])
  const roster = useMemo(() => agents.filter((a) => !a.expired_at && a.current_user_can_chat !== false), [agents])

  const [recipient, setRecipient] = useState<V5Recipient>(props.initialRecipient ?? "agent")
  const wanted = props.initialAgentId || null
  const isWanted = (a: V5NewChatAgent) => a.id === wanted || a.slug === wanted
  const initial = wanted ? roster.find(isWanted) : undefined
  // An agent the URL names is never swapped for another one: a message meant
  // for it must not reach a different agent (owner, 3 Dec). With no agent
  // named, the first allowed one is preselected.
  const [agentId, setAgentId] = useState<string | null>(initial?.id ?? (wanted ? null : roster[0]?.id ?? null))
  // The roster often arrives after the page opens. Until the person picks an
  // agent, the one the URL names wins as soon as it is in the roster.
  const pickedAgent = useRef(false)
  useEffect(() => {
    if (pickedAgent.current) return
    const next = wanted ? roster.find(isWanted)?.id ?? null : (roster.some((a) => a.id === agentId) ? agentId : roster[0]?.id ?? null)
    if (next !== agentId) setAgentId(next)
    // eslint-disable-next-line react-hooks/exhaustive-deps -- isWanted reads `wanted`
  }, [roster, wanted, agentId])
  const agent = roster.find((a) => a.id === agentId) ?? null
  // The named agent is not here (another workspace, or not one this person may chat with): say so.
  const namedElsewhere = !!wanted && agents.length > 0 && !roster.some(isWanted)
  const namedLocked = namedElsewhere ? agents.find(isWanted) : undefined
  const unknownAgentNote = namedElsewhere && !agent
    ? namedLocked ? `You can't chat with ${namedLocked.name} here. Choose an agent to start.` : `This agent isn't in ${props.workspaceName?.trim() || "this workspace"}. Choose an agent to start.`
    : null
  const [personId, setPersonId] = useState<string>("")
  const [members, setMembers] = useState<string[]>([])
  const [channelName, setChannelName] = useState("")
  const [visibility, setVisibility] = useState<"public" | "private">("public")
  const [channelAgents, setChannelAgents] = useState<string[]>([])
  const [channelMembers, setChannelMembers] = useState<string[]>([])

  const [text, setText] = useState("")
  const [files, setFiles] = useState<File[]>([])
  const [error, setError] = useState<string | null>(null)
  // What `error` says of a failed send stands until the connection is back, when
  // it was lost, or the text changes. A note about what was kept stays.
  const failed = useRef<"unreachable" | "refused" | null>(null)
  const forgetFailure = () => {
    if (failed.current) setError(null)
    failed.current = null
  }
  useRealtimeEventSafe("realtime.reconnected", () => { if (failed.current === "unreachable") forgetFailure() })
  const [sending, setSending] = useState(false)
  // A second click lands before React re-renders the disabled button; this latch holds it off.
  const busy = useRef(false)
  const firstSend = useRef(new FirstSend())
  const roomSend = useRef(new RoomSend())
  // What is written here survives a reload and a new sign-in (new-chat-draft.ts).
  const draftKey = me ? newChatDraftKey(me, workspaceId, wanted) : null
  const restoredKey = useRef<string | null>(null)
  // The beginning of a text that did not fit the tab's storage, as it came back.
  const keptBeginning = useRef<string | null>(null)
  useEffect(() => {
    if (!draftKey || restoredKey.current === draftKey) return
    restoredKey.current = draftKey
    const draft = readNewChatDraft(draftKey)
    if (!draft || text.trim()) return
    setText(draft.text)
    // The recipient comes back too: words meant for a person must not go to an agent.
    if (RECIPIENTS.some((r) => r.value === draft.recipient)) setRecipient(draft.recipient as V5Recipient)
    if (draft.agentId) { pickedAgent.current = true; setAgentId(draft.agentId) }
    if (draft.attempt) firstSend.current.resume(draft.attempt)
    if (draft.room) {
      setPersonId(draft.room.personId)
      setMembers(draft.room.members)
      setChannelName(draft.room.channelName)
      setVisibility(draft.room.visibility)
      setChannelAgents(draft.room.channelAgents)
      setChannelMembers(draft.room.channelMembers)
    }
    if (draft.roomAttempt) roomSend.current.resume(draft.roomAttempt)
    keptBeginning.current = draft.cut ? draft.text : null
    const kept = draft.cut ? "This tab had no room for your whole message. Check it before you send it again." : ""
    const attach = draft.fileNames.length > 0 ? `${kept ? "Its files were not kept." : "Your message was kept, but its files were not."} Attach again: ${draft.fileNames.join(", ")}.` : ""
    if (kept || attach) setError([kept, attach].filter(Boolean).join(" "))
    // eslint-disable-next-line react-hooks/exhaustive-deps -- once per draft; `text` only says whether typing came first
  }, [draftKey])
  const started = useRef(false)
  const keepDraft = () => {
    if (!draftKey || restoredKey.current !== draftKey || started.current) return
    writeNewChatDraft(draftKey, { text, recipient, agentId: pickedAgent.current ? agentId : null, fileNames: files.map((f) => f.name), attempt: firstSend.current.attempt,
      room: recipient === "agent" ? null : { personId, members, channelName, visibility, channelAgents, channelMembers }, roomAttempt: roomSend.current.attempt,
      ...(keptBeginning.current === text ? { cut: true } : {}) })
  }
  useEffect(keepDraft, [draftKey, text, recipient, agentId, files, sending, personId, members, channelName, visibility, channelAgents, channelMembers])
  const forgetDraft = () => {
    started.current = true
    if (draftKey) forgetNewChatDraft(draftKey)
  }
  const composer = useRef<HTMLTextAreaElement>(null)
  // A public channel's first message can @mention the agents added to it (C7): the same picker as the room thread.
  const channelMentionMembers = useMemo<CrewMember[]>(() => recipient === "channel" && visibility === "public"
    ? roster.filter((a) => channelAgents.includes(a.id)).map((a) => ({ id: a.id, slug: a.slug, name: a.name, kind: "agent" as const }))
    : [], [recipient, visibility, roster, channelAgents])
  const pickMention = (member: CrewMember, atIndex: number) => {
    const ws = text.slice(atIndex).search(/\s/)
    const end = ws === -1 ? text.length : atIndex + ws
    setText(text.slice(0, atIndex) + "@" + member.slug + " " + text.slice(end))
    requestAnimationFrame(() => {
      const caret = atIndex + member.slug.length + 2
      composer.current?.focus()
      composer.current?.setSelectionRange(caret, caret)
    })
  }
  useEffect(() => { composer.current?.focus() }, [])

  const hour = (props.now ?? new Date()).getHours()
  const nameOf = (id: string) => people.find((p) => p.id === id)?.name ?? "Workspace member"
  const agentName = (id: string) => roster.find((a) => a.id === id)?.name ?? "Agent"
  const chips = recipient === "agent" ? parseSuggestedPrompts(agent?.suggested_prompts).slice(0, 3) : []

  const target: RoomTarget | null = recipient === "person" ? { kind: "person", userId: personId }
    : recipient === "group" ? { kind: "group", title: members.map(nameOf).join(", ").slice(0, 120), memberIds: members }
    : recipient === "channel" ? { kind: "channel", name: channelName, visibility, agentIds: visibility === "public" ? channelAgents : [], ...(visibility === "private" ? { memberIds: channelMembers } : {}) }
    : null
  const ready = recipient === "agent" ? !!agent && !!text.trim() : !!target && roomTargetValid(target) && (recipient === "channel" || !!text.trim())

  const changeRecipient = (next: V5Recipient) => {
    if (sending) return
    setRecipient(next)
    failed.current = null
    setError(null)
    firstSend.current.reset()
    roomSend.current.reset()
  }

  const addFiles = (list: FileList | File[] | null) => {
    if (!list || list.length === 0) return
    setFiles((old) => {
      const next = [...old]
      for (const f of Array.from(list)) if (!next.some((o) => o.name === f.name && o.size === f.size && o.lastModified === f.lastModified)) next.push(f)
      if (next.length > MAX_FILES) setError(`Attach at most ${MAX_FILES} files to one message.`)
      return next.slice(0, MAX_FILES)
    })
  }

  // The thread composer's "+", mode (flagged) and dictation, feeding this page's draft.
  const composerTools = useNewChatTools({ text, setText, onFiles: addFiles, disabled: sending, resetKey: agentId ?? "" })
  // 08 under the modes flag: the agent's suggestions, then the three non-chat modes as starters.
  const modeChips = recipient === "agent" && composerTools.modesEnabled ? COMPOSER_MODES.filter((m) => m.id !== "chat") : []

  // C3 on this page: a file drag anywhere on the page shows "Drop to add to the chat".
  const page = useRef<HTMLElement>(null)
  const dragDepth = useRef(0)
  const [dropRect, setDropRect] = useState<DOMRect | null>(null)
  useEffect(() => {
    const clear = () => { dragDepth.current = 0; setDropRect(null) }
    window.addEventListener("dragend", clear)
    window.addEventListener("drop", clear)
    return () => { window.removeEventListener("dragend", clear); window.removeEventListener("drop", clear) }
  }, [])
  const dropHandlers = recipient === "agent" && !sending ? {
    onDragEnter: (e: React.DragEvent) => {
      if (!carriesFiles(e)) return
      dragDepth.current++
      if (dragDepth.current === 1 && page.current) setDropRect(page.current.getBoundingClientRect())
    },
    onDragLeave: (e: React.DragEvent) => {
      if (!carriesFiles(e)) return
      dragDepth.current = Math.max(0, dragDepth.current - 1)
      if (dragDepth.current === 0) setDropRect(null)
    },
    onDragOver: (e: React.DragEvent) => { if (carriesFiles(e)) e.preventDefault() },
    onDrop: (e: React.DragEvent) => {
      dragDepth.current = 0
      setDropRect(null)
      if (e.dataTransfer?.files?.length) { e.preventDefault(); addFiles(e.dataTransfer.files) }
    },
  } : {}

  async function send() {
    if (!ready || busy.current) return
    busy.current = true
    setSending(true)
    failed.current = null
    setError(null)
    try {
      if (recipient === "agent" && agent) {
        // The key is stored before the request leaves: its answer may be lost, and the page too.
        firstSend.current.prepare(agent.id)
        keepDraft()
        const { mayHoldEarlierText, ...result } = await firstSend.current.send({ workspaceId, agentId: agent.id, text, files, importWorkbook })
        // Changed after a try whose answer was lost: if that try is what arrived, the new words wait in the chat's box.
        if (mayHoldEarlierText && me && !(await savedAs(workspaceId, result.chatId, result.messageId, text, keptBeginning.current === text))) {
          useComposerStore.getState().setDraft(composerDraftKey(me, result.chatId), text)
          toast.warning("Your first version of this message had already been sent. The new one is in the message box.")
        }
        forgetDraft()
        onStarted({ ...result, agentId: agent.id })
      } else if (target) {
        const asked = target.kind === "channel" ? mentionedChannelAgents(text, roster.filter((a) => target.agentIds.includes(a.id))) : []
        const result = await roomSend.current.send(workspaceId, target, text, asked)
        // Same as above: the room holds the first version, the new words wait in its box.
        if (result.earlierText && me) {
          leaveInRoomBox(workspaceId, me, result.roomId, text)
          toast.warning("Your first version of this message had already been sent. The new one is in the message box.")
        }
        forgetDraft()
        onOpenRoom(result.roomId)
      }
    } catch (e) {
      if (recipient === "agent" && agent && props.onRestrictedMember && e instanceof ChatStartError && e.code === "restricted_member") {
        forgetDraft()
        props.onRestrictedMember({ agentId: agent.id, text, files })
        return
      }
      // The text and files stay; the next Send resumes with the same key.
      failed.current = e instanceof TypeError || (e instanceof ChatStartError && e.code === "network") ? "unreachable" : "refused"
      setError(recipient === "agent" ? firstSendFailure(e) : e instanceof Error && e.message ? e.message : "The conversation could not be started. Try again.")
    } finally {
      busy.current = false
      setSending(false)
    }
  }

  const sendLabel = recipient === "channel" && !text.trim() ? "Create channel" : "Send"
  return <main ref={page} className={cn("flex min-h-full flex-col items-center justify-center px-4 pb-[12vh] pt-10 coarse:py-6", props.className)} aria-labelledby="v5-new-chat-greeting"
    {...dropHandlers}>
    <V5DropOverlay rect={dropRect} agentName={agent?.name ?? "The agent"} />
    <div className="flex w-full max-w-[680px] flex-col gap-5">
      <header className="flex flex-col items-center gap-2 text-center">
        <SailsMark className="mb-1 h-10 w-auto" />
        <h1 id="v5-new-chat-greeting" className="text-display font-semibold text-foreground">{greetingFor(hour, userName)}</h1>
        <p className="text-body text-muted-foreground" data-testid="help-line">{recipient === "agent" ? helpLine(agent?.name) : recipient === "person" ? "Who do you want to write to?" : recipient === "group" ? "Who should be in the group?" : "Set up a channel for your team."}</p>
      </header>

      <div className="flex flex-col gap-2">
        <div className="flex justify-center"><Segmented ariaLabel="Recipient" value={recipient} onChange={changeRecipient} options={RECIPIENTS} /></div>

        {recipient === "agent" && roster.length === 0 && (
          <p className="text-label text-muted-foreground">
            No agents you can chat with yet.{" "}
            {props.canCreateAgent ? (
              <>
                Open Crews to add your first agent, then come back to Chat.{" "}
                <Link href="/crews" className="underline">Open Crews</Link>
              </>
            ) : "Ask your workspace admin for access to an agent."}
          </p>
        )}
        {recipient === "agent" && unknownAgentNote && <p role="status" data-testid="unknown-agent" className="text-center text-label text-chip-warn-fg">{unknownAgentNote}</p>}

        {recipient === "person" && <Picker label="Person" placeholder="Choose a person" value={personId || null} options={people} onPick={(id) => { setPersonId(id); roomSend.current.reset() }} />}

        {recipient === "group" && <div className="flex flex-col gap-2" data-testid="group-members">
          {members.length > 0 && <div className="flex flex-wrap gap-1.5" aria-label="Group members" role="list">
            {members.map((id) => <span role="listitem" key={id}><Token label={nameOf(id)} onRemove={() => { setMembers((m) => m.filter((x) => x !== id)); roomSend.current.reset() }} /></span>)}
          </div>}
          <Picker label="Add a member" placeholder="Add a member…" options={people.filter((p) => !members.includes(p.id))} onPick={(id) => { setMembers((m) => [...m, id]); roomSend.current.reset() }} />
          {/* N3: an agent's reply would be readable across the workspace, so groups hold people only for now. */}
          <p data-testid="group-people-only" className="text-micro text-muted-foreground">Groups are for people only. To work with an agent, start a chat with it or add it to a public channel.</p>
        </div>}

        {recipient === "channel" && <fieldset className="flex flex-col gap-2 rounded-lg border border-border p-3" data-testid="channel-form">
          <legend className="px-1 text-label text-muted-foreground">New channel</legend>
          <label className="flex flex-col gap-1">
            <span className="text-label text-foreground">Name</span>
            <Input value={channelName} maxLength={120} onChange={(e) => setChannelName(e.target.value)} placeholder="e.g. launch-planning" />
          </label>
          <Segmented ariaLabel="Visibility" value={visibility} onChange={setVisibility} options={[{ value: "public", label: "Public", icon: Hash }, { value: "private", label: "Private", icon: Lock }]} />
          <p className="text-micro text-muted-foreground">{visibility === "public" ? "Everyone in the workspace can find and read it." : "Only the people you add can see it."}</p>
          {visibility === "private" && <>
            {channelMembers.length > 0 && <div className="flex flex-wrap gap-1.5" role="list" aria-label="Channel members">
              {channelMembers.map((id) => <span role="listitem" key={id}><Token label={nameOf(id)} onRemove={() => { setChannelMembers((m) => m.filter((x) => x !== id)); roomSend.current.reset() }} /></span>)}
            </div>}
            <Picker label="Add a member" placeholder="Add a member…" options={people.filter((p) => !channelMembers.includes(p.id))} onPick={(id) => { setChannelMembers((m) => [...m, id]); roomSend.current.reset() }} />
          </>}
          {visibility === "public" && channelAgents.length > 0 && <div className="flex flex-wrap gap-1.5" role="list" aria-label="Channel agents">
            {channelAgents.map((id) => <span role="listitem" key={id}><Token label={agentName(id)} onRemove={() => setChannelAgents((a) => a.filter((x) => x !== id))} /></span>)}
          </div>}
          <Picker label="Add an agent" placeholder="Add an agent…" options={roster.filter((a) => !channelAgents.includes(a.id))} onPick={(id) => setChannelAgents((a) => [...a, id])}
            disabledReason={visibility === "private" ? "Agents can't join a private channel yet. Use a public channel to work with an agent." : undefined} />
        </fieldset>}
      </div>

      {recipient === "agent" && roster.length > 0 && <PrivateChatNote userId={me} />}
      <form className="flex flex-col gap-1" onSubmit={(e) => { e.preventDefault(); void send() }}>
       {recipient === "agent" && composerTools.status}
       <div className="relative flex flex-col gap-2 rounded-xl border border-control-border bg-card p-2 shadow-sm focus-within:ring-2 focus-within:ring-ring">
        {channelMentionMembers.length > 0 && <MentionAutocomplete text={text} textareaRef={composer} members={channelMentionMembers} onPick={pickMention} />}
        <label className="sr-only" htmlFor="v5-new-chat-composer">Message</label>
        <textarea id="v5-new-chat-composer" ref={composer} value={text} rows={3} onChange={(e) => { setText(e.target.value); forgetFailure() }}
          placeholder={recipient === "agent" && agent ? `Ask ${agent.name} anything · drop files or paste a screenshot` : "Write a message…"}
          onKeyDown={(e) => { if (e.key === "Enter" && !e.shiftKey && !e.nativeEvent.isComposing) { e.preventDefault(); void send() } }}
          onPaste={recipient === "agent" ? (e) => { if (e.clipboardData?.files?.length) { e.preventDefault(); addFiles(e.clipboardData.files) } } : undefined}
          className="min-h-[72px] w-full resize-none bg-transparent py-1 pl-2 pr-11 text-body text-foreground placeholder:text-muted-foreground focus:outline-none" />
        <button type="submit" disabled={!ready || sending} aria-busy={sending} aria-label={sending ? "Sending…" : sendLabel} title={sendLabel}
          className="kit-tap absolute right-2 top-2 inline-flex size-8 items-center justify-center rounded-md bg-primary text-primary-foreground transition-colors hover:bg-primary/90 disabled:bg-transparent disabled:text-muted-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring max-sm:size-[44px] coarse:size-[44px]">
          {sending ? <Loader2 aria-hidden className="size-4 animate-spin motion-reduce:animate-none" /> : <ArrowRight aria-hidden className="size-4" />}
        </button>
        {files.length > 0 && <ul className="flex flex-wrap gap-1.5 px-1" aria-label="Attached files">
          {files.map((f) => <li key={`${f.name}-${f.size}-${f.lastModified}`} className="inline-flex items-center gap-1 rounded-md bg-muted py-0.5 pl-2 pr-0.5 text-label">
            {isWorkbookName(f.name) ? <FileSpreadsheet aria-hidden className="size-3.5 text-sheet" /> : <Paperclip aria-hidden className="size-3.5 text-muted-foreground" />}
            <span className="max-w-[200px] truncate">{f.name}</span>
            {isWorkbookName(f.name) && importWorkbook && f === files.find((x) => isWorkbookName(x.name)) && <span className="text-micro text-muted-foreground">· opens as a Sheet</span>}
            <button type="button" disabled={sending} onClick={() => setFiles((old) => old.filter((x) => x !== f))} aria-label={`Remove ${f.name}`} className="kit-tap inline-flex size-6 coarse:size-[44px] items-center justify-center rounded text-muted-foreground hover:bg-accent"><X aria-hidden className="size-3" /></button>
          </li>)}
        </ul>}
        {recipient === "agent" && files.length > 0 && agent?.crew_id === null && (
          <p role="status" className="px-1 text-label text-muted-foreground">{AGENT_WITHOUT_CREW}</p>
        )}
        {recipient === "agent" && files.length > 0 && !text.trim() && (
          <p role="status" className="px-1 text-label text-muted-foreground">
            {files.length === 1 ? "Add a message to send this file." : "Add a message to send these files."}
            {files.some(file => isWorkbookName(file.name)) && " For example, ‘Summarize the first sheet.’"}
          </p>
        )}
       </div>
        {/* Under the box: the composer tools on the left (F5's slot), the agent chip on the right. */}
        <div className="flex min-w-0 items-center gap-1 px-1" data-testid="composer-row">
          {recipient === "agent" && composerTools.tools}
          <span className="flex-1" />
          {recipient === "agent" && roster.length > 0 && <AgentChip agent={agent} roster={roster} onPick={(id) => { pickedAgent.current = true; setAgentId(id); firstSend.current.reset() }} />}
        </div>
      </form>
      {error && <p role="alert" className="-mt-2 px-1 text-label text-destructive">{error}</p>}
      {recipient === "agent" && <p className="-mt-2 flex items-center justify-center gap-1.5 px-1 text-micro text-muted-foreground" data-testid="private-note"><Lock aria-hidden className="size-3" /><PrivateChatInfo label="New private session · workspace owners, admins and managers can read it. Who can see this chat" className="rounded-sm text-left underline decoration-dotted underline-offset-2 hover:text-foreground focus-visible:outline-none focus-visible:ring-[3px] focus-visible:ring-ring/50 coarse:min-h-[44px]">New private session · workspace owners, admins and managers can read it</PrivateChatInfo></p>}

      {(chips.length > 0 || modeChips.length > 0) && <div className="flex flex-wrap justify-center gap-2" aria-label="Suggestions" data-testid="suggestions">
        {chips.map((c) => <button key={c} type="button" onClick={() => { setText(c); composer.current?.focus() }} className={SUGGESTION}>{c}</button>)}
        {modeChips.map((m) => <button key={m.id} type="button" data-testid={`starter-mode-${m.id}`} title={m.description} aria-pressed={composerTools.mode === m.id}
          onClick={() => { composerTools.setMode(composerTools.mode === m.id ? "chat" : m.id); composer.current?.focus() }}
          className={cn(SUGGESTION, "inline-flex items-center gap-1.5", composerTools.mode === m.id && "border-primary/40 bg-primary/10 text-primary hover:bg-primary/15")}>
          <m.icon aria-hidden className="size-3.5 shrink-0" />{m.label}
        </button>)}
      </div>}
    </div>
  </main>
}

/** ⇧⌘O (⇧Ctrl+O elsewhere) opens New chat (PRD N6). The page host wires it to its route. */
export function useNewChatHotkey(onOpen: () => void, enabled = true) {
  const ref = useRef(onOpen)
  ref.current = onOpen
  useEffect(() => {
    if (!enabled) return
    const handler = (e: KeyboardEvent) => {
      if (!e.shiftKey || e.altKey || !(e.metaKey || e.ctrlKey) || e.key.toLowerCase() !== "o") return
      e.preventDefault()
      ref.current()
    }
    window.addEventListener("keydown", handler)
    return () => window.removeEventListener("keydown", handler)
  }, [enabled])
}
