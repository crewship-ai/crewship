# Chat v5 right panel (variant C)

PRD 6.6, P1–P15. Mounted by `ChatPanel` only under `design === "v5"`, in the right-side region where the
old `RightRail`, `RightDrawer`, `PanelResizer` split and `#chat-right-panel` viewer aside render. Without
`design` nothing here mounts and the old right side is unchanged (⌘1–3 included).

## Files

| File | What |
|---|---|
| `v5-right-panel.tsx` | `V5RightPanel`: rail, panel, resize handle, tablet overlay, phone sheet, document host |
| `chat-panel-region.tsx` | `V5ChatPanelRegion` (what ChatPanel mounts), `useV5PanelState`, `useV5SessionMemory`, `toV5Tab` |
| `panel-store.ts` | `useV5PanelMemory`: per-session tab and document (P15), persisted in this browser |
| `tabs/*` | Artifacts (P6), Work (P7), Memory (P8), Files (P9) |
| `shortcuts.ts` | `v5PanelShortcut` (pure), `V5_PANEL_SHORTCUTS` |
| `restricted.ts` | `v5PanelAvailable`, `v5OpenInPanel` for the thread in restricted chats (P13, V15) |
| `width.ts` | width limits, presets, preference key |
| `focus.ts` | `returnFocusToOpener`, `snapshotScroll` |

## `V5RightPanel` props

| Prop | Type | Meaning |
|---|---|---|
| `sessionId` | `string \| null \| undefined` | The chat. |
| `agentId` | `string` | |
| `agentName` | `string` | Used in "Shared with <agent>". |
| `crewName?` | `string` | Used in the access line, only with `artifactAudienceConfirmed`. |
| `executionProfile` | `"trusted" \| "restricted" \| "pending"` | Anything but `trusted` renders nothing (P13). |
| `open` | `boolean` | Panel open. The rail shows either way on desktop and tablet. |
| `onOpenChange(open)` | | Rail click on the active tab, Close, scrim, Escape, ⌥0, drag below 260 px. |
| `activeTab` | `"artifacts" \| "work" \| "memory" \| "files"` | |
| `onTabChange(tab)` | | |
| `openDocument?` | `V5PanelDocument \| null` | The document or Sheet opened from the thread. `content` is today's viewer (`SheetSidePanel`, `SavedDocumentPanel`, `LinkedArtifactPanel`, `ArtifactViewerPanel`, `ArtifactPane`). The host stays mounted while the prop is set; it is shown on Artifacts and Files and hidden (not unmounted) on Work, Memory, when the panel is closed and across layout changes (P14). Fields: `id`, `title`, `content`, `visible?`, `maximized?`, `onMaximizedChange?` (P5), `opener?` (P15), `memory?` (P15). |
| `onCloseDocument()` | | Escape inside the panel while the document shows. ChatPanel implements it by clicking the viewer's own Close, so today's unsaved-changes check runs. |
| `onAddFileToMessage(file)` | `V5PanelFile { path, name, size, crewId }` | "+" in Files. ChatPanel downloads the crew file and adds it through `useAttachmentUpload`. |
| `runActive` | `boolean` | Dot on Work. |

Optional, additive: `workspaceId`, `viewerId`, `workHeader` (decisions waiting for you, plan), `workTakeover`
(open decision, proposal or issue), `artifactDrafts` (titles shown as Drafting… while `runActive`),
`artifactAudienceConfirmed` (server signal for the audience footer; without it the footer is neutral, PRD ch. 7).

## State

- Open/closed and the live tab stay in `useDrawerStore` (`open`, `activeTab`). That keeps the slash palette's
  "Toggle right panel", file previews (`openFilePreview` → Artifacts) and any header switch working:
  the thread header's panel button calls `useDrawerStore.getState().toggle()`.
- Memory (P15): `useV5PanelMemory` keeps `{ tab, document, closed }` per user, workspace, agent and chat
  (`v5PanelMemoryKey`; 100 newest, localStorage `crewship-chat-v5-panel`). On entering a session its tab comes back; its Sheet opens again once the chat is
  verified (`openSheet(pageId, false)`, which does not take the keyboard). Only Sheets are remembered; saved
  documents, linked artifacts and projects open again from their thread card.
- Width (P4): user preference `chat.v5.panel.width.<user>` through `useUserPreference` (the mechanism of
  `chat.drawer.width.<user>`; own key because the range differs: 300 px to row − 380 px, default 460).

## Layouts

| Width | Layout |
|---|---|
| ≥ 1100 px | desktop: rail 48 px, panel beside the thread, one resize handle |
| 768–1099 px | tablet: rail 48 px, panel over the thread beside the rail with a scrim, outside click and Escape close. An expanded document covers the thread and the rail until “Show chat alongside” |
| < 768 px | phone: bottom sheet, fixed height `min(85dvh, 100dvh − 3rem)`, grab handle (marker only, no drag; owner decision), tabs as chips |

The element tree is the same in every layout; only classes change, so an open editor survives desktop → tablet →
desktop. The rail stays visible with the panel closed on desktop and tablet (PRD P1). A phone has no rail: the
sheet opens from the thread header's switch (SHELL) or ⌥0.

Entering a chat on a tablet or phone never opens the panel by itself: the drawer store's open state (from the
desktop, default open) is closed on entry, and a remembered document is reopened without opening the panel. The
thread shows first; the rail, the header switch or a card opens it (`useV5OverlayEntry` in `chat-panel-region.tsx`).

## Shortcuts (P10) and the collision check

Registry checked 2. 12. 2026 (`grep` for `useHotkeys`, `keydown`, `metaKey`, `altKey`, `Digit`, `⌘B` in `app/`,
`components/`, `hooks/`, `lib/`, `stores/`):

| Key | Already used by | Decision |
|---|---|---|
| ⌘B / Ctrl+B | `components/ui/sidebar.tsx` (`SIDEBAR_KEYBOARD_SHORTCUT = "b"`, window listener): pins the app sidebar, printed as "Expanded ⌘B" in the left nav and in Settings › Appearance. Also bold in the document editor (`document-rich-extensions.ts`, `Mod-b`). Today the old `RightRail` binds `mod+b` too, so one ⌘B in today's chat toggles both the app sidebar and the drawer. | **Not used by v5.** The panel toggle is **⌥0** (Alt+0), next to ⌥1–⌥4. |
| ⌥1–⌥4 | Nothing in the product. `useSpaceKeys` (panel-spaces), Crews, Skills and the artifact library use plain 1–9 and explicitly skip Alt. Design editor uses ⇧1/⇧0. | **Used**, as decided. |
| ⌥0 | Nothing in the product. | Panel toggle. |
| ⌘1–⌘3 | old `RightRail` | Gone under v5 (RightRail not mounted); unchanged with the flag off. |

Matching: `event.code` `Digit0`–`Digit4` with `altKey` and without Ctrl, ⌘ or ⇧. Ctrl is excluded because AltGr
arrives as Ctrl+Alt on Windows; matching by code means ⌥1 works on a Mac although it types "¡", and on layouts
whose digit row needs Shift. The keys are ignored inside the open document (Sheet cells, editors), in
contenteditable and while a dialog is open. They are also ignored in the composer and every other text field
(`panelKeysBelongElsewhere`): on many layouts ⌥ plus a digit types a character (⌥2 is @ and ⌥3 is # on a Spanish
Mac, ⌥3 is # on a British one), so while the person types, the keypress is theirs. Leave the field (Esc or a click
on the thread) or use the rail; whether the composer should take ⌥0 is an open owner decision.

Browser risk, not a product collision: on Linux, Chrome and Firefox use Alt+1–8 to switch browser tabs, and it is
not verified whether the page's `preventDefault` wins there. Not checkable on the Mac; check with Linux Chrome and
Firefox. If the browser wins, ⌥1–⌥4 still work on macOS and Windows and the rail stays the way in on Linux.

Under v5 the slash palette prints ⌥0 for "Toggle right panel" and ⌥1 for Artifacts (`v5PaletteShortcuts()` in
`v5/v5-slots.ts`, passed by ChatPanel as `shortcutOverrides`); the classic palette keeps ⌘B. Whether the panel should
take ⌘B under v5 is an open owner decision.

## Memory list (P8, built to grow)

`tabs/memory-list.tsx` (`V5MemoryList`, model `memoryModel`) replaces the classic `AgentMemoryTab` under v5 (the
classic drawer keeps it). Under "Add to memory": collapsible groups with counts, About <agent> (AGENT.md and other
knowledge notes, open), Pinned (pins.md, open), Recent days (agent `daily/*`, collapsed, newest first, three days then
"Show older (n)", each day a collapsed row with its count), Shared with the crew (CREW.md and crew notes, collapsed),
and About you right after About <agent> (open, `tabs/about-you.tsx`). About you folds the old Your preferences in: the
person's preferences from feedback to this agent (`/agents/{id}/peers`, Delete), the workspace profile facts about them
(`/users/me/user-model`, Delete per fact, shared by every agent) and this agent's notes about working with them
(`/users/me/peer-cards`, its own card, read-only: the server only forgets all cards at once). Its quiet footer is the
person's switch, "Personal memory on · Turn off and forget" (confirm dialog) or "Personal memory off · Turn on". Each entry is one truncated line; a click expands it with the note name and file as meta,
and AGENT.md / CREW.md bullets have Delete with an inline confirm. Headings, fences and rules are not entries. Past 10
entries a "Filter memory" field filters every group and opens those with matches.

## Files roots

The tab opens in the agent's home folder (`<crew>/<agent-slug>`, the crew files route with `subdir=<slug>`; 404 is an
empty home). A segmented "<Agent> | Crew" switch widens to the whole crew workspace. Breadcrumb: "<Agent> / home" or
"<Crew> / workspace". Dot-folders and dot-files stay behind "Show hidden files (n)". A drop on the empty area goes to
the current root, and the drop line names it ("…in Sam’s folder", "…in the crew folder", "…in the inputs folder").

## Memory Add (P8)

The Memory tab's input posts to `POST /api/v1/agents/{agentId}/memory/entries` (`{operation_id, text, scope}`,
`docs/api-reference/memory.mdx`). Enter saves; the entry appears under "Added just now" only after the 201, and a
refusal (permission, secret, full memory) shows inline under the input with the text kept. A retry of the same
text reuses its operation id, so a lost reply does not add the entry twice. The server writes through the same
guaranteed memory path as the agent's own memory tool (ledger, versions, scrubber, file cap) and records a
`memory.entry_added` audit row. Gate: MANAGER and above, or the `memory.write` capability. CLI: `crewship memory add`.

## Memory Delete (P8)

Each bullet of `AGENT.md` and `CREW.md` in the Memory tab has a Delete with an inline confirm ("Delete this from
memory?"). Confirming sends `DELETE /api/v1/agents/{agentId}/memory/entries` (`{operation_id, entry, scope,
expected_sha256}`, the last being the inventory revision the panel shows), then reloads the inventory. A changed
file is a 409 ("The memory changed meanwhile…"), a refusal shows under the entry and keeps it. Same gate as Add;
audit row `memory.entry_removed`. CLI: `crewship memory delete`. The classic chat's memory tab stays read-only.

## Attachments (V15)

A tile of a file the person sent opens it on top of the panel (`attachment-preview.tsx`): ChatPanel finds the saved
message's attachment (`findAttachmentTarget`). In direct chats supported documents including PDFs use the same Craft editor as Files. Other attachments use the permission-checked preview or download. The viewers under it stay mounted. A tile whose message is not saved yet opens Files.

## Drafting… (P6)

`artifactDraftsOf` reads the running reply's own tool calls: a pending `artifact_create` or `doc_create`, and a Docs
document this run created while it goes on with `doc_draft_*`.

## Not done here

- P8 delete: there is no user route to remove an agent or crew memory entry (only preferences, which Forget here).
  Needs a backend route before the Memory list can offer Delete.

- P8: the notes list above the preferences does not reload after an Add (it reloads on the next run's end); the
  entry is shown under "Added just now" meanwhile.
- P7 the run's live steps: Work shows `workHeader` above today's Work tab; the plan card data (TodoWrite) has to be
  passed in by the thread (SHELL / cards).
- P1 future tools (Browser, Side chat) are not drawn until decided.
