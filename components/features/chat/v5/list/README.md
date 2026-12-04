# V5ConversationList

The chat v5 left list (PRD 6.1, L1–L7). Render it behind `chatV5()` in place of
`ConversationsSidebar`; it takes the same data, so the page passes what it
already has.

```tsx
<V5ConversationList
  agents={agents}                 // ChatTreeAgent[] (+ optional crew {name})
  threadsByAgent={threadsByAgent}
  threadsLoaded={threadsLoaded}
  scope={scope} onScopeChange={setScope}
  activeThreadId={activeThreadId}
  draftConversation={draft}
  onSelectThread={openThread}
  onStartConversation={startDraft}
  onNewSession={(agent) => router.push(`/chat/new?agent=${agent.slug}`)}  // N8
  threadStates={states}           // optional, see below
  collapsed={collapsed} onToggleCollapse={toggle}
  layout={isPhone ? "phone" : "desktop"}
/>
```

## Props

Everything `ConversationsSidebar` takes (`components/features/chat/conversations-sidebar.tsx`,
`Props`) except `kindCounts`, `pickerSignal` and `onPickerHandled`, plus:

| Prop | Type | Meaning |
| --- | --- | --- |
| `agents` | `V5ListAgent[] \| null` | Roster rows. `crew.name` is shown on the agent card when present. |
| `threadStates` | `Record<threadId, V5ThreadState>` | Server-backed states the list endpoints do not carry: `asks`, `approval`, `interrupted` (with `at`). Without it a row shows its date. Never derive these on the client. |
| `onNewSession` | `(agent) => void` | "New session" on the focused agent's card. Defaults to `onStartConversation`. |
| `collapsed` | `boolean` | Desktop fold (L7): a 44 px rail with an expand button. Needs `onToggleCollapse`. |
| `layout` | `"desktop" \| "phone"` | Phone rows are 44 px tall and the list is meant to be its own navigation step: the host shows it full screen and pushes the session on select (use `usePhoneListDetail`). |

Channels and People read `useUnifiedConversations()`, so the list must sit inside
`UnifiedChatProvider` like today's column. Opening a room calls
`chat.select(id)` and `onUnifiedSelect`, which keeps today's room thread (L6, R15).

## Behaviour

- **L1** `SidebarSpaces` (shared with Inbox): Channels · People · Agents with
  unread counts (Agents shows "N working" while any agent runs). The choice is
  kept per workspace and person in `localStorage`
  (`crewship.chat-v5.space:<workspace>:<user>`), defaulting to Agents.
- **L2** Agents list: avatar, status dot (pulsing while running), crew or status
  subtitle, unread dot, favourite star. Click focuses the agent.
- **L3** Focused agent: "All agents" back link, card (name, crew/status),
  "New session", and its sessions. Subtitles come from `thread-status.ts`:
  Working… (running agent, freshest session), the injected states, "from a
  routine" (`kind`), else the day.
- **L4** Pulsing dot = running, solid dot = unread. The pulse stops under
  `prefers-reduced-motion`.
- **L5** The search field searches the focused agent's sessions (server title
  search, local fallback); with no focus it filters agents. Favourites, the
  type/status filter and ⌘⇧F (all chats search; Ctrl+Shift+F off a Mac) stay.
- **L6** Channels and People in the same row style; selecting opens today's room.
- **L7** `collapsed` rail on desktop; `layout="phone"` for the phone step.

## Not done here

- The page decides between this and `ConversationsSidebar` (`chatV5()`), and
  owns the phone list/detail step.
- `asks` / `approval` / `interrupted` need a server source (run state or the
  inbox); until one is wired those rows show their day.
