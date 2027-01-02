"use client"

import { HeldSends } from "./held-sends"
import { RunCheck } from "./run-check"
import { NetworkAccessRequests } from "@/components/features/crews/network-access-requests"
import { ARTIFACT_CREW_NOT_ALLOWED, SEND_REFUSED, SEND_REFUSED_BUSY, SHEET_CONSENT_STALE, SHEET_SEND_UNCONFIRMED } from "@/lib/artifact-refusal"
import { useArtifactProjectAvailability } from "@/hooks/use-artifact-project-availability"

import Link from "next/link"
import dynamic from "next/dynamic"
import { Spinner } from "@/components/ui/spinner"
import { useAttachmentScope } from "@/hooks/use-attachment-scope"
import { ChatSessionSource } from "./chat-session-source"
import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, type CSSProperties, type ReactNode } from "react"
import { AnimatePresence } from "motion/react"
import {
  Bot,
  Command,
  Check,
  Link2,
  Users,
  Search,
  Download,
  Slash as SlashIcon,
  ChevronLeft,
  ChevronRight,
} from "lucide-react"
import { StatusPill } from "@/components/ui/status-pill"
import { toast } from "sonner"
import { sheetSendGate, waitForSheet } from "@/lib/wait-for-sheet"
import { splitAttachmentBlock, withoutAttachedFiles } from "@/lib/attachment-message"
import { cn } from "@/lib/utils"
import { historyMetadata, isNativeCraftInstruction } from "@/lib/native-craft-instruction"
import { encodeApiPathSegment, requireApiPathSegment } from "@/lib/api-path-segment"

import {
  Conversation,
  ConversationContent,
  ConversationScrollButton,
  ConversationEmptyState,
} from "@/components/ai-elements/conversation"
import { MessageAnchorRelease } from "./message-anchor-release"
import { renderAskTemplate } from "@/lib/ask-template"
import { playSoundOnce } from "@/lib/notification-sound-coordinator"
import { useChat, type ChatTurn } from "@/hooks/use-chat"
import { loadChatHistory, type ChatHistoryResult } from "@/hooks/use-chat-history"
import { HistoryLoadError } from "./v5/states/history-load-error"
import { ConversationUnavailable } from "./v5/states/conversation-unavailable"
import { NOT_RUN_PREFIX, resendableNotRun, staleSheetOfNotRun } from "@/lib/chat-not-run"
import { checkpointSchema } from "@/lib/chat-event-contract"
import { useSession } from "@/hooks/use-auth"
import { useWorkspace } from "@/hooks/use-workspace"
import { useAccessMode } from "@/hooks/use-access-mode"
import { WsUnavailableError, type WSTicket } from "@/hooks/use-websocket"
import { messagesSignature, useRestrictedChatPoll } from "@/hooks/use-restricted-chat-poll"
import { useDrawerStore } from "@/stores/drawer-store"

import { TurnRenderer } from "./turn-renderer"
import { QueryClient, QueryClientContext, QueryClientProvider, useQueryClient } from "@tanstack/react-query"
import { useContext } from "react"
import { useChatEntityRefs } from "@/hooks/use-chat-entity-refs"
import { useIsMobile } from "@/hooks/use-mobile"
import { anchorEntityRefs, type EntityRef } from "@/lib/chat-entity-cards"
import { IssueEntityCard } from "./issue-entity-card"
import { ChatProposalCard } from "./chat-proposal-card"
import { ChatDecisionCard } from "./chat-decision-card"
import { DecisionWaitingSection } from "./decision-waiting-section"
import { useChatDecisions } from "@/hooks/use-chat-decisions"
import { useChatE2Cards } from "@/hooks/use-chat-e2-cards"
import { useIssuePeople } from "@/hooks/use-issue-people"
import { useWorkspaceAgentDirectory } from "@/hooks/use-workspace-agent-directory"
import type { DecisionRef, ProposalRef } from "@/lib/chat-e2-cards"
import type { PanelTarget } from "./chat-issue-panel"
import { Sheet, SheetContent, SheetTitle } from "@/components/ui/sheet"
import { PinToTopSpacer } from "./pin-to-top-spacer"
import { RightPanel } from "./right-panel"
import { RightRail } from "./right-rail"
import { RightDrawer } from "./right-drawer"
import { SlashPalette } from "./composer/slash-palette"
import { SlashActionModal } from "./composer/slash-action-modal"
import type { SlashActionSchema as ServerSlashCommand } from "@/hooks/use-slash-commands"
import { type CrewMember } from "./composer/mention-autocomplete"
import { ChatComposer } from "./composer/chat-composer"
import { RunPreflight } from "./run-preflight"
import { DocumentResultCards } from "./document-result-cards"
import type { ViewerTarget } from "./artifact-viewer/types"
import { SavedDocumentPanel } from "./artifacts/saved-document-panel"
import { useDocumentsAvailability } from "@/hooks/use-documents-availability"
import { confirmSheetChat, workbookUploadLimitBytes } from "./artifact-context/sheet/workbook-upload"
import { usePageCreationAccess } from "@/hooks/use-page-creation-access"
import { ArtifactContextCards, type OpenLinked } from "./artifact-context/artifact-context-cards"
import { ArtifactLibraryHost } from "./artifact-context/artifact-library-host"
import { LinkedArtifactPanel, type LinkedActive } from "./artifact-context/linked-artifact-panel"
import { ArtifactViewerProvider, type ArtifactViewerTarget } from "./artifact-context/projects/artifact-viewer-context"
import { SheetPanelProvider, type SheetChatFile } from "./artifact-context/sheet/sheet-panel-context"
import { SheetMessageChip } from "./artifact-context/sheet/sheet-message-chip"
import { publishAgentVersion } from "@/lib/mooring/native-agent-version"
import { useSetAgentEdits } from "./artifact-context/craft/use-agent-edits"
import { CraftDocumentChip, useCraftDocumentConsent } from "./artifact-context/craft/craft-document-consent"
import { SHEET_CONSENT_STALE_NOTICE, useSheetMessage } from "./artifact-context/sheet/use-sheet-message"
import { SheetFromFileRow } from "./artifact-context/sheet/sheet-from-file"
import { ConversationSheetLinks } from "./artifact-context/sheet/conversation-sheet-links"
import { conversationSheets, rememberConversationSheet } from "./artifact-context/sheet/conversation-sheets"
import { conversationRefsKey, useConversationSheets } from "./artifact-context/sheet/use-conversation-sheets"
import { useSheetAgentAccess } from "./artifact-context/sheet/use-sheet-agent-access"
import { askEditorToLeave, keepTyping, saveUnknown, whileInSight } from "@/components/features/pages/ask-editor-to-leave"
import type { NativeCraftHostStatus, NativeLeave } from "@/components/features/pages/native-craft-editor-host"
import { SheetIntakeProvider, sheetReplacesAttachment, splitForSheets, withdrawSheetAttachment, type SheetOffer } from "./artifact-context/sheet/sheet-intake"
import { SheetName } from "./artifact-context/sheet/sheet-name"
import { SheetSidePanel } from "./artifact-context/sheet/sheet-side-panel"
import { useDocumentOffer } from "./artifact-context/use-document-offer"
import { RememberDocument, useCurrentOpenDocument, withOpenDocument } from "./artifact-context/open-document"
import { confirmLeaveUnsavedSheet } from "./artifact-context/sheet/confirm-unsaved-sheet"
import { DocumentCloser, navigationAllowed } from "@/hooks/use-navigation-guard"
import { artifactCommentMessage, type ArtifactAgentRequest } from "./artifact-context/viewer/agent-dispatch"
import { ChatArtifactPanel } from "@/components/features/artifacts-library/kinds/chat-artifact-panel"
import { chatFilesRealtimeSheet } from "@/lib/feature-flags"
import { chatColumnClass, viewerAsideClass } from "./artifact-context/viewer/viewer-placement"
import { PanelResizer, useSplitWidth } from "./split/panel-resizer"
import { ComposerArtifactContextStrip } from "./artifact-context/composer/composer-artifact-context"
import { useComposerArtifactState } from "./artifact-context/use-composer-artifact-state"
import { useServerConfirmedPrivate } from "./artifact-context/use-server-chat-visibility"
import { PARTICIPANTS_MAX_AGE_MS, deriveChatPrivacy, type ParticipantsLoad } from "./artifact-context/chat-privacy"
import { useConversationLinks } from "./artifact-context/use-artifact-context-data"
import { checkChatMessageSize } from "./hooks/use-message-submit"
import { VirtualConversation, virtualChatEnabled } from "./virtual-conversation"
import { v5LayoutFor } from "./v5/panel/use-panel-layout"
import { ArtifactPane } from "./artifact/artifact-pane"
import { RestrictedFiles } from "./files/restricted-files"
import { RestrictedMemory } from "./restricted-memory"
import { Button } from "@/components/ui/button"
import { ProjectInputPicker } from "./files/project-input-picker"
import { useArtifactStore } from "@/stores/artifact-store"
import { isClientArtifactPath } from "./artifact/artifact-scope"
import { relativeToAgent } from "./files/file-scope"
import { FollowUps } from "./suggestions/follow-ups"
import { AskRail } from "./asks/ask-rail"
import { useAskForms } from "./asks/use-ask-forms"
import { lookupAskProvenance } from "./asks/ask-provenance"
import { askFormsFromColumn, type AskForm } from "./asks/types"
import { ConversationSearch } from "./search/conversation-search"
import { V5ChatPanelSurface } from "./v5/v5-chat-panel-surface"
import { v5PaletteShortcuts } from "./v5/v5-slots"
import { skillDraftHref } from "@/components/features/skills/skill-draft-handoff"
import { artifactDraftsOf } from "./v5/panel/artifact-drafts"
import { useHeldOpen } from "./v5/panel/use-held-open"
import { useDocumentExpanded } from "./v5/panel/use-document-expanded"
import { closePanelDocument, panelHasUnsavedWork, topDocumentUnsaved, useTopDocument } from "./v5/panel/use-top-document"
import { chatAttachmentHref, listChatAttachments, type ChatAttachment } from "@/lib/crew-files/origins"
import { V5TopDocument } from "./v5/panel/top-document"
import { HandoverDocument, HandoverDocuments, HandoverLine, useDocumentHandover } from "@/components/features/pages/document-handover"
import { findAttachmentTarget } from "./v5/panel/attachment-preview"
import { V5Queue } from "./v5/composer/v5-queue"
import { runHasStarted, useRunState } from "@/hooks/use-run-state"
import { CHAT_V5_SEND_OPT_INS, MEMORY_REVIEW_TEXT, MODEL_CREDENTIAL_MISSING, memoryReviewOf, waitsForCredential, type MemoryReviewScope } from "@/lib/chat-v5-api"
import { ExportDialog } from "./export/export-dialog"
import { ReconnectBanner } from "./messages/reconnect-banner"
import { AgentStrip, withRunStatus, type AgentStripAgent } from "./agent-strip"
import { ChatEmptyState } from "./chat-empty-state"
import type { ChatKind } from "./chat-kind"
import type { MayWrite } from "./use-may-write"
import { useChatAgent } from "./chat-agent-context"
import { ThinkingAvatar } from "./messages/thinking-avatar"
import { StreamingIndicator } from "./streaming-indicator"
import { turnRenderKeys } from "./turn-keys"
import { markAgentChatOpen } from "@/lib/chat-viewing"
import { useComposerStore, messageOwnAttachments } from "@/stores/composer-store"
import { getSuggestions } from "@/lib/agent-suggestions"
import { apiFetch, AUTH_EVENT } from "@/lib/api-fetch"
import { resolveWsBase } from "@/lib/server-base"
import { emitChatEvent } from "@/lib/telemetry"
import { copyToClipboard, writeClipboard } from "@/lib/clipboard"
import { randomUUIDv4 } from "@/lib/random-id"
import { proposalIntent, proposalRequestParam, type ProposalRequestTarget } from "@/lib/documents/proposal-request"
import { V5ChatPanelRegion } from "./v5/panel/chat-panel-region"
import { useV5PanelMemory, v5PanelMemoryKey } from "./v5/panel/panel-store"
import { V5PlanCard, latestMemoryProposalPartId, sessionAttention, useRememberStore, type SessionAttention, type V5CardContext } from "./v5/cards"
import { isPlanPart, planFromPart } from "./v5/cards/plan-model"
import { useDocumentChatResults } from "@/hooks/use-document-chat-results"
import { sameRemembered, type V5PanelDocument, type V5RememberedDocument } from "./v5/panel/types"

// The issue detail (the issue editor, lowlight with every highlight.js
// grammar) renders only once an issue card is opened: load it then, not with
// the chat page. The placeholder fills the panel so the Sheet does not jump.
const ChatIssuePanel = dynamic(() => import("./chat-issue-panel").then((module) => module.ChatIssuePanel), {
  ssr: false,
  loading: () => <div className="flex h-full min-h-0 flex-1 items-center justify-center" role="status"><Spinner className="size-5" /><span className="sr-only">Loading issue</span></div>,
})

const NOT_CONNECTED_KEPT = "Not connected — your message is still here. Try again when chat reconnects."
/** A Sheet whose editor reports nothing keeps a message waiting at most this long. */
const SHEET_SILENT_LIMIT_MS = 20_000
const SHEET_CHOICE_TOAST = "sheet-send-choice"
const NOT_CONNECTED_QUEUE = "Not connected — the queue is unchanged. Try again when chat reconnects."

function getWsUrl(): string {
  const base = resolveWsBase()
  return base === "" ? "" : `${base}/ws`
}

interface ChatPanelProps {
  agentId: string
  sessionId: string
  /** The caller minted `sessionId` itself and nothing has been sent into it,
   *  so the server has no row for it yet. Read once, at mount: the panel then
   *  requests nothing chat-scoped until its first send creates the row. */
  draft?: boolean
  agentName?: string
  /** Canonical agent slug used to build URLs (`/chat/[agentSlug]`).
   *  Required because SlashPalette commands like /new-session navigate
   *  back to the agent route — passing the display name there breaks
   *  for agents whose name has spaces or non-URL-safe characters. No
   *  fallback to agentName: the display label is the source of the bug
   *  the previous review flagged. */
  agentSlug: string
  /** Agent role / role_title. Used to pick role-aware suggestion packs. */
  agentRole?: string | null
  /** The agent's own chat suggestions — the raw `agents.suggested_prompts`
   *  column, one per line. When set it replaces the role pack's chips; when
   *  null/empty (every agent nobody has configured) the role pack answers
   *  exactly as before. */
  suggestedPrompts?: string | null
  /** The agent's questionnaire forms — the raw `agents.ask_forms` column, a
   *  JSON array as TEXT, from the record the caller already has.
   *
   *  The three states are distinct and all three are used:
   *    · a string → these are the forms;
   *    · `null`   → this agent has no forms (the answer for almost every
   *      agent), and no request is made;
   *    · omitted  → the caller has no agent record, and `useAskForms` falls
   *      back to fetching the detail endpoint for itself.
   *
   *  The chat page passes it because it resolved this agent out of the roster
   *  it fetched for the tree, exactly as it does for `suggestedPrompts`. */
  askForms?: string | null
  /** How this session was created — UI / CLI / WEBHOOK / CRON / AGENT.
   *  Rendered as a chip in the connection bar so the user knows where
   *  they are at a glance. Undefined = unknown (pre-migration). */
  sessionOrigin?: string | null
  /** The roster row, for the agent strip and the empty state. Optional: the
   *  onboarding chat mounts this panel without a roster. */
  agentMeta?: AgentStripAgent | null
  /** direct · routine · issue · agent — decides whether an empty transcript
   *  is something to start or a run that has not written yet. */
  sessionKind?: ChatKind
  /** Whether the viewer may write here: `no` for a chat they only read through their role. Nothing to write with is shown until it is `yes`. */
  mayWrite?: MayWrite
  onRetryMayWrite?: () => void
  /** Pre-populate the chat input with this text on first render. */
  initialInput?: string
  /** When true, `initialInput` is auto-sent once the socket is connected
   *  (used by the describe-first routine authoring handoff: navigate into
   *  a Lead's chat and fire the authoring prompt without a manual click).
   *  Fires at most once per mount. */
  autoSendInitial?: boolean
  /** A Page reference is resolved and authorized by the server on send. */
  pageContextSlug?: string
  /** The version the question is about; the server refuses rather than reads another. */
  pageContextVersion?: number
  /** The question about the Page was sent, or the person removed the Page: the host forgets it. */
  onPageContextSettled?: (sessionId: string) => void
  /** A Docs proposal request (#5137): the next message asks the agent to propose on this schema-4 Doc. */
  proposalRequest?: ProposalRequestTarget
  /** Mobile-only: which panel to show full-screen. Undefined = desktop mode. */
  mobilePanel?: "chat" | "artifacts" | "work" | "memory"
  /** Fired when the user sends a message — lets the parent optimistically
   *  title a freshly-created session in the sidebar (matching the server's
   *  auto-title) so the new entry shows its name without a manual refresh. */
  onSend?: (sessionId: string, text: string) => void
  /** A workbook added here opened as a Sheet created in this chat: lets the parent name an untitled chat after the file. */
  onSheetFromFile?: (sessionId: string, fileName: string) => void
  /** An expanded Sheet takes the surface: the page folds the sessions list meanwhile. */
  onSheetExpandedChange?: (expanded: boolean) => void
  /** Fired when a streamed reply settles (isStreaming true→false) for the
   *  session being viewed — lets the parent re-fire mark-read so the reply
   *  the user just watched doesn't linger as a server-side unread. */
  onReplySettled?: (sessionId: string) => void
  onNewConversation?: () => void
  onMobilePanelChange?: (panel: "chat" | "artifacts" | "work" | "memory") => void
  /** "v5" renders the Chat v5 surface (components/features/chat/v5). Absent = today's layout, unchanged. */
  design?: "v5"
  /** v5: the session's name for the thread header. */
  sessionTitle?: string | null
  /** v5: the session was renamed from the header's More menu. */
  onSessionRenamed?: (sessionId: string, title: string) => void
  /** v5: a trusted chat's attachment click. Defaults to opening the right panel on that file. */
  onOpenAttachment?: (path: string) => void
  /**
   * Chat v5: what this chat waits on from the viewer ("Asks you a question",
   * "Waiting for your approval"), from the authorized decision snapshot, so
   * the list can show it on the session's row. Called with null when nothing.
   */
  onSessionAttention?: (sessionId: string, attention: SessionAttention | null) => void
  /**
   * Chat v5: this chat's run started (true) or ended (false), so the list
   * row says "Working…" live. Not called with false before a true for the
   * session: an idle chat that just opened says nothing.
   */
  onSessionRunning?: (sessionId: string, running: boolean | null) => void
  /** Chat v5: the run preflight says the agent cannot run in this chat (null: it can). */
  onSessionHeld?: (sessionId: string, held: "missing_credential" | "budget_reached" | null) => void
  /**
   * Chat recovery screens (PRD 6.0 O1): a failed history read shows
   * "Couldn't load this conversation" and a 404 "This conversation isn't
   * available" instead of the empty-chat screen. Off keeps the old screens;
   * the v5 design turns it on.
   */
  recoveryStates?: boolean
  /** "Back to chats" on the unavailable screen (recoveryStates only). */
  onBackToChats?: () => void
}

/** How the chat palette's key is written for a human. The binding itself is
 *  `mod+slash` on the palette's own useHotkeys call; this is the label, and it
 *  lives here because this panel is the only thing that shows it. Kept out of
 *  slash-palette.tsx on purpose: half a dozen suites stub that module wholesale
 *  to mount this panel, and a second export would break every one of them. */
const CHAT_PALETTE_SHORTCUT = "⌘/"

/** Cold-start rail cap: two rows at 1280px (PRD §5.1). The rest collapses
 *  into `+N`. Follow-ups keep their own cap of 3, inside FollowUps. */
const EMPTY_STATE_CHIP_LIMIT = 6
const NO_PROJECT_INPUTS: string[] = []

type HistoryProblem = { sessionId: string; result: Extract<ChatHistoryResult, { kind: "error" | "not_found" }> }
/** The same problem again keeps the state object, so a re-run read cannot loop renders. */
function sameHistoryProblem(prev: HistoryProblem | null, sessionId: string, result: HistoryProblem["result"]): boolean {
  if (!prev || prev.sessionId !== sessionId || prev.result.kind !== result.kind) return false
  return prev.result.kind === "not_found" || (result.kind === "error" && prev.result.requestId === result.requestId)
}

/** The panel over or beside the thread, on a tab that shows the open document. */
function showDocumentPanel() {
  const drawer = useDrawerStore.getState()
  if (drawer.activeTab === "memory" || drawer.activeTab === "work") drawer.setActiveTab("artifacts")
  drawer.setOpen(true)
}

/** Chat panel with split view: conversation on the left, tabbed panel on the right. */
export function ChatPanel(props: ChatPanelProps) {
  const parent = useContext(QueryClientContext)
  const [client] = useState(() => new QueryClient())
  // The app provides a shared cache; standalone embedded chat also supports
  // the same authorized data hooks without depending on a dashboard layout.
  return parent ? <ChatPanelBody {...props} /> : <QueryClientProvider client={client}><ChatPanelBody {...props} /></QueryClientProvider>
}

const PAGE_CONTEXT_FAILED = "The Page did not load. Retry, or remove it to send your message without it."
const PAGE_CONTEXT_GONE = "You can no longer open this Page. Remove it to send your message without it."

function ChatPanelBody({ agentId, sessionId, draft, agentName, agentSlug, agentRole, suggestedPrompts, askForms, sessionOrigin, agentMeta, sessionKind = "direct", mayWrite = "yes", onRetryMayWrite, initialInput, autoSendInitial, pageContextSlug, pageContextVersion, onPageContextSettled, proposalRequest, mobilePanel, onSend, onSheetFromFile, onSheetExpandedChange, onReplySettled, onNewConversation, onMobilePanelChange, design, sessionTitle, onSessionRenamed, onOpenAttachment, onSessionAttention, onSessionRunning, onSessionHeld, recoveryStates = false, onBackToChats }: ChatPanelProps) {
  const queryClient = useQueryClient()
  const suggestionPack = getSuggestions(agentRole, suggestedPrompts)
  const defaultSuggestions = suggestionPack.empty
  const { workspaceId } = useWorkspace()
  // Identity unknown (session or workspace being re-read): nothing sends from
  // here (chips, auto-send, proposal comments) until it is confirmed again.
  const { waitingForSignIn } = useAttachmentScope(sessionId)
  const chatAgent = useChatAgent()
  const [pageContext, setPageContext] = useState<{ name: string; slug: string } | null>(null)
  // "failed": the preview did not load, access is unknown. "gone": the server
  // says this person can't open the Page. Neither sends without the Page.
  const [pageContextError, setPageContextError] = useState<"failed" | "gone" | null>(null)
  const [pageContextAttempt, setPageContextAttempt] = useState(0)
  const [pageContextRemoved, setPageContextRemoved] = useState(false)
  const pendingPageSendRef = useRef<string | null>(null)
  // One proposal request per handoff; a retry of the same text reuses its submission id.
  const [proposalRemoved, setProposalRemoved] = useState(false)
  const proposalSubmission = useRef<{ text: string; id: string } | null>(null)
  const proposalKey = proposalRequest ? proposalRequestParam(proposalRequest) : ""
  useEffect(() => { proposalSubmission.current = null; setProposalRemoved(false) }, [proposalKey, sessionId])
  const proposalActive = Boolean(proposalRequest) && !proposalRemoved
  useEffect(() => {
    pendingPageSendRef.current = null
    setPageContextRemoved(false)
  }, [pageContextSlug, sessionId])
  const settlePageContext = useRef(onPageContextSettled)
  useEffect(() => { settlePageContext.current = onPageContextSettled }, [onPageContextSettled])
  const dropPageContext = useCallback(() => {
    pendingPageSendRef.current = null
    setPageContextRemoved(true)
    settlePageContext.current?.(sessionId)
  }, [sessionId])
  // Leaving between an accepted send and its receipt: the question went out
  // with its Page, so the Page does not wait here for the next message.
  useEffect(() => () => {
    if (pendingPageSendRef.current !== null) settlePageContext.current?.(sessionId)
  }, [sessionId])
  useEffect(() => {
    setPageContext(null)
    setPageContextError(null)
    if (!pageContextSlug || !workspaceId) return
    const pageSegment = encodeApiPathSegment(pageContextSlug)
    if (pageSegment === null) { setPageContextError("gone"); return }
    const controller = new AbortController()
    apiFetch(`/api/v1/pages/${pageSegment}?workspace_id=${encodeURIComponent(workspaceId)}`, { signal: controller.signal })
      .then((r) => {
        if (r.ok) return r.json()
        if (!controller.signal.aborted && (r.status === 403 || r.status === 404)) setPageContextError("gone")
        return Promise.reject(new Error(`Page ${r.status}`))
      })
      .then((page: { name?: string; slug?: string }) => {
        if (controller.signal.aborted) return
        if (page.slug !== pageContextSlug || !page.name) throw new Error("Page unavailable")
        setPageContext({ name: page.name, slug: page.slug })
      })
      .catch(() => { if (!controller.signal.aborted) { setPageContext(null); setPageContextError((known) => known ?? "failed") } })
    return () => controller.abort()
  }, [pageContextSlug, workspaceId, sessionId, pageContextAttempt])

  // Does the composer currently hold a file the user has not sent yet?
  //
  // `messageOwnAttachments` rather than the raw list: an attachment with an
  // `owner` belongs to an ask-form field, not to the message being typed, and
  // filling in a form is not a reason to take the follow-up chips away.
  const { key: attachmentKey } = useAttachmentScope(sessionId)
  const stagedAttachments = useComposerStore(s => s.attachments[attachmentKey])
  const messageAttachments = messageOwnAttachments(stagedAttachments ?? [])
  const hasStagedAttachment = messageAttachments.length > 0

  // Sessions whose `chats` row this panel has CONFIRMED exists. Confirmed
  // means we created the row, loaded real messages, or received a current
  // authorized execution profile. Empty history alone is never evidence.
  // Confirmation is scoped to the viewer, workspace and session.
  //
  // It used to be inferred, and that was the bug: the history GET treated
  // an empty successful response as proof of existence. A draft session
  // therefore looked "ready", the create POST was
  // skipped, and the first message went out against a chat with no row: no
  // conversation persisted, an auto-title PATCH into the void, and a WS
  // channel the authorizer could not authorise (internal/ws/channel_auth.go,
  // isSessionOwner → send_message denied).
  //
  // A ref, not state: nothing renders from it, and the create path must read
  // the value as it is at click time rather than as it was when the callback
  // was memoised. Scoped keys prevent another viewer/workspace from reusing
  // existence evidence after the panel context changes.
  const confirmedRowsRef = useRef<Set<string>>(new Set())
  // A draft the caller minted has no row, so every chat-scoped read of it
  // would ask for a resource that does not exist (#4369). It stays a draft
  // until ensureSession creates the row; the panel is remounted per session.
  const [isDraft] = useState(!!draft)
  // In-flight create per viewer/workspace/session, so two sends in the same tick (a
  // suggestion chip plus a fast Enter) share one POST — and one re-subscribe.
  const createInFlightRef = useRef<Map<string, Promise<boolean>>>(new Map())
  // Scopes whose create the server refused (403/404: someone else's session ID,
  // or one that is gone). Arriving cannot tell a draft from such a chat, so the
  // refusal is the first definitive answer; the ref serves the click-time read,
  // the state the notice.
  const refusedRowsRef = useRef<Set<string>>(new Set())
  const [refusedScopes, setRefusedScopes] = useState<ReadonlySet<string>>(() => new Set())

  // Cutoff: turns whose timestamp is BEFORE this number skip the arrival
  // animation. Bumped on every session swap so loaded-from-history turns
  // appear instantly (no slide-up flash) while genuinely-new turns sent
  // or streamed AFTER the swap still animate.
  const [animateAfter, setAnimateAfter] = useState(() => Date.now())
  const [historyLoading, setHistoryLoading] = useState(true)
  // The last history read that did not produce messages, keyed by session
  // (chat recovery O1). Shown only when nothing is on screen.
  const [historyProblem, setHistoryProblem] = useState<HistoryProblem | null>(null)
  const sessionLoadedFor = useRef<string | null>(null)

  useEffect(() => {
    setHistoryLoading(true)
    setAnimateAfter(Date.now() + 250)
    sessionLoadedFor.current = sessionId
  }, [sessionId])

  const executionProfileRef = useRef<"trusted" | "restricted" | "pending">("pending")
  const session = useSession()
  const currentUserId = session.data?.user?.id ?? null
  const artifactScope = JSON.stringify([currentUserId, workspaceId, agentId, sessionId])
  // The panel's memory of this person in this chat; null while one of them is not known.
  const panelKey = v5PanelMemoryKey({ userId: currentUserId, workspaceId, agentId, sessionId })
  // One thing waits to open, over the Sheet or over the document on top: the last one opened.
  const dropSheetNext = useRef<() => void>(() => {})
  /** What the person pressed to open a document or a Sheet last. Going on with that opening later is no new press. */
  const pressedToOpen = useRef<Element | null>(null)
  // Chat v5 · V15: a file the person sent, opened from its tile in the right panel's document host.
  const { target: topDocument, opener: topOpener, bind: bindAttachment, show: showTopDocument, closed: topDocumentClosed, stayed: topDocumentStayed, clear: clearTopDocument, current: topIsCurrent, pageOf: topPageOf, opening: topOpening, opensNext: topOpensNext, leaving: topLeaving, cancelNext: cancelTopNext, panelClosed: topPanelClosed, toSheet: topToSheet, dropNext: dropTopNext, replace: replaceTopWith } = useTopDocument(artifactScope, () => { pressedToOpen.current = document.activeElement; dropSheetNext.current() })
  // The open document's own Close: it saves first, and stays with its reason when it can't.
  const requestTopClose = useRef<(() => void) | null>(null)
  const showStayed = () => { topDocumentStayed(); showDocumentPanel() }
  /**
   * What takes the place of the document on top opens at once, unless that has unsaved changes: then it opens after
   * they are saved, and not at all when they can't be. Asked for twice meanwhile, the last one opens.
   */
  const replaceTop = useCallback((open: () => void, byPerson = true) => {
    if (byPerson) dropSheetNext.current()
    if (!topDocument || !requestTopClose.current || !topDocumentUnsaved()) { open(); return }
    if (design === "v5") {
      // A reason to stay has to be seen, also when the panel had been closed over the document.
      showDocumentPanel()
    }
    replaceTopWith(() => {
      if (!topIsCurrent()) return
      clearTopDocument()
      open()
    }, requestTopClose.current, byPerson)
  }, [design, topDocument, topIsCurrent, clearTopDocument, replaceTopWith])
  const openFilePreview = useCallback((path: string) => {
    if (executionProfileRef.current !== "trusted") {
      toast.info("Use Output files to download files from this conversation.")
      return
    }
    const relative = relativeToAgent(path, chatAgent?.crewId, chatAgent?.slug)
    if (!isClientArtifactPath(relative)) {
      toast.error("This file is not available in Artifacts")
      return
    }
    const title = path.split("/").pop() || path
    useArtifactStore.getState().openFile({ id: `${agentId}:${path}`, agentId, path, title })
    useDrawerStore.getState().setActiveTab("artifacts")
    if (mobilePanel) onMobilePanelChange?.("artifacts")
  }, [agentId, chatAgent?.crewId, chatAgent?.slug, mobilePanel, onMobilePanelChange])
  // Narrow selectors — the panel only reads these three fields; a
  // whole-store subscription re-rendered the entire chat (message list
  // included) on every drawer width drag or unrelated store write.
  const drawerOpen = useDrawerStore((s) => s.open)
  const drawerActiveTab = useDrawerStore((s) => s.activeTab)
  const drawerMode = useDrawerStore((s) => s.mode)
  const artifactOpen = useArtifactStore((s) => s.open)
  const artifactFocus = useArtifactStore((s) => s.focus)
  useEffect(() => {
    // Existing browser preferences may still say overlay. The chat context
    // now shares space with the transcript and the file workspace.
    if (drawerMode !== "push") useDrawerStore.getState().setMode("push")
  }, [drawerMode])

  // Per-(re)connect ticket fetch. apiFetch promotes the 401 path —
  // either via silent refresh or the global session-expired event —
  // so this hook no longer needs its own authError state.
  //
  // Two distinct failure modes here, deliberately treated differently:
  //   - 401/403: real auth death. Return null; useWebSocket terminates.
  //   - 5xx / network throw / malformed JSON: transient. Throw; the
  //     WS hook's catch path treats it as a transport error and
  //     schedules the next backoff retry instead of evicting the user.
  // Conflating these two used to bounce users to /login on any
  // ws-token 5xx during a backend hiccup.
  //   - 404: the session has no realtime at all (restricted allowlist).
  //     Terminal and not an auth failure: no retry loop, no logout.
  const getWsToken = useCallback(async (): Promise<WSTicket | null> => {
    const res = await apiFetch("/api/v1/ws-token")
    if (res.status === 401 || res.status === 403) return null
    if (res.status === 404) throw new WsUnavailableError("ws-token returned 404")
    if (!res.ok) throw new Error(`ws-token fetch failed: ${res.status}`)
    const data = await res.json() // throws on malformed JSON — also transient
    if (typeof data?.token !== "string") {
      throw new Error("ws-token response missing token field")
    }
    const expiresAt = typeof data.credential_expires_at === "string" ? Date.parse(data.credential_expires_at) : NaN
    const binding = data.credential_binding
    return {
      token: data.token,
      ...(Number.isFinite(expiresAt) && typeof binding === "string" && binding ? { originalCredential: { expiresAt, binding } } : {}),
    }
  }, [])

  const documentsAvailability = useDocumentsAvailability(currentUserId ? workspaceId ?? "" : "")
  // The server admits a chat-created document only for a role or page.create (#4534).
  const mayCreatePages = usePageCreationAccess(workspaceId ?? "")
  const artifactProjectAvailable = useArtifactProjectAvailability(currentUserId ? workspaceId ?? "" : "", agentId)
  const artifactContextNonce = useRef(0)
  const [artifactContext, setArtifactContext] = useState<{ id: number; text: string; scope: string } | null>(null)
  const askArtifactSelection = useCallback((text: string) => {
    setArtifactContext({ id: ++artifactContextNonce.current, text: `Source agent: ${agentId} · workspace: ${workspaceId}\n${text}`, scope: artifactScope })
    if (mobilePanel) {
      useArtifactStore.getState().setOpen(false)
      onMobilePanelChange?.("chat")
    } else if (design === "v5" && v5LayoutFor(window.innerWidth) !== "desktop") {
      useArtifactStore.getState().setOpen(false)
      useDrawerStore.getState().setOpen(false)
    }
  }, [agentId, workspaceId, artifactScope, mobilePanel, onMobilePanelChange, design])
  // A restricted account has no WebSocket in any workspace (#2861).
  const sessionRealtime = useAccessMode() === "trusted"
  const canChat = mayWrite === "yes" && (sessionRealtime || agentMeta?.current_user_can_chat === true)
  const cannotWrite = mayWrite === "checking"
    ? "Checking whether you can write in this chat…"
    : mayWrite === "failed"
    ? <>We couldn’t check whether you can write in this chat. <button type="button" onClick={onRetryMayWrite} className="rounded-md border px-2 py-1 text-xs text-foreground hover:bg-accent coarse:min-h-[44px]">Retry</button></>
    : mayWrite === "no"
    ? "You can read this chat because you manage this workspace, and your reading is recorded. Only the people in the chat and workspace owners and admins can write here."
    : "You can discover this agent. Ask your administrator for chat access to send messages."

  // Bumped to force a history refetch when the server can't replay an in-flight
  // run (resume_reset — the replay buffer overflowed). Rare; a safety net.
  const [historyReloadNonce, setHistoryReloadNonce] = useState(0)
  const requestHistoryReload = useCallback(() => setHistoryReloadNonce((n) => n + 1), [])
  // Signature of the history last loaded, for the no-WebSocket poll below.
  const historySignatureRef = useRef<string | null>(null)

  const soundScopeRef = useRef<string | null>(null)
  const soundScope = currentUserId && workspaceId ? JSON.stringify([currentUserId, workspaceId]) : null
  const soundIdentity = JSON.stringify([soundScope, sessionId])
  soundScopeRef.current = soundIdentity
  useEffect(() => {
    soundScopeRef.current = soundIdentity
    return () => { soundScopeRef.current = null }
  }, [soundIdentity])
  const onAgentReplyCompleted = useCallback((reply: { sessionId: string; repliedAt: string }) => {
    // Reload canonical IDs/authors after completion; never match an own echo by text.
    if (reply.sessionId === sessionId) requestHistoryReload()
    if (!soundScope || reply.sessionId !== sessionId || sessionKind !== "direct") return
    void playSoundOnce(soundScope, {
      key: `agent-reply:${reply.sessionId}:${Date.parse(reply.repliedAt)}`,
      category: "chat",
    }, () => soundScopeRef.current === soundIdentity)
  }, [soundScope, soundIdentity, sessionId, sessionKind, requestHistoryReload])

  // The server refused a Project send because this agent's crew is outside the
  // workspace policy (a race or a policy change after availability was read).
  // The composer restores the typed message and names the reason; Project stays
  // hidden for this agent until the panel is remounted.
  const [sendRefusal, setSendRefusal] = useState<{ id: number; code: string; message?: string; returned?: boolean } | null>(null)
  const recheckSheetConsent = useRef<(() => void) | null>(null)
  const [crewRefusedAgent, setCrewRefusedAgent] = useState<string | null>(null)
  const handleSendRefused = useCallback((reason: string, message?: string, returned?: boolean) => {
    // Any send the server refused without saving it gives the message back.
    if (reason === SHEET_CONSENT_STALE) {
      recheckSheetConsent.current?.()
      recheckSheetConsent.current = null
    } else if (reason !== ARTIFACT_CREW_NOT_ALLOWED && reason !== SEND_REFUSED_BUSY && reason !== SEND_REFUSED && reason !== SHEET_SEND_UNCONFIRMED) return
    if (reason === ARTIFACT_CREW_NOT_ALLOWED) setCrewRefusedAgent(agentId)
    setSendRefusal(previous => ({ id: (previous?.id ?? 0) + 1, code: reason, ...(message ? { message } : {}), ...(returned ? { returned } : {}) }))
  }, [agentId])

  // The server's echo of our own message is what spends a targeted-edit intent (set once the artifact composer state exists).
  const artifactEchoRef = useRef<(content: string, metadata?: Record<string, unknown>) => void>(() => {})
  const handleOwnMessageSaved = useCallback((content: string, metadata?: Record<string, unknown>) => {
    artifactEchoRef.current(content, metadata)
    const page = metadata?.page_context
    const savedSlug = page && typeof page === "object" && "slug" in page ? page.slug : undefined
    const pending = pendingPageSendRef.current
    if (pending && savedSlug === pageContextSlug && content.startsWith(`${pending}\n\n`)) {
      dropPageContext()
    }
  }, [pageContextSlug, dropPageContext])

  const [preparingProjectInputs, setPreparingProjectInputs] = useState(false)
  const [sharedRestrictedChat,setSharedRestrictedChat] = useState(false)
  // Protected reads require a successful profile probe for this exact identity.
  const chatReadScope = artifactScope
  const currentChatReadScopeRef = useRef(chatReadScope)
  currentChatReadScopeRef.current = chatReadScope
  const [verifiedChatScope, setVerifiedChatScope] = useState<string | null>(null)
  const [executionProfile, setExecutionProfile] = useState<"trusted" | "restricted" | "pending">("pending")
  // Whether this session's mount-time profile probe has answered. A draft
  // has no row yet, so the probe answers 404 and the profile stays "pending"
  // until the first send creates the row (#2898). That answer is what lets
  // the composer offer the first send — which still goes through
  // ensureSessionForSend, so nothing is sent on a pending or denied profile.
  const [profileRetry, setProfileRetry] = useState(0)
  const [profileProbeSettled, setProfileProbeSettled] = useState(false)
  useEffect(() => {
    setVerifiedChatScope(null)
    executionProfileRef.current = "pending"
    setExecutionProfile("pending")
    setProfileProbeSettled(false)
    setSharedRestrictedChat(false)
    if (!sessionId || !workspaceId || !currentUserId) return
    // Nothing to probe: the answer for a draft is known, and the first send
    // reads the profile right after it creates the row (ensureSessionForSend).
    if (isDraft) { setProfileProbeSettled(true); return }
    const sessionSegment = encodeApiPathSegment(sessionId)
    if (!sessionSegment) return
    const controller = new AbortController()
    void apiFetch(`/api/v1/chats/${sessionSegment}/execution-profile?workspace_id=${encodeURIComponent(workspaceId)}`,{signal:controller.signal}).then(async response => {
      if (!response.ok) return
      const profile = await response.json() as {mode:string;audience?:string}
      if (controller.signal.aborted || currentChatReadScopeRef.current !== chatReadScope) return
      if (profile.mode === "trusted" || profile.mode === "restricted") confirmedRowsRef.current.add(chatReadScope)
      if (profile.mode === "trusted") setVerifiedChatScope(chatReadScope)
      if (profile.mode === "trusted" || profile.mode === "restricted") {executionProfileRef.current = profile.mode;setExecutionProfile(profile.mode);setSharedRestrictedChat(profile.mode === "restricted" && profile.audience === "group")}
    }).catch(() => {}).finally(() => { if (!controller.signal.aborted && currentChatReadScopeRef.current === chatReadScope) setProfileProbeSettled(true) })
    return () => controller.abort()
  }, [sessionId,workspaceId,currentUserId,chatReadScope,isDraft,profileRetry])

  const [incompleteAuditScope, setIncompleteAuditScope] = useState<string>()
  const { turns, sendMessage, stopGeneration, stopping, waitingForBuild, regenerateLastTurn, resendNotRun, editAndResend, takeBackUnconfirmed, heldSends, loadHistory, markHistoryUnavailable, markHistoryDenied, historyDenied, resubscribeSession, isStreaming, connectionStatus, connectionReason, retryConnection, runState, modelRetry, contextReport, queue } = useChat({
    canSend: canChat,
    sendOptIns: design === "v5" ? CHAT_V5_SEND_OPT_INS : undefined,
    realtimeEnabled: sessionRealtime,
    executionProfile,
    getExecutionProfile: () => executionProfileRef.current,
    workspaceId,
    agentId: design === "v5" && sessionKind === "direct" ? agentId : null,
    wsUrl: getWsUrl(),
    getToken: getWsToken,
    sessionId,
    currentUserId: currentUserId ?? undefined,
    onStreamReset: requestHistoryReload,
    onReplyCompleted: onAgentReplyCompleted,
    onOwnMessageSaved: handleOwnMessageSaved,
    onSendRefused: handleSendRefused,
    // Its Page waits for the next send again, also when the person leaves first.
    onSendReturned: (content) => { if (content === undefined || pendingPageSendRef.current === content.trim()) pendingPageSendRef.current = null },
    validateSheetConsent: (refs) => {
      const current = sheetMessageRef.current.metadata()?.artifact_refs
      const original = refs[0]
      return current?.length === 1 && refs.length === 1 && original !== null && typeof original === "object" &&
        "page_id" in original && original.page_id === current[0].page_id &&
        "version" in original && original.version === current[0].version
    },
  })
  // A send on a just-created row has to wait for the socket the trusted
  // profile turns on: realtime stays off while the profile is pending, so the
  // first send of a draft starts from a closed socket (#2898). Waiters resolve
  // true once connected and false if the connection fails or the session
  // changes underneath them.
  const connectionStatusRef = useRef(connectionStatus)
  connectionStatusRef.current = connectionStatus
  const currentSessionRef = useRef(sessionId)
  currentSessionRef.current = sessionId
  const connectionWaitersRef = useRef<{ session: string; resolve: (ok: boolean) => void }[]>([])
  useEffect(() => {
    const waiters = connectionWaitersRef.current
    if (!waiters.length) return
    // "offline": the fast retries are spent, so a send waiting on the socket
    // is told now rather than at its timeout. The socket keeps retrying.
    const failed = connectionStatus === "error" || connectionStatus === "unavailable" || connectionStatus === "offline"
    if (connectionStatus !== "connected" && !failed) return
    connectionWaitersRef.current = []
    for (const w of waiters) w.resolve(!failed && w.session === currentSessionRef.current)
  }, [connectionStatus])
  useEffect(() => () => {
    const waiters = connectionWaitersRef.current
    connectionWaitersRef.current = []
    for (const w of waiters) w.resolve(false)
  }, [sessionId])
  const waitForConnection = useCallback((session: string, timeoutMs = 15000): Promise<boolean> => {
    if (connectionStatusRef.current === "connected") return Promise.resolve(currentSessionRef.current === session)
    return new Promise<boolean>((resolve) => {
      let settled = false
      const done = (ok: boolean) => { if (!settled) { settled = true; clearTimeout(timer); resolve(ok) } }
      const timer = setTimeout(() => done(false), timeoutMs)
      connectionWaitersRef.current.push({ session, resolve: done })
    })
  }, [])

  const projectInputScope = JSON.stringify([currentUserId, workspaceId, sessionId])
  const [projectInputSelection, setProjectInputSelection] = useState<{ scope: string; ids: string[] }>({ scope: "", ids: [] })
  const selectedProjectInputs = projectInputSelection.scope === projectInputScope ? projectInputSelection.ids : NO_PROJECT_INPUTS
  const changeProjectInputs = useCallback((ids: string[]) => {
    setProjectInputSelection({ scope: projectInputScope, ids })
  }, [projectInputScope])
  useEffect(() => { setProjectInputSelection({ scope: projectInputScope, ids: [] }) }, [projectInputScope])
  const submitDraftRef = useRef<(() => void) | null>(null)
  const documentDraftRef = useRef<(() => () => boolean) | null>(null)
  const sendMessageWithPage = useCallback((text: string, metadata?: Record<string, unknown>, explicit: boolean | (() => void) = false) => {
    if (!canChat || waitingForSignIn) return false
    // P1b: the document open beside this chat goes with the message (checked by the server, never a write grant).
    metadata = withOpenDocument(sessionId, metadata)
    if (executionProfileRef.current === "restricted" && selectedProjectInputs.length) { metadata = { ...metadata, project_file_versions: [...selectedProjectInputs] } }
    if (pageContextSlug && !pageContextRemoved && pageContextError) {
      // Sent without its Page, a question would be an ordinary message: the
      // agent would not be held to reading. The person decides.
      toast.error(pageContextError === "gone" ? PAGE_CONTEXT_GONE : PAGE_CONTEXT_FAILED)
      return false
    }
    if (pageContextSlug && !pageContextRemoved) {
      const withPage = { ...metadata, page_context: { slug: pageContextSlug, mode: "ask", ...(pageContextVersion ? { version: pageContextVersion } : {}) } }
      const sizeCheck = checkChatMessageSize(sessionId, text, withPage)
      if (!sizeCheck.ok) {
        toast.error(sizeCheck.message)
        return false
      }
      // The durable user_message receipt consumes Page context synchronously,
      // before an Ask send's confirmation promise resolves.
      const pendingText = text.trim()
      pendingPageSendRef.current = pendingText
      const clearPending = () => {
        if (pendingPageSendRef.current === pendingText) pendingPageSendRef.current = null
      }
      let sent
      try { sent = explicit ? sendMessage(text, withPage, explicit) : sendMessage(text, withPage) }
      catch (error) { clearPending(); throw error }
      if (sent instanceof Promise) return sent.then((accepted) => {
        if (!accepted) clearPending()
        return accepted
      }, (error: unknown) => { clearPending(); throw error })
      if (sent === false) {
        clearPending()
        toast.error(NOT_CONNECTED_KEPT)
        return false
      }
      return true
    } else if (proposalRequest && proposalActive) {
      // The server admits this only in a private chat, for a person with Edit and an agent the Doc allows.
      const held = proposalSubmission.current
      const id = held && held.text === text ? held.id : randomUUIDv4()
      proposalSubmission.current = { text, id }
      const intent = { ...metadata, document_iteration_intent: proposalIntent(proposalRequest, id) }
      const sent = explicit ? sendMessage(text, intent, explicit) : sendMessage(text, intent)
      const settle = (accepted: boolean) => { if (accepted) setProposalRemoved(true); else toast.error(NOT_CONNECTED_KEPT); return accepted }
      if (sent instanceof Promise) return sent.then(settle)
      return settle(sent !== false)
    } else {
      const sent = explicit ? sendMessage(text, metadata, explicit) : metadata ? sendMessage(text, metadata) : sendMessage(text)
      if (sent === false) toast.error(NOT_CONNECTED_KEPT)
      return sent
    }
  }, [canChat, waitingForSignIn, sendMessage, pageContextSlug, pageContextVersion, pageContextRemoved, pageContextError, sessionId, selectedProjectInputs, proposalRequest, proposalActive])

  // Reply-settled hook: when a stream the user watched in THIS session
  // finishes (isStreaming true→false), tell the parent so it can re-fire
  // mark-read — the server counted the just-persisted reply as unread,
  // and without this the session grows a phantom badge the moment the
  // user switches away. The ref pins the session the stream belonged to,
  // so swapping sessions mid-stream never fires for the wrong one.
  const streamingSessionRef = useRef<string | null>(null)
  useEffect(() => {
    if (isStreaming) {
      streamingSessionRef.current = sessionId
    } else if (streamingSessionRef.current === sessionId) {
      streamingSessionRef.current = null
      onReplySettled?.(sessionId)
    }
  }, [isStreaming, sessionId, onReplySettled])

  // The Sheet the last message gave the agent: while that reply runs, the Sheet panel says the agent is editing
  // it (its single writes take milliseconds, so between them nothing else would show). Cleared when the reply ends.
  const [sheetRunPage, setSheetRunPage] = useState<string | null>(null)
  useEffect(() => { if (!isStreaming) setSheetRunPage(null) }, [isStreaming])
  useEffect(() => { setSheetRunPage(null) }, [sessionId])

  // While this agent's chat is open, its run-completed toast is redundant:
  // the reply is on screen (components/layout/realtime-toasts.tsx).
  useEffect(() => markAgentChatOpen(agentId), [agentId])
  const turnKeys = useMemo(() => turnRenderKeys(turns), [turns])

  useEffect(() => {
    // workspaceId is REQUIRED by GET /chats/{id}/messages — without it the
    // endpoint 400s ("workspace_id is required") and history silently stays
    // empty. useWorkspace() resolves asynchronously, so wait for it (the effect
    // re-runs when workspaceId arrives) rather than firing a doomed request.
    historySignatureRef.current = null
    if (!sessionId || !workspaceId) return
    // A draft's history is empty by definition. Settle it without asking; a
    // reload requested after the first send has a row to read.
    if (isDraft && !confirmedRowsRef.current.has(chatReadScope)) {
      historySignatureRef.current = messagesSignature([])
      loadHistory([])
      setHistoryLoading(false)
      return
    }
    const sessionSegment = encodeApiPathSegment(sessionId)
    if (!sessionSegment) return
    let cancelled = false

    // Fetch history with a couple of retries on transient failures. A failed
    // read LEAVES the existing turns in place rather than wiping them: a
    // network blip or a server read error must never look like an empty chat
    // (the server answers a coded 5xx, never 200 []).
    //
    // A 404 and a 200 carrying an empty list both settle as "no history" here,
    // and this panel draws no other conclusion from either. The server returns
    // 404 for an uncreated chat, indistinguishable from a denied chat; either
    // response must leave the draft unconfirmed. Only messages that actually
    // came back prove a row exists, and that is recorded below.
    // (hooks/use-chat-history.ts)
    const run = async () => {
      const result = await loadChatHistory({
        sessionSegment,
        workspaceId,
        sourceWasConfirmed: () => confirmedRowsRef.current.has(chatReadScope),
        isCancelled: () => cancelled,
      })
      if (!result || cancelled) return

      if (result.kind === "denied") {
        markHistoryDenied()
        setHistoryLoading(false)
        historySignatureRef.current = "denied"
        return
      }

      if (result.kind === "error") {
        // All attempts failed — do NOT wipe existing turns; only stop the
        // loading spinner. Still mark history "settled" so the streaming gate
        // opens: otherwise a transient history 5xx would freeze the live stream
        // (every seq'd event would buffer unseen behind the closed gate).
        markHistoryUnavailable()
        setHistoryProblem((prev) => sameHistoryProblem(prev, sessionId, result) ? prev : { sessionId, result })
        setHistoryLoading(false)
        // Unknown: any list the poll reads differs, so it retries the load.
        historySignatureRef.current = "unavailable"
        return
      }

      if (result.kind === "not_found") {
        setHistoryProblem((prev) => sameHistoryProblem(prev, sessionId, result) ? prev : { sessionId, result })
        historySignatureRef.current = messagesSignature([])
        loadHistory([])
        setHistoryLoading(false)
        return
      }

      setHistoryProblem(null)
      const { messages, incompleteAudit } = result
      setIncompleteAuditScope(incompleteAudit ? chatReadScope : undefined)
      historySignatureRef.current = messagesSignature(messages)
      // Messages exist ⇒ the chat they belong to exists. This is the one
      // reading of a history response that is safe, and it is what lets a
      // conversation the user is coming back to skip the create POST.
      if (messages.length > 0) confirmedRowsRef.current.add(chatReadScope)
      // Replace atomically — including with [] for an empty (newly created)
      // session — so visible turns swap cleanly between sessions.
      loadHistory(messages.map((m) => ({
        id: m.id,
        originalMessageId: m.role === "user" ? m.id : undefined,
        originalAuthorUserId: m.role === "user" ? m.author_user_id : undefined,
        role: m.role as "user" | "assistant" | "system" | "tool",
        content: m.content,
        parts: m.parts,
        checkpoint: checkpointSchema.safeParse(m.checkpoint).data,
        runId: m.run_id,
        timestamp: new Date(m.ts),
        metadata: historyMetadata(m),
      })), { revision: result.revision, runState: result.runState, context: result.context })
      setHistoryLoading(false)
    }

    void run()
    return () => { cancelled = true }
  }, [sessionId, workspaceId, chatReadScope, isDraft, loadHistory, markHistoryUnavailable, markHistoryDenied, historyReloadNonce])

  // No WebSocket for this chat — a restricted chat never opens one, and a
  // restricted account has none at all — so messages this tab did not send
  // (another participant, another tab) arrive by a bounded poll of the
  // allowlisted history endpoint instead (#2861).
  useRestrictedChatPoll({
    enabled: executionProfile === "restricted" || (executionProfile === "trusted" && !sessionRealtime),
    sessionId,
    workspaceId,
    paused: isStreaming,
    getKnownSignature: () => historySignatureRef.current,
    isSourceConfirmed: () => confirmedRowsRef.current.has(chatReadScope),
    onDenied: markHistoryDenied,
    onChange: requestHistoryReload,
  })

  // Group-chat participants → display-name map for author attribution. Empty
  // for a private 1:1 chat (the endpoint returns no participants), so the
  // resolver yields null and messages render exactly as before.
  const [participantNames, setParticipantNames] = useState<Record<string, string>>({})
  // What this session's participants read said, for this session only. Nothing is assumed from a missing or failed read.
  const [participantsLoad, setParticipantsLoad] = useState<ParticipantsLoad | null>(null)
  // A draft has participants once its first send has created the row and
  // resolved the profile; until then there is nothing to read.
  const participantsReadable = !isDraft || executionProfile !== "pending"
  const participantsScope = `${workspaceId ?? ""}:${sessionId ?? ""}`
  const privacyInput = { scope: participantsScope, sessionKind, sharedRestricted: sharedRestrictedChat, probeSettled: profileProbeSettled, profileKnown: executionProfile !== "pending", participants: participantsLoad, currentUserId }
  const privacyInputRef = useRef(privacyInput)
  privacyInputRef.current = privacyInput
  const chatPrivacy = deriveChatPrivacy(privacyInput)
  // Artifact context (flag off: inert). The strip's choices ride with the next send as one stable submission.
  const serverConfirmedPrivate = useServerConfirmedPrivate(sessionId ?? "")
  const artifactComposer = useComposerArtifactState({ workspaceId: workspaceId ?? "", chatId: sessionId ?? "", executor: agentName ?? null, online: connectionStatus === "connected", chatPrivacy, serverConfirmedPrivate })
  // Repeating the participants read exists only for the privacy check that can matter once the server confirms privacy; otherwise it is the single load per session.
  const refreshParticipants = artifactComposer.enabled && serverConfirmedPrivate
  const refreshParticipantsRef = useRef(refreshParticipants)
  refreshParticipantsRef.current = refreshParticipants
  const { prepareSend: prepareArtifactSend, markSent: artifactMarkSent, confirmEcho: artifactConfirmEcho } = artifactComposer
  artifactEchoRef.current = artifactConfirmEcho
  const [panelWidth, setPanelWidth] = useSplitWidth(currentUserId)
  // Workbooks of this message being made into Sheets, when the last one finished, and whether its choice is still being checked.
  const sheetsMaking = useRef(new Set<string>()), sheetMadeAt = useRef(0), sheetAccessCheckingRef = useRef(false)
  type ImportedSheet = { id: string; pageId: string; path?: string; name: string }
  const sheetImports = useRef<ImportedSheet[]>([])
  const [review, setReview] = useState<{ scope: string; sheets: ImportedSheet[] } | null>(null)
  const sheetSelection = useRef<string | null>(null)
  // Sheets of this message that could not be made, and the wait of a message held for them.
  const sheetsFailed = useRef(new Set<string>()), sheetHold = useRef<AbortController | null>(null), sheetOfferIds = useRef(new Set<string>())
  // Filled below, where the Sheet beside the chat is known; only the composer's own send reads it.
  const attached = useRef<Pick<ReturnType<typeof useDocumentOffer>, "selected" | "selection" | "consume"> | null>(null)
  const sheetMessageRef = useRef<{ phone?: string; pick?: object | null; version?: string; consumePick(): void } & Pick<ReturnType<typeof useSheetMessage>, "metadata" | "sent" | "stale" | "requireConsent">>({
    metadata: () => undefined, sent: () => {}, consumePick: () => {}, stale: false, requireConsent: () => {},
  })
  // The Sheet the message should carry, still opening: its version is not known yet, and nothing else stops it.
  const sheetOpeningRef = useRef(false)
  // What its editor last said: it is opening, or it will not open. Undefined while it has said nothing.
  const sheetEditorSays = useRef<"opening" | "failed" | undefined>(undefined)
  const [sendWithoutSheet, setSendWithoutSheet] = useState<{ scope: string; pageId: string } | null>(null)
  // Only the composer's own send may spend the one-time artifact submission; chips, auto-send and other callers go through sendMessageWithPage untouched.
  // A workbook of this message still becoming a Sheet: Send waits for it, so the message carries the Sheet rather than
  // the file; the Sheet's own choice must be settled too. A Sheet that could not be made holds the message until the
  // person tries again or sends the workbook as a plain file; it never goes as a plain file by itself. The person can
  // cancel the wait; the message then stays in the composer.
  const sendWithSheet = useCallback((text: string, metadata: Record<string, unknown> | undefined, selected: string | null, queuePlain?: (text: string) => boolean): boolean | Promise<boolean> => {
    // A previous panel may have gone away during import. Its File is gone,
    // but the chip still records the choice. Never resume this send implicitly.
    const pending = messageOwnAttachments(useComposerStore.getState().attachments[attachmentKey] ?? []).filter(a => a.sheetPending)
    if (pending.some(a => !sheetOfferIds.current.has(a.id))) {
      toast.error("Choose what to do with the interrupted Sheet before sending.")
      return false
    }
    // Just made: the Sheet's chip and its check start on the next render, so give them a moment unless it already rides along.
    const gate = () => sheetSendGate({
      making: [...sheetsMaking.current].filter(id => sheetOfferIds.current.has(id)).length,
      checking: sheetAccessCheckingRef.current,
      sinceMadeMs: queuePlain ? Infinity : Date.now() - sheetMadeAt.current,
      ridesAlong: Boolean(sheetMessageRef.current.metadata()),
      failed: [...sheetsFailed.current].filter(id => sheetOfferIds.current.has(id)).length,
      opening: sheetOpeningRef.current,
    })
    // The composer builds text before checking the session. A workbook can
    // finish during that check as well as while waiting here.
    const finish = () => {
      const imports = sheetImports.current
      const refs = sheetMessageRef.current.metadata()?.artifact_refs
      const [workbook] = imports
      if (imports.length > 1 || (workbook && (refs?.length !== 1 || refs[0].page_id !== workbook.pageId || sheetSelection.current !== workbook.pageId))) {
        setReview({ scope: artifactScope, sheets: [...imports] })
        toast.error("A message can carry only one Sheet. Choose which Sheet to send and try again.")
        return false
      }
      // Only a workbook already opening at submit time may become the
      // target while the send waits. A later selection needs a new Send.
      const chip = workbook && stagedAttachments?.find(a => a.id === workbook.id)
      if (selected !== sheetSelection.current && (selected !== null || !chip?.sheetPending)) {
        toast.error("The selected Sheet changed. Check the message and send it again.")
        return false
      }
      // Only a chip present when this message was composed can occur in
      // its attachment block. A later upload could reuse the same path.
      const path = chip && workbook.path
      return sendNow(path ? withoutAttachedFiles(text, [path]) : text, metadata)
    }
    // A queued message has no Sheet metadata. Never downgrade a Sheet send
    // or resume it automatically when the current run ends.
    if (queuePlain) {
      if (attached.current?.selected || sheetMessageRef.current.phone) {
        toast.error("Wait for the current reply. Your message and document are still here.")
        return false
      }
      if (pending.length || gate() !== "ready" || sheetImports.current.length || selected !== sheetSelection.current || sheetMessageRef.current.metadata() || sheetMessageRef.current.stale) {
        toast.error("This message needs a Sheet choice and cannot be queued. Check the Sheet and send again after the agent finishes.")
        return false
      }
      return queuePlain(text)
    }
    if (gate() === "ready") return finish()
    sheetHold.current?.abort()
    const stop = sheetHold.current = new AbortController()
    const notice = "sheet-send-hold"
    const say = (state: "wait" | "failed") => toast[state === "failed" ? "error" : "info"](state === "failed"
      ? "The Sheet could not be created, so the message was not sent. Try again, or send the workbook as a plain file."
      : "Opening the Sheet… the message goes once it is open.", { id: notice, duration: Infinity, action: { label: "Cancel", onClick: () => stop.abort() } })
    let shown = gate() as "wait" | "failed"
    toast.dismiss?.(SHEET_CHOICE_TOAST)
    say(shown)
    // An editor that is opening has limits of its own, longer for a large workbook. One that failed or says nothing ends the wait here.
    let silentSince = Date.now(), unopened = false
    const ready = () => {
      const state = gate()
      if (state !== "ready" && state !== shown) { shown = state; say(state) }
      const editor = sheetEditorSays.current
      if (state !== "wait" || !sheetOpeningRef.current || sheetsMaking.current.size > 0 || editor === "opening") silentSince = Date.now()
      else if (editor === "failed" || Date.now() - silentSince >= SHEET_SILENT_LIMIT_MS) { unopened = true; stop.abort() }
      return state === "ready"
    }
    return waitForSheet(ready, Infinity, stop.signal).then(outcome => {
      // Optional: test doubles of the toast library often leave it out; the wait must end either way.
      toast.dismiss?.(notice)
      // Cancelled: nothing went, and the message stays in the composer.
      if (outcome !== "ready") {
        // The Sheet did not open: only the person may let the message go without it.
        if (unopened && selected && selected === sheetSelection.current) toast.error("The Sheet did not open, so the message was not sent.", {
          id: SHEET_CHOICE_TOAST, duration: Infinity,
          description: `Your message is still here.${stagedAttachments?.length ? " Reloading the page removes its attached files." : ""}`,
          action: { label: "Send without the Sheet", onClick: () => {
            if (!unopened || selected !== sheetSelection.current || !sheetOpeningRef.current) return
            unopened = false
            setSendWithoutSheet({ scope: artifactScope, pageId: selected })
          } },
          cancel: { label: "Reload page", onClick: () => window.location.reload() },
        })
        return false
      }
      return new Promise<void>(r => setTimeout(r, 0)).then(() => {
        if (stop.signal.aborted || gate() !== "ready") return false
        return finish()
      })
    }).finally(() => { if (sheetHold.current === stop) sheetHold.current = null })
  }, [attachmentKey, artifactScope, stagedAttachments]) // sendNow is read through its ref below
  const sendNowRef = useRef<(text: string, metadata?: Record<string, unknown>) => boolean | Promise<boolean>>(() => false)
  const sendNow = (text: string, metadata?: Record<string, unknown>) => sendNowRef.current(text, metadata)
  const sendNowImpl = useCallback((text: string, metadata?: Record<string, unknown>) => {
    // Privacy is judged at the moment of sending, from a participants read that is not stale.
    const prepared = prepareArtifactSend(text, metadata, deriveChatPrivacy({ ...privacyInputRef.current, now: refreshParticipantsRef.current ? Date.now() : undefined }))
    if (!prepared.ok) { toast.error(prepared.message); return false }
    const sheet = sheetMessageRef.current
    if (sheet.stale) return false
    const refs = sheet.metadata()
    // The server takes a Sheet on its own only. The choice is never dropped silently: the person decides what goes.
    if (refs && prepared.metadata && Object.keys(prepared.metadata).length > 0) {
      toast.error("This message already carries something else for the agent, so it cannot also let the agent change the Sheet. Turn one of them off.")
      return false
    }
    const choice = attached.current
    if (choice?.selected && (sheet.phone || refs || prepared.metadata?.open_document || prepared.metadata?.artifact_refs)) {
      toast.error("Choose one document for this message.")
      return false
    }
    const readOnly = sheet.phone && !refs ? { page_id: sheet.phone, format: "xlsx", version: Number(sheet.version), view: "viewing" } : null
    if (readOnly && (!sheet.version || prepared.metadata?.artifact_refs || prepared.metadata?.open_document)) {
      toast.error("Check the selected Sheet before sending.")
      return false
    }
    const selected = choice?.selected ?? readOnly
    const outgoing = selected ? { ...prepared.metadata, open_document: selected } : refs ?? prepared.metadata
    if (refs) {
      const sizeCheck = checkChatMessageSize(sessionId, text, refs)
      if (!sizeCheck.ok) { toast.error(sizeCheck.message); return false }
    }
    const markSent = () => {
      if (choice?.selected) choice.consume()
      sheet.consumePick()
      artifactMarkSent(text, prepared.intent)
      if (refs) {
        const pageId = refs.artifact_refs[0]?.page_id
        sheetImports.current = sheetImports.current.filter(entry => entry.pageId !== pageId)
        setReview(null)
        setSheetRunPage(pageId ?? null)
        sheet.sent()
        void queryClient.invalidateQueries({ queryKey: conversationRefsKey(workspaceId, sessionId) })
      }
    }
    recheckSheetConsent.current = refs ? sheet.requireConsent : null
    const explicit = Boolean(selected || sheet.phone)
    const capture = explicit ? documentDraftRef.current : null
    const clearDraft = capture?.()
    const late = () => {
      const current = sheetMessageRef.current
      if (choice?.selection !== attached.current?.selection || current.pick !== sheet.pick ||
        current.phone !== sheet.phone || current.version !== sheet.version ||
        JSON.stringify(current.metadata()) !== JSON.stringify(refs)) return
      if (clearDraft?.()) markSent()
    }
    const sent = outgoing ? sendMessageWithPage(text, outgoing, clearDraft ? late : explicit) : sendMessageWithPage(text)
    if (sent instanceof Promise) return sent.then((accepted) => {
      if (accepted) markSent()
      return accepted
    })
    if (sent !== false) markSent()
    return sent
  }, [prepareArtifactSend, artifactMarkSent, sendMessageWithPage, sessionId, workspaceId, queryClient])
  sendNowRef.current = sendNowImpl
  useEffect(() => {
    // A different session never inherits the previous one's participants.
    setParticipantNames({})
    setParticipantsLoad(null)
    if (!sessionId || !workspaceId || !participantsReadable) return
    const sessionSegment = encodeApiPathSegment(sessionId)
    if (!sessionSegment) return
    let cancelled = false
    const scope = `${workspaceId}:${sessionId}`
    // Read again now and then and on focus only when the privacy check can matter (flag on and the server confirms privacy); otherwise this is the one load per session.
    const load = () => {
      apiFetch(`/api/v1/chats/${sessionSegment}/participants?workspace_id=${encodeURIComponent(workspaceId)}`)
        .then(async (r) => ({ ok: r.ok, data: r.ok ? await r.json().catch(() => undefined) : undefined }))
        .then(({ ok, data }: { ok: boolean; data: { participants?: unknown } | undefined }) => {
          if (cancelled) return
          // A 200 that does not look like a participants list is not a confirmation of anything.
          const list = ok && data && Array.isArray(data.participants) ? data.participants as { user_id?: unknown; email?: string; full_name?: string }[] : null
          if (!list || list.some(p => !p || typeof p.user_id !== "string" || !p.user_id)) { setParticipantsLoad({ scope, status: "error", userIds: [], at: Date.now() }); return }
          const map: Record<string, string> = {}
          for (const p of list) map[p.user_id as string] = p.full_name || p.email || "Teammate"
          setParticipantNames(map)
          setParticipantsLoad({ scope, status: "ok", userIds: Object.keys(map), at: Date.now() })
        })
        .catch(() => { if (!cancelled) setParticipantsLoad({ scope, status: "error", userIds: [], at: Date.now() }) /* no attribution; privacy stays unverified */ })
    }
    load()
    const interval = refreshParticipants ? window.setInterval(load, PARTICIPANTS_MAX_AGE_MS / 2) : null
    if (refreshParticipants) window.addEventListener("focus", load)
    return () => { cancelled = true; if (interval !== null) window.clearInterval(interval); window.removeEventListener("focus", load) }
  }, [sessionId, workspaceId, refreshParticipants, participantsReadable])

  const resolveAuthorName = useCallback(
    (userId: string): string | null => {
      if (!userId || userId === currentUserId) return null
      return participantNames[userId] ?? "Teammate"
    },
    [currentUserId, participantNames],
  )

  const isGroupChat = Object.keys(participantNames).length > 1

  // @mention autocomplete members. The chat's agent is always offered
  // (mentioning it is what makes it respond in a group chat); teammates are
  // offered too as a courtesy. The picker itself lives in ChatComposer.
  const mentionMembers = useMemo<CrewMember[]>(() => {
    const list: CrewMember[] = [{ id: agentId, slug: agentSlug, name: agentName ?? agentSlug, role_title: agentRole ?? undefined, kind: "agent" }]
    for (const [uid, name] of Object.entries(participantNames)) {
      if (uid !== currentUserId) {
        list.push({ id: uid, slug: name.replace(/\s+/g, "").toLowerCase(), name, kind: "human" })
      }
    }
    return list
  }, [agentId, agentSlug, agentName, agentRole, participantNames, currentUserId])

  /**
   * Make sure this session's `chats` row exists before anything is sent into
   * it (PRD Step 3: arriving is not sending, so the row is created by the
   * first message).
   *
   * Returns whether the row is there. **Callers must not send when it is
   * false** — the WS channel authorizer resolves a session by looking the chat
   * up (internal/ws/channel_auth.go, isSessionOwner), so a `send_message` for
   * a row that does not exist is refused server-side and the reply, the
   * persisted turn and the auto-title all quietly fail to happen.
   *
   * The rule is "confirm, don't infer": on the first send for a session we
   * POST unless we have already confirmed the row. The POST is an upsert
   * (`INSERT OR IGNORE`, internal/api/agent_chats.go CreateChat), so the
   * redundant one — for a session created by /chats up front, or one whose
   * history came back legitimately empty — costs a single round trip that
   * writes nothing, once per session, on a surface that is about to open a
   * WebSocket anyway. Probing first to avoid it would cost the same round trip
   * and could not answer the question (see `confirmedRowsRef`).
   *
   * A failure is not latched: nothing is marked confirmed, so the next send
   * tries again.
   */
  const ensureSession = useCallback(async (): Promise<boolean> => {
    if (!workspaceId || !sessionId || !currentUserId) return false
    if (confirmedRowsRef.current.has(chatReadScope)) return true

    // Two sends racing into the same fresh session share one POST — and
    // therefore one resubscribeSession.
    const pending = createInFlightRef.current.get(chatReadScope)
    if (pending) return pending

    const sid = sessionId
    const attempt = (async (): Promise<boolean> => {
      try {
        const res = await apiFetch(
          `/api/v1/agents/${requireApiPathSegment(agentId)}/chats?workspace_id=${encodeURIComponent(workspaceId)}`,
          { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ session_id: sid, origin: "UI" }) },
        )
        if (!res.ok) {
          if (res.status === 403 || res.status === 404) { refusedRowsRef.current.add(chatReadScope); setRefusedScopes(new Set(refusedRowsRef.current)) }
          return false
        }
        if (refusedRowsRef.current.has(chatReadScope)) { refusedRowsRef.current.delete(chatReadScope); setRefusedScopes(new Set(refusedRowsRef.current)) }
        confirmedRowsRef.current.add(chatReadScope)
        if (currentChatReadScopeRef.current !== chatReadScope) return false
        // The conversation begins here, not at mount: a draft session is a URL
        // and a text box until this POST gives it a row. `composer` because
        // typing (or attaching) is what asked for it — the explicit "New
        // session" control emits `sidebar` from chat-page-client.tsx. A create
        // that failed emits nothing: there is no conversation to have started.
        emitChatEvent("chat_session_created", { session_id: sid, agent_id: agentId, source: "composer" })
        // The mount-time `subscribe` for this session was refused — the
        // channel authorizer needs the row, and until this POST there was no
        // row (see the comment on resubscribeSession in hooks/use-chat.ts).
        // Now there is, so take the channel before the message goes out.
        // resubscribeSession is per-session idempotent and reuses the socket
        // this panel already has; it never opens a second one.
        resubscribeSession()
        return true
      } catch {
        return false
      } finally {
        createInFlightRef.current.delete(chatReadScope)
      }
    })()
    createInFlightRef.current.set(chatReadScope, attempt)
    return attempt
  }, [agentId, workspaceId, sessionId, currentUserId, chatReadScope, resubscribeSession])

  /** ensureSession, plus the one thing the user has to be told about.
   *
   *  A create that fails means nothing can be added to this conversation, and
   *  work that could not be added must not look added — the composer keeps the
   *  draft (onSent never runs), the sidebar gets no phantom row (onSend never
   *  runs), and this says why. It fires only when the create is actually
   *  refused, never on a background probe or a retry, so it cannot become the
   *  noise nobody reads.
   *
   *  It says WHAT FAILED and not what did not happen next, because it has two
   *  callers and only one of them is a send. The composer takes a single
   *  ensureSession prop and gives the same function to both paths — the send
   *  (useMessageSubmit) and the attachment upload, which creates the row for
   *  the same reason before it uploads a byte (EnsureChatSessionProvider,
   *  composer/attachment-zone.tsx). It used to end "your message wasn't sent",
   *  which was a second toast about a message the user never wrote whenever a
   *  file was what failed to attach.
   *
   *  So the consequence is stated by the caller that knows it: the upload path
   *  already names the file, says it is not on the agent and offers Retry
   *  (toastUploadFailure), and the send path leaves the draft in the box where
   *  the user can see it. */
  const ensureSessionForSend = useCallback(async (): Promise<boolean> => {
    if (!canChat || waitingForSignIn) return false
    const sid = sessionId
    let ok = await ensureSession()
    if (ok) {
      try {
        const response = await apiFetch(`/api/v1/chats/${requireApiPathSegment(sid)}/execution-profile?workspace_id=${encodeURIComponent(workspaceId ?? "")}`)
        if (!response.ok) ok = false
        else {
          const profile = await response.json() as {mode:string;audience?:string}
          if (currentChatReadScopeRef.current !== chatReadScope) return false
          // A draft has no mount probe (or, for an older row, it 404ed), so this answer is
          // the first one for the scope; without it chat-scoped reads (linked
          // issues, proposals, decisions) stay off until a reload.
          if (profile.mode === "trusted") setVerifiedChatScope(chatReadScope)
          if (profile.mode === "trusted" || profile.mode === "restricted") {executionProfileRef.current = profile.mode;setExecutionProfile(profile.mode);setSharedRestrictedChat(profile.mode === "restricted" && profile.audience === "group")}
          else ok = false
        }
      } catch {ok = false}
    }
    // The user moved to another conversation while this one was being
    // created: its message belongs to the conversation they left, whose
    // composer keeps the draft. Nothing to say, nothing to send.
    if (currentChatReadScopeRef.current !== chatReadScope) return false
    // A trusted send goes over the socket, which the resolved profile has only
    // just switched on. Restricted sends are HTTP and report connected.
    if (ok && executionProfileRef.current === "trusted") ok = await waitForConnection(sid)
    if (currentChatReadScopeRef.current !== chatReadScope) return false
    if (!ok) {
      toast.error(refusedRowsRef.current.has(chatReadScope)
        ? "This conversation isn't available to you. Start a new chat to continue."
        : "Couldn't start this conversation. Check your connection and try again.")
    }
    return ok
  }, [canChat,waitingForSignIn,ensureSession,sessionId,workspaceId,chatReadScope,waitForConnection])

  /** The chat row, and nothing else, for an upload. Unlike the send path it
   *  neither probes the execution profile nor waits for the socket, and it does
   *  not give up when the person has moved to another chat: an upload queued
   *  here finishes in the background and must still reach THIS chat. */
  const ensureSessionForUpload = useCallback(async (): Promise<boolean> => {
    if (!canChat) return false
    return ensureSession()
  }, [canChat, ensureSession])

  // #2121 — a suggestion/follow-up chip sends the instant it's clicked, and
  // on a draft session `ensureSessionForSend` awaits a real POST. `isStreaming`
  // cannot change until a send produces a render, so two clicks inside that
  // window both used to pass the guard and both send — these chips don't go
  // through `useMessageSubmit`, so the #2075 `submittingRef` latch doesn't
  // cover them. Unlike the composer, a second chip click is a different
  // question, not a duplicate of the first — silently dropping it would be a
  // real loss, so this disables the rail (extending the existing
  // `isStreaming` disable backwards) rather than latching or queuing. Set
  // synchronously before the await so the very next render reflects it.
  const [creatingSession, setCreatingSession] = useState(false)

  // A draft whose profile probe has answered without a profile can still be
  // sent: the send creates the row and resolves the profile first.
  const draftSendable = canChat && executionProfile === "pending" && profileProbeSettled

  // Bumped on every locally-sent message; arms the pin-to-top spacer so the
  // just-sent question anchors at the viewport top while the reply streams
  // in below it (the pin-to-top scroll pattern).
  const [pinNonce, setPinNonce] = useState(0)
  const lastUserTurnId = useMemo(() => {
    for (let i = turns.length - 1; i >= 0; i--) {
      // Skip teammate messages (authorUserId set): in a group chat an
      // incoming user_message must not retarget an active pin mid-stream.
      if (turns[i].role === "user" && !turns[i].authorUserId) return turns[i].id
    }
    return null
  }, [turns])

  // Fires from ChatComposer when a message actually went out (the size
  // guard passed) — re-arms the pin-to-top spacer. Input/draft clearing
  // lives inside the composer, next to the state it clears.
  const handleSent = useCallback(() => {
    setPinNonce((n) => n + 1)
    changeProjectInputs([])
  }, [changeProjectInputs])

  // Auto-send the initial prompt once, after the socket is connected.
  // The WS `send` silently drops while not OPEN, so we gate on
  // connectionStatus rather than firing on mount. Guarded by a ref so a
  // re-render (or a transient reconnect) can't double-send. When
  // auto-sending, the composer is NOT prefilled (the prefill used to be
  // cleared right after the send anyway — see composerInitialInput below).
  const autoSentRef = useRef(false)
  const [autoSendRejected, setAutoSendRejected] = useState(false)
  useEffect(() => {
    if (!autoSendInitial || autoSentRef.current || waitingForSignIn) return
    const text = (initialInput ?? "").trim()
    if (!text) return
    if ((connectionStatus !== "connected" && !draftSendable) || isStreaming) return
    autoSentRef.current = true
    void (async () => {
      // No row, no send — the server would refuse it anyway, and the handoff
      // silently dropping the goal it was sent here with is exactly the shape
      // of failure this whole change is about. The toast tells the user; the
      // ref stays set so a failed handoff does not retry itself in a loop.
      if (!(await ensureSessionForSend())) { setAutoSendRejected(true); return }
      if (sendMessageWithPage(text) === false) { setAutoSendRejected(true); return }
      onSend?.(sessionId, text)
    })()
  }, [autoSendInitial, waitingForSignIn, initialInput, connectionStatus, draftSendable, isStreaming, ensureSessionForSend, sendMessageWithPage, onSend, sessionId])

  const composerInitialInput = autoSendInitial && !autoSendRejected ? undefined : initialInput
  const pageContextChip = pageContextSlug && !pageContextRemoved ? (
    <div className="mx-auto flex w-full max-w-3xl items-center gap-2 px-4 py-1 text-xs" data-testid="page-context-chip">
      <span className={cn("min-w-0 flex-1", pageContextError ? "text-destructive" : "truncate")} role={pageContextError ? "alert" : undefined}>
        {pageContextError === "gone" ? PAGE_CONTEXT_GONE : pageContextError ? PAGE_CONTEXT_FAILED :
          pageContext ? `Page: ${pageContext.name}${pageContextVersion ? ` · v${pageContextVersion}` : ""} · read only · access rechecked when sent` : "Checking Page…"}
      </span>
      {pageContextError === "failed" && <button type="button" className="rounded px-2 py-1 font-medium hover:text-foreground coarse:min-h-[44px]" onClick={() => setPageContextAttempt((n) => n + 1)} aria-label="Retry loading the Page">Retry</button>}
      <button type="button" className="rounded px-2 py-1 text-muted-foreground hover:text-foreground coarse:min-h-[44px]" onClick={dropPageContext} aria-label="Remove Page context">Remove</button>
    </div>
  ) : null

  const proposalChip = proposalActive ? (
    <div className="mx-auto flex w-full max-w-3xl items-center gap-2 px-4 py-1 text-xs" data-testid="proposal-request-chip">
      <span className="min-w-0 flex-1 truncate">Proposal request · the agent proposes changes to the document, you review them there</span>
      <button type="button" className="rounded px-2 py-1 text-muted-foreground hover:text-foreground coarse:min-h-[44px]" onClick={() => setProposalRemoved(true)} aria-label="Remove proposal request">Remove</button>
    </div>
  ) : null

  const handleSuggestionClick = useCallback(async (suggestion: string) => {
    if (isStreaming || creatingSession) return
    setCreatingSession(true)
    try {
      if (!(await ensureSessionForSend())) return
      if (sendMessageWithPage(suggestion) === false) return
      setPinNonce((n) => n + 1)
      onSend?.(sessionId, suggestion)
    } finally {
      setCreatingSession(false)
    }
  }, [isStreaming, creatingSession, sendMessageWithPage, ensureSessionForSend, sessionId, onSend])

  // This agent's questionnaire forms. Empty for every agent nobody has
  // configured — which is to say for almost all of them — and an empty list
  // is what makes the rail below render exactly the chips it rendered before
  // this feature existed.
  //
  // Parsed here, from the column the caller handed down, so the chat costs no
  // request for it. `undefined` (no record at all) is passed through as
  // undefined, which is what leaves the hook's own fetch in charge. Memoised
  // because the hook takes the parsed list as a dependency: a fresh array
  // every render would re-run its effect on every render.
  const providedAskForms = useMemo(
    () => (askForms === undefined ? undefined : askFormsFromColumn(askForms)),
    [askForms],
  )
  const askFormList = useAskForms(agentId, providedAskForms)

  // The form whose sheet is open, if any. Owned here rather than in the
  // composer because the chips that open it live here; the SHEET is mounted
  // by the composer, which is the only place it can both sit above the input
  // and reuse the composer's own submit path.
  const [activeAskForm, setActiveAskForm] = useState<AskForm | null>(null)
  // A sheet is about one conversation. Swapping sessions with one open would
  // leave it hovering over a chat it was never opened from, holding answers
  // meant for the previous one.
  useEffect(() => { setActiveAskForm(null) }, [sessionId])

  const handleFormClick = useCallback((form: AskForm) => {
    // Deliberately no send, no ensureSession, no pin. Opening a form is not
    // an interaction with the agent yet — that is the whole distinction the
    // chip's glyph and ellipsis are promising.
    setActiveAskForm(form)
  }, [])

  const closeAskForm = useCallback(() => setActiveAskForm(null), [])

  /** "via Add a receipt" over a user bubble that came out of a form. */
  const resolveAskProvenance = useCallback(
    (content: string) => lookupAskProvenance(sessionId, content),
    [sessionId],
  )

  const handleCopy = copyToClipboard

  // Regenerate/edit also stream a fresh reply, so they re-arm the pin just
  // like a plain send — otherwise the scroll behavior is inconsistent.
  const regenerateWithPin = useCallback(() => {
    if (!canChat) return
    regenerateLastTurn()
    setPinNonce((n) => n + 1)
  }, [canChat, regenerateLastTurn])

  const editAndResendWithPin = useCallback((turnId: string, newContent: string) => {
    if (!canChat) return
    editAndResend(turnId, newContent)
    setPinNonce((n) => n + 1)
  }, [canChat, editAndResend])

  // ── The slash palette's delegated commands ────────────────────────────────
  //
  // Every id the palette hands over must DO something here. It used to hand
  // over branch / search / export / run-task as well, and this handler covered
  // regenerate and clear: the other four closed the palette and did nothing
  // (audit P0.8). Search and export are now real — the two surfaces that own
  // those UIs already existed, they were just unreachable from anywhere but
  // their own hotkey — and the rest are classified in the palette itself.
  //
  // The list the palette delegates is PANEL_HANDLED_COMMAND_IDS, which
  // chat-panel-slash-actions.test.tsx walks: a new delegated command is red
  // until it is handled here.
  const [searchOpen, setSearchOpen] = useState(false)
  const [exportOpen, setExportOpen] = useState(false)

  // The palette's open state is held here rather than inside the palette,
  // because the panel is what puts a BUTTON on screen for it (below). It had
  // no button, and its only key was ⌘K — which the toolbar's global palette
  // also answers to, so the two used to open together. The key moved to ⌘/;
  // the button is what stops the surface from being reachable only by people
  // who already knew.
  const [slashPaletteOpen, setSlashPaletteOpen] = useState(false)
  // A palette is about one conversation, same rule as the ask sheet and the
  // action modal below it.
  useEffect(() => { setSlashPaletteOpen(false) }, [sessionId])

  // "Remember from this chat" is decided below, once the chat's read scope is known.
  const rememberRef = useRef<((scope?: MemoryReviewScope) => boolean | Promise<boolean>) | null>(null)
  const rememberReasonRef = useRef<string | null>(null)
  const handleSlashCommand = useCallback((id: string) => {
    if (id === "regenerate") regenerateWithPin()
    else if (id === "clear") loadHistory([], { reset: true })
    else if (id === "search") setSearchOpen(true)
    else if (id === "export") setExportOpen(true)
    else if (id === "remember") {
      const reason = rememberReasonRef.current
      if (reason) toast.error(reason)
      else void rememberRef.current?.()
    }
  }, [regenerateWithPin, loadHistory])

  // Rows that would be no-ops on THIS conversation right now. Static
  // classification (does the capability exist at all?) lives in the palette;
  // this is the part only the host can know.
  const lastUserIsInstruction = isNativeCraftInstruction(turns.findLast((t) => t.role === "user"))
  // It may have been saved already: "Answer again" would send it a second time.
  const lastUserUnconfirmed = !!turns.findLast((t) => t.role === "user")?.unconfirmed
  // A message the busy agent did not run: Send again under its note, while nothing else runs.
  const notRunId = resendableNotRun(turns)
  const staleRetryPage = staleSheetOfNotRun(turns.find(turn => turn.id === `notrun-${notRunId}`)?.metadata)
  const slashDisabledCommands = useMemo<Record<string, string>>(() => {
    const out: Record<string, string> = {}
    if (turns.length === 0) {
      out.clear = "Nothing to clear yet"
      out.regenerate = "Nothing to regenerate yet"
      out.search = "Nothing to search yet"
      out.export = "Nothing to export yet"
    } else if (isStreaming) {
      out.regenerate = "Wait for the reply to finish"
    } else if (lastUserIsInstruction) {
      out.regenerate = "A saved Craft instruction starts from the document"
    }
    return out
  }, [turns.length, isStreaming, lastUserIsInstruction])

  // The server-driven action the user picked, if any. The panel owns the
  // modal (not the palette) because the form pre-fills from the conversation.
  const [slashAction, setSlashAction] = useState<ServerSlashCommand | null>(null)
  useEffect(() => { setSlashAction(null) }, [sessionId])

  /** What "…from this conversation" means for an action's form: the transcript,
   *  trimmed, as the raw material for the field that asks for one. Only fields
   *  the catalogue actually declares are used (SlashActionModal ignores keys
   *  that no field is named after). */
  const slashActionPreFill = useMemo<Record<string, string>>(() => {
    const transcript = turns
      .filter((t) => (t.role === "user" || t.role === "assistant") && !isNativeCraftInstruction(t))
      .slice(-6)
      .map((t) => {
        const text = t.parts.filter((p) => p.type === "text").map((p) => p.content).join("\n").trim()
        if (!text) return ""
        return `${t.role === "user" ? "You" : agentName ?? "Assistant"}: ${text}`
      })
      .filter(Boolean)
      .join("\n\n")
      .slice(0, 4000)
    const preFill: Record<string, string> = {}
    if (transcript) {
      preFill.prompt = transcript
      preFill.description = transcript
    }
    return preFill
  }, [turns, agentName])

  const accessMode = useAccessMode()
  const isPhone = useIsMobile()
  const isMobile = isPhone || mobilePanel !== undefined
  const verifiedChatReadScope = !historyDenied && accessMode === "trusted" && executionProfile === "trusted" && verifiedChatScope === chatReadScope
  // Chat v5 "Remember from this chat": the person's own private chat with an
  // agent, trusted. The request is a user message with metadata.memory_review;
  // the server prompts the agent to call propose_memory and the card renders
  // from that call (v5/cards/memory-proposal-card.tsx). Sent without Page
  // context or attachments: the server refuses a review mixed with them.
  const rememberAvailable = design === "v5" && !!sessionId && !!workspaceId && !!currentUserId && verifiedChatReadScope && canChat
    && executionProfile === "trusted" && sessionKind === "direct" && chatPrivacy === "private"
  const rememberReason = !rememberAvailable
    ? design === "v5" ? "Works in your own private chat with an agent" : "Available in the new chat"
    : turns.length === 0 ? "Nothing to remember yet"
      : isStreaming ? "Wait for the reply to finish" : null
  const lastMemoryReview = useMemo(() => {
    for (let i = turns.length - 1; i >= 0; i--) {
      const review = turns[i].role === "user" ? memoryReviewOf(turns[i].metadata) : undefined
      if (review) return review
    }
    return undefined
  }, [turns])
  const requestMemoryReview = useCallback((scope?: MemoryReviewScope): boolean | Promise<boolean> => {
    if (!rememberAvailable || !sessionId) return false
    if (isStreaming) { toast.error("Wait for the reply to finish, then try again."); return false }
    const text = MEMORY_REVIEW_TEXT
    const settle = (accepted: boolean) => {
      if (!accepted) { toast.error("Not connected. Try again in a moment."); return false }
      onSend?.(sessionId, text)
      setPinNonce((n) => n + 1)
      return true
    }
    const sent = sendMessage(text, { memory_review: scope ?? { scope: "all" } })
    return sent instanceof Promise ? sent.then((accepted) => settle(accepted !== false)) : settle(sent !== false)
  }, [rememberAvailable, sessionId, isStreaming, sendMessage, onSend])
  rememberRef.current = requestMemoryReview
  rememberReasonRef.current = rememberReason
  // The Memory tab's "Suggest from this chat" sends through this chat.
  useEffect(() => {
    if (!rememberAvailable || !sessionId) return
    const entry = { agentId, chatId: sessionId, run: (scope?: MemoryReviewScope) => rememberRef.current?.(scope) ?? false }
    useRememberStore.getState().setRequest(entry)
    return () => { if (useRememberStore.getState().request === entry) useRememberStore.getState().setRequest(null) }
  }, [rememberAvailable, agentId, sessionId])
  const paletteDisabledCommands = useMemo(() => rememberReason ? { ...slashDisabledCommands, remember: rememberReason } : slashDisabledCommands, [slashDisabledCommands, rememberReason])
  // Saved Documents have human Page identity, never an agent file/store target.
  const [documentPreview, setDocumentPreview] = useState<{ target: ViewerTarget; scope: string; activation: number } | null>(null)
  const [documentExpanded, setDocumentExpanded] = useState(false)
  const [linked, setLinked] = useState<(LinkedActive & { scope: string }) | null>(null)
  const documentActivation = useRef(0)
  const documentOpener = useRef<HTMLElement | null>(null)
  const documentPreviewEnabled = verifiedChatReadScope && documentsAvailability.data === true
  const documentTarget = documentPreviewEnabled && documentPreview?.scope === artifactScope ? documentPreview.target : null
  useEffect(() => { setDocumentPreview(null); setLinked(null) }, [artifactScope, mobilePanel])
  const openSavedDocument = useCallback((target: ViewerTarget, opener: HTMLAnchorElement) => {
    if (!documentPreviewEnabled || target.workspaceId !== workspaceId) return
    replaceTop(() => {
      documentOpener.current = opener
      setDocumentExpanded(false)
      setLinked(null)
      setDocumentPreview({ target, scope: artifactScope, activation: ++documentActivation.current })
    })
  }, [documentPreviewEnabled, workspaceId, artifactScope, replaceTop])
  useEffect(() => {
    const clear = () => { ++documentActivation.current; setDocumentPreview(null); setLinked(null) }
    window.addEventListener(AUTH_EVENT, clear)
    return () => window.removeEventListener(AUTH_EVENT, clear)
  }, [])
  const v5SavedDocumentOnPhone = design === "v5" && isPhone
  const savedDocumentPanel = <SavedDocumentPanel workspaceId={workspaceId ?? ""} chatId={sessionId ?? ""} currentUserId={currentUserId}
    activationKey={documentPreview ? String(documentPreview.activation) : ""} target={documentTarget} enabled={documentPreviewEnabled}
    layout={mobilePanel === "chat" || v5SavedDocumentOnPhone ? "mobile" : "side"} expanded={documentExpanded} onExpandedChange={setDocumentExpanded}
    onClose={() => {
      setDocumentPreview(null)
      if (v5SavedDocumentOnPhone) useDrawerStore.getState().setOpen(false)
    }} openerRef={documentOpener} />
  // Conversation-linked artifacts (flag off: none of this renders or requests anything).
  const artifactContextOn = artifactComposer.enabled && verifiedChatReadScope && Boolean(workspaceId && sessionId && currentUserId)
  const linkedTarget = artifactContextOn && linked?.scope === artifactScope ? linked : null
  const conversationLinks = useConversationLinks({ workspaceId: workspaceId ?? "", chatId: sessionId ?? "", currentUserId: linkedTarget ? currentUserId : null })
  const openLinked = useCallback<OpenLinked>((target, title, opener) => {
    if (!artifactContextOn || target.workspaceId !== workspaceId) return
    replaceTop(() => {
      documentOpener.current = opener
      setDocumentPreview(null)
      setDocumentExpanded(false)
      setLinked({ target, title, scope: artifactScope, activation: ++documentActivation.current })
    })
  }, [artifactContextOn, workspaceId, artifactScope, replaceTop])
  // Artifact project cards and their side viewer (the server says whether the workspace has them).
  const artifactProjectsOn = verifiedChatReadScope && Boolean(workspaceId && currentUserId)
  const [project, setProject] = useState<{ target: ArtifactViewerTarget; scope: string } | null>(null)
  const projectTarget = artifactProjectsOn && project?.scope === artifactScope ? project.target : null
  const projectSlug = projectTarget?.slug
  const changeProject = useCallback((target: ArtifactViewerTarget | null) => {
    if (!target) {
      setProject(null)
      if (panelKey && projectSlug) useV5PanelMemory.getState().close(panelKey, `app:${projectSlug}`)
      return
    }
    replaceTop(() => {
      setDocumentPreview(null); setLinked(null)
      setProject({ target, scope: artifactScope })
      if (panelKey) useV5PanelMemory.getState().reopen(panelKey, `app:${target.slug}`)
    })
  }, [artifactScope, panelKey, projectSlug, replaceTop])
  // Opening a saved document or linked item replaces the project in the one side pane.
  useEffect(() => { if (documentPreview || linked) setProject(null) }, [documentPreview, linked])
  // A native Sheet beside the chat. It stays mounted (opening a large one is slow)
  // while another viewer takes the pane, and is unmounted only when closed.
  // `file`: the chat file it was opened from in Files (P2a), for that file's downloads and Share as artifact.
  const [sheet, setSheet] = useState<{ pageId: string; scope: string; shown: boolean; file?: SheetChatFile; /** Which opening this is: opened again after it closed, a Sheet gets a fresh editor. */ opening: number; /** The Sheet it took the place of: the way back when this one can't be opened. */ before?: { pageId: string; file?: SheetChatFile } } | null>(null)
  const sheetOpenings = useRef(0)
  // Closing saves first. What is opened meanwhile waits for it: the closing editor is locked and can't be kept, and a
  // close that ends late must not take away what was opened after it was pressed. The last one opened counts.
  const sheetClosing = useRef<number | null>(null)
  const [sheetNext, setSheetNext] = useState<{ pageId: string; scope: string; file?: SheetChatFile } | null>(null)
  const sheetNextNow = useRef(sheetNext)
  const queueSheet = useCallback((next: typeof sheetNext) => { sheetNextNow.current = next; setSheetNext(next) }, [])
  dropSheetNext.current = () => { if (sheetNextNow.current) queueSheet(null) }
  const sheetKnown = useRef(new Set<string>())
  const documentKnown = useRef(new Set<string>())
  // What the person pressed to open the Sheet: the panel takes the keyboard from it, and gives it back on close.
  const sheetOpener = useRef<Element | null>(null)
  // After an action removes what had the keyboard (a chip, a notice), it goes back to the message being written.
  const focusComposer = useCallback(() => requestAnimationFrame(() => {
    // The composer marks its field; the placeholder is only a fallback for an older composer.
    const field = document.querySelector<HTMLTextAreaElement>("textarea[data-chat-composer-input]")
      ?? document.querySelector<HTMLTextAreaElement>('form textarea[placeholder^="Message "], form textarea[placeholder="Send a message..."]')
    field?.focus()
  }), [])
  const verifiedSheetSession = Boolean(workspaceId && sessionId && currentUserId) && verifiedChatReadScope
  const sheetSession = verifiedSheetSession && !isMobile
  // An open Sheet stays when the window gets narrow, also below the phone
  // breakpoint: the conversation around it is not mounted again.
  const sheetTarget = verifiedSheetSession && mobilePanel === undefined && sheet?.scope === artifactScope ? sheet : null
  // A phone opens no Sheet beside the chat: a Sheet of this conversation is picked for the next message instead.
  const phoneSheetSession = Boolean(workspaceId && sessionId && currentUserId) && verifiedChatReadScope && isMobile
  const [phonePick, setPhonePick] = useState<{ pageId: string; scope: string } | null>(null)
  const phoneSheet = phoneSheetSession && phonePick?.scope === artifactScope ? phonePick.pageId : null
  // Letting the agent change the Sheet is chosen for one message; the server decides again each time.
  const [sheetDetached, setSheetDetached] = useState<string | null>(null)
  const v5AttachmentShown = design === "v5" && executionProfile === "trusted" ? topDocument : null
  // A covered editor stays mounted for its draft, but the next message
  // must not carry its identity or permission to edit it.
  const sheetCovered = Boolean(v5AttachmentShown || documentTarget || linkedTarget || projectTarget)
  const sheetShown = Boolean(sheetTarget?.shown) && !sheetCovered
  const panelVisible = design !== "v5" || (drawerOpen && drawerActiveTab !== "work" && drawerActiveTab !== "memory")
  const sheetPicked = sheetCovered ? null : sheetTarget?.shown && panelVisible ? sheetTarget.pageId : phoneSheet
  const sheetForMessage = sheetPicked && sheetDetached !== sheetPicked && sessionKind === "direct" && canChat ? sheetPicked : null
  // Capture the selection from the submit render, before ensureSession awaits.
  sheetSelection.current = sheetForMessage
  const sendFromComposer = (text: string, metadata?: Record<string, unknown>) => sendWithSheet(text, metadata, sheetForMessage)
  const sheetBlocked = pageContextSlug && !pageContextRemoved ? "This message carries a Page. Remove it to let the agent change the Sheet."
    : proposalActive ? "This message asks for a proposal. Remove it to let the agent change the Sheet." : null
  const [sheetEditor, setSheetEditor] = useState<{ pageId: string; scope: string; status: NativeCraftHostStatus }>()
  const sheetStatus = sheetEditor && sheetEditor.pageId === sheetTarget?.pageId && sheetEditor.scope === artifactScope ? sheetEditor.status : undefined
  // The server says whether the agent may change this Sheet in this chat, and why not; the client adds no rules of its own.
  const sheetAccess = useSheetAgentAccess(workspaceId, sheetForMessage, sessionId, false)
  sheetAccessCheckingRef.current = sheetAccess.checking
  const sheetDefaultAllowed = true
  // On desktop the opened editor names the causal base. The phone's chip displays the version the server names.
  const sheetSeenVersion = sheetTarget ? (sheetStatus?.ready ? sheetStatus.version : undefined) : sheetAccess.seen?.version
  const sheetMessage = useSheetMessage({ scope: artifactScope, pageId: sheetForMessage, blocked: sheetBlocked ?? sheetAccess.refusal ?? (sheetAccess.checking ? "checking" : null) ?? (sheetSeenVersion ? null : "opening"), version: sheetSeenVersion, ownSave: sheetTarget ? sheetStatus?.savedVersion : undefined, defaultAllowed: sheetDefaultAllowed, stored: sheetAccess.editsOn ?? null })
  // The Craft document open beside the chat from Files (any application) has its own "Allow agent edits";
  // it rides the same consent path as the Sheet's, one or the other.
  const openDocument = useCurrentOpenDocument(sessionKind === "direct" && canChat ? sessionId : null)
  const offer = useDocumentOffer(artifactScope, sessionId, design === "v5" && verifiedSheetSession && sessionKind === "direct" &&
    canChat && !openDocument && !sheetForMessage && !sheetBlocked)
  const offeredDoc = sheetBlocked || sheetMessage.allowed ? null : openDocument
  const docAccess = useSheetAgentAccess(workspaceId, offeredDoc?.page_id && offeredDoc.page_id !== sheetForMessage ? offeredDoc.page_id : null, sessionId, false)
  const docConsent = useCraftDocumentConsent({ scope: artifactScope, doc: offeredDoc, exclude: sheetForMessage, blocked: docAccess.checking || Boolean(docAccess.refusal), stored: docAccess.editsOn ?? null })
  // For a document the agent created in this chat the server keeps the choice.
  const agentEdits = useSetAgentEdits(workspaceId, sessionId)
  const agentEditsError = agentEdits.error
  useEffect(() => { if (agentEditsError) toast.error(agentEditsError) }, [agentEditsError])
  attached.current = offer
  sheetMessageRef.current = { ...sheetMessage, pick: phonePick, phone: phoneSheet && phoneSheet === sheetForMessage ? phoneSheet : undefined, version: sheetSeenVersion,
    // A delayed acknowledgement belongs to the submitted pick, never its replacement.
    consumePick: () => {
      if (phonePick && phoneSheet === sheetForMessage && phoneSheet) setPhonePick(current => current === phonePick ? null : current)
    },
    metadata: () => sheetMessage.metadata() ?? docConsent.metadata(),
    sent: () => { sheetMessage.sent(); docConsent.sent() },
    requireConsent: () => {
      sheetMessage.requireConsent()
      docConsent.sent()
      void queryClient.invalidateQueries({ queryKey: ["sheet-agent-access", workspaceId, sheetForMessage, sessionId] })
    } }
  const sheetHead = sheetAccess.seen?.version
  const restoringSheetConsent = sheetMessage.stale && (sheetAccess.refreshing || !sheetSeenVersion || !sheetHead || sheetSeenVersion !== sheetHead)
  useEffect(() => {
    if (sheetMessage.stale && sheetTarget?.pageId && sheetHead && sheetSeenVersion && BigInt(sheetHead) > BigInt(sheetSeenVersion)) {
      publishAgentVersion({ pageId: sheetTarget.pageId, version: sheetHead })
    }
  }, [sheetMessage.stale, sheetTarget?.pageId, sheetHead, sheetSeenVersion])
  sheetOpeningRef.current = sheetMessage.awaitsVersion && !sheetBlocked && !sheetAccess.refusal
  sheetEditorSays.current = !sheetStatus || sheetStatus.ready ? undefined : sheetStatus.opening ? "opening" : "failed"
  // The choice belongs to this Sheet in this chat, and only while the Sheet is not open.
  const sheetOpened = Boolean(sheetSeenVersion)
  useEffect(() => () => { toast.dismiss?.(SHEET_CHOICE_TOAST) }, [artifactScope, sheetForMessage, sheetOpened])
  useEffect(() => {
    if (!sendWithoutSheet) return
    if (sendWithoutSheet.scope !== artifactScope || (sheetForMessage && sheetForMessage !== sendWithoutSheet.pageId)) { setSendWithoutSheet(null); return }
    if (sheetForMessage) {
      // Its workbook leaves the message too: it must not go as a plain file instead.
      for (const entry of sheetImports.current) if (entry.pageId === sheetForMessage) useComposerStore.getState().removeAttachment(attachmentKey, entry.id)
      sheetImports.current = sheetImports.current.filter(entry => entry.pageId !== sheetForMessage)
      setSheetDetached(sheetForMessage)
      setPhonePick(null)
      return
    }
    setSendWithoutSheet(null)
    submitDraftRef.current?.()
  }, [sendWithoutSheet, artifactScope, sheetForMessage, attachmentKey])
  const seenSavedRefusal = useRef<string | null>(null)
  const [approvedSavedRetry, setApprovedSavedRetry] = useState<string | null>(null)
  const savedRetryKey = notRunId && staleRetryPage === sheetForMessage ? JSON.stringify([artifactScope, notRunId, staleRetryPage]) : null
  useEffect(() => {
    if (seenSavedRefusal.current === savedRetryKey) return
    seenSavedRefusal.current = savedRetryKey
    setApprovedSavedRetry(null)
    if (savedRetryKey) sheetMessageRef.current.requireConsent()
  }, [savedRetryKey])
  const setSheetAllowed = (value: boolean) => {
    if (sheetForMessage && sheetAccess.editsOn !== undefined && sheetAccess.editsOn !== value) void agentEdits.set(sheetForMessage, value)
    sheetMessage.setAllowed(value)
    if (savedRetryKey) setApprovedSavedRetry(value ? savedRetryKey : null)
  }
  const docChip = docConsent.pageId && docConsent.version && workspaceId
    ? <CraftDocumentChip workspaceId={workspaceId} pageId={docConsent.pageId} version={docConsent.version} allowed={docConsent.allowed} checking={docAccess.checking} refusal={docAccess.refusal} shareLifts={docAccess.shareLifts} sentWithConsent={sheetRunPage === docConsent.pageId} sending={isStreaming} stored={docAccess.editsOn !== undefined} onAllowedChange={value => { if (docAccess.editsOn === undefined) docConsent.setAllowed(value); else void agentEdits.set(docConsent.pageId!, value) }} />
    : null
  const sheetAccessRetry = staleRetryPage && canChat && !isDraft && !historyDenied && !isStreaming &&
    workspaceId && sessionId && currentUserId && profileProbeSettled && executionProfile === "pending"
    ? <div className="flex flex-wrap items-center gap-2 text-sm">
        <span role="alert">We couldn’t check your access.</span>
        <Button type="button" size="sm" variant="outline" className="coarse:min-h-[44px]" onClick={() => setProfileRetry(n => n + 1)}>Try again</Button>
      </div>
    : null
  const sheetChip = sheetForMessage && workspaceId
    ? <SheetMessageChip workspaceId={workspaceId} pageId={sheetForMessage} structuralEditsUnavailable={connectionStatus === "connected" && sheetAccess.structuralEditsUnavailable} allowed={sheetMessage.allowed} offline={Boolean(sheetStatus?.offlineText)} chosen={sheetMessage.chosen} blocked={sheetBlocked} checking={sheetAccess.checking || restoringSheetConsent} refusal={sheetAccess.refusal} shareLifts={sheetAccess.shareLifts} warning={null} notice={sheetMessage.stale ? (savedRetryKey ? "The Sheet changed. Turn Allow agent edits on again, then send the saved message again." : SHEET_CONSENT_STALE_NOTICE) : null} seen={sheetTarget ? null : sheetAccess.seen} sending={isStreaming}
        standing={sheetDefaultAllowed} stored={sheetAccess.editsOn !== undefined} onAllowedChange={setSheetAllowed} onRemove={() => { sheetMessage.setAllowed(false); setSheetDetached(sheetForMessage); setPhonePick(null); focusComposer() }} /> : null
  // Workbooks added to the message, each offered as a Sheet; another conversation starts with none.
  const [sheetOffers, setSheetOffers] = useState<(SheetOffer & { id: string; scope: string })[]>([])
  useEffect(() => {
    setSheetOffers(previous => previous.some(o => o.scope !== artifactScope) ? previous.filter(o => o.scope === artifactScope) : previous)
  }, [artifactScope])
  const sheetIntakeOn = Boolean(workspaceId && currentUserId) && verifiedChatReadScope && sessionKind === "direct" && canChat
  // A new chat starts with no row and no confirmed profile. A workbook added there creates the
  // conversation the way the first send does; its offer is shown only once the server confirmed
  // a trusted profile for it (sheetIntakeOn), never for a refused, restricted or foreign one.
  const sheetIntakeDraft = !sheetIntakeOn && isDraft && executionProfile === "pending" && profileProbeSettled && !historyDenied && accessMode === "trusted"
    && !refusedScopes.has(chatReadScope) && Boolean(workspaceId && currentUserId && sessionId) && sessionKind === "direct" && canChat
  const takeSheetFiles = useCallback((files: File[], identify?: (file: File, id: string) => void) => {
    const split = splitForSheets(files, documentsAvailability.gridcraftWorkbook ? workbookUploadLimitBytes() : undefined)
    // Until the conversation is confirmed, only a workbook that is also attached is offered; one too
    // large to attach is refused as usual, so it is never silently dropped if the server says no.
    const offers = sheetIntakeOn ? split.offers : split.offers.filter(offer => offer.attached)
    const attach = sheetIntakeOn ? split.attach : files
    if (offers.length) {
      const additions = offers.map(offer => {
        const id = randomUUIDv4()
        if (offer.attached) identify?.(offer.file, id)
        return { ...offer, id, scope: artifactScope }
      })
      setSheetOffers(previous => [...previous.filter(offer => offer.scope === artifactScope), ...additions])
    }
    if (offers.length && !sheetIntakeOn) void ensureSessionForSend()
    return attach
  }, [artifactScope, sheetIntakeOn, ensureSessionForSend, documentsAvailability.gridcraftWorkbook])
  const sheetDirty = useRef(false)
  const prepareSheetLeave = useRef<NativeLeave<boolean> | null>(null)
  const sheetStatusNow = useRef(sheetStatus)
  sheetStatusNow.current = sheetStatus
  const currentTop = useRef(v5AttachmentShown)
  currentTop.current = v5AttachmentShown
  const sheetCurrent = useRef<string | null>(null)
  sheetCurrent.current = sheetTarget?.pageId ?? null
  const sheetOpening = useRef<number | null>(null)
  sheetOpening.current = sheetTarget?.opening ?? null
  const scopeNow = useRef(artifactScope)
  scopeNow.current = artifactScope
  // Another Sheet waits for the changed one it replaces. One at a time: the last one opened is what `show` opens.
  const sheetSwitch = useRef<{ from: string; /** What opens in its place. */ to: { pageId: string; name?: string }; prepare: NativeLeave<boolean> | null; top: typeof v5AttachmentShown; show: () => void; dropped: AbortController; end?: Promise<"close" | "superseded"> } | null>(null)
  /** The person stays with the Sheet that was to be replaced: its editor is told, so it can be typed in again. */
  const dropSheetSwitch = useCallback(() => { const waiting = sheetSwitch.current; sheetSwitch.current = null; setSwitchingSheet(false); setUnnamedSheet(null); waiting?.dropped.abort() }, [])
  /** The name of the Sheet in the panel, and the page of the one that waits to replace it while that has no name yet. */
  const sheetName = useRef<string | undefined>(undefined)
  const [unnamedSheet, setUnnamedSheet] = useState<string | null>(null)
  /** The Sheet in the panel is being left for another one. */
  const [switchingSheet, setSwitchingSheet] = useState(false)
  // Something else was opened over it meanwhile, or closed: that came last, and this Sheet stays under it.
  useLayoutEffect(() => { if (sheetSwitch.current && sheetSwitch.current.top !== v5AttachmentShown) dropSheetSwitch() }, [v5AttachmentShown, dropSheetSwitch])
  const showSheetNow = useRef<() => void>(() => {})
  const sheetInSight = useRef(false)
  sheetInSight.current = sheetShown && panelVisible
  const openSheet = useCallback((pageId: string, byPerson = true, file?: SheetChatFile) => {
    if (!sheetSession) {
      if (!phoneSheetSession) return
      setPhonePick({ pageId, scope: artifactScope }); setSheetDetached(null)
      if (currentUserId && workspaceId && sessionId) rememberConversationSheet({ userId: currentUserId, workspaceId, chatId: sessionId }, pageId)
      return
    }
    if (byPerson) pressedToOpen.current = document.activeElement
    if (sheetOpening.current !== null && sheetClosing.current === sheetOpening.current) {
      if (byPerson) { dropTopNext(); queueSheet({ pageId, scope: artifactScope, file }) }
      return
    }
    const reveal = () => {
      // Also not for a save that ends after the person left this chat and came back.
      if (currentTop.current !== v5AttachmentShown || !topIsCurrent()) return
      if (v5AttachmentShown) clearTopDocument()
      // Opened by the agent's change, the panel never takes the keyboard.
      sheetOpener.current = byPerson ? document.activeElement : null
      sheetKnown.current.add(pageId)
      if (panelKey) useV5PanelMemory.getState().reopen(panelKey, pageId)
      setDocumentPreview(null); setLinked(null); setProject(null)
      // The same Sheet opened again (from a card, from Files) keeps its one editor and what it knows of its chat file.
      const opening = ++sheetOpenings.current
      setSheet(previous => {
        const same = previous?.pageId === pageId && previous.scope === artifactScope ? previous : undefined
        const before = same ? same.before : previous?.scope === artifactScope ? { pageId: previous.pageId, file: previous.file } : undefined
        return { pageId, scope: artifactScope, shown: true, file: file ?? same?.file, opening: same?.opening ?? opening, before }
      })
      if (currentUserId && workspaceId && sessionId) rememberConversationSheet({ userId: currentUserId, workspaceId, chatId: sessionId }, pageId)
      if (byPerson) {
        setSheetDetached(null)
        if (design === "v5") {
          showDocumentPanel()
        }
      }
    }
    const show = () => {
      if (currentTop.current !== v5AttachmentShown) return
      if (v5AttachmentShown && requestTopClose.current) replaceTopWith(reveal, requestTopClose.current, byPerson)
      else reveal()
    }
    // Replacing a Sheet with unsaved changes needs the same yes as closing it.
    if (sheetCurrent.current && sheetCurrent.current !== pageId && sheetDirty.current) {
      const from = sheetCurrent.current, prepare = prepareSheetLeave.current, top = v5AttachmentShown, waiting = sheetSwitch.current
      if (waiting?.end && waiting.from === from && waiting.prepare === prepare && waiting.top === top) {
        if (byPerson) { waiting.show = show; waiting.to = { pageId, name: file?.filename }; setUnnamedSheet(file?.filename ? null : pageId) }
        return waiting.end
      }
      const mine: NonNullable<typeof sheetSwitch.current> = { from, to: { pageId, name: file?.filename }, prepare, top, show, dropped: new AbortController() }
      dropSheetSwitch()
      sheetSwitch.current = mine
      setSwitchingSheet(true)
      setUnnamedSheet(file?.filename ? null : pageId)
      // Keep the attachment in place until the previous editor has finished.
      // A newer document owns its own Close, even if this save finishes later.
      const current = () => sheetSwitch.current === mine && currentTop.current === top && sheetCurrent.current === from && prepareSheetLeave.current === prepare
      mine.end = (async () => {
        // A save that never ends keeps nobody in: they are asked, and go on typing when they stay.
        const answer = prepare ? await askEditorToLeave(prepare, () => sheetStatusNow.current, saved => !saved, prepare, mine.dropped.signal) : undefined
        if (!current()) return "superseded" as const
        const closes = answer === true || answer === "kept"
        // Never asked about a Sheet that is not in sight.
        if (!closes) showDocumentPanel()
        const leave = closes || await confirmLeaveUnsavedSheet("Sheet", saveUnknown(prepare, answer, sheetStatusNow.current), mine.dropped.signal, { leaves: sheetName.current, opens: mine.to.name ?? null })
        if (!current()) return "superseded" as const
        if (leave) mine.show()
        else {
          // What was asked about may lie under another document.
          showSheetNow.current()
          keepTyping(whileInSight(prepare?.focusEditor, () => sheetInSight.current))
        }
        return "close" as const
      })().finally(() => { if (sheetSwitch.current === mine) { sheetSwitch.current = null; setSwitchingSheet(false); setUnnamedSheet(null) } })
      return mine.end
    }
    // Back to the Sheet that was to be replaced: it stays.
    if (byPerson) dropSheetSwitch()
    // The Sheet takes the place of an open App, which may still be sending photos. The document on top is closed by `show`:
    // asked here as well, one that was already closing answered too late, and the Sheet never opened.
    // Nor is the Sheet asked whether it may be left for itself.
    if (navigationAllowed(show, v5AttachmentShown && requestTopClose.current ? requestTopClose : null, sheetCurrent.current === pageId ? prepareSheetLeave : null)) show()
  }, [design, sheetSession, phoneSheetSession, artifactScope, currentUserId, workspaceId, sessionId, panelKey, v5AttachmentShown, clearTopDocument, topIsCurrent, queueSheet, dropTopNext, replaceTopWith, dropSheetSwitch])
  const openSheetNow = useRef(openSheet)
  openSheetNow.current = openSheet
  // What waits does not open a panel that the person closed meanwhile.
  const [uncovered, setUncovered] = useState<string | null>(null)
  /** A chat file that only waits for its Sheet lies on top, over what `underTop` names. */
  const topWaits = useRef<boolean>(null)
  const underTop = useRef<string | null>(null)
  const closeTopNow = useRef(topDocumentClosed)
  closeTopNow.current = topDocumentClosed
  // Only as the panel closes: a file opened again on return to the chat may be looked up in a panel closed all along.
  useEffect(() => {
    if (design !== "v5") return
    if (drawerOpen) { setUncovered(null); return }
    dropSheetSwitch(); queueSheet(null); topPanelClosed()
    if (!topWaits.current) return
    // The file goes at once: left there it covers the Sheet under it, and found later it would ask about that Sheet.
    // What was under it comes back in sight, in a panel that stays closed.
    setUncovered(underTop.current)
    closeTopNow.current()
  }, [design, drawerOpen, dropSheetSwitch, queueSheet, topPanelClosed])
  const sheetPanelClosing = (closing: boolean) => {
    if (closing) { sheetClosing.current = sheetTarget?.opening ?? null; return }
    // The person stayed: this Sheet stays, and nothing opens in its place when it closes later.
    if (sheetClosing.current === sheetTarget?.opening) { sheetClosing.current = null; queueSheet(null) }
  }
  /** Closes the opening it was made for, which may end late. True: another Sheet takes its place now. */
  const closeSheet = (closed: NonNullable<typeof sheetTarget>): boolean => {
    setSheet(now => now?.opening === closed.opening ? null : now)
    if (sheetOpening.current !== closed.opening || scopeNow.current !== closed.scope) return false
    const next = sheetNextNow.current
    sheetClosing.current = null; sheetOpening.current = null; sheetCurrent.current = null; sheetDirty.current = false
    queueSheet(null)
    if (next?.scope !== closed.scope) return false
    const pressed = pressedToOpen.current
    openSheetNow.current(next.pageId, true, next.file ?? (next.pageId === closed.pageId ? closed.file : undefined))
    pressedToOpen.current = pressed
    return true
  }
  // Asked about this Sheet, the person chose to stay: it comes back over whatever covers it.
  const before = sheetTarget?.before
  const sheetBack = before && (() => { void openSheet(before.pageId, true, before.file) })
  const showSheetAgain = () => {
    const reveal = () => {
      if (v5AttachmentShown) clearTopDocument()
      if (sheetCovered) { setDocumentPreview(null); setLinked(null); setProject(null) }
      setSheet(now => now && !now.shown ? { ...now, shown: true } : now)
      showDocumentPanel()
    }
    if (v5AttachmentShown && requestTopClose.current) replaceTopWith(reveal, requestTopClose.current, true, true)
    else reveal()
  }
  showSheetNow.current = showSheetAgain
  const sendAgain = (() => {
    if (!canChat || isStreaming || runState?.status === "running" || !notRunId) return undefined
    const turnId = `notrun-${notRunId}`
    if (!staleRetryPage) return { turnId, run: () => { if (resendNotRun(notRunId)) setPinNonce((n) => n + 1) } }
    // Until the profile is verified, openSheet cannot accept a selection.
    if (!verifiedSheetSession) return undefined
    if (!savedRetryKey) return { turnId, label: "Review Sheet", run: () => openSheet(staleRetryPage) }
    const refs = sheetMessage.metadata()?.artifact_refs
    if (approvedSavedRetry !== savedRetryKey || !refs) return undefined
    return { turnId, run: () => {
      const submitted = sheetMessageRef.current
      const finish = (accepted: boolean) => {
        if (!accepted) return
        submitted.consumePick()
        setPinNonce((n) => n + 1)
        setApprovedSavedRetry(current => current === savedRetryKey ? null : current)
        if (seenSavedRefusal.current === savedRetryKey) seenSavedRefusal.current = null
      }
      const sent = resendNotRun(notRunId, refs, submitted.phone ? () => finish(true) : false)
      if (sent instanceof Promise) void sent.then(finish)
      else finish(sent)
    } }
  })()
  // Sheets opened here before, found again after a reload; this browser only, and the server decides what shows.
  const rememberedSheets = useMemo(() => (sheetSession || phoneSheetSession) && currentUserId && workspaceId && sessionId ? conversationSheets({ userId: currentUserId, workspaceId, chatId: sessionId }) : [],
    [sheetSession, phoneSheetSession, currentUserId, workspaceId, sessionId, sheetTarget?.pageId, phoneSheet]) // eslint-disable-line react-hooks/exhaustive-deps -- read again when a Sheet opens
  // The server lists the Sheets messages here carried, for this reader; those opened in this browser follow.
  const conversationSheetIds = useConversationSheets(workspaceId, sheetSession || phoneSheetSession ? sessionId : null, rememberedSheets)
  const sheetLinks = workspaceId && !sheetTarget?.shown
    ? <ConversationSheetLinks workspaceId={workspaceId} pageIds={conversationSheetIds.filter(id => id !== phoneSheet)} onOpen={openSheet} choose={!sheetSession} /> : null
  // A chat on the server already; a draft one is started first (ensureSheetChat), so the Sheet is always tied to it.
  const sheetChat = !isDraft && sessionId ? sessionId : undefined
  // A held send belongs to this exact conversation. Removing the offer on
  // navigation or access loss must never release the message as a plain file.
  useLayoutEffect(() => () => {
    sheetHold.current?.abort()
  }, [artifactScope, sheetIntakeOn])
  useLayoutEffect(() => {
    setReview(null)
    return () => { sheetImports.current = [] }
  }, [artifactScope])
  const ensureSheetChat = useCallback(async (signal: AbortSignal) => {
    if (!sheetIntakeOn || !sessionId || !workspaceId || waitingForSignIn) return
    // Never recreate an existing conversation that has since disappeared.
    if (isDraft && !(await ensureSessionForUpload())) return
    if (signal.aborted || currentChatReadScopeRef.current !== chatReadScope) return
    const id = await confirmSheetChat(workspaceId, agentId, sessionId, signal)
    if (!signal.aborted && currentChatReadScopeRef.current === chatReadScope) return id
  }, [sheetIntakeOn, sessionId, workspaceId, waitingForSignIn, isDraft, ensureSessionForUpload, chatReadScope, agentId])
  // Only an offer still shown can hold a message: one gone with an earlier message never holds the next.
  const visibleOffers = sheetIntakeOn ? sheetOffers.filter(offer => offer.scope === artifactScope) : []
  const visibleIds = new Set(visibleOffers.map(offer => offer.id))
  sheetOfferIds.current = visibleIds
  const markSheetPending = (id: string, sheetPending: boolean) => useComposerStore.getState().updateAttachment(attachmentKey, id, { sheetPending })
  const interrupted = messageAttachments.filter(a => a.sheetPending && !visibleIds.has(a.id))
  const sheetFileRows = <>
    {review?.scope === artifactScope && review.sheets.map(entry => <div key={entry.pageId} className="mx-auto flex w-full max-w-3xl flex-wrap items-center gap-2 px-4 py-1 text-xs">
      <span className="break-all">{entry.name} is saved in Artifacts. Send one Sheet at a time.</span>
      <Button type="button" size="xs" variant="outline" className="coarse:min-h-[44px]" onClick={() => openSheet(entry.pageId)}>Open Sheet</Button>
      <Button type="button" size="xs" variant="outline" className="coarse:min-h-[44px]" onClick={() => {
        sheetHold.current?.abort()
        sheetImports.current = sheetImports.current.filter(item => item !== entry)
        if (entry.pageId === sheetForMessage) setSheetDetached(entry.pageId)
        setReview({ scope: artifactScope, sheets: [...sheetImports.current] })
      }}>Leave out of message</Button>
    </div>)}
    {interrupted.map(a => <div key={a.id} role="alert" className="mx-auto flex w-full max-w-3xl flex-wrap items-center gap-2 px-4 py-1 text-xs">
      <p className="break-all">Opening {a.name} as a Sheet was interrupted. Check Artifacts before trying again. To retry, remove this attachment and attach the workbook again.</p>
      <Button type="button" size="xs" variant="outline" className="coarse:min-h-[44px]" onClick={() => markSheetPending(a.id, false)}>Send as a plain file</Button>
      <span>Then press Send to send your message.</span>
    </div>)}
    {workspaceId && visibleOffers.map(offer =>
    <SheetFromFileRow key={offer.id} workspaceId={workspaceId} agentId={agentId} userId={currentUserId ?? undefined} chatId={sheetChat} ensureChat={ensureSheetChat}
      onWorking={working => {
        if (working) {
          sheetsMaking.current.add(offer.id)
          markSheetPending(offer.id, true)
        } else {
          sheetsMaking.current.delete(offer.id)
          sheetMadeAt.current = Date.now()
        }
      }}
      onFailed={failed => { if (failed) sheetsFailed.current.add(offer.id); else sheetsFailed.current.delete(offer.id) }}
      onSendPlain={async () => {
        // A send may have been waiting since before access to this chat was lost.
        const held = sheetHold.current
        if (held) {
          if (!(await ensureSessionForSend())) { held.abort(); return }
          if (held.signal.aborted || sheetHold.current !== held) return
        }
        markSheetPending(offer.id, false)
        sheetsFailed.current.delete(offer.id)
      }} file={offer.file} attached={offer.attached} sideBySide={sheetSession}
      onOpen={(pageId, chat) => {
        const path = sheetReplacesAttachment(offer, chat) ? withdrawSheetAttachment(attachmentKey, offer.id) : undefined
        sheetImports.current.push({ id: offer.id, pageId, path, name: offer.file.name })
        if (chat) onSheetFromFile?.(chat, offer.file.name)
        openSheet(pageId)
      }}
      // Dismissed without a choice: a message held for it is not sent; it stays in the composer.
      onDismiss={() => {
        markSheetPending(offer.id, false)
        if (sheetsFailed.current.delete(offer.id)) sheetHold.current?.abort()
        setSheetOffers(previous => previous.filter(entry => entry.id !== offer.id))
      }} />)}
  </>
  useEffect(() => { sheetKnown.current.clear() }, [artifactScope])
  useEffect(() => { if (documentPreview || linked || project) setSheet(previous => previous && previous.shown ? { ...previous, shown: false } : previous) }, [documentPreview, linked, project])
  // The same for any other document the agent made or changed; the person's Open always shows it.
  const documentPanel = design === "v5" && sheetSession && executionProfile === "trusted"
  const rememberAttachment = useCallback((attachmentId: string, pageId: string) => {
    documentKnown.current.add(pageId)
    if (panelKey) useV5PanelMemory.getState().reopen(panelKey, pageId)
    bindAttachment(attachmentId, pageId)
  }, [bindAttachment, panelKey])
  const openPageDocument = useCallback((pageId: string) => {
    if (!sessionId) return
    documentKnown.current.add(pageId)
    if (panelKey) useV5PanelMemory.getState().reopen(panelKey, pageId)
    showTopDocument({ page: { id: pageId, chatId: sessionId }, path: `page:${pageId}`, name: "Document", contentType: "", src: "" })
  }, [sessionId, panelKey, showTopDocument])
  // The same guard is read again after copying a run file, when the panel may have changed.
  const occupied = useRef(false)
  occupied.current = Boolean(topDocument || documentTarget || linkedTarget || projectTarget || sheetTarget || artifactOpen)
  const mayOpenByItself = useCallback(() => !occupied.current && !panelHasUnsavedWork() &&
    !document.querySelector("[data-v5-document-host]"), [])
  const { suggest: openByItself, action: resultAction } = useHeldOpen(artifactScope, mayOpenByItself, file => {
    occupied.current = true
    if ("sheet" in file) { openSheet(file.sheet, file.manual); return }
    if ("page" in file) { openPageDocument(file.page); return }
    documentKnown.current.add(`app:${file.app}`)
    changeProject({ slug: file.app, ...(file.source === undefined ? {} : { source: file.source }) })
  })
  // Closed by the person in this chat, also before it was left and entered again.
  const wasClosed = useCallback((key: string) => Boolean(panelKey && useV5PanelMemory.getState().sessions[panelKey]?.closed?.includes(key)), [panelKey])
  const noteSheetChanged = useCallback((pageId: string) => {
    if (!wasClosed(pageId) && !sheetKnown.current.has(pageId)) openByItself({ sheet: pageId })
  }, [openByItself, wasClosed])
  const notePageDocument = useCallback((pageId: string) => {
    if (!wasClosed(pageId) && !documentKnown.current.has(pageId)) openByItself({ page: pageId })
  }, [openByItself, wasClosed])
  const noteProject = useCallback((slug: string, source?: string) => {
    if (!wasClosed(`app:${slug}`) && !documentKnown.current.has(`app:${slug}`)) openByItself({ app: slug, source })
  }, [openByItself, wasClosed])
  useEffect(() => { documentKnown.current.clear() }, [artifactScope])
  // A comment saved for the agent starts its run here, in the chat that holds the project.
  const sendCommentToAgent = useCallback(async ({ pageId, comment }: ArtifactAgentRequest) => {
    const { text, metadata } = artifactCommentMessage(pageId, comment)
    return (await sendMessageWithPage(text, metadata)) !== false
  }, [sendMessageWithPage])
  // The provider stays mounted under the build flag: toggling it with access
  // would change the root element and remount the whole chat (composer, scroll).
  const sheetPickValue = useMemo(() => phoneSheetSession ? { choose: openSheet, chosenPageId: phoneSheet } : null, [phoneSheetSession, openSheet, phoneSheet])
  // P2a: a workbook from this chat's Files opens beside the chat as the realtime Sheet, in the person's own private chat only.
  const realtimeFiles = chatFilesRealtimeSheet() && sessionKind === "direct" && chatPrivacy === "private" && canChat && Boolean(sheetChat)
  const openSheetFile = useCallback((pageId: string, file: SheetChatFile) => {
    const pressed = pressedToOpen.current
    try { return openSheet(pageId, true, file) } finally { pressedToOpen.current = pressed }
  }, [openSheet])
  const sheetPanelValue = sheetSession ? { open: openSheet, noteChanged: noteSheetChanged, activePageId: sheetShown && sheetTarget ? sheetTarget.pageId : null, openingPageId: sheetNext?.scope === artifactScope ? sheetNext.pageId : null,
    editingPageId: sheetTarget && sheetStatus?.editing ? sheetTarget.pageId : null, chatId: sheetChat ?? null,
    mountedPageId: sheetTarget?.pageId ?? null, realtimeFiles, openFile: openSheetFile,
    ...(documentPanel ? { openDocument: openPageDocument, rememberAttachment, noteDocument: notePageDocument, noteProject, mayOpenByItself } : {}) } : null
  const withProjects = (node: ReactNode) => <RememberDocument.Provider value={offer.remember}><SheetPanelProvider value={sheetPanelValue} pick={sheetPickValue} workspaceId={verifiedChatReadScope && workspaceId ? workspaceId : null}><SheetIntakeProvider value={sheetIntakeOn || sheetIntakeDraft ? takeSheetFiles : null}><ArtifactViewerProvider workspaceId={workspaceId ?? ""} enabled={artifactProjectsOn} target={projectTarget} onTargetChange={changeProject} sendToAgent={sendCommentToAgent}>{node}</ArtifactViewerProvider></SheetIntakeProvider></SheetPanelProvider></RememberDocument.Provider>
  // An expanded Sheet is the surface; the chat stays beside it as a narrow column that can be folded.
  const sheetBeside = sheetShown && documentExpanded
  const [chatFolded, setChatFolded] = useState(false)
  useEffect(() => { if (!sheetBeside) setChatFolded(false) }, [sheetBeside])
  useEffect(() => { onSheetExpandedChange?.(sheetBeside) }, [sheetBeside, onSheetExpandedChange])
  useEffect(() => () => onSheetExpandedChange?.(false), [onSheetExpandedChange])
  const viewerOpen = Boolean(documentTarget || linkedTarget || projectTarget || sheetShown)
  const viewerPanel = projectTarget
    ? <ChatArtifactPanel covers={mobilePanel === "chat"} />
    : linkedTarget && workspaceId && sessionId && currentUserId
    ? <LinkedArtifactPanel workspaceId={workspaceId} chatId={sessionId} currentUserId={currentUserId} active={linkedTarget} links={conversationLinks.links}
      layout={mobilePanel === "chat" ? "mobile" : "side"} expanded={documentExpanded} onExpandedChange={setDocumentExpanded} openerRef={documentOpener}
      onSwitch={(target, title) => setLinked(previous => previous && { ...previous, target, title, activation: ++documentActivation.current })}
      onUseInMessage={(target, title) => { artifactComposer.attach(target, title); if (mobilePanel === "chat") setLinked(null) }}
      onClose={() => setLinked(null)} />
    : savedDocumentPanel
  const artifactContextCards = artifactContextOn && workspaceId && sessionId
    ? <ArtifactContextCards key={`artifact-cards:${chatReadScope}`} workspaceId={workspaceId} chatId={sessionId} currentUserId={currentUserId} onOpen={openLinked} /> : null
  const artifactLibrary = artifactContextOn && workspaceId && sessionId
    ? <ArtifactLibraryHost key={`artifact-library:${chatReadScope}`} workspaceId={workspaceId} chatId={sessionId} currentUserId={currentUserId} onOpen={openLinked} /> : null
  const artifactStrip = artifactContextOn
    ? <ComposerArtifactContextStrip context={artifactComposer.context} onModeChange={artifactComposer.setMode} onUpdateTargetChange={artifactComposer.setUpdateTarget} onDetach={artifactComposer.detach} /> : null
  const entities = useChatEntityRefs({ workspaceId, chatId: sessionId, userId: currentUserId ?? undefined,
    enabled: verifiedChatReadScope && canChat })
  const proposals = useChatE2Cards({ kind: "proposal", workspaceId, chatId: sessionId, userId: currentUserId ?? undefined,
    enabled: verifiedChatReadScope && canChat })
  const proposalRefs = proposals.refs.filter((ref): ref is ProposalRef => ref.kind === "proposal")
  const decisions = useChatDecisions({ workspaceId, chatId: sessionId, userId: currentUserId ?? undefined,
    enabled: verifiedChatReadScope && canChat })
  const decisionRefs = decisions.references
  const reconcileDecisions = decisions.reconcile
  const decisionKey = (ref: DecisionRef) => JSON.stringify([ref.decision.source.type, ref.decision.source.id])
  const [decisionTarget, setDecisionTarget] = useState<string | null>(null)
  const decisionOpener = useRef<HTMLElement | null>(null)
  const decisionPanelStart = useRef<HTMLButtonElement | null>(null)
  const selectedDecision = decisionRefs.find(ref => decisionKey(ref) === decisionTarget)
  const closeDecision = useCallback(() => {
    setDecisionTarget(null)
    requestAnimationFrame(() => { if (decisionOpener.current?.isConnected) decisionOpener.current.focus() })
  }, [])
  useEffect(() => { setDecisionTarget(null) }, [sessionId, workspaceId, currentUserId])
  useEffect(() => {
    if (decisions.unavailable || !decisions.rechecking && decisionTarget && !selectedDecision) setDecisionTarget(null)
  }, [decisions.unavailable, decisions.rechecking, decisionTarget, selectedDecision])
  useEffect(() => {
    if (decisionTarget && !isMobile && drawerActiveTab === "work") decisionPanelStart.current?.focus()
  }, [decisionTarget, isMobile, drawerActiveTab])
  useEffect(() => {
    if (!decisionTarget || isMobile || drawerActiveTab !== "work") return
    const escape = (event: KeyboardEvent) => { if (event.key === "Escape" && !event.defaultPrevented) closeDecision() }
    window.addEventListener("keydown", escape)
    return () => window.removeEventListener("keydown", escape)
  }, [decisionTarget, isMobile, drawerActiveTab, closeDecision])
  const previousDecisionConnection = useRef(connectionStatus)
  useEffect(() => {
    const previous = previousDecisionConnection.current
    previousDecisionConnection.current = connectionStatus
    if (connectionStatus === "connected" && previous !== "connected") reconcileDecisions()
  }, [connectionStatus, reconcileDecisions])
  // A waiting message that leaves the queue without starting was taken back, here or elsewhere.
  // It stays in the chat with a new note: read it again.
  const waitingBefore = useRef<{ sessionId: string | null | undefined; ids: string[] }>({ sessionId, ids: [] })
  const placeWaits = queue?.state.placeWaits
  useEffect(() => {
    const mine = (placeWaits ?? []).filter((wait) => wait.chatId === sessionId)
    const before = waitingBefore.current
    waitingBefore.current = { sessionId, ids: mine.filter((wait) => wait.state === "waiting").map((wait) => wait.messageId) }
    if (before.sessionId === sessionId && before.ids.some((id) => !mine.some((wait) => wait.messageId === id))) requestHistoryReload()
  }, [placeWaits, sessionId, requestHistoryReload])
  // Chat v5 · B4: read the queue when the chat opens and again after every reconnect.
  const queueRefresh = queue?.refresh
  const queueTrusted = design === "v5" && executionProfile === "trusted"
  useEffect(() => {
    if (queueTrusted && connectionStatus === "connected") queueRefresh?.()
  }, [queueTrusted, connectionStatus, sessionId, queueRefresh])
  const pickerEnabled = proposals.state === "ready" && proposalRefs.length > 0
  const proposalPeople = useIssuePeople(workspaceId ?? "", pickerEnabled)
  const proposalAgents = useWorkspaceAgentDirectory(pickerEnabled ? workspaceId ?? undefined : undefined)
  const proposalAssignees = [...(proposalAgents.agents ?? []).map(agent => ({ id: agent.id, name: agent.name })), ...proposalPeople.people]
  const [proposalTarget, setProposalTarget] = useState<string | null>(null)
  const proposalOpener = useRef<HTMLElement | null>(null)
  const proposalPanelStart = useRef<HTMLButtonElement | null>(null)
  useEffect(() => {
    if (proposalTarget && !isMobile && drawerActiveTab === "work") proposalPanelStart.current?.focus()
  }, [proposalTarget, isMobile, drawerActiveTab])
  const closeProposal = useCallback(() => {
    setProposalTarget(null)
    requestAnimationFrame(() => { if (proposalOpener.current?.isConnected) proposalOpener.current.focus() })
  }, [])
  const [issueTarget, setIssueTarget] = useState<PanelTarget | null>(null)
  const issueOpener = useRef<HTMLElement | null>(null)
  const closeIssue = useCallback(() => {
    setIssueTarget(null)
    requestAnimationFrame(() => { if (issueOpener.current?.isConnected) issueOpener.current.focus() })
  }, [])
  useEffect(() => {
    if (!issueTarget || isMobile || drawerActiveTab !== "work") return
    const escape = (event: KeyboardEvent) => { if (event.key === "Escape" && !event.defaultPrevented) closeIssue() }
    window.addEventListener("keydown", escape)
    return () => window.removeEventListener("keydown", escape)
  }, [issueTarget, isMobile, drawerActiveTab, closeIssue])
  const selectedRef = entities.refs.find((r) => r.entity.id === issueTarget?.id && !r.entity.deleted)
  const anchors = useMemo(() => anchorEntityRefs(turns, entities.slots), [turns, entities.slots])
  const proposalAnchors = useMemo(() => anchorEntityRefs(turns, proposalRefs), [turns, proposalRefs])
  const decisionAnchors = useMemo(() => anchorEntityRefs(turns, decisionRefs), [turns, decisionRefs])
  const selectedProposal = proposalRefs.find(ref => ref.entity.id === proposalTarget)
  useEffect(() => { setProposalTarget(null) }, [sessionId, workspaceId, currentUserId])
  useEffect(() => {
    if (proposals.state === "unavailable" || proposals.state === "ready" && proposalTarget && !selectedProposal) setProposalTarget(null)
  }, [proposals.state, proposalTarget, selectedProposal])
  useEffect(() => {
    if (!proposalTarget || isMobile || drawerActiveTab !== "work") return
    const escape = (event: KeyboardEvent) => { if (event.key === "Escape" && !event.defaultPrevented) closeProposal() }
    window.addEventListener("keydown", escape)
    return () => window.removeEventListener("keydown", escape)
  }, [proposalTarget, isMobile, drawerActiveTab, closeProposal])
  useEffect(() => { setIssueTarget(null) }, [sessionId, workspaceId, currentUserId])
  useEffect(() => {
    if (entities.state === "unavailable" || entities.state === "ready" && issueTarget && !selectedRef) setIssueTarget(null)
  }, [entities.state, issueTarget, selectedRef])
  const openIssue = (ref: EntityRef) => {
    setDecisionTarget(null)
    setProposalTarget(null)
    issueOpener.current = document.activeElement instanceof HTMLElement ? document.activeElement : null
    useArtifactStore.getState().setOpen(false)
    setIssueTarget({ kind: "issue", id: ref.entity.id, identifier: ref.entity.identifier ?? ref.entity.id, workspaceId: ref.entity.workspace_id })
    useDrawerStore.getState().setActiveTab("work")
  }
  const openProposal = (ref: ProposalRef) => {
    setDecisionTarget(null)
    proposalOpener.current = document.activeElement instanceof HTMLElement ? document.activeElement : null
    setIssueTarget(null)
    useArtifactStore.getState().setOpen(false)
    setProposalTarget(ref.entity.id)
    useDrawerStore.getState().setActiveTab("work")
  }
  const openDecision = (ref: DecisionRef) => {
    decisionOpener.current = document.activeElement instanceof HTMLElement ? document.activeElement : null
    setIssueTarget(null)
    setProposalTarget(null)
    useArtifactStore.getState().setOpen(false)
    setDecisionTarget(decisionKey(ref))
    useDrawerStore.getState().setActiveTab("work")
  }
  const renderDecision = (ref: DecisionRef, surface: "card" | "panel") => <ChatDecisionCard
    key={JSON.stringify([workspaceId, currentUserId, sessionId, ref.decision.source.type, ref.decision.source.id, surface])}
    reference={ref} chatId={sessionId} userId={currentUserId!} rechecking={decisions.rechecking}
    onChanged={decisions.reconcile} onOpen={surface === "card" ? () => openDecision(ref) : undefined}
    onAccessLost={() => {
      if (decisionTarget === decisionKey(ref)) closeDecision()
      decisions.evictSource(ref.decision.source.type, ref.decision.source.id)
      decisions.reconcile()
    }} />
  const renderProposal = (ref: ProposalRef, surface: "card" | "panel") => <ChatProposalCard
    key={`${workspaceId}:${currentUserId}:${ref.entity.id}:${surface}`} reference={ref} chatId={sessionId}
    userId={currentUserId!} surface={surface} rechecking={proposals.state !== "ready"} assignees={proposalAssignees}
    onOpen={surface === "card" ? () => openProposal(ref) : undefined}
    onSnapshot={snapshot => { void proposals.applySnapshot(snapshot); entities.reconcile() }}
    onAccessLost={() => { closeProposal(); proposals.evictSource(ref.entity.id); entities.reconcile() }}
    onComment={async comment => {
      if (proposals.state !== "ready" || isStreaming || !canChat || waitingForSignIn) return false
      const target = agentSlug?.trim()
      if (!target) return false
      const text = `@${target} Regarding proposal ${ref.entity.id}:\n${comment}`
      if (sendMessageWithPage(text) === false) return false
      onSend?.(sessionId, text)
      return true
    }}
    renderIssue={issue => {
      const reference = entities.refs.find(value => value.entity.id === issue.id)
      return reference ? <IssueEntityCard reference={reference} chatId={sessionId} userId={currentUserId ?? undefined}
        rechecking={entities.state !== "ready"} live={entities.live} checkedAt={entities.checkedAt} onOpen={openIssue} reconcile={entities.reconcile} />
        : <p role="status" className="text-xs text-muted-foreground">Issue details unavailable until verified</p>
    }} />
  const renderEntityCards = (turn: ChatTurn) => {
    const group = anchors.get(turn.id)
    const proposalGroup = proposalAnchors.get(turn.id)
    // Chat v5 shows decisions as its own question and approval cards (v5/cards), never both.
    const decisionGroup = design === "v5" ? undefined : decisionAnchors.get(turn.id)
    if (!group && !proposalGroup && !decisionGroup) return null
    return <div className="min-w-0">
      {group?.withoutReply && entities.state === "ready" && <p className="mt-2 text-xs text-muted-foreground" role="status">{group.refs[0]?.anchor.run_status === "running" ? "Run in progress" : group.refs[0]?.anchor.run_status ? `Run ended without a reply · ${group.refs[0].anchor.run_status}` : "Run without a reply · status unknown"}</p>}
      {group?.refs.filter(ref => !proposalGroup?.refs.some(proposal => proposal.proposal.outcome?.issues.some(issue => issue.id === ref.entity.id))).map((ref) => <IssueEntityCard key={`${workspaceId}:${currentUserId}:${ref.event_id}`} reference={ref} chatId={sessionId} userId={currentUserId ?? undefined}
        rechecking={entities.state !== "ready"} live={entities.live} checkedAt={entities.checkedAt} onOpen={openIssue} reconcile={entities.reconcile} />)}
      {proposalGroup?.withoutReply && proposals.state === "ready" && <p role="status" className="mt-2 text-xs text-muted-foreground">Proposal from a run without a reply</p>}
      {proposalGroup?.refs.map(ref => renderProposal(ref, "card"))}
      {decisionGroup?.withoutReply && !decisions.rechecking && <p role="status" className="mt-2 text-xs text-muted-foreground">Decision from a run without a reply</p>}
      {decisionGroup?.refs.map(ref => <section key={decisionKey(ref)} aria-label="Decision in chat">{renderDecision(ref, "card")}</section>)}
    </div>
  }
  const proposalPanel = selectedProposal && proposals.state !== "unavailable" ? <section aria-label="Proposal detail" className="min-w-0 space-y-3 p-3">
    <Button ref={proposalPanelStart} variant="outline" className="coarse:min-h-[44px]" onClick={closeProposal}>Back to Work</Button>{renderProposal(selectedProposal, "panel")}
  </section> : null
  const decisionPanel = selectedDecision && !decisions.unavailable ? <section aria-label="Decision detail" className="min-w-0 space-y-3 p-3">
    <Button ref={decisionPanelStart} variant="outline" className="coarse:min-h-[44px]" onClick={closeDecision}>Back to Work</Button>{renderDecision(selectedDecision, "panel")}
  </section> : null
  const actionableDecisions = decisionRefs.filter(ref => ref.decision.status === "pending" && ref.decision.allowed_actions.some(action => action !== "view"))
  const waitingForYou = actionableDecisions.length
    ? <DecisionWaitingSection references={actionableDecisions} rechecking={decisions.rechecking} onOpen={openDecision} /> : null
  // Chat v5 cards (v5/cards/README.md): one context per chat, from what the panel already loads.
  const v5Cards = design === "v5" && sessionId && workspaceId && currentUserId && verifiedChatReadScope && canChat
  // Only v5 cards observe the chat's saved Documents here. Without them the
  // hook gets no chat id, so it never shares the query of the classic
  // DocumentResultCards: a disabled observer on the same key would own the
  // query's options when an invalidation refetches it, and its "unavailable"
  // answer would empty those cards (flag-off e2e "Open document …").
  const v5DocumentsOn = !!v5Cards && !historyDenied && documentsAvailability.data === true
  const v5Documents = useDocumentChatResults(workspaceId ?? "", v5DocumentsOn ? sessionId ?? "" : "", currentUserId, isStreaming, v5DocumentsOn)
  const workspaceRole = useWorkspace().role
  const latestMemoryPartId = useMemo(() => rememberAvailable ? latestMemoryProposalPartId(turns) : undefined, [rememberAvailable, turns])
  const v5CardContext = useMemo<V5CardContext | undefined>(() => v5Cards ? {
    workspaceId: workspaceId!,
    chatId: sessionId,
    agentId,
    userId: currentUserId!,
    agentName: chatAgent?.name || agentName || "the agent",
    crewId: chatAgent?.crewId ?? undefined,
    crewName: agentMeta?.crew?.name ?? undefined,
    viewerRole: workspaceRole ?? undefined,
    decisions: decisionRefs,
    decisionsRechecking: decisions.rechecking,
    reconcileDecisions: decisions.reconcile,
    evictDecision: decisions.evictSource,
    documents: v5Documents.data?.results,
    sendMessage: async (text: string) => {
      if (isStreaming || !canChat) return false
      const sent = await sendMessageWithPage(text)
      if (sent === false) return false
      onSend?.(sessionId, text)
      return true
    },
    onOpenDocument: documentPreviewEnabled ? (target, opener) => {
      openSavedDocument(target, opener as HTMLAnchorElement)
      useDrawerStore.getState().setOpen(true)
    } : undefined,
    onOpenRoutineDraft: (url: string) => { window.location.assign(url) },
    // K4 "Edit first": the proposal opens in the Skills editor, written out.
    onEditSkill: (proposal) => { window.location.assign(skillDraftHref({ name: proposal.name, description: proposal.description, body: proposal.body ?? "", source: { crewId: proposal.crewId, fileName: proposal.fileName } }, workspaceId)) },
    memoryReview: rememberAvailable ? {
      agentId,
      latestPartId: latestMemoryPartId,
      scope: lastMemoryReview?.scope === "since" ? "since" : "all",
      request: !isStreaming ? requestMemoryReview : undefined,
      onOpenMemory: () => { const drawer = useDrawerStore.getState(); drawer.setActiveTab("memory"); drawer.setOpen(true) },
    } : undefined,
    messageText: (id: string) => turns.find((turn) => turn.originalMessageId === id || turn.id === id)?.parts.find((part) => part.type === "text")?.content,
    userName: (id: string) => resolveAuthorName(id) ?? undefined,
  } : undefined, [v5Cards, workspaceId, sessionId, currentUserId, chatAgent?.name, chatAgent?.crewId, agentName, agentMeta?.crew?.name, workspaceRole,
    decisionRefs, decisions.rechecking, decisions.reconcile, decisions.evictSource, v5Documents.data?.results, isStreaming, canChat,
    sendMessageWithPage, onSend, documentPreviewEnabled, openSavedDocument, turns, resolveAuthorName,
    rememberAvailable, agentId, latestMemoryPartId, lastMemoryReview?.scope, requestMemoryReview])
  // The list's row subtitle for this chat (LIST): approval wins over a question.
  const v5Attention = v5Cards && !decisions.rechecking ? sessionAttention(decisionRefs) : null
  useEffect(() => {
    if (design !== "v5" || !sessionId || !onSessionAttention || decisions.rechecking) return
    onSessionAttention(sessionId, v5Attention)
  }, [design, sessionId, onSessionAttention, v5Attention, decisions.rechecking])
  // P7: the run's live steps (K1) head the panel's Work tab, above what waits for you.
  const v5PlanPart = design === "v5" ? turns.findLast((turn) => turn.role === "assistant" && turn.parts.some(isPlanPart)) : undefined
  const v5Plan = v5PlanPart ? planFromPart(v5PlanPart.parts.findLast(isPlanPart)!, {
    waitingForYou: !!v5PlanPart.runId && decisionRefs.some((ref) => ref.anchor.run_id === v5PlanPart.runId && ref.decision.status === "pending"),
    streaming: v5PlanPart.isStreaming,
    turnParts: v5PlanPart.parts,
  }) : null
  const v5WorkHeader = v5Plan || waitingForYou ? <>{v5Plan && <section aria-label="Plan" className="px-3 pt-3"><V5PlanCard plan={v5Plan} /></section>}{waitingForYou}</> : null
  const mobileDecisionPanel = isMobile ? <Sheet open={!!decisionTarget && !decisions.unavailable} onOpenChange={open => { if (!open) closeDecision() }}>
    <SheetContent side="right" onCloseAutoFocus={event => { event.preventDefault(); if (decisionOpener.current?.isConnected) decisionOpener.current.focus() }} className="w-full max-w-full gap-0 overflow-y-auto p-0 sm:max-w-full">
      <SheetTitle className="sr-only">Decision detail</SheetTitle>{decisionPanel}
    </SheetContent>
  </Sheet> : null
  const mobileProposalPanel = isMobile ? <Sheet open={!!proposalTarget && proposals.state !== "unavailable"} onOpenChange={open => { if (!open) closeProposal() }}>
    <SheetContent side="right" onCloseAutoFocus={event => { event.preventDefault(); if (proposalOpener.current?.isConnected) proposalOpener.current.focus() }} className="w-full max-w-full gap-0 overflow-y-auto p-0 sm:max-w-full">
      <SheetTitle className="sr-only">Proposal detail</SheetTitle>{proposalPanel}
    </SheetContent>
  </Sheet> : null
  const runCheck = !historyDenied && sessionId && workspaceId && runState?.status === "running" && (runState.held || runState.stopState)
    ? <RunCheck checking={historyLoading} failed={historyProblem?.sessionId === sessionId}
        onCheck={() => { setHistoryLoading(true); requestHistoryReload() }} /> : null
  const networkRequestCards = !historyDenied && !historyLoading && currentUserId && workspaceId && sessionId
    ? <NetworkAccessRequests key={chatReadScope} workspaceId={workspaceId} chatId={sessionId} /> : null
  const entityStatus = accessMode === "loading" || executionProfile === "pending" ? null : entities.state === "unavailable" ? <p role="status" className="px-4 py-2 text-xs text-muted-foreground">Unavailable</p>
    : entities.state === "rechecking" && !entities.slots.length ? <p role="status" className="px-4 py-2 text-xs text-muted-foreground">Checking current access…</p> : null
  const issuePanel = issueTarget && selectedRef && entities.state !== "unavailable" ? <ChatIssuePanel userId={currentUserId ?? undefined} key={`${workspaceId}:${currentUserId}:${issueTarget.id}`} target={issueTarget} reference={selectedRef}
    rechecking={entities.state !== "ready"} checkedAt={entities.checkedAt} reconcile={entities.reconcile} onClose={closeIssue} /> : null
  const mobileIssuePanel = isMobile ? <Sheet open={!!issueTarget && entities.state !== "unavailable"} onOpenChange={(open) => { if (!open) closeIssue() }}>
    <SheetContent side="right" onCloseAutoFocus={(event) => { event.preventDefault(); if (issueOpener.current?.isConnected) issueOpener.current.focus() }} className="w-full max-w-full gap-0 p-0 sm:max-w-full"><SheetTitle className="sr-only">Issue detail</SheetTitle>{issuePanel}</SheetContent>
  </Sheet> : null

  // Opt-in virtualized list (localStorage crewship.virtualChat=1) — mounts
  // only the viewport instead of every turn. Initialized false and flipped
  // post-mount: reading localStorage during the hydration render made the
  // client tree diverge from the prerendered HTML (recoverable React 19
  // hydration error for flag users). One post-mount swap is the price of
  // an experimental gate; flipping the flag still requires a reload.
  const [useVirtualChat, setUseVirtualChat] = useState(false)
  useEffect(() => {
    setUseVirtualChat(virtualChatEnabled(design === "v5"))
  }, [design])

  // One conversation surface, rendered by both the mobile-chat and desktop
  // branches — the two copies had already drifted once; don't re-fork them.
  const documentResultCards = !historyDenied && currentUserId && workspaceId && sessionId && documentsAvailability.data === true
    ? <DocumentResultCards key={chatReadScope} workspaceId={workspaceId} chatId={sessionId} currentUserId={currentUserId} isStreaming={isStreaming} documentsEnabled onOpenDocument={documentPreviewEnabled ? openSavedDocument : undefined} />
    : null
  const conversationEl = useVirtualChat ? (
    <VirtualConversation
      pinNonce={pinNonce}
      turns={turns}
      workspaceId={workspaceId ?? undefined}
      renderEntityCards={renderEntityCards}
      sessionId={sessionId}
      agentId={agentId}
      agentName={agentName}
      canChat={canChat}
      historyLoading={historyLoading}
      isStreaming={isStreaming}
      animateAfter={animateAfter}
      onCopy={handleCopy}
      onFileClick={openFilePreview}
      onRegenerate={canChat && !isStreaming && !lastUserIsInstruction && !lastUserUnconfirmed ? regenerateWithPin : undefined}
      sendAgain={sendAgain}
      onEditUserMessage={canChat && !isStreaming ? editAndResendWithPin : undefined}
      resolveAuthorName={resolveAuthorName}
      resolveAskProvenance={resolveAskProvenance}
      footer={<>{runCheck}{networkRequestCards}{entityStatus}{documentResultCards}{artifactContextCards}<StreamingIndicator isStreaming={isStreaming} stopping={stopping} turns={turns} agentName={agentName} /></>}
    />
  ) : (
    <Conversation>
      <MessageAnchorRelease sessionId={sessionId} sendNonce={pinNonce} />
      <ConversationContent className="mx-auto w-full max-w-3xl">
        {incompleteAuditScope === chatReadScope && !historyDenied && !isStreaming && (
          <p role="status" className="border-b px-4 py-2 text-sm text-muted-foreground">A run in this conversation has an incomplete record.</p>
        )}
        {turns.length === 0 && !historyLoading && (
          recoveryStates && !isDraft && historyProblem?.sessionId === sessionId && historyProblem.result.kind === "error" ? (
            <HistoryLoadError onRetry={() => { setHistoryLoading(true); requestHistoryReload() }} requestId={historyProblem.result.requestId} at={historyProblem.result.at} />
          ) : recoveryStates && !isDraft && historyProblem?.sessionId === sessionId && historyProblem.result.kind === "not_found" ? (
            <ConversationUnavailable onBack={onBackToChats} />
          ) : agentMeta && canChat ? (
            // The agent card and "what this agent can do" — who you are
            // about to talk to, from the roster row and its skills. A routine
            // step or an issue chat gets one line: it is a transcript, and
            // nothing has been written into it yet.
            <ChatEmptyState agent={agentMeta} workspaceId={workspaceId} onPick={(p) => void handleSuggestionClick(p)} kind={sessionKind} />
          ) : (
            <ConversationEmptyState
              // The agent's own face, not a generic robot. This is the one
              // screen in the product where you are about to talk to a
              // specific named colleague and have no other cue as to which —
              // the transcript that would carry their portrait is, by
              // definition, empty. Falls back to the glyph when there is no
              // skin (classic /chat) or no agent resolved yet.
              icon={
                chatAgent ? (
                  <ThinkingAvatar agent={chatAgent} active={false} className="h-12 w-12" />
                ) : (
                  <Bot className="h-12 w-12" />
                )
              }
              title={canChat ? "Start a conversation" : "Agent shared for discovery"}
              description={canChat ? (agentName ? `Send a message to ${agentName}` : "Send a message or pick a suggestion below") : "Chat has not been shared with you."}
            />
          )
        )}
        <AnimatePresence key={sessionId} initial={false} mode="popLayout">
          {turns.map((turn, idx) => (
            <TurnRenderer
              key={turnKeys[idx]}
              turn={turn}
              entityCards={renderEntityCards(turn)}
              onCopy={handleCopy}
              onFileClick={openFilePreview}
              isLastAssistant={turn.role === "assistant" && idx === turns.length - 1}
              onRegenerate={canChat && turn.role === "assistant" && idx === turns.length - 1 && !isStreaming && !lastUserIsInstruction && !lastUserUnconfirmed ? regenerateWithPin : undefined}
              onSendAgain={sendAgain?.turnId === turn.id ? sendAgain.run : undefined}
              sendAgainLabel={sendAgain?.turnId === turn.id ? sendAgain.label : undefined}
              onEditUserMessage={canChat && !isStreaming ? editAndResendWithPin : undefined}
              onTakeBack={takeBackUnconfirmed}
              animateAfter={animateAfter}
              agentId={agentId}
              chatId={sessionId}
              workspaceId={workspaceId ?? undefined}
              resolveAuthorName={resolveAuthorName}
              resolveAskProvenance={resolveAskProvenance}
            />
          ))}
        </AnimatePresence>
        {runCheck}{networkRequestCards}{entityStatus}
        {documentResultCards}
        {artifactContextCards}
        <StreamingIndicator isStreaming={isStreaming} stopping={stopping} turns={turns} agentName={agentName} />
        <PinToTopSpacer pinNonce={pinNonce} pinTurnId={lastUserTurnId} sessionId={sessionId} />
      </ConversationContent>
      <ConversationScrollButton />
    </Conversation>
  )

  const compactScrollerRef = useRef<HTMLDivElement>(null)
  const keepDraftControlsVisible = () => {
    const scroller = compactScrollerRef.current
    if (!scroller || !window.matchMedia("(max-height: 640px)").matches) return
    // An editor input can grow its box. Follow explicit typing in the outer
    // pane, while passive resizes and incoming turns leave both scroll
    // positions alone.
    requestAnimationFrame(() => {
      if (scroller.isConnected) scroller.scrollTop = 0
    })
  }

  const conversationUnavailable = refusedScopes.has(chatReadScope)
  // Chat v5 · F0: Stopped / interrupted / Continue / saved partial from the server's run state.
  const v5RunView = useRunState({ runState, isStreaming, agentName: chatAgent?.name || agentName, canSend: canChat })
  // Chat v5 (O1/O3): a run the server reports as running counts as running even
  // when this page did not start it (reload, coming back): working row and Stop
  // until done / message_saved moves the run state on.
  const v5RunActive = isStreaming || v5RunView.kind === "working" || v5RunView.kind === "held"
  const v5RunStarted = runHasStarted(runState, turns)
  // P6: what the running agent is creating shows as Drafting… in Artifacts.
  // V15: the saved attachment behind a tile opens on top of the panel; one not saved yet (still uploading) opens Files.
  const openV5Attachment = useCallback((path: string) => {
    const target = findAttachmentTarget(turns, path, workspaceId, sessionKind === "direct" ? sessionId : null)
    if (target) { showTopDocument(target); return }
    const drawer = useDrawerStore.getState()
    drawer.setActiveTab("files")
    drawer.setOpen(true)
  }, [sessionId, workspaceId, turns, sessionKind, showTopDocument])
  // A file the agent made, opened from its card: the chat's own copy, in the same place as an attachment.
  // Files opens its attachments there too, also those of the agent's other chats.
  const openV5Attached = useCallback((att: ChatAttachment, opener: Element | null = null) => {
    showTopDocument({ craft: att, path: att.path, name: att.filename, contentType: att.contentType,
      src: chatAttachmentHref(workspaceId ?? "", agentId, att.chatId, att.id) }, opener)
  }, [workspaceId, agentId, showTopDocument])
  const openV5Document = useCallback((att: ChatAttachment) => { if (att.chatId === sessionId) openV5Attached(att) }, [sessionId, openV5Attached])
  const v5ArtifactDrafts = useMemo(() => (design === "v5" ? artifactDraftsOf(turns, v5RunActive) : []), [design, turns, v5RunActive])
  // The list row's "Working…" follows this chat's run while it is open.
  const reportedRunning = useRef<{ sessionId: string; running: boolean } | null>(null)
  useEffect(() => {
    if (design !== "v5" || !sessionId || !onSessionRunning) return
    const last = reportedRunning.current?.sessionId === sessionId ? reportedRunning.current.running : false
    if (last === v5RunActive) return
    reportedRunning.current = { sessionId, running: v5RunActive }
    onSessionRunning(sessionId, v5RunActive)
  }, [design, sessionId, onSessionRunning, v5RunActive])
  // Leaving the chat (another chat, the list, unmount): what this panel saw stops counting, so the row
  // follows the server again instead of keeping "Working…" from the moment it was left.
  useEffect(() => {
    if (design !== "v5" || !sessionId || !onSessionRunning) return
    return () => {
      if (reportedRunning.current?.sessionId !== sessionId) return
      reportedRunning.current = null
      onSessionRunning(sessionId, null)
    }
  }, [design, sessionId, onSessionRunning])
  const unavailableNotice = conversationUnavailable ? (
    <div role="alert" className="mx-4 mb-2 rounded-md border p-3 text-sm">
      <p>This conversation isn&apos;t available to you. It may be private to someone else, or it no longer exists. Your draft is still in the box below.</p>
      {onNewConversation
        ? <button type="button" onClick={onNewConversation} className="mt-1 inline-flex items-center font-medium underline underline-offset-2 coarse:min-h-[44px]">Start a new chat</button>
        : <Link href={`/chat/${encodeURIComponent(agentSlug)}?new=1`} className="mt-1 inline-flex items-center font-medium underline underline-offset-2 coarse:min-h-[44px]">Start a new chat</Link>}
    </div>
  ) : null

  // Classic chat only: the v5 PRD has no such control (owner, 3 Dec).
  const prepareProjectInputs = design !== "v5" && !conversationUnavailable && executionProfile === "pending" && sessionKind === "direct" && currentUserId && sessionId && workspaceId ? (
    <div className="px-4 pb-2">
      <Button variant="outline" size="sm" className="coarse:min-h-[44px]" disabled={preparingProjectInputs || isStreaming} onClick={async () => {
        setPreparingProjectInputs(true)
        try { await ensureSessionForSend() } finally { setPreparingProjectInputs(false) }
      }}>
        {preparingProjectInputs ? "Preparing conversation…" : "Prepare project inputs"}
      </Button>
      <p className="text-xs text-muted-foreground mt-1">Creates this conversation without sending a message. Available project inputs appear for native chats.</p>
    </div>
  ) : null

  // Chat v5 (P4): one panel for the tabs and the opened document. The same viewers as today, hosted by V5RightPanel,
  // which keeps them mounted while hidden (P14) and returns focus to the opener without moving the thread (P15).
  // Tells apart every opening of every document: what one of them reports late is never taken for the one in sight.
  const topShownId = `top:${topOpening}`, sheetShownId = `sheet:${sheetTarget?.opening}`
  const handover = useDocumentHandover({ scope: artifactScope, visible: design === "v5" && panelVisible, waiting: topOpensNext || sheetNext?.scope === artifactScope || switchingSheet,
    shown: v5AttachmentShown ? topShownId : sheetShown ? sheetShownId : viewerOpen || artifactOpen ? "viewer" : null, plain: !v5AttachmentShown && !sheetShown, pressed: pressedToOpen })
  const v5SheetPanel = design === "v5" && sheetTarget && workspaceId ? <SheetSidePanel key={`${artifactScope}:${sheetTarget.pageId}:${sheetTarget.opening}`} workspaceId={workspaceId} pageId={sheetTarget.pageId} hidden={!sheetShown || !panelVisible} drawn onReveal={showDocumentPanel} onStayed={showSheetAgain} dirtyRef={sheetDirty} prepareLeaveRef={prepareSheetLeave} nameRef={sheetName} coveredBy={v5AttachmentShown?.name} realtimeChatId={sheetChat ?? sessionId ?? undefined} onStatus={status => setSheetEditor(status ? { pageId: sheetTarget.pageId, scope: artifactScope, status } : undefined)} chatFile={sheetTarget.file} agentName={chatAgent?.name || agentName || undefined} agentRunning={isStreaming && sheetRunPage === sheetTarget.pageId}
    expanded={documentExpanded} onExpandedChange={setDocumentExpanded} onClose={() => {
      if (panelKey) useV5PanelMemory.getState().close(panelKey, sheetTarget.pageId)
      if (sheetOpening.current === sheetTarget.opening) offer.forget()
      closeSheet(sheetTarget)
    }} onClosing={sheetPanelClosing} onBack={sheetBack} opensNext={sheetNext?.scope === artifactScope} onCancelNext={() => queueSheet(null)} opener={sheetOpener.current} /> : null
  const nameOfNextSheet = unnamedSheet && workspaceId ? <SheetName workspaceId={workspaceId} pageId={unnamedSheet} onName={(pageId, name) => { if (sheetSwitch.current?.to.pageId === pageId) sheetSwitch.current.to.name = name }} /> : null
  // Opening a document, Sheet or artifact from the thread replaces the attachment on top.
  // Whatever opened it, unsaved work there is saved first; until then, and when it can't be, it stays on top.
  const replaceTopNow = useRef(replaceTop)
  replaceTopNow.current = replaceTop
  // What was opened counts, not whether it can be shown just now: a check of the applications that fails, or the same
  // answer coming back, opens nothing and takes nothing away.
  const openedHere = <T extends { scope: string }>(item: T | null) => item?.scope === artifactScope ? item : null
  const openedDocument = openedHere(documentPreview), openedLink = openedHere(linked), openedProject = openedHere(project), openedSheet = openedHere(sheet)?.pageId
  const sheetBefore = useRef(openedSheet)
  useEffect(() => {
    const closed = sheetBefore.current && !openedSheet
    sheetBefore.current = openedSheet
    // Nor does a Sheet that finishes its save and closes under a document opened over it.
    if (!closed) replaceTopNow.current(clearTopDocument, false)
  }, [clearTopDocument, openedDocument, openedLink, openedProject, openedSheet, artifactOpen])
  const closeTopDocument = () => {
    const end = topDocumentClosed()
    if (end === "superseded" || end === "replaced") return
    if (panelKey) useV5PanelMemory.getState().close(panelKey, topPageOf(v5AttachmentShown))
    if (end === "closed") offer.forget()
  }
  const restoring = useRef<AbortController | null>(null)
  // Before the panel's own effects, which may ask for the document in the same commit.
  useLayoutEffect(() => { const visit = restoring.current = new AbortController(); return () => visit.abort() }, [artifactScope])
  // Opened again on return to the chat (P15), unless something else took the panel meanwhile.
  const restoreV5Document = (doc: V5RememberedDocument) => {
    if (doc.kind === "sheet") { openSheet(doc.pageId, false); return }
    if (!sessionId || !workspaceId) return
    if (doc.kind !== "attachment") {
      documentKnown.current.add(doc.pageId)
      showTopDocument({ page: { id: doc.pageId, chatId: sessionId }, path: `page:${doc.pageId}`, name: "Document", contentType: "", src: "" }, null, true)
      return
    }
    const { attachmentId } = doc
    // The visit this was asked for. By the time the list comes, `restoring` may belong to somebody else's.
    const visit = restoring.current
    if (!visit || !panelKey) return
    void listChatAttachments({ workspaceId, agentId, chatId: sessionId, signal: visit.signal }).then(files => {
      const file = files.find(item => item.id === attachmentId)
      const still = useV5PanelMemory.getState().sessions[panelKey]?.document
      if (file && !visit.signal.aborted && !occupied.current && sameRemembered(still, doc)) showTopDocument({ craft: file, path: file.path, name: file.filename, contentType: file.contentType,
        src: chatAttachmentHref(workspaceId, agentId, file.chatId, file.id) }, null, true)
    }).catch(() => {})
  }
  const [topExpanded, setTopExpanded] = useDocumentExpanded(topDocument, isPhone)
  const v5DocumentVisible = !!v5AttachmentShown || viewerOpen || (executionProfile === "trusted" && artifactOpen)
  const underTopId = projectTarget ? "project" : linkedTarget ? `linked:${linked?.activation}` : documentTarget ? `document:${documentPreview?.activation}` : sheetTarget?.shown ? `sheet:${sheetTarget.pageId}` : artifactOpen ? "artifact" : "kept"
  underTop.current = underTopId
  const v5Document: V5PanelDocument | null = design === "v5" && executionProfile === "trusted" && (v5DocumentVisible || v5SheetPanel) ? {
    id: v5AttachmentShown ? `attachment:${v5AttachmentShown.path}` : underTopId,
    title: v5AttachmentShown ? v5AttachmentShown.name : projectTarget ? "Artifact viewer" : sheetShown ? "Sheet panel" : viewerOpen ? "Saved document panel" : "Artifact",
    visible: v5DocumentVisible,
    uncovered: !v5AttachmentShown && underTopId === uncovered,
    maximized: v5AttachmentShown ? topExpanded : viewerOpen ? documentExpanded : artifactFocus,
    // Hidden on a phone, the document gives no room back to the thread, so it comes back as large as it was.
    onMaximizedChange: v5AttachmentShown ? (isPhone ? undefined : setTopExpanded) : viewerOpen ? setDocumentExpanded : (value: boolean) => useArtifactStore.getState().setFocus(value),
    opener: v5AttachmentShown ? topOpener : sheetShown ? sheetOpener.current : viewerOpen ? documentOpener.current : null,
    memory: v5AttachmentShown
      ? v5AttachmentShown.page ? { kind: "page", pageId: v5AttachmentShown.page.id }
        : v5AttachmentShown.craft?.chatId === sessionId && v5AttachmentShown.craft ? { kind: "attachment", attachmentId: v5AttachmentShown.craft.id } : undefined
      : sheetShown && sheetTarget ? { kind: "sheet", pageId: sheetTarget.pageId } : undefined,
    content: <HandoverDocuments of={handover}>
      <HandoverLine of={handover} />
      {/* V15: the attachment lies on top; the viewers under it stay mounted in place (P14). */}
      {v5AttachmentShown && <HandoverDocument of={handover} id={topShownId}><DocumentCloser.Provider value={requestTopClose}><V5TopDocument target={v5AttachmentShown} workspaceId={workspaceId} agentId={agentId} requestCloseRef={requestTopClose} waitingRef={topWaits} unseen={!panelVisible} onReveal={() => { if (topIsCurrent()) showDocumentPanel() }} onClose={closeTopDocument} onHandedOver={topDocumentClosed} onStayed={showStayed}
        opening={topOpening} onLeaving={topLeaving} opensNext={topOpensNext} onCancelNext={cancelTopNext} toSheet={topToSheet}
        expanded={topExpanded} onExpandedChange={setTopExpanded} /></DocumentCloser.Provider></HandoverDocument>}
      <div className={v5AttachmentShown || sheetShown || !(viewerOpen || artifactOpen) ? "hidden" : "flex min-h-0 flex-1 flex-col [&>*]:min-h-0 [&>*]:flex-1"}>
        {sheetShown || !viewerOpen ? null : viewerPanel}
        <div className={viewerOpen || !artifactOpen ? "hidden" : "flex min-h-0 flex-1 flex-col [&>aside]:!w-full [&>aside]:flex-1 [&>aside]:border-l-0"}>
          <ArtifactPane scopeKey={artifactScope} onAskSelection={askArtifactSelection} agentId={agentId} />
        </div>
      </div>
      {/* Beside them, not inside: a Sheet covered by another document has to stay drawn to save. */}
      {v5SheetPanel && <HandoverDocument of={handover} id={sheetShownId}>{v5SheetPanel}</HandoverDocument>}
      {nameOfNextSheet}
    </HandoverDocuments>,
  } : null
  const v5Region = design === "v5" ? <V5ChatPanelRegion sessionId={sessionId} agentId={agentId} agentName={chatAgent?.name || agentName || "the agent"} crewName={agentMeta?.crew?.name ?? undefined}
    executionProfile={executionProfile} workspaceId={workspaceId ?? null} viewerId={currentUserId ?? null} runActive={v5RunActive}
    artifactDrafts={v5ArtifactDrafts}
    openDocument={v5Document} onCloseDocument={closePanelDocument} onOpenAttachment={openV5Attached} restoreDocument={restoreV5Document} canRestoreDocument={sheetSession}
    ensureSessionForUpload={ensureSessionForUpload} workHeader={v5WorkHeader} workTakeover={decisionPanel ?? proposalPanel ?? issuePanel ?? undefined} /> : null
  // Chat v5 (PRD V1–V16): one surface for every width; the right panel takes
  // the place of the mobile panels. The flag-off render below is unchanged.
  // Chat v5 · F0 recovery: the history read failed or the chat is gone (recoveryStates only).
  const v5Recovery = design === "v5" && recoveryStates && !isDraft && turns.length === 0 && !historyLoading && historyProblem?.sessionId === sessionId
    ? historyProblem.result.kind === "error"
      ? <HistoryLoadError onRetry={() => { setHistoryLoading(true); requestHistoryReload() }} requestId={historyProblem.result.requestId} at={historyProblem.result.at} />
      : <ConversationUnavailable onBack={onBackToChats} onNewChat={onNewConversation} />
    : null
  // A conversation that is not there has nothing to type into: the notice is the whole page (PRD ch. 7).
  const v5Unavailable = !!v5Recovery && historyProblem?.result.kind === "not_found"
  // Chat v5 · B4 queue: a trusted chat queues a plain send while the agent answers.
  // Restricted chats send over REST and keep the clear busy refusal (409).
  const v5Queueing = design === "v5" && executionProfile === "trusted" && canChat
  const v5Send = (text: string, metadata?: Record<string, unknown>): boolean | Promise<boolean> => {
    if (v5Queueing && v5RunActive && (!metadata || Object.keys(metadata).length === 0)) {
      return sendWithSheet(text, metadata, sheetForMessage, content => {
        if (queue?.enqueue(content)) return true
        toast.error(NOT_CONNECTED_KEPT)
        return false
      })
    }
    return sendFromComposer(text, metadata)
  }
  // A saved message that waits for a run place is in the conversation already.
  const savedMessageText = (messageId: string) => {
    const note = turns.findIndex((turn) => turn.id === NOT_RUN_PREFIX + messageId)
    const turn = turns.find((t) => t.role === "user" && (t.id === messageId || t.originalMessageId === messageId))
      ?? turns.slice(0, Math.max(note, 0)).findLast((t) => t.role === "user")
    const { text, files } = splitAttachmentBlock(turn?.parts.find((part) => part.type === "text")?.content ?? "")
    return text.trim() || files[0]?.name
  }
  const v5QueueList = v5Queueing && queue ? <V5Queue state={queue.state} userId={currentUserId} agentName={agentName} editingItemId={queue.editingItemId}
    messageText={savedMessageText} onRemove={(id) => { if (!queue.remove(id)) toast.error(NOT_CONNECTED_QUEUE) }} onSendNow={(id) => { if (!queue.sendNow(id)) toast.error(NOT_CONNECTED_QUEUE) }}
    onEdit={(item) => {
      const result = queue.removeForEdit(item.id, item.content, () => focusComposer())
      if (result === "offline") toast.error(NOT_CONNECTED_QUEUE)
    }} /> : null
  // Chat v5 · B9: say "will be answered after that" only when the server recorded the wait.
  const v5LastNotRun = design === "v5" ? turns.findLast((turn) => turn.parts.some((part) => part.metadata?.not_run_reason === MODEL_CREDENTIAL_MISSING || part.metadata?.reason === MODEL_CREDENTIAL_MISSING)) : undefined
  const v5CredentialWait = !!v5LastNotRun?.parts.some((part) => waitsForCredential(part.metadata))
    || !!queue?.state.credentialWaits?.some((wait) => wait.chatId === sessionId)
  if (design === "v5") {
    return withProjects(
      <V5ChatPanelSurface
        agentId={agentId}
        agentSlug={agentSlug}
        agentName={agentName}
        agentMeta={agentMeta ? withRunStatus(agentMeta, isStreaming) : null}
        sessionId={sessionId}
        sessionKind={sessionKind}
        sessionTitle={sessionTitle}
        onSessionRenamed={onSessionRenamed}
        workspaceId={workspaceId ?? undefined}
        currentUserId={currentUserId}
        canChat={canChat}
        isPrivate={chatPrivacy === "private"}
        executionProfile={executionProfile}
        turns={turns}
        turnKeys={turnKeys}
        isStreaming={v5RunActive}
        stopping={stopping}
        historyLoading={historyLoading}
        historyDenied={historyDenied}
        virtual={useVirtualChat}
        pinNonce={pinNonce}
        lastUserTurnId={lastUserTurnId}
        connectionStatus={connectionStatus}
        connectionReason={connectionReason}
        retryConnection={retryConnection}
        onCopy={handleCopy}
        onAnswerAgain={canChat && !isStreaming && !lastUserIsInstruction && !lastUserUnconfirmed ? regenerateWithPin : undefined}
        onTakeBack={takeBackUnconfirmed}
        onEditLast={canChat && !isStreaming && !lastUserIsInstruction && executionProfile === "trusted" ? editAndResendWithPin : undefined}
        onContinue={canChat && !isStreaming ? () => { void (async () => { if (await ensureSessionForSend() && await sendFromComposer("Continue")) setPinNonce((n) => n + 1) })() } : undefined}
        runView={v5RunView}
        runStarted={v5RunStarted}
        onOpenAttachment={onOpenAttachment ?? openV5Attachment}
        onFileClick={openFilePreview}
        onOpenDocument={openV5Document}
        renderEntityCards={renderEntityCards}
        cards={v5CardContext}
        resolveAuthorName={resolveAuthorName}
        resolveAskProvenance={resolveAskProvenance}
        sendAgain={sendAgain}
        suggestions={defaultSuggestions}
        onPickSuggestion={(prompt) => void handleSuggestionClick(prompt)}
        suggestionsDisabled={isStreaming || creatingSession}
        onNewConversation={onNewConversation}
        onCommands={() => setSlashPaletteOpen(true)}
        onExport={() => setExportOpen(true)}
        rightPanel={v5Region}
        modelRetry={modelRetry}
        contextReport={contextReport}
        queueing={v5Queueing}
        queue={v5QueueList}
        onRunHeld={onSessionHeld}
        credentialWillAnswerAfter={v5CredentialWait}
        credentialMessageKept={!!v5LastNotRun || v5CredentialWait}
        verifiedChatReadScope={verifiedChatReadScope}
        recovery={v5Recovery}
        hideComposer={v5Unavailable}
        unavailable={conversationUnavailable ? unavailableNotice : null}
        sharedRestrictedChat={sharedRestrictedChat}
        runCheck={runCheck}
        threadFooter={<>{networkRequestCards}{entityStatus}{v5CardContext ? null : documentResultCards}{artifactContextCards}</>}
        aboveComposer={<>
          {prepareProjectInputs}
          {executionProfile === "restricted" && currentUserId && sessionId && workspaceId && <ProjectInputPicker key={projectInputScope} userId={currentUserId} chatId={sessionId} workspaceId={workspaceId} selected={selectedProjectInputs} onChange={changeProjectInputs} disabled={isStreaming} refreshKey={turns.length * 2 + Number(isStreaming)} />}
          {pageContextChip}{proposalChip}{artifactStrip}{sheetLinks}{sheetFileRows}{sheetAccessRetry}{sheetChip}{docChip}{offer.chip}{resultAction}
          <FollowUps prompts={[]} onPick={handleSuggestionClick} forms={askFormList} onPickForm={handleFormClick} disabled={creatingSession}
            show={canChat && !isStreaming && !hasStagedAttachment && turns.length > 0 && turns[turns.length - 1].role === "assistant"} />
        </>}
        composer={canChat ? <ChatComposer submitDraftRef={submitDraftRef} documentDraftRef={documentDraftRef}
          agentId={agentId}
          sessionId={sessionId}
          agentName={agentName}
          documentCreationEnabled={documentsAvailability.data === true && mayCreatePages && sessionKind === "direct" && !pageContextSlug && !proposalActive && Boolean(currentUserId && workspaceId)}
          artifactCreationEnabled={artifactProjectAvailable && crewRefusedAgent !== agentId && sessionKind === "direct" && !pageContextSlug && !proposalActive && Boolean(currentUserId && workspaceId)}
          sendRefusal={sendRefusal}
          variant="desktop"
          isStreaming={v5RunActive}
          connectionStatus={connectionStatus}
          draftSendable={draftSendable}
          stopGeneration={stopGeneration}
          stopping={stopping}
          waitingForBuild={waitingForBuild}
          ensureSession={ensureSessionForSend}
          ensureSessionForUpload={ensureSessionForUpload}
          sendMessage={v5Send}
          queueWhileStreaming={v5Queueing}
          onSend={onSend}
          onSent={handleSent}
          initialInput={composerInitialInput}
          contextRequest={artifactContext?.scope === artifactScope ? artifactContext : undefined}
          onContextApplied={() => setArtifactContext(null)}
          mentionMembers={mentionMembers}
          askForm={activeAskForm}
          onCloseAskForm={closeAskForm}
          renderAskTemplate={renderAskTemplate}
        /> : <><HeldSends sends={heldSends} /><p role="status" className="px-4 py-4 text-body text-muted-foreground">{cannotWrite}</p></>}
        overlays={<>
          <SlashPalette agentSlug={agentSlug} workspaceId={workspaceId ?? undefined} onCommand={handleSlashCommand} onNewConversation={onNewConversation} onAction={setSlashAction} disabledCommands={paletteDisabledCommands} open={slashPaletteOpen} onOpenChange={setSlashPaletteOpen}
            shortcutOverrides={v5PaletteShortcuts()} />
          {workspaceId && <SlashActionModal command={slashAction} workspaceId={workspaceId} contextPreFill={slashActionPreFill} onClose={() => setSlashAction(null)} />}
          <ConversationSearch turns={turns} open={searchOpen} onOpenChange={setSearchOpen} />
          <ExportDialog turns={turns} agentName={agentName} title={sessionTitle} open={exportOpen} onOpenChange={setExportOpen} />
        </>}
      />,
    )
  }

  if (mobilePanel === "artifacts" || mobilePanel === "work" || mobilePanel === "memory") {
    if (executionProfile !== "trusted") return <div className="h-full overflow-auto">
      {executionProfile === "restricted" && sessionId && workspaceId
        ? mobilePanel === "memory"
          ? <RestrictedMemory key={sessionId} chatId={sessionId} workspaceId={workspaceId} userId={currentUserId ?? undefined} refreshKey={turns.length * 2 + Number(isStreaming)} />
          : <RestrictedFiles key={sessionId} chatId={sessionId} workspaceId={workspaceId} refreshKey={turns.length * 2 + Number(isStreaming)} />
        : <p className="p-4 text-sm text-muted-foreground">Checking conversation access…</p>}
    </div>
    return (
      <div className="relative h-full">
        {mobileDecisionPanel}
        <RightPanel
          key={`${currentUserId}:${workspaceId}:${agentId}:${sessionId}`}
          agentId={agentId}
          workspaceId={workspaceId}
          chatId={sessionId}
          viewerId={currentUserId}
          initialTab={mobilePanel}
          hideTabs
          workHeader={waitingForYou}
          style={{ width: "100%", height: "100%" }}
        />
        {mobilePanel === "artifacts" && executionProfile === "trusted" && <ArtifactPane scopeKey={artifactScope} onAskSelection={askArtifactSelection} agentId={agentId} />}
      </div>
    )
  }

  if (mobilePanel === "chat") {
    return withProjects(
      <div className="relative flex flex-col h-full">
        <div ref={compactScrollerRef} data-slot="compact-chat-scroll" className="flex min-h-0 flex-1 flex-col overflow-y-auto [overflow-anchor:none] [@media(max-height:640px)]:flex-col-reverse" style={{ display: viewerOpen ? "none" : undefined }} inert={viewerOpen}>
        <div className="flex min-h-0 flex-1 flex-col [@media(max-height:640px)]:min-h-min">
        {mobileIssuePanel}{mobileProposalPanel}{mobileDecisionPanel}
          <ReconnectBanner status={connectionStatus} reason={connectionReason} onRetry={retryConnection} />
          {sharedRestrictedChat && <p className="border-b px-4 py-2 text-xs text-muted-foreground" role="note">Shared conversation: messages are visible to its participants and to workspace owners, admins and managers. Changing participants starts a new context.</p>}
          <div className="flex items-center gap-2 px-4 py-1.5 shrink-0">
            {isGroupChat && (
              <span className="inline-flex items-center gap-1 rounded-full bg-primary/10 px-2 py-0.5 text-micro font-medium text-primary">
                <Users className="h-3 w-3" />
                Group · {Object.keys(participantNames).length}
              </span>
            )}
            <span className="ml-auto flex items-center gap-1.5">
              {/* Search, export and the command palette were mounted in the
                  desktop branch only, so on a phone they did not exist — not
                  degraded, absent. The palette's other way in is ⌘/, which a
                  phone has no way to press. */}
              <MobileChatAction label="Search this conversation" onClick={() => setSearchOpen(true)}>
                <Search className="h-4 w-4" />
              </MobileChatAction>
              <MobileChatAction label="Export conversation" onClick={() => setExportOpen(true)}>
                <Download className="h-4 w-4" />
              </MobileChatAction>
              <MobileChatAction label={`Chat commands (${CHAT_PALETTE_SHORTCUT})`} onClick={() => setSlashPaletteOpen(true)}>
                <SlashIcon className="h-4 w-4" />
              </MobileChatAction>
              <CopyLinkButton />
            </span>
          </div>
          {artifactLibrary}
          {/* Keep the history itself scrollable even when the short pane
              expands to fit the composer and surrounding controls. */}
          <div data-slot="chat-transcript" className="flex min-h-0 flex-1 flex-col [@media(max-height:640px)]:min-h-20 [@media(max-height:640px)]:basis-0 [@media(max-height:640px)]:[contain:size]">
            {conversationEl}
          </div>
          <div className="shrink-0 empty:hidden [@media(max-height:520px)]:max-h-[20dvh] [@media(max-height:520px)]:overflow-y-auto">
            {executionProfile === "restricted" && sessionId && workspaceId && <RestrictedFiles key={sessionId} chatId={sessionId} workspaceId={workspaceId} refreshKey={turns.length * 2 + Number(isStreaming)} />}
            {executionProfile === "restricted" && sessionId && workspaceId && <RestrictedMemory key={`memory:${sessionId}`} chatId={sessionId} workspaceId={workspaceId} userId={currentUserId ?? undefined} refreshKey={turns.length * 2 + Number(isStreaming)} />}
          </div>
          {canChat && turns.length === 0 && !historyLoading && sessionKind === "direct" && (
            <div className="px-4 pb-2 shrink-0">
              <AskRail
                questions={defaultSuggestions}
                forms={askFormList}
                limit={EMPTY_STATE_CHIP_LIMIT}
                disabled={isStreaming || creatingSession}
                onPickQuestion={handleSuggestionClick}
                onPickForm={handleFormClick}
              />
            </div>
          )}
        <div className="shrink-0 bg-background" onInputCapture={(event) => {
          if (event.target instanceof HTMLTextAreaElement) keepDraftControlsVisible()
        }}>
          <div className="empty:hidden [@media(max-height:520px)]:max-h-[20dvh] [@media(max-height:520px)]:overflow-y-auto">
            {unavailableNotice}
            {prepareProjectInputs}
            {executionProfile === "restricted" && currentUserId && sessionId && workspaceId && <ProjectInputPicker key={projectInputScope} userId={currentUserId} chatId={sessionId} workspaceId={workspaceId} selected={selectedProjectInputs} onChange={changeProjectInputs} disabled={isStreaming} refreshKey={turns.length * 2 + Number(isStreaming)} />}
            {pageContextChip}
            {proposalChip}
            {artifactStrip}
            {sheetLinks}
            {sheetFileRows}
            {sheetAccessRetry}{sheetChip}{docChip}{offer.chip}{resultAction}
            {canChat && verifiedChatReadScope && currentUserId && sessionId && workspaceId && <RunPreflight key={chatReadScope} chatId={sessionId} workspaceId={workspaceId} userId={currentUserId} enabled />}
          </div>
          {canChat ? <ChatComposer submitDraftRef={submitDraftRef} documentDraftRef={documentDraftRef}
            agentId={agentId}
            sessionId={sessionId}
            agentName={agentName}
            documentCreationEnabled={documentsAvailability.data === true && mayCreatePages && sessionKind === "direct" && !pageContextSlug && !proposalActive && Boolean(currentUserId && workspaceId)}
            artifactCreationEnabled={artifactProjectAvailable && crewRefusedAgent !== agentId && sessionKind === "direct" && !pageContextSlug && !proposalActive && Boolean(currentUserId && workspaceId)}
            sendRefusal={sendRefusal}
            variant="mobile"
            mentionMembers={mentionMembers}
            isStreaming={isStreaming}
            connectionStatus={connectionStatus}
            draftSendable={draftSendable}
            stopGeneration={stopGeneration}
            stopping={stopping}
            waitingForBuild={waitingForBuild}
            ensureSession={ensureSessionForSend}
            ensureSessionForUpload={ensureSessionForUpload}
            sendMessage={sendFromComposer}
            onSend={onSend}
            onSent={handleSent}
            initialInput={composerInitialInput}
            contextRequest={artifactContext?.scope === artifactScope ? artifactContext : undefined}
            onContextApplied={() => setArtifactContext(null)}
            askForm={activeAskForm}
            onCloseAskForm={closeAskForm}
            renderAskTemplate={renderAskTemplate}
          /> : <><HeldSends sends={heldSends} /><p role="status" className="border-t px-4 py-4 text-sm text-muted-foreground">{cannotWrite}</p></>}
        </div>

        <SlashPalette
          agentSlug={agentSlug}
          workspaceId={workspaceId ?? undefined}
          onCommand={handleSlashCommand}
          onNewConversation={onNewConversation}
          onAction={setSlashAction}
          disabledCommands={paletteDisabledCommands}
          open={slashPaletteOpen}
          onOpenChange={setSlashPaletteOpen}
        />
        {workspaceId && (
          <SlashActionModal
            command={slashAction}
            workspaceId={workspaceId}
            contextPreFill={slashActionPreFill}
            onClose={() => setSlashAction(null)}
          />
        )}
        <ConversationSearch turns={turns} open={searchOpen} onOpenChange={setSearchOpen} />
        <ExportDialog turns={turns} agentName={agentName} title={sessionTitle} open={exportOpen} onOpenChange={setExportOpen} />
        </div>
        </div>
        <div className="absolute inset-0 z-20 min-h-0 bg-background" hidden={!viewerOpen}>{viewerPanel}</div>
      </div>
    )
  }

  // Desktop: chat + icon rail; drawer overlays (or pushes) when open
  const pushOpen = drawerOpen && drawerMode === "push"
  return withProjects(
    <div className="relative flex h-full">
      <div id="chat-conversation-column" className={chatColumnClass({ narrow: sheetBeside, hidden: viewerOpen ? documentExpanded && (!sheetBeside || chatFolded) : executionProfile === "trusted" && artifactFocus && artifactOpen })}>
        <ReconnectBanner status={connectionStatus} reason={connectionReason} onRetry={retryConnection} />
        {sharedRestrictedChat && <p className="border-b px-4 py-2 text-xs text-muted-foreground" role="note">Shared conversation: messages are visible to its participants and to workspace owners, admins and managers. Changing participants starts a new context.</p>}
        {/* Who you are talking to, not the session id. The strip carries the
            agent (face, status, role, crew, model, skills, credentials), and
            the origin chip says where a machine-started chat came from. A
            lost connection is the reconnect banner's alone (#3783): a header
            pill said "Disconnected" a second time, in red, from the first
            second of every restart.
            The session id left the header: it is the URL, and "Copy link"
            hands it over in the form a person can use. */}
        <div className="flex min-h-[52px] items-center gap-3 border-b px-4 py-1.5 md:px-6 shrink-0">
          {agentMeta && canChat ? (
            <AgentStrip
              agent={withRunStatus(agentMeta, isStreaming)}
              className="min-w-0 flex-1"
              trailing={
                <>
                  <OriginChip origin={sessionOrigin} kind={sessionKind} /><ChatSessionSource agentId={agentId} sessionId={sessionId} workspaceId={workspaceId} onOpenWork={() => onMobilePanelChange?.("work")} />
                  {canChat && onNewConversation && <button type="button" onClick={onNewConversation} className="rounded-md border px-2 py-1 text-xs text-foreground hover:bg-accent">New session</button>}
                  <CommandsButton onClick={() => setSlashPaletteOpen(true)} />
                  <CopyLinkButton />
                </>
              }
            />
          ) : (
            <>
              <OriginChip origin={sessionOrigin} kind={sessionKind} /><ChatSessionSource agentId={agentId} sessionId={sessionId} workspaceId={workspaceId} onOpenWork={() => onMobilePanelChange?.("work")} />
              <div className="ml-auto flex items-center gap-2">
                {canChat && onNewConversation && <button type="button" onClick={onNewConversation} className="rounded-md border px-2 py-1 text-xs text-foreground hover:bg-accent">New session</button>}
                <CommandsButton onClick={() => setSlashPaletteOpen(true)} />
                <CopyLinkButton />
              </div>
            </>
          )}
        </div>
        {artifactLibrary}
        <div className="flex-1 flex flex-col overflow-hidden min-h-0">
          {conversationEl}
        </div>
        {executionProfile === "restricted" && sessionId && workspaceId && <RestrictedFiles key={sessionId} chatId={sessionId} workspaceId={workspaceId} refreshKey={turns.length * 2 + Number(isStreaming)} />}
        {executionProfile === "restricted" && sessionId && workspaceId && <RestrictedMemory key={`memory:${sessionId}`} chatId={sessionId} workspaceId={workspaceId} userId={currentUserId ?? undefined} refreshKey={turns.length * 2 + Number(isStreaming)} />}
        {/* Starter chips are for a conversation; a routine step or an issue
            chat is a transcript, and "Help me get started" under one is
            noise. */}
        {canChat && turns.length === 0 && !historyLoading && sessionKind === "direct" && (
          <div className="mx-auto w-full max-w-3xl px-4 md:px-6 pb-2 shrink-0">
            <AskRail
              questions={defaultSuggestions}
              forms={askFormList}
              limit={EMPTY_STATE_CHIP_LIMIT}
              disabled={isStreaming || creatingSession}
              onPickQuestion={handleSuggestionClick}
              onPickForm={handleFormClick}
            />
          </div>
        )}
        <div className="mx-auto w-full max-w-3xl">
        {/* No generic follow-up prompts under a reply; the agent's own ask
            forms still offer themselves here. */}
        <FollowUps
          prompts={[]}
          onPick={handleSuggestionClick}
          forms={askFormList}
          onPickForm={handleFormClick}
          disabled={creatingSession}
          // Staging a file is the user saying what this message is about, and
          // a follow-up chip SENDS IMMEDIATELY — so leaving the chips up put
          // "Tell me more" one mis-click away from firing a message that
          // silently consumes the attachment the reader was still composing
          // around. They come back the moment the attachment clears.
          show={
            canChat && !isStreaming &&
            !hasStagedAttachment &&
            turns.length > 0 &&
            turns[turns.length - 1].role === "assistant"
          }
        />
        </div>
        {unavailableNotice}
        {prepareProjectInputs}
        {executionProfile === "restricted" && currentUserId && sessionId && workspaceId && <ProjectInputPicker key={projectInputScope} userId={currentUserId} chatId={sessionId} workspaceId={workspaceId} selected={selectedProjectInputs} onChange={changeProjectInputs} disabled={isStreaming} refreshKey={turns.length * 2 + Number(isStreaming)} />}
        {pageContextChip}
        {proposalChip}
        {artifactStrip}
        {sheetLinks}
        {sheetFileRows}
        {sheetAccessRetry}{sheetChip}{docChip}{offer.chip}{resultAction}
        {canChat && verifiedChatReadScope && currentUserId && sessionId && workspaceId && <RunPreflight key={chatReadScope} chatId={sessionId} workspaceId={workspaceId} userId={currentUserId} enabled />}
        {canChat ? <ChatComposer submitDraftRef={submitDraftRef} documentDraftRef={documentDraftRef}
          agentId={agentId}
          sessionId={sessionId}
          agentName={agentName}
          documentCreationEnabled={documentsAvailability.data === true && mayCreatePages && sessionKind === "direct" && !pageContextSlug && !proposalActive && Boolean(currentUserId && workspaceId)}
          artifactCreationEnabled={artifactProjectAvailable && crewRefusedAgent !== agentId && sessionKind === "direct" && !pageContextSlug && !proposalActive && Boolean(currentUserId && workspaceId)}
          sendRefusal={sendRefusal}
          variant="desktop"
          isStreaming={isStreaming}
          connectionStatus={connectionStatus}
          draftSendable={draftSendable}
          stopGeneration={stopGeneration}
          stopping={stopping}
          waitingForBuild={waitingForBuild}
          ensureSession={ensureSessionForSend}
          ensureSessionForUpload={ensureSessionForUpload}
          sendMessage={sendFromComposer}
          onSend={onSend}
          onSent={handleSent}
          initialInput={composerInitialInput}
          contextRequest={artifactContext?.scope === artifactScope ? artifactContext : undefined}
          onContextApplied={() => setArtifactContext(null)}
          mentionMembers={mentionMembers}
          askForm={activeAskForm}
          onCloseAskForm={closeAskForm}
          renderAskTemplate={renderAskTemplate}
        /> : <><HeldSends sends={heldSends} /><p role="status" className="border-t px-4 py-4 text-sm text-muted-foreground">{cannotWrite}</p></>}
      </div>

      {/* The divider between the chat and the panel: dragged, or ←/→; the width is kept per person. */}
      {viewerOpen && !documentExpanded && <PanelResizer value={panelWidth} onChange={setPanelWidth} controls="chat-right-panel" />}
      {sheetBeside && <button type="button" aria-controls="chat-conversation-column" aria-expanded={!chatFolded} onClick={() => setChatFolded(f => !f)}
        title={chatFolded ? "Show the chat" : "Hide the chat"} className="group flex w-3 shrink-0 items-center justify-center border-x bg-muted/40 text-muted-foreground hover:bg-accent hover:text-foreground max-lg:hidden">
        <span className="sr-only">{chatFolded ? "Show the chat" : "Hide the chat"}</span>
        {chatFolded ? <ChevronRight aria-hidden className="size-3" /> : <ChevronLeft aria-hidden className="size-3" />}
      </button>}
      <aside id="chat-right-panel" aria-label={projectTarget ? "Artifact viewer" : sheetShown ? "Sheet panel" : viewerOpen ? "Saved document panel" : undefined} hidden={!viewerOpen}
        style={{ "--chat-panel-width": `${panelWidth}%` } as CSSProperties}
        className={viewerAsideClass({ expanded: documentExpanded, beside: sheetBeside })}>
        {sheetShown ? null : viewerPanel}
        {nameOfNextSheet}
        {sheetTarget && workspaceId && <SheetSidePanel key={`${artifactScope}:${sheetTarget.pageId}:${sheetTarget.opening}`} workspaceId={workspaceId} pageId={sheetTarget.pageId} hidden={!sheetShown} dirtyRef={sheetDirty} prepareLeaveRef={prepareSheetLeave} nameRef={sheetName} coveredBy={v5AttachmentShown?.name} realtimeChatId={sheetChat ?? sessionId ?? undefined} onStatus={status => setSheetEditor(status ? { pageId: sheetTarget.pageId, scope: artifactScope, status } : undefined)} chatFile={sheetTarget.file} agentName={chatAgent?.name || agentName || undefined} agentRunning={isStreaming && sheetRunPage === sheetTarget.pageId}
          expanded={documentExpanded} onExpandedChange={setDocumentExpanded} onClosing={sheetPanelClosing} onBack={sheetBack} opensNext={sheetNext?.scope === artifactScope} onCancelNext={() => queueSheet(null)} onClose={() => { if (closeSheet(sheetTarget)) return; const opener = sheetOpener.current; requestAnimationFrame(() => { if (opener instanceof HTMLElement && opener.isConnected) opener.focus(); else focusComposer() }) }} opener={sheetOpener.current} />}
      </aside>
      <div style={{ display: viewerOpen ? "none" : "contents" }} inert={viewerOpen}>
      {executionProfile === "trusted" && <ArtifactPane scopeKey={artifactScope} onAskSelection={askArtifactSelection} agentId={agentId} expanded={artifactFocus} />}
      {executionProfile === "trusted" && (!artifactOpen || artifactFocus) && <RightDrawer>
        {(drawerActiveTab === "work" ? decisionPanel ?? proposalPanel ?? issuePanel : null) ?? <RightPanel
          key={`${currentUserId}:${workspaceId}:${agentId}:${sessionId}`}
          agentId={agentId}
          workspaceId={workspaceId}
          chatId={sessionId}
          viewerId={currentUserId}
          initialTab={drawerActiveTab}
          workHeader={waitingForYou}
          hideTabs
          style={{ width: "100%", height: "100%" }}
        />
        }
      </RightDrawer>}
      {executionProfile === "trusted" && (!artifactOpen || artifactFocus) && <RightRail className={cn(pushOpen && "border-l-0")} />}
      </div>
      {mobileIssuePanel}{mobileProposalPanel}{mobileDecisionPanel}
      {/* workspaceId is what makes the server-driven Actions group exist at
          all: useSlashCommands(undefined) never runs its query, so the palette
          rendered without it could only ever show the client rows. */}
      <SlashPalette
        agentSlug={agentSlug}
        workspaceId={workspaceId ?? undefined}
        onCommand={handleSlashCommand}
        onNewConversation={onNewConversation}
        onAction={setSlashAction}
        disabledCommands={paletteDisabledCommands}
        open={slashPaletteOpen}
        onOpenChange={setSlashPaletteOpen}
      />
      {workspaceId && (
        <SlashActionModal
          command={slashAction}
          workspaceId={workspaceId}
          contextPreFill={slashActionPreFill}
          onClose={() => setSlashAction(null)}
        />
      )}
      <ConversationSearch turns={turns} open={searchOpen} onOpenChange={setSearchOpen} />
      <ExportDialog turns={turns} agentName={agentName} title={sessionTitle} open={exportOpen} onOpenChange={setExportOpen} />
    </div>
  )
}

/* ---- Small shared sub-components extracted to reduce duplication ---- */

/** The session id, in the one form a person can use: the address. */
function CopyLinkButton() {
  const [copied, setCopied] = useState(false)
  return (
    <button
      type="button"
      onClick={() => {
        writeClipboard(window.location.href).then(() => {
          setCopied(true)
          window.setTimeout(() => setCopied(false), 1500)
        }).catch(() => { toast.error("Couldn’t copy the link") })
      }}
      aria-label="Copy link to this conversation"
      title="Copy link to this conversation"
      data-state={copied ? "copied" : undefined}
      // Centred, because a touch screen raises every control to 44 px and a
      // pill that only grew put its icon off-centre in an empty ring (#3883).
      // Phones hide the label, so the icon itself says "Copied".
      className="inline-flex items-center justify-center gap-1.5 rounded-full border border-border px-2 py-0.5 text-micro text-muted-foreground transition-colors hover:text-foreground coarse:min-w-[44px]"
    >
      {copied
        ? <Check className="h-3 w-3 text-success" aria-hidden="true" />
        : <Link2 className="h-3 w-3" aria-hidden="true" />}
      <span className="hidden sm:inline">{copied ? "Copied" : "Copy link"}</span>
      {/* Phones hide the label; say it to a screen reader as well. */}
      <span className="sr-only" role="status">{copied ? "Link copied" : ""}</span>
    </button>
  )
}

/**
 * The chat palette's visible door.
 *
 * Until this existed the palette had exactly one entry point — ⌘K — which is
 * also the toolbar's global palette, so the two opened together and the
 * shortcut appeared nowhere on screen. The key is now ⌘/, and a key that
 * nothing announces is a key nobody presses, so it is spelled out here: in the
 * label a screen reader gets, in the tooltip a mouse gets, and in a <kbd>
 * matching the one the toolbar's search button wears two rows up.
 *
 * It is also the only way in for anyone whose layout does not put Slash on a
 * bare key — react-hotkeys-hook matches the PHYSICAL key — and for anyone
 * driving this surface with a pointer.
 */
/**
 * A phone-sized icon trigger for the chat header. Square, labelled, and grown
 * to the touch floor under a coarse pointer — the desktop pill (CommandsButton
 * below) carries its label as text and does not fit three of them on a 390px
 * header.
 */
function MobileChatAction({
  label,
  onClick,
  children,
}: {
  label: string
  onClick: () => void
  children: React.ReactNode
}) {
  return (
    <button
      type="button"
      onClick={onClick}
      aria-label={label}
      title={label}
      className="inline-flex h-8 w-8 coarse:h-[44px] coarse:w-[44px] items-center justify-center rounded-md text-muted-foreground transition-colors hover:text-foreground"
    >
      {children}
    </button>
  )
}

function CommandsButton({ onClick }: { onClick: () => void }) {
  const label = `Chat commands (${CHAT_PALETTE_SHORTCUT})`
  return (
    <button
      type="button"
      onClick={onClick}
      aria-label={label}
      title={label}
      data-testid="chat-commands-trigger"
      className="flex items-center gap-1.5 rounded-full border border-border px-2 py-0.5 text-micro text-muted-foreground transition-colors hover:text-foreground"
    >
      <Command className="h-3 w-3" aria-hidden="true" />
      <span className="hidden sm:inline">Commands</span>
      <kbd className="pointer-events-none hidden select-none rounded border border-foreground/[0.08] bg-foreground/[0.03] px-1 font-mono text-[10px] leading-none sm:inline">
        {CHAT_PALETTE_SHORTCUT}
      </kbd>
    </button>
  )
}

/** Origin chip in the chat header strip — tells the user at a glance
 *  whether they're looking at a session started from the UI, the CLI,
 *  a webhook, a cron, or an agent-to-agent assignment. Hidden when
 *  origin is unknown (pre-migration sessions or legacy backends). */
function OriginChip({ origin, kind }: { origin?: string | null; kind?: ChatKind }) {
  if (kind === "issue") return <StatusPill tone="purple" label="From issue" data-testid="origin-chip" />
  if (!origin) return null
  // Words a reader does not have to decode, and ROUTINE is in the map: a
  // routine step's chat carried no chip at all, so the one transcript most
  // in need of a "this was not a person" label had none.
  const map: Record<string, { label: string; tone: "blue" | "purple" | "warn" | "muted" }> = {
    UI:      { label: "Started here", tone: "muted" },
    CLI:     { label: "From the CLI", tone: "purple" },
    WEBHOOK: { label: "Webhook",      tone: "warn" },
    CRON:    { label: "Scheduled",    tone: "warn" },
    ROUTINE: { label: "From routine", tone: "purple" },
    AGENT:   { label: "Delegated",    tone: "purple" },
  }
  const tag = map[origin]
  if (!tag || origin === "UI") return null
  return <StatusPill tone={tag.tone} label={tag.label} data-testid="origin-chip" />
}

