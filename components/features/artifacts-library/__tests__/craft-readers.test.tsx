import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import type { LibraryItem } from "../library-items"

vi.mock("@/lib/feature-flags", async importOriginal => ({ ...(await importOriginal<typeof import("@/lib/feature-flags")>()), artifactsSharingMock: () => true }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "me" } }, status: "authenticated" }) }))
vi.mock("@/hooks/use-issue-people", () => ({ useIssuePeople: () => ({ people: [{ id: "me", name: "Me" }, { id: "u2", name: "Ada Lovelace" }], error: false }) }))
// Share offers the workspace's agents beside its people.
const agents = vi.hoisted(() => ({ fail: false }))
vi.mock("@/lib/api-fetch", async importOriginal => ({
  ...(await importOriginal<typeof import("@/lib/api-fetch")>()),
  apiFetch: async (url: string) => {
    if (!url.startsWith("/api/v1/agents?")) throw new Error(`unexpected request to ${url}`)
    return agents.fail ? new Response(null, { status: 503 }) : Response.json([{ id: "a1", slug: "jana", name: "Jana" }])
  },
}))

import { clearStaleCache } from "@/lib/stale-cache"
import { AccessTab } from "../sharing/access-tab"
import { bulkReaders, publishedNote, unopenedNote } from "../sharing/craft-readers"
import { ShareDialog } from "../sharing/share-dialog"
import { mockSharingApi, resetSharingMock, type AccessEntry, type ShareLevel } from "../sharing/sharing-api"

const item = (over: Partial<LibraryItem> = {}): LibraryItem => ({
  slug: "brief", name: "Brief", kind: "word", family: "document", sharedVersion: null, native: true, projectBacked: false,
  empty: false, private: true, ownerLabel: "You", ownedByMe: true, folder: null, updatedAt: null, ...over,
})
const file = (craftApp: string, over: Partial<LibraryItem> = {}) => item({ kind: "file", craftApp, ...over })
const FILES = [["PDF", "pdfcraft"], ["CAD", "cadcraft"], ["FigCraft", "figcraft"]] as const
const DOCS = [["Word", "word"], ["Sheet", "sheet"]] as const
const LEVELS: ShareLevel[] = ["read", "comment", "write"]
const wrap = (node: React.ReactNode) => render(<QueryClientProvider client={new QueryClient()}>{node}</QueryClientProvider>)
const share = (it: LibraryItem, latest?: number) => wrap(<ShareDialog workspaceId="ws1" item={it} latest={latest} open onOpenChange={() => {}} />)
const options = (name: string) => within(screen.getByRole("combobox", { name })).getAllByRole("option").map(o => o.textContent)
const entry = (over: Partial<AccessEntry>): AccessEntry => ({ subjectType: "user", subjectId: "u2", label: "Ada Lovelace", level: "read", via: "grant", ...over })

beforeEach(() => { agents.fail = false; clearStaleCache(); resetSharingMock(); localStorage.clear() })
afterEach(cleanup)

describe.each(FILES)("a %s file", (label, app) => {
  it("is shared with Edit only, and Share says why", async () => {
    share(file(app))
    await screen.findByRole("combobox", { name: "Level" })
    expect(options("Level")).toEqual(["Edit"])
    expect(screen.getByText(`${label} files open only with Edit, so Read and Comment aren’t offered. Whoever you add can also change the file.`)).toBeInTheDocument()
    const recipient = screen.getByRole("combobox", { name: "Share with" })
    await waitFor(() => expect(recipient).toBeEnabled())
    fireEvent.change(recipient, { target: { value: "workspace:" } })
    fireEvent.click(screen.getByRole("button", { name: "Share" }))
    await waitFor(async () => expect(await mockSharingApi("ws1").access(file(app))).toContainEqual(expect.objectContaining({ subjectType: "workspace", level: "write" })), { timeout: 5000 })
  })

  it.each([["user", "u2", "read"], ["user", "u2", "comment"], ["crew", "c1", "read"], ["crew", "c1", "comment"], ["workspace", "", "read"], ["workspace", "", "comment"]] as const)(
    "keeps access given earlier to a %s %s at %s, with a note", async (subjectType, subjectId, level) => {
      const name = subjectType === "workspace" ? "Everyone in this workspace" : "Somebody"
      await mockSharingApi("ws1").share(file(app), { subjectType, subjectId, label: name, level })
      share(file(app))
      const note = `${level === "read" ? "Read" : "Comment"} alone doesn’t open ${label} files.`
      expect(await screen.findByText(note)).toBeInTheDocument()
      expect(options(`Level for ${name}`)).toEqual(["Edit", level === "read" ? "Read" : "Comment"])
      expect(screen.getByRole("button", { name: `Remove ${name}` })).toBeEnabled()
      cleanup()
      wrap(<AccessTab workspaceId="ws1" item={file(app)} />)
      expect(await screen.findByText(note)).toBeInTheDocument()
    })

  it("has no note on Edit, nor on people who open it by their role or crew", () => {
    const it = file(app)
    expect(unopenedNote(it, { entry: entry({ level: "write" }), also: [] })).toBeNull()
    expect(unopenedNote(it, { entry: entry({}), also: [entry({ via: "role" })] })).toBeNull()
    expect(unopenedNote(it, { entry: entry({ via: "crew" }), also: [] })).toBeNull()
    expect(unopenedNote(it, { entry: entry({ subjectType: "agent" }), also: [] })).toBeNull()
    expect(unopenedNote(it, { entry: entry({ via: "folder" }), also: [] })).toContain(label)
  })

  it.each(LEVELS)("in a bulk share at %s", async level => {
    const result = await mockSharingApi("ws1").bulk({ action: "share", items: [file(app)], subjectType: "user", subjectId: "u2", subjectLabel: "Ada", level, dryRun: true })
    expect(result.items[0]).toMatchObject(level === "write" ? { ok: true } : { ok: false, reason: `${label} files open only with Edit` })
  })
})

describe("the agents in Share", () => {
  const choices = () => within(screen.getByRole("combobox", { name: "Share with" })).getAllByRole("option").map(o => o.textContent)
  it("are offered once their list is read", async () => {
    share(item())
    await waitFor(() => expect(choices()).toContain("Jana"))
  })

  it("blocks sharing until the agent directory can be loaded", async () => {
    agents.fail = true
    share(item())
    expect(await screen.findByRole("alert")).toHaveTextContent("We couldn’t load people and agents. Try again before sharing.")
    expect(screen.queryByRole("combobox", { name: "Share with" })).not.toBeInTheDocument()
    expect(screen.queryByRole("button", { name: "Share" })).not.toBeInTheDocument()

    agents.fail = false
    fireEvent.click(screen.getByRole("button", { name: "Retry" }))
    await waitFor(() => expect(choices()).toContain("Jana"))
    expect(choices()).toContain("Ada Lovelace")
    fireEvent.change(screen.getByRole("combobox", { name: "Share with" }), { target: { value: "user:u2" } })
    // The directory can finish before the selected person's access levels.
    await waitFor(() => expect(screen.getByRole("button", { name: "Share" })).toBeEnabled())
    fireEvent.click(screen.getByRole("button", { name: "Share" }))
    await waitFor(async () => expect(await mockSharingApi("ws1").access(item())).toContainEqual(expect.objectContaining({ subjectType: "user", subjectId: "u2" })), { timeout: 5000 })
  })
})

describe.each(DOCS)("a native %s", (_label, kind) => {
  it("offers every level and says that nothing is published, and where to publish", async () => {
    share(item({ kind }))
    await screen.findByRole("combobox", { name: "Level" })
    expect(options("Level")).toEqual(["Edit", "Comment", "Read"])
    expect(screen.getByText(/^Nothing is published yet, so people with Read or Comment can’t see the content\. To publish the latest version, open the document, start editing and choose … › Publish preview\./)).toHaveTextContent("It opens in Chrome or Edge on a computer.")
  })

  it("says when readers see an older version than the latest, and when they see the latest", () => {
    share(item({ kind, sharedVersion: 2 }), 5)
    expect(screen.getByText(/see v2, latest is v5\. To publish the latest version/)).toBeInTheDocument()
    cleanup()
    share(item({ kind, sharedVersion: 5 }), 5)
    expect(screen.getByText(/see v5, the latest version\./)).not.toHaveTextContent("Publish preview")
  })

  it("claims no latest version where only the list was read", () => {
    expect(publishedNote(item({ kind, sharedVersion: 2 }))).toMatch(/only the published version \(v2\), not later changes\./)
  })

  it("points to the owner, and says that a crew’s document has no published version", () => {
    expect(publishedNote(item({ kind, ownedByMe: false, ownerLabel: null }))).toContain("Only its owner can publish it")
    expect(publishedNote(item({ kind, ownedByMe: false, ownerLabel: "Finance" }))).toContain("A crew’s document can’t be published.")
  })

  it.each(LEVELS)("in a bulk share at %s", level => {
    expect(bulkReaders(item({ kind }), level).note).toEqual(level === "write" ? undefined : expect.stringContaining("Nothing is published yet"))
    expect(bulkReaders(item({ kind, sharedVersion: 1 }), level)).toEqual({})
  })
})

it("leaves other kinds as they were", () => {
  for (const other of [item({ kind: "project", native: false }), item({ kind: "slides", native: false }), item({ kind: "design", native: false }), item({ kind: "word", native: false })]) {
    expect(publishedNote(other)).toBeNull()
    expect(bulkReaders(other, "read")).toEqual({})
    expect(unopenedNote(other, { entry: entry({}), also: [] })).toBeNull()
  }
})
