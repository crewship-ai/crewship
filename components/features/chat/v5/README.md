# Chat v5

The Chat v5 surface (PRD `crewship-chat-design-2026-12-02`, phases V and F2).
It sits behind a flag; with the flag off nothing here renders and the classic
chat is unchanged.

## Turning it on

- Build: `NEXT_PUBLIC_CHAT_V5=true`.
- One browser: open any page with `?chat_v5=1` (stored as
  `localStorage["crewship.chatV5"]="1"`); `?chat_v5=0` clears it.
- Code: `chatV5()` in `lib/feature-flags.ts`; components use `useChatV5()`
  (`v5/use-chat-v5.ts`), which reads the browser opt-in after mount so the
  static export hydrates cleanly.
- Long threads (V12): under v5 the thread is the react-virtuoso list
  (`virtual-conversation.tsx`) once history has turns; the empty page and the
  first history read stay on `V5Thread`. `localStorage["crewship.virtualChat"]="0"`
  turns the list off in one browser (V5Thread with its 80-turn window).
- Optional server fields the thread reads: `run_state.interrupt_cause` and
  `run_state.interrupted_at` (interrupted block), result-part `steps` and
  `retries` (end-of-turn line), and a list row's `routine_name` /
  `routine_started_at` (or `source.kind === "routine"`) for "Started by the
  routine …". Missing fields are left out.

## Where it plugs in

`app/(dashboard)/chat/chat-client.tsx` renders `ChatV5Layout` when the flag is
on, and passes `design="v5"` to `ChatPanel`. `ChatPanel` returns
`V5ChatPanelSurface` from its render section; everything above that (data,
`useChat`, sending, history) is shared with the classic render.

## Slots for the other workstreams

### LIST and NEW: wired in chat-client

Under the flag chat-client renders `V5ConversationList` (same data as the old
sidebar; `threadStates` is plumbed and empty until a server source exists) and
the New chat page through `v5-new-chat-host.tsx` (with `useWorkbookImporter`).

- `/chat?new=1` or `/chat?new=1&agent=<slug>` (also `/chat/<slug>?new=1`)
  shows the page; nothing is created or read for a chat until Send.
- The sub-bar's New chat, ⇧⌘O (`useNewChatHotkey`) and the focused agent's
  "New session" (N8) open it, the last two preselecting the agent.
- `onStarted` opens the saved chat like any thread (URL `/chat/<slug>?session=`,
  ChatPanel loads its history). `onOpenRoom` selects the room.
- A restricted member's 403 `restricted_member` goes to `onRestrictedMember`:
  a draft session whose ChatPanel sends the text (today's path). With files
  picked (N5a), the host hands them over (`composer/handed-off-files.ts`) and
  keeps the text unsent: that chat's composer tools upload the files through
  the chat's one upload path and the person sends text and files together.
- Phone: list and thread (or the New chat page) are two steps with a back
  control; the old Chat/Artifacts/Work/Memory tab row and the old New chat
  dropdown are not rendered under v5.

### CARDS: wired in ChatPanel and V5Turn

ChatPanel builds one `V5CardContext` per chat under v5 (decisions from
`useChatDecisions`, saved documents from `useDocumentChatResults`, the
composer's send, the panel's document opener, role, crew and agent name) and
passes it through the surface to `V5Turn`:

- each part goes through `renderV5Card`; a part a card takes over leaves the
  activity row; artifact and sheet tools keep today's lifted cards;
- `V5TurnCards` mounts after the assistant turn that ends an exchange;
- the old in-thread decision cards and the old saved-document cards are not
  rendered under v5 (the Work tab keeps "Waiting for you");
- a run with no reply keeps its cards in the thread, under the person's
  message that started it; cards whose run and message are not loaded go
  after the last turn (never only in Work);
- the newest K1 plan heads the Work tab (P7);
- `sessionAttention` of the open chat reaches the list as `threadStates`
  (`onSessionAttention`). The list's server states (`?states=1`) win: a live
  value overrides them only until the next server read of the list, and a
  live `null` clears a stale ask or approval (never an interruption).

### F0 and BACKEND-2: wired

- Recovery (F0): chat-client passes `recoveryStates` and `onBackToChats` under
  v5; the v5 surface shows `HistoryLoadError` / `ConversationUnavailable` in
  place of the empty session.
- Run state (F0): `useRunState` over `useChat().runState` drives Stopped, the
  interrupted block, Continue (only when the person may send) and "Everything
  above is saved." on the last turn, or under the person's message when the
  run ended before any reply. The old `partialSaved` prop is gone.
- Queue (B4): in a trusted chat a plain send during a run goes to
  `queue.enqueue` (ChatComposer `queueWhileStreaming`; Stop stays). Queued
  items show above the box (`composer/v5-queue.tsx`) with Remove and, when
  paused, Send now for their author. `queue.refresh()` runs on open and after
  every reconnect. Restricted chats and sends carrying metadata keep the busy
  refusal.
- Model retry (B3): `useChat().modelRetry` (live `model_retry` event, cleared
  by the run's next event or its end) renders `V5ModelRetryLive`, counting
  down to the retry.
- Credential wait (B9): "will be answered after that" only when a not-run note
  says `waiting_for_credential` or the queue lists a credential wait for the
  chat. The opt-in send flag (`defer_on_missing_credential`) is not in
  BACKEND-API-2.md yet, so v5 does not send it.

### PANEL: the right panel

ChatPanel computes PANEL's `V5ChatPanelRegion` (`v5/panel/`, see its README)
before the v5 early return and hands it to the surface as `rightPanel`; the
surface places it beside the reading column. The region hosts the opened
document, Sheet and artifact viewer (P4, P14), so the v5 surface mounts no
separate viewer.

One source of truth for open/closed and the tab: `useDrawerStore`.

- The header's panel switch calls `useDrawerStore.getState().toggle()`
  (shown for trusted chats only; restricted chats have no panel, P13).
- An attachment click in a trusted chat sets the tab to `"files"` and opens
  the panel; the agent card's memory row opens `"memory"`.
- The slash palette shows ⌥0 for "Toggle right panel" and ⌥1 for Artifacts
  under v5 (`V5_PALETTE_SHORTCUTS` in `v5/v5-slots.ts`).

### F0: history and availability

- `ChatPanel.historyLoadError?: ReactNode`: drawn above the first turn
  (`v5/states/history-load-error.tsx` is F0's).
- `ChatPanel.conversationUnavailableState?: ReactNode`: replaces the built-in
  "isn't available" notice above the composer
  (`v5/states/conversation-unavailable.tsx` is F0's).

### BACKEND-driven props

| ChatPanel prop | source | effect |
| --- | --- | --- |
| `partialSaved` (default `false`) | O5: server confirmed the partial reply was saved | adds "Everything above is saved." to the interrupted block |
| `modelRetry?: ModelRetryInfo` | B3 `model_retry` | "<runtime> can’t reach the model API (503 · overloaded). Retrying in 4 s · attempt 2 of 5" |
| `credentialWillAnswerAfter` (default `false`) | B9 | missing-credential block says "will be answered after that" instead of "Send it again" |
| `onOpenAttachment?: (path) => void` | — | trusted attachment click; defaults to opening the right panel on `"files"` |
| `sessionTitle`, `onSessionRenamed` | chat-client | header title; More → Rename PATCHes and calls back |

### BACKEND-1: versions, summary, context size

- V8 versions: `thread/use-answer-versions.ts` reads `…/messages?versions=1`
  when the chat opens and after its newest answer was replaced without a new
  question, never during a stream. Answers replaced by Answer again chain back
  by `superseded.by_run_id`; answers an edit replaced are not offered (their
  question is gone). `V5VersionSwitch` (‹ 2 / 2 ›) sits in the reply actions;
  the version on screen is the `turn` the actions get, so feedback goes to
  that version's message id. Answer again shows on the newest version only.
- V13: `thread/v5-summary-divider.tsx` draws "Older messages are summarised
  for the agent" before the first message the agent reads in full, from
  `useChat().contextReport`; it opens `GET …/context-summary` when a summary
  was kept.
- V14: `composer/v5-context-meter.tsx` beside the model label: the share of
  the model window the last run's prompt used, with the figures in its tooltip.
- `useChat().contextReport` is the history `context`, then each run's live
  `context_report` event.

Stopped is `metadata.interrupted === true` (B2) or `turnState === "cancelled"`.
Interrupted (V11) is `turnState === "interrupted"` without that flag.
Answer again calls ChatPanel's `regenerateWithPin` (the one function), which
goes through B1's answer-again route in direct chats.

## Files

- `chat-v5-layout.tsx`: page frame, sub-bar New chat (⇧⌘O), list fold, phone steps.
- `v5-chat-panel-surface.tsx`: ChatPanel's v5 render (header, thread, composer, panel slot, rename).
- `v5-chat-surface.tsx`: the frame (header, notice, thread, composer, right panel, viewer).
- `thread/`: header (V2), agent card (V3), sail and working line (V4), activity (V5), turn
  (V1, V6, V10, V11, V15, V16), actions (V7), jump to latest (V12), announcer, rename dialog.
- `states/`: empty session, connection lost, model retry, missing credential, budget,
  attachment failed, stopped/interrupted, preflight.
- `composer/v5-composer.tsx`: chrome around ChatComposer (C1, C9, C10).
- `composer/v5-composer-tools.tsx` (F5, C2–C8): ChatComposer reads `V5ComposerHostContext`
  (`composer/composer-host.ts`) and renders these tools inside its upload provider; they
  portal into V5Composer's footer row. "+" (files ⌘U, photo on touch, screenshot where the
  Screen Capture API exists, Paste a link… (one validated http/https address, added to the
  message on its own line with a removable chip), New artifact… when allowed, Artifacts and crew files in trusted
  chats), drop anywhere on `#chat-conversation-column`, dictation (Web Speech API, hidden
  without it), "/" in an empty box opens the chat commands. Files refused before upload come
  back through `AttachmentRefusalContext` (composer/attachment-zone.tsx) as inline chips.
  Modes (C6) sit behind `NEXT_PUBLIC_CHAT_V5_MODES=true` or `?chat_v5_modes=1`, UI only.
- `new-chat/v5-new-chat-tools.tsx`: the New chat page's row uses the same "+" menu, mode
  switch and dictation (left), with the agent chip on the right. Nothing exists before Send,
  so files join the page's draft instead of the chat's upload path; drop (anywhere on the
  page) and paste (in the box) are the page's single handlers.

## Tokens (`app/globals.css`)

`--thread-max-width` (48rem), `--thread-inset`, `--thread-text` (15px),
`--thread-leading` (1.4 ≈ 21px), `--bubble-radius` (18px), `--bubble-user`
and `--bubble-user-foreground` (light and dark; Tailwind `bg-bubble-user`).
