import React from "react"
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { afterEach, expect, it, vi } from "vitest"
import { IssueDetailSurface } from "../issue-detail-surface"
import type { Mission } from "@/lib/types/mission"
import type { IssueCardEdit } from "../issue-card-editors"
const { fetch } = vi.hoisted(() => ({ fetch: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: fetch }))
vi.mock("@/hooks/use-realtime", () => ({ useRealtimeEvent: () => {} }))
vi.mock("@/hooks/use-pipelines", () => ({ usePipelines: () => ({ pipelines: [] }) }))
vi.mock("@/hooks/use-automations", () => ({ useAutomations: () => ({ automations: [] }) }))
vi.mock("@/hooks/use-pipeline-run-records", () => ({ usePipelineRunRecords: () => ({ records: [] }) }))
vi.mock("../issue-card-detail", () => ({ IssueCardDetail: ({ issue, edit, commentDraft, onCommentDraft, onSubmitComment }: { issue: Mission; edit: IssueCardEdit; commentDraft: string; onCommentDraft: (v: string) => void; onSubmitComment: (v: string) => Promise<boolean> }) => <><input aria-label="Title" value={issue.title} onChange={e => edit.onTitleDraft?.(e.target.value)} /><textarea aria-label="Comment" value={commentDraft} onChange={e => onCommentDraft(e.target.value)} /><button onClick={() => void onSubmitComment(commentDraft)}>Post</button></> }))
afterEach(() => { cleanup(); fetch.mockReset() })
const actions = ["view", "edit_fields", "comment"] as const
const write = { patch: vi.fn(async () => true), comment: vi.fn(async () => true) }
function setup() {
  fetch.mockImplementation(async (path: string) => new Response(JSON.stringify(path.startsWith("/api/v1/issues/") ? { id: "issue", identifier: "ENG-1", title: "Server title", revision: 1, crew_id: "crew", allowed_actions: actions, labels: [] } : [])))
  return render(<IssueDetailSurface workspaceId="w" identifier="ENG-1" actions={actions} write={write} authorizationKey={1} />)
}
it("clears only the successful operation's draft", async () => {
  const view = setup()
  await screen.findByDisplayValue("Server title")
  fireEvent.change(screen.getByLabelText("Title"), { target: { value: "Field draft" } })
  fireEvent.change(screen.getByLabelText("Comment"), { target: { value: "Comment draft" } })
  view.rerender(<IssueDetailSurface workspaceId="w" identifier="ENG-1" actions={actions} write={{ ...write, saved: "PATCH" }} authorizationKey={1} />)
  await waitFor(() => expect(screen.getByLabelText("Title")).toHaveValue("Server title"))
  expect(screen.getByLabelText("Comment")).toHaveValue("Comment draft")
  fireEvent.change(screen.getByLabelText("Title"), { target: { value: "Another field draft" } })
  view.rerender(<IssueDetailSurface workspaceId="w" identifier="ENG-1" actions={actions} write={{ ...write, saved: "POST" }} authorizationKey={1} />)
  await waitFor(() => expect(screen.getByLabelText("Comment")).toHaveValue(""))
  expect(screen.getByLabelText("Title")).toHaveValue("Another field draft")
})
it("keeps the focused editor mounted while access is rechecked", async () => {
  const view = setup()
  const title = await screen.findByDisplayValue("Server title")
  title.focus()
  fireEvent.change(title, { target: { value: "Composing draft" } })
  view.rerender(<IssueDetailSurface workspaceId="w" identifier="ENG-1" actions={actions} write={write} authorizationKey={1} rechecking />)
  expect(screen.getByLabelText("Title")).toBe(title)
  expect(title).toHaveFocus()
  expect(title).toHaveValue("Composing draft")
  view.rerender(<IssueDetailSurface workspaceId="w" identifier="ENG-1" actions={actions} write={write} authorizationKey={2} />)
  await waitFor(() => expect(fetch.mock.calls.filter(([path]) => String(path).startsWith("/api/v1/issues/")).length).toBeGreaterThan(2))
  expect(screen.getByLabelText("Title")).toBe(title)
  expect(title).toHaveFocus()
  expect(title).toHaveValue("Composing draft")
})

it.each(["Later", "Server title"])("saves the next chat draft %s against the confirmed revision", async (later) => {
  const view = setup()
  const title = await screen.findByDisplayValue("Server title")
  let finish!: (ok: boolean) => void
  write.patch.mockClear().mockImplementationOnce(() => new Promise(resolve => { finish = resolve }))
  fireEvent.change(title, { target: { value: "First" } })
  fireEvent.click(screen.getByRole("button", { name: "Save changes" }))
  expect(write.patch).toHaveBeenCalledWith(expect.any(String), { title: "First" }, 1)
  fireEvent.change(title, { target: { value: later } })
  fetch.mockImplementation(async (path: string) => Response.json(path.startsWith("/api/v1/issues/") ? {
    id: "issue", identifier: "ENG-1", title: "First", revision: 2, crew_id: "crew", allowed_actions: actions, labels: [],
  } : []))
  await act(async () => finish(true))
  view.rerender(<IssueDetailSurface workspaceId="w" identifier="ENG-1" actions={actions} write={{ ...write, saved: "PATCH" }} authorizationKey={1} />)
  expect(title).toHaveValue(later)
  fireEvent.click(screen.getByRole("button", { name: "Save changes" }))
  await waitFor(() => expect(write.patch).toHaveBeenNthCalledWith(2, expect.any(String), { title: later }, 2))
})

it("a recovered POST clears only the comment it sent", async () => {
  const view = setup()
  const input = await screen.findByLabelText("Comment")
  write.comment.mockResolvedValueOnce(false)
  fireEvent.change(input, { target: { value: "First comment" } })
  fireEvent.click(screen.getByRole("button", { name: "Post" }))
  await waitFor(() => expect(write.comment).toHaveBeenCalledWith(expect.any(String), { body: "First comment" }))
  fireEvent.change(input, { target: { value: "Second comment" } })
  view.rerender(<IssueDetailSurface workspaceId="w" identifier="ENG-1" actions={actions} write={{ ...write, saved: "POST" }} authorizationKey={1} />)
  expect(input).toHaveValue("Second comment")
})

it("does not adopt somebody else's revision after the chat PATCH", async () => {
  const view = setup()
  const title = await screen.findByDisplayValue("Server title")
  const host = { ...write, savedRevision: () => 2 }
  view.rerender(<IssueDetailSurface workspaceId="w" identifier="ENG-1" actions={actions} write={host} authorizationKey={1} />)
  let finish!: (ok: boolean) => void
  write.patch.mockClear().mockImplementationOnce(() => new Promise(resolve => { finish = resolve }))
  fireEvent.change(title, { target: { value: "First" } })
  fireEvent.click(screen.getByRole("button", { name: "Save changes" }))
  fireEvent.change(title, { target: { value: "Later" } })
  fetch.mockImplementation(async (path: string) => Response.json(path.startsWith("/api/v1/issues/") ? {
    id: "issue", identifier: "ENG-1", title: "Other editor", revision: 3, crew_id: "crew", allowed_actions: actions, labels: [],
  } : []))
  await act(async () => finish(true))
  write.patch.mockResolvedValueOnce(false)
  fireEvent.click(screen.getByRole("button", { name: "Save changes" }))
  await waitFor(() => expect(write.patch).toHaveBeenNthCalledWith(2, expect.any(String), { title: "Later" }, 2))
  expect(title).toHaveValue("Later")
})
