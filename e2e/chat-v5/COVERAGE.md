# Chat v5 test coverage (PRD ch. 7 states, ch. 12 tests)

Paths are relative to the repo root. V = Vitest, E = Playwright (`e2e/chat-v5/chat-v5.spec.ts`, not runnable on the Mac or the build VM; type-checked and listed), G = Go (build VM).
"New" marks tests added by the coverage pass.

## Ch. 7 state catalogue

| State | V | E | Notes |
|---|---|---|---|
| Loading history (nothing for 2 s, then a skeleton) | `v5-state-catalogue.test.tsx` (no empty flash) | | BUG: no skeleton exists; the skipped test records it. |
| Load failed (Try again, Copy details) | `v5/__tests__/recovery-states.test.tsx`, `chat/__tests__/chat-panel-history-recovery.test.tsx`, `hooks/__tests__/use-chat-history.test.ts` | | G: `internal/api/chat_history_recovery_test.go`, `internal/server/chat_history_recovery_test.go` |
| Conversation unavailable (Back to chats) | `recovery-states.test.tsx` | | |
| New empty session (greeting, 3 suggestions) | `v5-states.test.tsx`, `v5-new-chat-page.test.tsx` | new chat from a URL | |
| Agent working (sail, status line, Stop) | `v5-thread.test.tsx`, `chat-panel-v5.test.tsx` | reload mid-run, leave and return | |
| Stopping… | `v5-thread.test.tsx` | | |
| Stopped (label, Answer again) | `v5-states.test.tsx`, `chat-panel-v5.test.tsx` | New: Stop | G: `internal/orchestrator/chat_versions_context_test.go` (SIGINT for Codex) |
| Interrupted (Continue, "saved" only when confirmed) | `v5-states.test.tsx`, `recovery-states.test.tsx`, `chat-panel-v5.test.tsx` | | G: `internal/chatrunstate/state_test.go` |
| Connection lost (bar, Retry now) | `v5-states.test.tsx`; New: `v5-state-catalogue.test.tsx` (grace period, goes away, polite status) | | |
| Model retry line | `v5-states.test.tsx`, `chat-panel-v5.test.tsx`, `lib/__tests__/chat-v5-api-backend2.test.ts` | | G: `internal/orchestrator/model_retry_test.go` (Claude, Codex, OpenCode) |
| Missing model credential (kept, will be answered) | `v5-states.test.tsx`, `chat-panel-v5.test.tsx`, `chat/__tests__/run-preflight.test.tsx` | credential wait B9 | G: `internal/api/chat_credential_wait_poke_test.go` |
| Waiting for approval (card, subtitle) | `cards.test.tsx` (Allow once, Always allow, Deny), `v5-conversation-list.test.tsx` | | G: `internal/api/chat_decision_always_allow_test.go` |
| Agent asks (card, subtitle) | `cards.test.tsx`, `v5-conversation-list.test.tsx`, `chat/__tests__/chat-panel-decisions.test.tsx` | | G: `internal/api/chat_ask_followup_test.go`, `internal/chatbridge/ask_followup_test.go` |
| Budget reached (Raise budget, Ask an admin) | `v5-states.test.tsx` | | |
| Attachment failed (Retry, Remove) | `v5-states.test.tsx`, `chat/composer/__tests__/attachment-queue.test.tsx` | | |
| Rules: one cause one manifestation, no sentence without a signal, no internal ids | New: `v5-state-catalogue.test.tsx`; `chat-panel-v5.test.tsx` (credential once) | | |

## Ch. 12 tests

| Item | Where |
|---|---|
| Vitest per component and state | 27 files in `components/features/chat/v5/__tests__/` plus `hooks/__tests__/`, `lib/__tests__/chat-v5*` |
| E2E: new chat until the reply | New: "new chat: Send creates the chat..." |
| E2E: attachment by drop | New: new chat drop and in-thread drop |
| E2E: attachment by paste | New: in-thread paste |
| E2E: Stop | New: "Stop: ..."; queue test also checks Stop pauses the queue |
| E2E: Answer again (context changes) | "Answer again" (double click, versions) and the stale-view 409 test |
| E2E: A, B, A during a run | New: "A, then B, then A ..."; "send, leave, come back" and "reload during the run" |
| E2E: right panel (cards, handle, keyboard) | New: "side panel by keyboard"; "side panel opens and closes" at 1440 and 390 |
| E2E: phone viewport | New: "phone 390"; side panel at 390 |
| Runtime B1 (Answer again, all adapters) | G: `internal/chatbridge/rerun_test.go`, `rerun_context_test.go`, `internal/conversation/supersede_test.go`, `internal/api/chat_rerun_test.go`, `internal/ws/chat_rerun_test.go`, `internal/orchestrator/chat_versions_context_test.go` |
| Runtime B2 (interrupted, Codex SIGINT) | G: `internal/orchestrator/chat_versions_context_test.go`, `internal/chatbridge/rerun_test.go` |
| Runtime B3 (model_retry on all three adapters) | G: `internal/orchestrator/model_retry_test.go`, `parser_claude_test.go` |
| Runtime B4 (queue) | G: `internal/chatbridge/chat_queue_test.go`, `internal/chatqueue/*_test.go`, `internal/ws/chat_queue_test.go` |
| Runtime B5 (summary, context meter) | G: `internal/conversation/supersede_test.go`; New: `internal/conversation/context_report_test.go` (LatestContextReport) |
| Runtime B6, B8, B9, B10 | G: `internal/orchestrator/mcp_ask_person_exposure_test.go`, `internal/sidecar/ask_person_mcp_test.go`, `claude_attachments_test.go`, `run_attachments_test.go`, `internal/api/chat_credential_wait_poke_test.go`, `internal/api/chat_start_test.go` |
| Accessibility (axe) | New: two axe scans in `chat-v5.spec.ts` (thread with panel, new chat page). There is no `e2e/a11y` folder; `e2e/a11y.spec.ts` covers other pages. Manual keyboard and VoiceOver pass stays manual. |
| Visual references `c5c` | Manual (Harbor 4 prototype); no automated test. |

## Open items

- Loading skeleton after 2 s is missing in the product (BUG note in `v5-state-catalogue.test.tsx`).
- The fixture start route in `fake-chat.ts` counted `/api/v1/chats/start`, a path the page never calls; it now counts `/api/v1/agents/{id}/chats/start`.
- E2E, axe and A, B, A tests were only type-checked and listed here; the first run on the build VM may need selector adjustments.
