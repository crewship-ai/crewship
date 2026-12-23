# Chat v5 thread cards (K1–K6, B6)

Cards that sit in the conversation under `chatV5()`. The turn renderer mounts
them through two entry points and never needs to know the card types.

```tsx
import { renderV5Card, V5TurnCards, latestPlanPartId, type V5CardContext } from "./cards"

// per part of an assistant turn
const latestPlanId = latestPlanPartId(turn.parts)
const card = renderV5Card(part, ctx, { result, latestPlanId, runId: turn.runId })
if (card !== undefined) return card          // null = consumed, render nothing
/* …otherwise render the part as today… */

// once per exchange, after the last part
<V5TurnCards runId={turn.runId} triggerMessageId={triggerMessageId} ctx={ctx} />
```

## Mapping

| Source | Card | Where it comes from |
| --- | --- | --- |
| `TodoWrite` tool call (Claude Code), system part with `metadata.subtype === "todo_list"` (Codex) | **K1 Plan** `plan-card.tsx` | `renderV5Card`. Only the newest plan part of a turn renders (`latestPlanId`); older snapshots return `null`. A step turns into "waiting for you" while the run has a pending decision. Collapses when complete. |
| Decision `decision_type: "information"` (escalation, incl. `ask_person`) | **K2 Question** `question-card(-container).tsx` | `V5TurnCards`, from `ctx.decisions` anchored to the run or trigger message. |
| `ask_person` tool call | nothing (`null`) | The question card above is the visible form. |
| Decision `whole_run_approval` / `workflow` | **K3 Approval** `approval-card(-container).tsx` | `V5TurnCards`. Replaces the technical `crew-whole-run-approval` card under v5. |
| Bash / shell call that POSTs to `localhost:9119/skills/author` | **K4 Skill proposal** `skill-proposal-card.tsx` | `renderV5Card` + its result part. Actions only when the server result says `pending_review: true` and returns a `file_name`. |
| `save_routine_draft` (crewship-routines MCP) | **K5 Routine proposal** `routine-proposal-card.tsx` | `renderV5Card` + its result. Actions only with the server's `editor_url`. |
| `doc_create` while running | **K6 Drafting…** `result-card.tsx` | `renderV5Card`; returns `null` once the call finished. |
| Saved document for the run (`useDocumentChatResults`) | **K6 Result** | `V5TurnCards`, by `run_id`. Server-verified; never parsed from text. |
| `propose_memory` (crewship-notify MCP) | **Remember from this chat** `memory-proposal-card.tsx` | `renderV5Card` + its result, only with `ctx.memoryReview` (the person's own private agent chat). `null` while it runs (the working line says "<Agent> is reading this chat for things to remember…"); a failed call stays an activity row. Older proposals show as replaced. Saves through `…/memory-saves`; phone: peek row and bottom sheet. |
| `craft_sheet_apply`, gridcraft writes, artifact tools | existing `ArtifactToolCard` / `SheetChatCard` | `renderV5Card` delegates. |
| `craft_call` answered `needs_confirmation` | **Craft confirmation** `../../artifact-context/craft/craft-confirmation-card.tsx` | `renderV5Card` + its result, with `ctx.agentId`. Confirm / Cancel go to `…/craft-confirmations/{id}`; the server lets only the person whose message started the run answer, others see nothing. |
| `artifact_content_request` answered `asked` | **Add content to a page** `../../artifact-context/content/content-request-card.tsx` | `renderV5Card` + its result, with `ctx.agentId`. Only the request's ID comes from the agent; the texts, the person's own Apps and their lists come from `…/content-requests/{id}`. Others see nothing. |

Anything else returns `undefined` and stays with the turn renderer.

## The context (`types.ts`)

The SHELL builds `V5CardContext` once per chat from data the panel already has:

- `decisions`, `decisionsRechecking`, `reconcileDecisions`, `evictDecision` ←
  `useChatDecisions({ workspaceId, userId, chatId, enabled: true })`
  (`references`, `rechecking`, `reconcile`, `evictSource`).
- `documents` ← `useDocumentChatResults(...).data?.results`.
- `sendMessage(text)` ← the composer's send (`useChat().sendMessage`). Must
  return `false` when nothing was sent (busy, offline).
- `answerDelivered(ref)` ← optional: `false` when no user message exists after
  the decision's turn; used only to offer "Send it to <agent>".
- `onOpenDocument` ← the panel's viewer opener (P4).
- `onOpenRoutineDraft(url)` ← `router.push(url)`.
- `onEditSkill` ← optional; without it "Edit first" is hidden.
- `messageText(id)` ← text of the trigger message (approval preview).
- `userName(id)` ← member display name.
- `viewerRole`, `crewId`, `crewName`, `agentName`, `agentAvatar`.
- `alwaysAllow(ref)` ← leave undefined. A waitpoint card whose routine gate
  may be trusted carries `can_always_allow` and `always_allow.scope_label`;
  the card then shows "Always allow in <scope_label>", records the rule with
  `recordAlwaysAllow()` and approves this one. Without the flag the button
  stays hidden.

## B6 · questions with options on every runtime

`ask_person` is a tool on the `crewship-notify` MCP server
(`internal/sidecar/ask_person_mcp.go`), which every adapter already mounts
(Claude `.mcp.json`, Codex, OpenCode, …). It records a TEXT escalation with the
options in its metadata, so the chat card, the Inbox item and the answer
route are one source. The tool returns at once and tells the agent to end its
turn. When the person answers in the card, the answer is saved on the
decision and then sent as the next user message
(`<question> — <answer>`), which starts the agent's next turn. That send is
latched per question in `sessionStorage`, so it happens once.

An answer given in the Inbox (or any other surface) also starts the next
turn: the server enqueues `<question> — <answer>` once per question, after a
short grace so the card's own send wins while the chat is open, and skips it
when the card already sent it. "Send it to <agent>" stays as a fallback when
the host reports no later message.

## Session subtitle (LIST)

`sessionAttention(refs)` → `"Waiting for your approval" | "Asks you a question" | null`
for one chat's decision snapshot. It counts only what the viewer can act on;
approval wins over question.
