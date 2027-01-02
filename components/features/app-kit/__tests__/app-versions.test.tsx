import { act, cleanup, fireEvent, render, screen } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { afterEach, beforeEach, expect, it, vi } from "vitest"

const state = vi.hoisted(() => ({ fetch: vi.fn() }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "me" } }, status: "authenticated" }) }))
vi.mock("@/components/features/chat/artifact-context/projects/use-artifact-proposals", () => ({ useArtifactProposals: () => null }))
vi.mock("@/lib/api-fetch", async original => ({ ...await original<object>(), apiFetch: state.fetch }))

import { AUTH_EVENT } from "@/lib/api-fetch"
import { checkApp } from "@/lib/pages/app-kit/check"
import { draftId, keepDraft, memberPlace } from "@/lib/pages/app-kit/form"
import AppKitView from "../app-kit-view"
import { AppVersions } from "../app-versions"
import { accessTo } from "../context"

const FORM = { id: "visit", type: "form", title: "Visit", collection: "rows", submit: "Save visit", fields: [{ name: "house", label: "House", kind: "text" }] }
const text = (words: string) => ({ id: "intro", type: "text", content: [{ paragraph: words }] })
interface Shown { version?: number; words?: string; form?: object | null; canWrite?: boolean; latest?: number; actor?: string; onChanged?: () => void; history?: boolean; pageId?: string }
let posts: { version: number; values: object }[]
let reads: string[]

function open(first: Shown = {}) {
  const client = new QueryClient()
  const tree = ({ version = 2, words = `Text ${version}`, form = FORM, canWrite = true, latest = version, actor = "agent:a:run", onChanged, history = true, pageId = "p1" }: Shown) => {
    const files = [
      { path: "app.json", media_type: "application/json", content: JSON.stringify({ schema_version: 1, title: "T", screens: [
        { id: "home", title: "Home", blocks: [text(words), ...form ? [form] : []] }, { id: "other", title: "Other", blocks: [{ ...text("Second screen"), id: "second" }] },
      ] }) },
      { path: "dashboard.json", media_type: "application/json", content: `{"schema_version":1,"collections":["rows"]}` },
    ]
    return <QueryClientProvider client={client}><AppVersions view={AppKitView} latest={version === latest} line={{ otherwise: `Showing version ${version}` }}
      versions={history ? Array.from({ length: latest }, (_, index) => ({ version: index + 1, actor })) : []}
      check={checkApp(files)} pageId={pageId} files={files} screen="" onScreen={() => {}} access={accessTo(canWrite, version, latest, 0)} onChanged={onChanged} source={{ workspaceId: "w", slug: "@p1", version, files: [] }} /></QueryClientProvider>
  }
  const view = render(tree(first))
  return (next: Shown) => view.rerender(tree(next))
}
const type = (value: string) => fireEvent.change(screen.getByLabelText("House"), { target: { value } })
const line = () => (screen.queryByTestId("agent-working") ?? screen.getByTestId("agent-change-note")).textContent

beforeEach(() => {
  window.dispatchEvent(new Event(AUTH_EVENT))
  posts = []; reads = []
  state.fetch.mockImplementation(async (url: string, init?: RequestInit) => {
    if (init?.method === "POST") { posts.push(JSON.parse(String(init.body))); return Response.json({ id: "f-1" }) }
    const version = new URL(url, "http://x").searchParams.get("version")
    reads.push(String(version))
    return Response.json({ collection: "rows", code_version: Number(version), documents: [] })
  })
})
afterEach(() => { cleanup(); state.fetch.mockReset() })

it("opens the agent's next version by itself when nothing is typed, and names the screen that changed", () => {
  const show = open()
  expect(line()).toBe("Showing version 2")
  show({ version: 3 })
  expect(screen.getByText("Text 3")).toBeVisible()
  expect(screen.queryByRole("button", { name: "Show" })).toBeNull()
  expect(line()).toBe("The agent updated Home")
  show({ version: 4, words: "Text 3" })
  expect(line()).toBe("Showing version 4")
})

it("keeps the version with something typed in it and offers the next one", () => {
  const show = open()
  type("Lake")
  const field = screen.getByLabelText("House")
  show({ version: 3, form: null })
  expect(screen.getByLabelText("House")).toBe(field)
  expect(field).toHaveValue("Lake")
  expect(screen.getByText("Text 2")).toBeVisible()
  expect(line()).toBe("New version ready")
  fireEvent.click(screen.getByRole("button", { name: "Show" }))
  expect(screen.getByText("Text 3")).toBeVisible()
  expect(screen.queryByLabelText("House")).toBeNull()
  // The form is back, and so is what was typed.
  show({ version: 4 })
  expect(screen.getByLabelText("House")).toHaveValue("Lake")
})

it("opens the next version when what was typed is taken back", () => {
  const show = open()
  type("Lake")
  show({ version: 3 })
  expect(screen.getByText("Text 2")).toBeVisible()
  type("")
  expect(screen.getByText("Text 3")).toBeVisible()
})

it("saves the answers from the version that waits, then opens the next one and still says so", async () => {
  const show = open()
  type("Lake")
  show({ version: 3 })
  fireEvent.click(screen.getByRole("button", { name: "Save visit" }))
  expect(await screen.findByText("Text 3")).toBeVisible()
  // The server takes answers for the newest version, and this form is the same there.
  expect(posts).toMatchObject([{ version: 3, values: { house: "Lake" } }])
  expect(screen.getByText("Saved.")).toBeVisible()
})

it("sends a form that is different in the next version as what it is", async () => {
  const show = open()
  type("Lake")
  show({ version: 3, form: { ...FORM, fields: [{ name: "house", label: "Building", kind: "text" }] } })
  await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Save visit" })) })
  expect(posts).toMatchObject([{ version: 2 }])
})

it("reads the rows of the newest version meanwhile, the only one an editor may read", async () => {
  const show = open()
  await vi.waitFor(() => expect(reads).toEqual(["2"]))
  type("Lake")
  show({ version: 3 })
  await vi.waitFor(() => expect(reads).toEqual(["2", "3"]))
})

it.each<[string, Shown]>([["the right to write is gone", { canWrite: false }], ["this person saved the version", { actor: "me" }], ["an older version is picked", { version: 1, latest: 3 }]])("does not wait when %s", (_, change) => {
  const show = open()
  type("Lake")
  show({ version: 3, ...change })
  expect(screen.queryByText("Text 2")).toBeNull()
  expect(screen.queryByRole("button", { name: "Show" })).toBeNull()
})

it.each<[string, Shown]>([["may no longer change the App", { canWrite: false }], ["may no longer see the history", { history: false }]])("takes the note back when the person %s, and does not bring it back", (_, change) => {
  const show = open()
  show({ version: 3 })
  expect(line()).toBe("The agent updated Home")
  show({ version: 3, ...change })
  expect(line()).toBe("Showing version 3")
  show({ version: 3 })
  expect(line()).toBe("Showing version 3")
})

it("takes the note back in another version of the history and in another App", () => {
  const show = open()
  show({ version: 3 })
  show({ version: 1, latest: 3 })
  show({ version: 3 })
  expect(line()).toBe("Showing version 3")
  show({ version: 4 })
  expect(line()).toBe("The agent updated Home")
  show({ version: 4, pageId: "p2" })
  expect(line()).toBe("Showing version 4")
})

it("keeps nothing one App was asked for in the next one", () => {
  const show = open()
  type("Lake")
  show({ version: 3 })
  fireEvent.click(screen.getByRole("button", { name: "Show" }))
  show({ version: 2, pageId: "p2" })
  expect(screen.getByLabelText("House")).toHaveValue("")
  type("Pond")
  show({ version: 3, pageId: "p2" })
  expect(screen.getByRole("button", { name: "Show" })).toBeVisible()
  expect(screen.getByText("Text 2")).toBeVisible()
})

it("does not take the agent's version for this person's own after they lost and regained the right", async () => {
  const onChanged = vi.fn()
  const View = ({ onChanged: change, source }: { onChanged?: () => void; source: { version: number } }) => <button onClick={change}>Changed {source.version}</button>
  const files = (version: number) => [{ path: "app.json", media_type: "application/json", content: JSON.stringify({ schema_version: 1, title: "T", screens: [{ id: "home", title: "Home", blocks: [text(`Text ${version}`), FORM] }] }) }, { path: "dashboard.json", media_type: "application/json", content: `{"schema_version":1,"collections":["rows"]}` }]
  const tree = (version: number, canWrite: boolean) => <AppVersions view={View as never} latest check={checkApp(files(version))} pageId="p1" files={files(version)} screen="" onScreen={() => {}} access={accessTo(canWrite, version, version, 0)} onChanged={onChanged} source={{ workspaceId: "w", slug: "@p1", version, files: [] }} />
  const view = render(tree(2, true))
  // The change never came through as a version.
  fireEvent.click(screen.getByRole("button", { name: "Changed 2" }))
  view.rerender(tree(2, false)); view.rerender(tree(2, true))
  act(() => keepDraft(draftId(memberPlace("me", "w", "p1"), "visit"), { key: "k", values: { house: "Lake" } }))
  view.rerender(tree(3, true))
  expect(screen.getByRole("button", { name: "Changed 2" })).toBeVisible()
  expect(screen.getByRole("button", { name: "Show" })).toBeVisible()
})

it("says who changed the App only to a person who can see the history, and nothing to a reader", () => {
  const show = open({ history: false })
  show({ version: 3, history: false })
  expect(line()).toBe("Updated Home")
  show({ version: 4, canWrite: false })
  expect(line()).toBe("Showing version 4")
})
