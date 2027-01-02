import { act, cleanup, render, screen, waitFor } from "@testing-library/react"
import { EditorView, runScopeHandlers } from "@codemirror/view"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { answerConfirm, mountConfirmHost } from "@/components/ui/__tests__/confirm-test-utils"

// The real editor: what a save does to text typed meanwhile is decided there.
vi.mock("next/dynamic", async () => {
  const { FileEditor } = await import("@/components/features/files/file-editor")
  return { default: () => FileEditor }
})
vi.mock("next/navigation", () => ({ useRouter: () => ({ push: vi.fn() }) }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "u" } } }) }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ workspaceId: "ws", role: "OWNER", loading: false }) }))

/** The agent's files as the server holds them, and saves it answers only when told. */
const server = vi.hoisted(() => ({ files: new Map<string, string>(), saves: [] as { path: string; text: string; answer: () => void }[] }))
vi.mock("@/lib/api-fetch", async (importOriginal) => ({
  ...await importOriginal<typeof import("@/lib/api-fetch")>(),
  apiFetch: (url: string, init?: RequestInit) => {
    const path = new URL(url, "http://x").searchParams.get("path") ?? ""
    if (init?.method === "PUT") return new Promise<Response>(resolve => server.saves.push({ path, text: String(init.body), answer: () => {
      server.files.set(path, String(init.body)); resolve(new Response(JSON.stringify({ status: "saved" })))
    } }))
    const text = server.files.get(path)
    return Promise.resolve(text === undefined ? new Response(null, { status: 404 }) : new Response(text, { headers: { "content-type": "application/octet-stream" } }))
  },
}))

import { ArtifactPane } from "../artifact-pane"
import { useArtifactStore } from "@/stores/artifact-store"

const A = "c/scout/a.txt", B = "c/scout/b.txt"
const open = (path: string) => act(() => useArtifactStore.getState().openFile({ id: path, agentId: "agent", path, title: path.split("/").pop()! }))
const editor = () => EditorView.findFromDOM(document.querySelector<HTMLElement>(".cm-editor")!)!
const text = () => editor().state.doc.toString()
const type = (more: string) => act(() => editor().dispatch({ changes: { from: editor().state.doc.length, insert: more } }))
const save = () => act(() => { runScopeHandlers(editor(), new KeyboardEvent("keydown", { key: "s", ctrlKey: true }), "editor") })
const saving = (n: number) => waitFor(() => expect(server.saves).toHaveLength(n))
const answer = async (n: number) => { await act(async () => { server.saves[n].answer(); await new Promise(r => setTimeout(r, 5)) }) }
const dirty = () => screen.queryByText(/^Editing/) !== null

beforeEach(async () => {
  server.files = new Map([[A, "start"], [B, "other"]]); server.saves = []
  useArtifactStore.setState({ open: false, tabs: [], activeId: null })
  mountConfirmHost()
  render(<ArtifactPane agentId="agent" />)
  open(A)
  await waitFor(() => expect(text()).toBe("start"))
})
afterEach(cleanup)

describe("ArtifactPane: saving while the person goes on", () => {
  it("keeps what was typed during a save, and keeps it unsaved", async () => {
    type(" A"); save(); await saving(1)
    type(" B")
    await answer(0)
    expect(server.files.get(A)).toBe("start A")
    expect(text()).toBe("start A B")
    expect(dirty()).toBe(true)
    save(); await saving(2); await answer(1)
    expect(server.files.get(A)).toBe("start A B")
    expect(dirty()).toBe(false)
  })

  it("sends saves one after another, in order", async () => {
    type(" A"); save(); await saving(1)
    type(" B"); save()
    await act(async () => { await new Promise(r => setTimeout(r, 20)) })
    expect(server.saves).toHaveLength(1)
    await answer(0); await saving(2); await answer(1)
    expect(server.saves.map(s => s.text)).toEqual(["start A", "start A B"])
    expect(dirty()).toBe(false)
  })

  it("leaves another file alone that was opened during a save", async () => {
    type(" A"); save(); await saving(1)
    open(B)
    await waitFor(() => expect(text()).toBe("other"))
    await answer(0)
    expect(text()).toBe("other")
    expect(server.files).toEqual(new Map([[A, "start A"], [B, "other"]]))
  })

  it("asks before it replaces a version an agent saved meanwhile", async () => {
    type(" mine")
    server.files.set(A, "agent's")
    save()
    await answerConfirm("Keep editing")
    expect(server.saves).toHaveLength(0)
    expect(text()).toBe("start mine")
    expect(dirty()).toBe(true)
    save()
    await answerConfirm("Save mine")
    await saving(1); await answer(0)
    expect(server.files.get(A)).toBe("start mine")
  })
})
