import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { EditorView } from "@codemirror/view"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { answerConfirm, mountConfirmHost } from "@/components/ui/__tests__/confirm-test-utils"

const server = vi.hoisted(() => ({ text: "start", etag: "1", puts: [] as string[] }))
vi.mock("@/lib/api-fetch", async (importOriginal) => ({
  ...await importOriginal<typeof import("@/lib/api-fetch")>(),
  apiFetch: async (url: string, init?: RequestInit) => {
    const json = (body: unknown, headers = {}) => new Response(JSON.stringify(body), { headers: { "content-type": "application/json", ...headers } })
    if (init?.method === "PUT") { server.puts.push(String(init.body)); server.text = String(init.body); server.etag += "x"; return json({ status: "saved" }) }
    if (url.includes("/files/download")) return new Response(url.includes("b.txt") ? "second" : server.text)
    if (url.includes("/files/activity")) return json([])
    if (url.includes("subdir=sam")) return json([
      ...["a.txt", "b.txt"].map(name => ({ path: `c1/sam/${name}`, name, size: 5, is_dir: false, etag: name === "a.txt" ? server.etag : "b", place: "agent_home", actions: ["read", "write", "organize"] })),
      { path: "c1/sam/docs", name: "docs", size: 0, is_dir: true, place: "agent_home", actions: ["read", "write"] },
    ], { "X-Crewship-Folder-Actions": "read,write" })
    return json([])
  },
}))
vi.mock("next/dynamic", async () => {
  const { FileEditor } = await import("@/components/features/files/file-editor")
  return { default: () => FileEditor }
})
vi.mock("next/navigation", () => ({ useRouter: () => ({ push: vi.fn() }) }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ role: "OWNER" }) }))

import { CrewFiles } from "../crew-files"

const view = () => EditorView.findFromDOM(document.querySelector<HTMLElement>(".cm-editor")!)!
const text = () => view().state.doc.toString()
const question = () => screen.queryByRole("alertdialog", { name: "Discard unsaved file changes?" })

beforeEach(async () => {
  server.text = "start"; server.etag = "1"; server.puts = []
  mountConfirmHost()
  render(<CrewFiles layout="wide" workspaceId="ws" crewId="c1" crewName="Research" agentSlug="sam" agentName="Sam" agentId="a1" />)
  fireEvent.click(await screen.findByRole("gridcell", { name: /a\.txt/ }))
  fireEvent.click(await screen.findByRole("button", { name: "Edit" }))
  await waitFor(() => expect(text()).toBe("start"))
  act(() => view().dispatch({ changes: { from: 5, insert: " typed" } }))
  await screen.findByText("Unsaved changes")
})
afterEach(cleanup)

describe("CrewFiles: unsaved text in the opened file", () => {
  it.each([
    ["Close file", () => fireEvent.click(screen.getByRole("button", { name: "Close file" }))],
    ["another file", () => fireEvent.click(screen.getByRole("gridcell", { name: /b\.txt/ }))],
    ["a folder", () => fireEvent.click(screen.getByRole("gridcell", { name: /docs/ }))],
    ["Escape", () => fireEvent.keyDown(screen.getByTestId("crew-files-detail"), { key: "Escape" })],
    ["Delete", () => fireEvent.keyDown(screen.getByRole("gridcell", { name: /a\.txt/ }), { key: "Delete" })],
  ])("%s asks first and keeps the text on no", async (_name, leave) => {
    leave()
    await waitFor(() => expect(question()).not.toBeNull())
    await answerConfirm("Keep editing")
    expect(text()).toBe("start typed")
    leave()
    await answerConfirm("Discard")
    await waitFor(() => expect(screen.queryByText("Unsaved changes")).toBeNull())
  })

  it("a refreshed list keeps the editor, says the file changed and asks before replacing it", async () => {
    server.text = "agent's"; server.etag = "2"
    fireEvent.contextMenu(screen.getByTestId("crew-files-area"))
    fireEvent.click(await screen.findByRole("menuitem", { name: "Refresh" }))
    await screen.findByText(/changed on the server while you were editing/)
    expect(text()).toBe("start typed")
    fireEvent.click(screen.getByRole("button", { name: "Save" }))
    await answerConfirm("Keep editing")
    expect(server.puts).toEqual([])
    expect(text()).toBe("start typed")
    fireEvent.click(await screen.findByRole("button", { name: "Save" }))
    await answerConfirm("Save mine")
    await waitFor(() => expect(server.puts).toEqual(["start typed"]))
  })
})
