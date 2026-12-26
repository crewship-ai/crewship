import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { afterEach, expect, it, vi } from "vitest"
import { addPeople } from "@/lib/pages/client-links"
import { WebhooksCard } from "../../pages/page-settings"
import { DocsComments } from "../kinds/docs/docs-comments"
import { AddClients } from "../sharing/clients/add-clients"

const account = vi.hoisted(() => ({ id: "one" }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: account } }) }))
vi.mock("@/lib/pages/client-links", async original => ({ ...await original<object>(), addPeople: vi.fn() }))

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
  vi.clearAllMocks()
  account.id = "one"
})

function delayed() {
  let finish!: () => void
  const pending = new Promise<void>(resolve => { finish = resolve })
  return { pending, finish }
}

function panel(element: React.ReactElement) {
  const client = new QueryClient()
  const open = () => render(<QueryClientProvider client={client}>{element}</QueryClientProvider>)
  let view = open()
  return () => { view.unmount(); view = open() }
}

it.each(["Comment", "Reply"])("keeps a later %s when the first write finishes", async label => {
  const { pending, finish } = delayed()
  const write = vi.fn(() => pending)
  const cancel = vi.fn()
  const root = { id: "1", actor: "author", body: "remark", rev: 1, version: 1, created_at: "", resolved: false }
  const reopen = panel(<DocsComments scope={["ws", "page", "one"]} data={{ canComment: true, canResolve: false, comments: [root] }}
    nameOf={() => "Author"} active={null} draft={{ block: "b", from: 0, to: 2, quote: "hi" }}
    notice={null} onCancelDraft={cancel} onJump={vi.fn()} onWrite={write} />)
  const button = () => screen.getByRole("button", { name: label })
  if (label === "Reply") fireEvent.click(button())
  const field = () => screen.getByRole("textbox", { name: label })
  fireEvent.change(field(), { target: { value: "First" } })
  fireEvent.click(button())
  expect(write).toHaveBeenCalledWith(expect.objectContaining({ text: "First" }))
  fireEvent.change(field(), { target: { value: "Next" } })
  await act(async () => finish())
  expect(cancel).not.toHaveBeenCalled()
  expect(field()).toHaveValue("Next")
  reopen()
  expect(field()).toHaveValue("Next")
  await act(async () => { fireEvent.click(button()) })
  if (label === "Reply") fireEvent.click(button())
  expect(field()).toHaveValue("")
})

it("keeps a changed client address after Done without resubmitting unchanged clients", async () => {
  const { pending, finish } = delayed()
  vi.mocked(addPeople).mockImplementationOnce(async () => { await pending; return { links: [] } })
  const reopen = panel(<AddClients at={{ workspaceId: "ws", slug: "page" }} ready mail={false} onChanged={vi.fn()} />)
  const field = () => screen.getByLabelText("E-mail of client 1")
  fireEvent.change(field(), { target: { value: "first@example.com" } })
  fireEvent.click(screen.getByText("Another client"))
  fireEvent.change(screen.getByLabelText("E-mail of client 2"), { target: { value: "other@example.com" } })
  fireEvent.click(screen.getByText("Make links"))
  await waitFor(() => expect(addPeople).toHaveBeenCalledTimes(1))
  expect(vi.mocked(addPeople).mock.calls[0][1].map(row => row.email)).toEqual(["first@example.com", "other@example.com"])
  fireEvent.change(field(), { target: { value: "next@example.com" } })
  await act(async () => finish())
  fireEvent.click(await screen.findByText("Done"))
  expect(field()).toHaveValue("next@example.com")
  expect(screen.queryByLabelText("E-mail of client 2")).toBeNull()
  reopen()
  expect(field()).toHaveValue("next@example.com")
  account.id = "two"
  reopen()
  expect(field()).toHaveValue("")
})

it("keeps a later webhook label after minting and reopening", async () => {
  const { pending, finish } = delayed()
  const requests: string[] = []
  vi.stubGlobal("fetch", async (_input: unknown, init?: RequestInit) => {
    if (init?.method !== "POST") return Response.json({ webhooks: [] })
    requests.push(JSON.parse(String(init.body)).name)
    await pending
    return Response.json({ panel: "one", url: "https://example.com/hook" })
  })
  const reopen = panel(<WebhooksCard workspaceId="ws" slug="page" panelIDs={["one"]} />)
  const field = () => screen.getByLabelText("A label for this token")
  fireEvent.change(await screen.findByLabelText("A label for this token"), { target: { value: "First" } })
  fireEvent.click(screen.getByRole("button", { name: "Mint" }))
  await waitFor(() => expect(requests).toEqual(["First"]))
  fireEvent.change(field(), { target: { value: "Next" } })
  await act(async () => finish())
  fireEvent.click(await screen.findByText("I have it"))
  expect(field()).toHaveValue("Next")
  reopen()
  expect(await screen.findByLabelText("A label for this token")).toHaveValue("Next")
})

function discussion(resolved: boolean, write: () => Promise<void>) {
  const root = { id: "1", actor: "author", body: "remark", rev: 1, version: 1, created_at: "", resolved }
  return <DocsComments scope={["ws", "page", "one"]} data={{ canComment: true, canResolve: true, comments: [root] }}
    nameOf={() => "Author"} active={null} draft={{ block: "b", from: 0, to: 2, quote: "hi" }}
    notice={null} onCancelDraft={vi.fn()} onJump={vi.fn()} onWrite={write} />
}

it("allows Reopen with an unfinished reply and restores it afterwards", async () => {
  const client = new QueryClient()
  const write = vi.fn(async () => {})
  const view = (resolved: boolean) => <QueryClientProvider client={client}>{discussion(resolved, write)}</QueryClientProvider>
  const { rerender } = render(view(false))
  fireEvent.click(screen.getByRole("button", { name: "Reply" }))
  fireEvent.change(screen.getByLabelText("Reply", { selector: "textarea" }), { target: { value: "Next" } })
  rerender(view(true))
  fireEvent.click(screen.getByText("Show"))
  await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Reopen" })) })
  expect(write).toHaveBeenCalledWith(expect.objectContaining({ kind: "resolve", resolved: false }))
  rerender(view(false))
  expect(screen.getByRole("textbox", { name: "Reply" })).toHaveValue("Next")
})

it.each(["Comment", "Reply"])("prevents a second %s after reopening until the request fails", async label => {
  const { pending, finish } = delayed()
  const write = vi.fn(async () => { await pending; throw new Error("Offline") })
  const reopen = panel(discussion(false, write))
  if (label === "Reply") fireEvent.click(screen.getByRole("button", { name: label }))
  const field = () => screen.getByRole("textbox", { name: label })
  fireEvent.change(field(), { target: { value: "First" } })
  fireEvent.click(screen.getByRole("button", { name: label }))
  reopen()
  expect(field()).toHaveValue("First")
  expect(screen.getByRole("button", { name: "Sending…" })).toBeDisabled()
  fireEvent.submit(field().closest("form")!)
  expect(write).toHaveBeenCalledTimes(1)
  await act(async () => finish())
  expect(screen.getByRole("button", { name: label })).toBeEnabled()
  expect(field()).toHaveValue("First")
})

it("keeps invitation submission busy across reopening until refusal", async () => {
  const { pending, finish } = delayed()
  vi.mocked(addPeople).mockImplementationOnce(async () => { await pending; throw new Error("Offline") })
  const reopen = panel(<AddClients at={{ workspaceId: "ws", slug: "page" }} ready mail={false} onChanged={vi.fn()} />)
  fireEvent.change(screen.getByLabelText("E-mail of client 1"), { target: { value: "first@example.com" } })
  fireEvent.click(screen.getByText("Make links"))
  await waitFor(() => expect(addPeople).toHaveBeenCalledTimes(1))
  reopen()
  expect(screen.getByText("Sending…")).toBeDisabled()
  fireEvent.submit(screen.getByRole("form", { name: "Add clients" }))
  await act(async () => finish())
  expect(await screen.findByText("Make links")).toBeEnabled()
  expect(addPeople).toHaveBeenCalledTimes(1)
  expect(screen.getByLabelText("E-mail of client 1")).toHaveValue("first@example.com")
})

it("keeps Mint disabled across reopening until refusal", async () => {
  const { pending, finish } = delayed()
  const post = vi.fn()
  vi.stubGlobal("fetch", async (_input: unknown, init?: RequestInit) => {
    if (init?.method !== "POST") return Response.json({ webhooks: [] })
    post()
    await pending
    return Response.json({ error: "Refused" }, { status: 422 })
  })
  const reopen = panel(<WebhooksCard workspaceId="ws" slug="page" panelIDs={["one"]} />)
  fireEvent.change(await screen.findByLabelText("A label for this token"), { target: { value: "First" } })
  const mint = () => screen.getByRole("button", { name: "Mint" })
  fireEvent.click(mint())
  await waitFor(() => expect(post).toHaveBeenCalledTimes(1))
  reopen()
  expect(await screen.findByLabelText("A label for this token")).toHaveValue("First")
  expect(mint()).toBeDisabled()
  fireEvent.click(mint())
  await act(async () => finish())
  await waitFor(() => expect(mint()).toBeEnabled())
  expect(post).toHaveBeenCalledTimes(1)
})
