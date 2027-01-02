import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { afterEach, describe, expect, it, vi } from "vitest"

// The crew is idle: the server takes a file and holds it until the crew starts.
vi.mock("@/lib/api-fetch", async (importOriginal) => ({
  ...await importOriginal<typeof import("@/lib/api-fetch")>(),
  apiFetch: async (url: string, init?: RequestInit) => {
    const json = (body: unknown, status = 200, headers = {}) => new Response(JSON.stringify(body), { status, headers: { "content-type": "application/json", ...headers } })
    if (init?.method === "PUT") {
      const taken = url.endsWith("a.txt") && (init.headers as Record<string, string>)["If-None-Match"]
      return taken ? json({ error: "name_taken", etag: "\"1\"" }, 409) : json({ status: "staged" })
    }
    if (url.includes("subdir=sam")) return json([{ path: "c1/sam/a.txt", name: "a.txt", size: 5, is_dir: false, etag: "\"1\"", place: "agent_home", actions: ["read", "write"] }], 200, { "X-Crewship-Folder-Actions": "read,write" })
    return json([])
  },
}))
vi.mock("next/navigation", () => ({ useRouter: () => ({ push: vi.fn() }) }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ role: "OWNER" }) }))

import { CrewFiles } from "../crew-files"

afterEach(cleanup)

describe("CrewFiles: a name conflict while the crew is idle", () => {
  it.each([["Replace", "Replaced a.txt."], ["Keep both", "Kept both: a.txt saved under a new name."]])("%s says that the agent sees the file only later", async (choice, done) => {
    render(<CrewFiles layout="wide" workspaceId="ws" crewId="c1" crewName="Research" agentSlug="sam" agentName="Sam" agentId="a1" />)
    await screen.findByRole("gridcell", { name: /a\.txt/ })
    fireEvent.drop(screen.getByTestId("crew-files-area"), { dataTransfer: { files: [new File(["x"], "a.txt")], types: ["Files"] } })
    await screen.findByTestId("crew-files-conflict")
    fireEvent.click(screen.getByRole("button", { name: choice }))
    await waitFor(() => expect(document.body.textContent).toContain(`${done} The crew is idle, so Sam sees it when the crew next starts.`))
  })
})
