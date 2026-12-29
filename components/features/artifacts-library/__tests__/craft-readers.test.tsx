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
import { bulkReaders, privateReason, publishedNote, unopenedNote } from "../sharing/craft-readers"
import { ShareDialog } from "../sharing/share-dialog"
import { mockSharingApi, resetSharingMock, type AccessEntry, type ShareLevel } from "../sharing/sharing-api"

const item = (over: Partial<LibraryItem> = {}): LibraryItem => ({
  slug: "brief", name: "Brief", kind: "word", family: "document", sharedVersion: null, native: true, projectBacked: false,
  empty: false, private: true, ownerLabel: "You", ownedByMe: true, folder: null, updatedAt: null, ...over,
})
const file = (craftApp: string, over: Partial<LibraryItem> = {}) => item({ kind: "file", craftApp, private: false, ...over })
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
      // Everyone reads a file that is not private, so that row carries a note of its own.
      const row = async () => (await within(screen.getByRole("region", { name: "People with access" })).findByText(name)).closest("li")!
      expect(within(await row()).getByText(note)).toBeInTheDocument()
      expect(options(`Level for ${name}`)).toEqual(["Edit", level === "read" ? "Read" : "Comment"])
      expect(screen.getByRole("button", { name: `Remove ${name}` })).toBeEnabled()
      cleanup()
      wrap(<AccessTab workspaceId="ws1" item={file(app)} />)
      expect((await screen.findAllByText(note)).length).toBeGreaterThan(0)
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
    share(item({ private: false }))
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
    await waitFor(async () => expect(await mockSharingApi("ws1").access(item({ private: false }))).toContainEqual(expect.objectContaining({ subjectType: "user", subjectId: "u2" })), { timeout: 5000 })
  })
})

describe.each(DOCS)("a native %s", (_label, kind) => {
  it("offers every level and says that nothing is published, and where to publish", async () => {
    share(item({ private: false, kind }))
    await screen.findByRole("combobox", { name: "Level" })
    expect(options("Level")).toEqual(["Edit", "Comment", "Read"])
    expect(screen.getByText(/^Nothing is published yet, so people with Read or Comment can’t see the content\. To publish the latest version, open the document, start editing and choose … › Publish preview\./)).toHaveTextContent("It opens in Chrome or Edge on a computer.")
  })

  it("says when readers see an older version than the latest, and when they see the latest", () => {
    share(item({ private: false, kind, sharedVersion: 2 }), 5)
    expect(screen.getByText(/see v2, latest is v5\. To publish the latest version/)).toBeInTheDocument()
    cleanup()
    share(item({ private: false, kind, sharedVersion: 5 }), 5)
    expect(screen.getByText(/see v5, the latest version\./)).not.toHaveTextContent("Publish preview")
  })

  it("claims no latest version where only the list was read", () => {
    expect(publishedNote(item({ private: false, kind, sharedVersion: 2 }))).toMatch(/only the published version \(v2\), not later changes\./)
  })

  it("points to the owner, and says that a crew’s document has no published version", () => {
    expect(publishedNote(item({ private: false, kind, ownedByMe: false, ownerLabel: null }))).toContain("Only its owner can publish it")
    expect(publishedNote(item({ private: false, kind, ownedByMe: false, ownerLabel: "Finance" }))).toContain("A crew’s document can’t be published.")
  })

  it.each(LEVELS)("in a bulk share at %s", level => {
    expect(bulkReaders(item({ private: false, kind }), level).note).toEqual(level === "write" ? undefined : expect.stringContaining("Nothing is published yet"))
    expect(bulkReaders(item({ private: false, kind, sharedVersion: 1 }), level)).toEqual({})
  })
})

it("leaves other kinds as they were", () => {
  for (const other of [item({ private: false, kind: "project", native: false }), item({ private: false, kind: "slides", native: false }), item({ private: false, kind: "design", native: false }), item({ private: false, kind: "word", native: false })]) {
    expect(publishedNote(other)).toBeNull()
    expect(bulkReaders(other, "read")).toEqual({})
    expect(unopenedNote(other, { entry: entry({}), also: [] })).toBeNull()
  }
})

const recipients = () => within(screen.getByRole("combobox", { name: "Share with" })).getAllByRole("option").map(o => o.textContent)

describe.each([["Word document", "word"], ["Sheet", "sheet"]] as const)("a private native %s", (label, kind) => {
  it("offers its owner agents only, says why, and an agent can still be added", async () => {
    share(item({ kind }))
    await waitFor(() => expect(recipients()).toEqual(["Add an agent…", "Jana"]))
    expect(screen.getByText(`This ${label} is private and can’t be shared with people yet. Publishing a preview doesn’t change who can open it.`)).toBeInTheDocument()
    expect(screen.queryByText(/Publish preview/)).not.toBeInTheDocument()
    expect(screen.getByText("Private. No public links.")).toBeInTheDocument()
    await waitFor(() => expect(screen.getByRole("combobox", { name: "Share with" })).toBeEnabled())
    fireEvent.change(screen.getByRole("combobox", { name: "Share with" }), { target: { value: "agent:a1" } })
    fireEvent.click(screen.getByRole("button", { name: "Share" }))
    await waitFor(async () => expect(await mockSharingApi("ws1").access(item({ kind }))).toContainEqual(expect.objectContaining({ subjectType: "agent", subjectId: "a1" })), { timeout: 5000 })
  })

  it("says that agents, not people, could not be loaded", async () => {
    agents.fail = true
    share(item({ kind }))
    expect(await screen.findByRole("alert")).toHaveTextContent("We couldn’t load agents. Try again before sharing.")
  })

  it("offers nobody to an administrator who doesn’t own it, and still lists who has access", async () => {
    share(item({ kind, ownedByMe: false, ownerLabel: null }))
    expect(await screen.findByRole("region", { name: "People with access" })).toBeInTheDocument()
    expect(screen.queryByRole("combobox", { name: "Share with" })).not.toBeInTheDocument()
    expect(screen.queryByText("Loading people…")).not.toBeInTheDocument()
    expect(screen.getByText(/can’t be shared with people yet/)).toBeInTheDocument()
  })
})

it.each([
  ["a Word document already shared", item({ private: false, sharedVersion: 1 })],
  ["a Sheet already shared", item({ kind: "sheet", private: false, sharedVersion: 1 })],
  ["a PDF that is not private", file("pdfcraft")],
  ["a project already shared", item({ kind: "project", native: false, projectBacked: true, private: false, sharedVersion: 1 })],
])("still offers people and everyone for %s", async (_name, it) => {
  share(it)
  await waitFor(() => expect(recipients()).toEqual(expect.arrayContaining(["Everyone in this workspace", "Ada Lovelace"])))
  expect(screen.queryByText(/can’t be shared with people yet/)).not.toBeInTheDocument()
})

// The server refuses people on every private artifact, so no kind may be missing here.
describe.each([
  ["PDF", file("pdfcraft", { private: true })],
  ["CAD drawing", file("cadcraft", { private: true })],
  ["FigCraft design", file("figcraft", { private: true })],
  ["presentation", file("deckcraft", { private: true })],
  ["file", item({ kind: "file" })],
] as const)("a private %s", (noun, it_) => {
  it("offers its owner agents only and says why", async () => {
    share(it_)
    await waitFor(() => expect(recipients()).toEqual(["Add an agent…", "Jana"]))
    expect(screen.getByText(`This ${noun} is private and can’t be shared with people yet.`)).toBeInTheDocument()
    expect(screen.getByText("Private. No public links.")).toBeInTheDocument()
  })

  it("offers nobody to an administrator who doesn’t own it", async () => {
    share({ ...it_, ownedByMe: false, ownerLabel: null })
    expect(await screen.findByRole("region", { name: "People with access" })).toBeInTheDocument()
    expect(screen.queryByRole("combobox", { name: "Share with" })).not.toBeInTheDocument()
  })
})

describe.each([
  ["app", item({ kind: "project", native: false, projectBacked: true })],
  ["deck", item({ kind: "slides", native: false, projectBacked: true })],
  // An app made private again keeps its shared version, and the server refuses people on it all the same.
  ["app", item({ kind: "project", native: false, projectBacked: true, sharedVersion: 3 })],
] as const)("a private %s", (noun, it_) => {
  it("offers nobody and says that sharing a version comes first", async () => {
    share(it_)
    expect(await screen.findByText(`This ${noun} is private. Share a version first, then you can add people.`)).toBeInTheDocument()
    expect(screen.queryByRole("combobox", { name: "Share with" })).not.toBeInTheDocument()
  })

  it("points anyone else to its owner", () => {
    expect(privateReason({ ...it_, ownedByMe: false })).toBe(`This ${noun} is private. People can be added after its owner shares a version.`)
  })
})

it("names the command that opens a private workbook of the older kind", async () => {
  share(item({ kind: "sheet", native: false }))
  expect(await screen.findByText("This Sheet is private. Name its first editor with crewship workbook share --publish.")).toBeInTheDocument()
  expect(screen.queryByRole("combobox", { name: "Share with" })).not.toBeInTheDocument()
})

it("has no private reason for an artifact that is not private", () => {
  expect(privateReason(item({ private: false }))).toBeNull()
})

it.each(LEVELS)("skips private artifacts in a bulk share at %s, says why, and shares the rest", async level => {
  const items = [
    item({ slug: "word" }), item({ slug: "old-sheet", kind: "sheet", native: false }), file("pdfcraft", { slug: "pdf", private: true }),
    item({ slug: "app", kind: "project", native: false, projectBacked: true }), item({ slug: "open", private: false, sharedVersion: 1 }),
  ]
  const result = await mockSharingApi("ws1").bulk({ action: "share", items, subjectType: "user", subjectId: "u2", subjectLabel: "Ada", level, dryRun: true })
  expect(result.items.map(row => [row.slug, row.ok, row.reason])).toEqual([
    ["word", false, "Private. It can’t be shared with people yet."],
    ["old-sheet", false, "Private. Its owner names the first editor with crewship workbook share --publish."],
    ["pdf", false, "Private. It can’t be shared with people yet."],
    ["app", false, "Private. Share a version of it first."],
    ["open", true, undefined],
  ])
})
