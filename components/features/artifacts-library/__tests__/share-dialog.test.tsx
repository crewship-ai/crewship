import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import type { LibraryItem } from "../library-items"

const flags = vi.hoisted(() => ({ mock: true, fetch: vi.fn() }))
vi.mock("@/lib/feature-flags", async importOriginal => ({ ...(await importOriginal<typeof import("@/lib/feature-flags")>()), artifactsSharingMock: () => flags.mock }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: flags.fetch }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "me" } }, status: "authenticated" }) }))
vi.mock("@/hooks/use-issue-people", () => ({ useIssuePeople: () => ({ people: [{ id: "me", name: "Me Myself" }, { id: "u2", name: "Ada Lovelace" }, { id: "u3", name: "Alan Turing" }], error: false }) }))

vi.mock("../sharing/share-address", () => ({ ShareAddress: () => null }))
vi.mock("../sharing/share-content-access", () => ({ ShareContentAccess: () => null }))
const clients = vi.hoisted(() => ({ people: undefined as { clients: { state: string }[] } | undefined }))
vi.mock("../sharing/clients/share-clients", () => ({ ShareClients: () => null, useClientPeople: () => ({ data: clients.people }) }))
const anyone = vi.hoisted(() => ({ state: "off" }))
vi.mock("../sharing/clients/public-link", () => ({ usePublicLink: () => ({ data: anyone }) }))

import { mockSharingApi, resetSharingMock } from "../sharing/sharing-api"
import { ShareDialog } from "../sharing/share-dialog"

const item = (over: Partial<LibraryItem> = {}): LibraryItem => ({
  slug: "brief", name: "Partner brief", kind: "word", family: "document", sharedVersion: 1, native: true, projectBacked: false,
  empty: false, private: false, ownerLabel: "You", folder: null, updatedAt: null, ...over,
})

beforeEach(() => { resetSharingMock(); localStorage.clear(); flags.mock = true; flags.fetch.mockReset() })
afterEach(cleanup)

const renderDialog = (it: LibraryItem = item()) => render(<QueryClientProvider client={new QueryClient()}>
  <ShareDialog workspaceId="ws1" item={it} open onOpenChange={() => {}} />
</QueryClientProvider>)

const list = () => screen.getByRole("region", { name: "People with access" })
const row = (label: string) => within(list()).getByText(label).closest("li") as HTMLElement

it("titles the item and lists the owner and workspace read for a non-private item", async () => {
  renderDialog()
  expect(screen.getByRole("heading", { name: "Share “Partner brief”" })).toBeTruthy()
  expect(screen.getByRole("status").textContent).toMatch(/Loading/)
  await within(list()).findByText("Everyone in this workspace")
  const owner = row("You")
  expect(within(owner).getByText("Owner")).toBeTruthy()
  expect(within(owner).getByText("Edit")).toBeTruthy()
  expect(within(owner).queryByRole("button", { name: /Remove/ })).toBeNull()
  const everyone = row("Everyone in this workspace")
  expect(within(everyone).getByText("Shared directly")).toBeTruthy()
  expect((within(everyone).getByRole("combobox") as HTMLSelectElement).value).toBe("read")
  expect(screen.getByText("Only people in this workspace. No public links.")).toBeTruthy()
})

it("a private item lists only its owner", async () => {
  renderDialog(item({ private: true }))
  await within(list()).findByText("You")
  expect(within(list()).getAllByRole("listitem")).toHaveLength(1)
})

it("adds a person with Comment, then changes the level and removes them", async () => {
  renderDialog()
  await within(list()).findByText("Everyone in this workspace")
  fireEvent.change(screen.getByRole("combobox", { name: "Share with" }), { target: { value: "user:u2" } })
  fireEvent.change(screen.getByRole("combobox", { name: "Level" }), { target: { value: "comment" } })
  expect(screen.getByText(/Comment: Opens the shared version and leaves comments/)).toBeTruthy()
  fireEvent.click(screen.getByRole("button", { name: "Share" }))
  expect(await screen.findByRole("button", { name: "Sharing…" })).toBeTruthy()
  await within(list()).findByText("Ada Lovelace")
  const select = () => within(row("Ada Lovelace")).getByRole("combobox", { name: "Level for Ada Lovelace" }) as HTMLSelectElement
  expect(select().value).toBe("comment")
  expect((screen.getByRole("combobox", { name: "Share with" }) as HTMLSelectElement).value).toBe("")

  const remove = () => within(row("Ada Lovelace")).getByRole("button", { name: "Remove Ada Lovelace" }) as HTMLButtonElement
  fireEvent.change(select(), { target: { value: "write" } })
  // The selected level can update optimistically. Wait for the same render
  // to show the new level and allow another action after the refetch.
  await waitFor(() => {
    expect(select().value).toBe("write")
    expect(remove().disabled).toBe(false)
  }, { timeout: 5000 })
  const stored = await act(() => mockSharingApi("ws1").access(item()))
  expect(stored).toContainEqual(expect.objectContaining({ subjectId: "u2", level: "write", via: "grant" }))

  fireEvent.click(remove())
  await waitFor(() => expect(within(list()).queryByText("Ada Lovelace")).toBeNull(), { timeout: 5000 })
  expect(within(list()).getByText("Everyone in this workspace")).toBeTruthy()
})

it("shows folder rows read-only with where to change them", async () => {
  const folder = { slug: "fin", name: "Finance", icon: null, color: null }
  await mockSharingApi("ws1").saveFolderSettings("fin", { defaultAudience: "folder", entries: [{ subjectType: "user", subjectId: "u3", label: "Alan Turing", level: "write", via: "folder" }] })
  renderDialog(item({ folder }))
  await within(list()).findByText("Alan Turing")
  const folderRow = row("Alan Turing")
  expect(within(folderRow).getByText("Via folder Finance · Change in folder settings")).toBeTruthy()
  expect(within(folderRow).getByText("Edit")).toBeTruthy()
  expect(within(folderRow).queryByRole("combobox")).toBeNull()
  expect(within(folderRow).queryByRole("button")).toBeNull()
})

const perms = (read: boolean, comment = false, edit = false) => ({ read, comment, edit, produce: false })
const OWNER = { subject_type: "user", subject_id: "me", label: "You", paths: ["owner"], effective_permissions: perms(true, true, true), sources: [{ path: "owner", inherited: false, permissions: perms(true, true, true) }] }
/** GET …/access and …/grants as #4444 serves them; writes answer with the grants envelope. */
const serve = (grants: unknown[], write?: (method: string, url: string) => Response | undefined, subjects: unknown[] = [OWNER]) => flags.fetch.mockImplementation(async (url: string, init?: RequestInit) => {
  const method = init?.method ?? "GET"
  const answer = method === "GET" ? undefined : write?.(method, url)
  if (answer) return answer
  if (url.includes("/artifact?")) return Response.json({ manifest: { version: Number(new URL(url, "http://x").searchParams.get("version")), entrypoint: "index.html", files: [{ path: "index.html", media_type: "text/html", content: "<h1>x</h1>" }] }, attached_files: [] })
  return new Response(JSON.stringify(url.includes("/grants") ? { page: "brief", grants, recipient_levels: { u2: ["read","comment","write"], u3: ["read"] } } : { page: "brief", page_id: "p1", pages_version: 3, subjects }), { status: 200 })
})

it("says in plain words that sharing was refused, not in the server's", async () => {
  flags.mock = false
  serve([], method => method === "PUT" ? new Response(JSON.stringify({ error: "page \"brief\" write denied" }), { status: 403 }) : undefined)
  renderDialog()
  await within(list()).findByText("You")
  fireEvent.change(screen.getByRole("combobox", { name: "Share with" }), { target: { value: "workspace:" } })
  fireEvent.click(screen.getByRole("button", { name: "Share" }))
  expect((await screen.findByRole("alert")).textContent).toBe("You can't change who opens this artifact. Ask its owner.")
  expect(JSON.parse(flags.fetch.mock.calls.find(([, init]) => init?.method === "PUT")![1].body)).toEqual({ subject_type: "workspace", level: "read" })
})

it("offers no expiry, guest or link sharing", async () => {
  renderDialog()
  await within(list()).findByText("Everyone in this workspace")
  const dialog = screen.getByRole("dialog")
  expect(within(dialog).queryByText(/expir/i)).toBeNull()
  expect(within(dialog).queryByLabelText(/expir/i)).toBeNull()
  expect(within(dialog).queryAllByRole("textbox").filter(box => /guest|link|email/i.test(`${box.getAttribute("aria-label")} ${box.getAttribute("placeholder")}`))).toEqual([])
  expect(within(dialog).queryAllByRole("textbox")).toEqual([])
  const subjects = [...(screen.getByRole("combobox", { name: "Share with" }) as HTMLSelectElement).options].map(o => o.textContent)
  expect(subjects).toEqual(["Add a person…", "Everyone in this workspace", "Ada Lovelace", "Alan Turing"])
  expect([...(screen.getByRole("combobox", { name: "Level" }) as HTMLSelectElement).options].map(o => o.textContent)).toEqual(["Edit", "Comment", "Read"])
})

it("on the server, a downgrade from Edit to Read keeps stronger inherited access visible", async () => {
  flags.mock = false
  const direct = { subject_type: "user", subject: "ada@example.test", subject_id: "u2", level: "write", live: true }
  serve([direct], () => { direct.level = "read"; return undefined }, [OWNER, {
    ...direct, label: direct.subject, sources: [], effective_permissions: { ...perms(true, true, true), produce: true },
  }])
  renderDialog()
  await within(list()).findByText("ada@example.test")
  fireEvent.change(within(row("ada@example.test")).getByRole("combobox"), { target: { value: "read" } })
  await within(list()).findByText("Effective access is Edit.")
  expect(within(list()).getByText("Also has producer access.")).toBeTruthy()
  const writes = flags.fetch.mock.calls.filter(([, init]) => init?.method && init.method !== "GET")
  expect(writes.map(([url, init]) => [init.method, init.body ? JSON.parse(init.body) : new URL(url, "http://h").searchParams.toString()])).toEqual([
    ["PUT", { subject_type: "user", subject: "u2", level: "read", replace_levels: ["write"] }],
  ])
})

it("never offers the signed-in person as someone to share with, and names their own row You", async () => {
  renderDialog()
  await within(list()).findByText("Everyone in this workspace")
  const options = Array.from((screen.getByLabelText("Share with", { exact: true }) as HTMLSelectElement).options).map(o => o.textContent)
  expect(options).toContain("Ada Lovelace")
  expect(options).not.toContain("Me Myself")
})

it("returns focus to the Share button that opened it once the dialog unmounts", async () => {
  const opener = document.createElement("button")
  opener.textContent = "Share"
  document.body.append(opener)
  opener.focus()
  const { unmount } = renderDialog()
  expect(document.activeElement).not.toBe(opener)
  unmount()
  await waitFor(() => expect(document.activeElement).toBe(opener))
  opener.remove()
})

const AGENT_GRANT = { subject_type: "agent", subject: "scribe", subject_id: "a1", level: "propose", live: true }

it("shows an agent's Propose grant as Can propose, and the owner changes it to Edit", async () => {
  flags.mock = false
  const direct = { ...AGENT_GRANT }
  serve([direct], () => { direct.level = "write"; return undefined })
  renderDialog(item({ ownedByMe: true }))
  await within(list()).findByText("scribe")
  const select = within(row("scribe")).getByRole("combobox", { name: "Level for scribe" }) as HTMLSelectElement
  expect(select.value).toBe("propose")
  expect([...select.options].map(o => o.textContent)).toEqual(["Edit", "Can propose", "Read"])
  fireEvent.change(select, { target: { value: "write" } })
  await waitFor(() => expect(flags.fetch.mock.calls.some(([, init]) => init?.method === "PUT")).toBe(true))
  const writes = flags.fetch.mock.calls.filter(([, init]) => init?.method && init.method !== "GET")
  expect(writes.map(([url, init]) => [init.method, init.body ? JSON.parse(init.body) : new URL(url, "http://h").searchParams.toString()])).toEqual([
    ["PUT", { subject_type: "agent", subject: "a1", level: "write", replace_levels: ["propose"] }],
  ])
})

const AGENTS = [{ id: "a1", slug: "scribe", name: "Scribe" }]
const withAgents = () => {
  const served = flags.fetch.getMockImplementation()!
  flags.fetch.mockImplementation(async (url: string, init?: RequestInit) => url.startsWith("/api/v1/agents?") ? Response.json(AGENTS) : served(url, init))
}

it.each([false, true])("the owner adds an agent with its own levels (private: %s)", async isPrivate => {
  flags.mock = false
  const writes: unknown[] = []
  serve([], () => undefined)
  withAgents()
  const inner = flags.fetch.getMockImplementation()!
  flags.fetch.mockImplementation(async (url: string, init?: RequestInit) => {
    if (init?.method === "PUT") writes.push(JSON.parse(String(init.body)))
    return inner(url, init)
  })
  renderDialog(item({ slug: "agents-own", ownedByMe: true, private: isPrivate }))
  await screen.findByRole("option", { name: "Scribe" })
  fireEvent.change(screen.getByRole("combobox", { name: "Share with" }), { target: { value: "agent:a1" } })
  const level = screen.getByRole("combobox", { name: "Level" }) as HTMLSelectElement
  expect(level.value).toBe("read")
  expect([...level.options].map(o => o.text)).toEqual(["Edit", "Can propose", "Read"])
  fireEvent.change(level, { target: { value: "write" } })
  expect(screen.getByText(/It never shares it/)).toBeTruthy()
  expect(screen.getByText("The agent sees this document only in your own private chats with it.")).toBeTruthy()
  fireEvent.click(screen.getByRole("button", { name: "Share" }))
  await waitFor(() => expect(writes).toEqual([{ subject_type: "agent", subject: "a1", level: "write" }]))
})

it.each([["someone else's", { ownedByMe: false }], ["a private one that is no Craft document", { ownedByMe: true, private: true, native: false, kind: "page" as const }]])("offers no agents for %s", async (_name, over) => {
  flags.mock = false
  serve([])
  withAgents()
  renderDialog(item({ slug: "agents-none", ...over }))
  await within(list()).findByText("You")
  expect(screen.queryByRole("option", { name: "Scribe" })).toBeNull()
  expect(flags.fetch.mock.calls.some(([url]) => String(url).startsWith("/api/v1/agents?"))).toBe(false)
})

/** Removing scribe answers with the agent that made the document. */
const serveCreator = (creator: unknown, off = 200) => {
  let grants: unknown[] = [AGENT_GRANT]
  const puts: [string, unknown][] = []
  flags.mock = false
  flags.fetch.mockImplementation(async (url: string, init?: RequestInit) => {
    if (url.startsWith("/api/v1/agents?")) return Response.json(AGENTS)
    if (url.includes("/craft/agent-access")) { puts.push([url.split("?")[0], JSON.parse(String(init?.body))]); return Response.json({ created_by_agent: true, edits_on: false }, { status: off }) }
    if (init?.method === "DELETE") grants = []
    return Response.json(url.includes("/grants") ? { page: "brief", grants, ...(creator ? { creator_agent: creator } : {}) } : { page: "brief", page_id: "p1", pages_version: 3, subjects: [OWNER] })
  })
  return puts
}
const removeScribe = async () => fireEvent.click(await within(list()).findByRole("button", { name: "Remove scribe" }))

it("says that a removed agent which created the document still changes it, and turns that off", async () => {
  const puts = serveCreator({ agent_id: "a1", chat_id: "c1", edits_on: true })
  renderDialog(item({ slug: "creator-on", ownedByMe: true }))
  await within(list()).findByText("scribe")
  expect(screen.queryByText(/created this document/)).toBeNull()
  await removeScribe()
  await screen.findByText("scribe created this document, so it can still change it in that chat.")
  expect(puts).toEqual([])
  fireEvent.click(screen.getByRole("button", { name: "Turn off agent edits" }))
  await screen.findByText("scribe can no longer change this document in the chat where it created it.")
  expect(puts).toEqual([["/api/v1/pages/creator-on/craft/agent-access", { chat_id: "c1", allowed: false }]])
  expect(screen.queryByRole("button", { name: "Turn off agent edits" })).toBeNull()
})

it("keeps the offer when turning the edits off fails", async () => {
  serveCreator({ agent_id: "a1", chat_id: "c1", edits_on: true }, 500)
  renderDialog(item({ slug: "creator-fails", ownedByMe: true }))
  await removeScribe()
  fireEvent.click(await screen.findByRole("button", { name: "Turn off agent edits" }))
  expect((await screen.findByRole("alert")).textContent).toBe("Agent edits could not be turned off. Try again.")
  expect(screen.getByRole("button", { name: "Turn off agent edits" })).toBeTruthy()
})

it.each([
  ["another agent created", { agent_id: "a2", chat_id: "c1", edits_on: true }],
  ["no agent created", null],
  ["it created with its edits already off", { agent_id: "a1", chat_id: "c1", edits_on: false }],
])("adds nothing when the removed agent leaves a document %s", async (name, creator) => {
  serveCreator(creator)
  renderDialog(item({ slug: `creator-none-${name.length}`, ownedByMe: true }))
  await removeScribe()
  await waitFor(() => expect(within(list()).queryByText("scribe")).toBeNull())
  expect(screen.queryByText(/created this document/)).toBeNull()
  expect(screen.queryByRole("button", { name: "Turn off agent edits" })).toBeNull()
})

it("a non-owner sees an agent's Can propose read-only", async () => {
  flags.mock = false
  serve([AGENT_GRANT])
  renderDialog()
  await within(list()).findByText("scribe")
  const agent = row("scribe")
  expect(within(agent).getByText("Can propose")).toBeTruthy()
  expect(within(agent).queryByRole("combobox")).toBeNull()
  expect(within(agent).queryByRole("button", { name: /Remove/ })).toBeNull()
})

// An administrator who owns the artifact reaches it twice; they are one person.
it("lists a person once, with the strongest level and every other way in beside it", async () => {
  flags.mock = false
  serve([], undefined, [{ ...OWNER, paths: ["owner", "role"], sources: [...OWNER.sources, { path: "role", permissions: perms(true, false, false) }] }])
  renderDialog()
  expect(await within(list()).findAllByText("You")).toHaveLength(1)
  expect(within(list()).getAllByRole("listitem")).toHaveLength(1)
  expect(row("You")).toHaveTextContent("Edit")
  expect(row("You")).toHaveTextContent("Also: Workspace role (Read)")
})

// #5317 PR5 (Harbor 2 v92): a Personal artifact says who else can open it.
it("says on a Personal artifact that admins can open it and every open is logged", async () => {
  renderDialog(item({ private: true }))
  expect(await screen.findByText("Personal: admins can open it, and every open is logged.")).toBeTruthy()
})

it("says nothing about admin opens on a shared artifact", async () => {
  renderDialog()
  await within(list()).findByText("You")
  expect(screen.queryByText(/every open is logged/)).toBeNull()
})

it.each([true, false])("explains the shared App version without guessing its preview from interactive=%s", interactive => {
  renderDialog(item({ kind: "project", projectBacked: true, interactive, sharedVersion: 4 }))
  expect(screen.getByText(/Readers see only the shared version \(v4\)/)).toHaveTextContent("select the guest by name and choose Read")
  expect(screen.getByText(/Guests see a static view/)).toBeTruthy()
  expect(screen.getByText(/A link alone doesn’t grant access/)).toBeTruthy()
  expect(screen.queryByText(/this app is interactive/i)).toBeNull()
})

it("distinguishes workspace access from sharing a version of a private App", () => {
  renderDialog(item({ kind: "project", projectBacked: true, private: true, sharedVersion: null }))
  expect(screen.getByText(/owner must share a version/)).toHaveTextContent("Guests can’t access private apps.")
  expect(screen.queryByText(/select the guest by name/)).toBeNull()
})

it.each([
  { kind: "slides" }, { kind: "design" }, { kind: "project", designSystem: true },
] as const)("keeps the existing Share dialog for $kind outside Apps", over => {
  renderDialog(item({ projectBacked: true, ...over }))
  expect(screen.getByText("Only people in this workspace. No public links.")).toBeTruthy()
  expect(screen.queryByText(/interactive apps/)).toBeNull()
})

it.each([
  { kind: "slides" }, { kind: "design" }, { kind: "project", designSystem: true },
] as const)("says which version of $kind readers see, and that without one they see nothing", over => {
  const { unmount } = renderDialog(item({ projectBacked: true, ownedByMe: true, sharedVersion: 2, ...over }))
  expect(screen.getByText("Readers see only the shared version (v2).")).toBeTruthy()
  unmount()
  renderDialog(item({ projectBacked: true, ownedByMe: true, sharedVersion: null, ...over }))
  expect(screen.getByText("No version is shared yet, so readers can’t open it. Share one in Version history.")).toBeTruthy()
})

it("sends a named workspace member’s Read grant for an App without granting workspace access", async () => {
  flags.mock = false
  serve([])
  renderDialog(item({ kind: "project", projectBacked: true, sharedVersion: 4 }))
  await within(list()).findByText("You")
  const person = screen.getByRole("combobox", { name: "Share with" })
  const level = screen.getByRole("combobox", { name: "Level" })
  fireEvent.change(person, { target: { value: within(person).getByRole("option", { name: "Ada Lovelace" }).getAttribute("value") } })
  fireEvent.change(level, { target: { value: within(level).getByRole("option", { name: "Read" }).getAttribute("value") } })
  await waitFor(() => expect(screen.getByRole("button", { name: "Share" })).toBeEnabled())
  fireEvent.click(screen.getByRole("button", { name: "Share" }))
  await waitFor(() => expect(flags.fetch.mock.calls.filter(([, init]) => init?.method === "PUT").map(([, init]) => JSON.parse(init.body)))
    .toEqual([{ subject_type: "user", subject: "u2", level: "read" }]))
})

it("lists the shared version's attached files before a person is added", async () => {
  let answer: (value: Response) => void = () => {}
  flags.fetch.mockImplementation(() => new Promise<Response>(resolve => { answer = resolve }))
  renderDialog(item({ kind: "project", projectBacked: true, pageId: "p1", sharedVersion: 2 }))
  await within(list()).findByText("Everyone in this workspace")
  expect(flags.fetch).not.toHaveBeenCalled()
  fireEvent.change(screen.getByRole("combobox", { name: "Share with" }), { target: { value: "user:u2" } })
  expect(screen.getByRole("button", { name: "Share" })).toBeDisabled()
  expect(flags.fetch.mock.calls[0][0]).toBe("/api/v1/pages/%40p1/artifact?workspace_id=ws1&version=2")
  await act(async () => answer(Response.json({ manifest: { version: 2, entrypoint: "index.html", files: [{ path: "index.html", media_type: "text/html", content: "<h1>x</h1>" }] }, attached_files: [{ path: "plan.pdf", sha256: "a".repeat(64), size: 5, media_type: "application/pdf", inline: true }] })))
  expect(await screen.findByText("Includes 1 attached file")).toBeInTheDocument()
  expect(screen.getByText(/entire source of v2/)).toBeInTheDocument()
  expect(screen.getByRole("button", { name: "Share" })).toBeEnabled()
})

it("does not say workspace only of an App that clients can open", async () => {
  const app = item({ kind: "project", projectBacked: true, pageId: "p1", sharedVersion: 2 })
  clients.people = { clients: [{ state: "revoked" }] }
  renderDialog(app)
  expect(screen.getByText("Workspace only. A link alone doesn’t grant access.")).toBeInTheDocument()
  cleanup()
  clients.people = { clients: [{ state: "active" }] }
  renderDialog(app)
  expect(screen.getByText("People in this workspace, and clients with their own link.")).toBeInTheDocument()
  cleanup()
  anyone.state = "on"
  renderDialog(app)
  expect(screen.getByText("Public. Anyone with the link can see this App.")).toBeInTheDocument()
  anyone.state = "off"
  clients.people = undefined
})

it("asks nothing about attached files for a Design, which has none", async () => {
  renderDialog(item({ kind: "design", projectBacked: true, pageId: "p1", sharedVersion: 2 }))
  await within(list()).findByText("Everyone in this workspace")
  fireEvent.change(screen.getByRole("combobox", { name: "Share with" }), { target: { value: "user:u2" } })
  expect(screen.getByRole("button", { name: "Share" })).toBeEnabled()
  expect(flags.fetch).not.toHaveBeenCalled()
})

it("never shows the server's own text when the access list cannot be read", async () => {
  flags.mock = false
  flags.fetch.mockImplementation(async () => new Response(JSON.stringify({ error: "page \"brief\" not found" }), { status: 404 }))
  renderDialog()
  expect(await screen.findByText("This artifact isn't available to you for sharing. Ask its owner.")).toBeInTheDocument()
  expect(screen.queryByText(/not found/)).toBeNull()
})

it("keeps a late answer of a finished test out of the next one's store", async () => {
  const late = mockSharingApi("ws1").access(item({ private: true }))
  const write = mockSharingApi("ws1").revoke(item(), "workspace", "")
  await new Promise(resolve => setTimeout(resolve, 20))
  resetSharingMock(); localStorage.clear()
  const next = mockSharingApi("ws1").access(item())
  await Promise.all([late, write])
  expect((await next).map(entry => entry.subjectType)).toEqual(["user", "workspace"])
  expect(localStorage.getItem("artifacts-sharing-mock:ws1")).toBeNull()
})

it("offers only Read for a shared version and resets a previous Edit selection", async () => {
  flags.mock = false
  serve([])
  renderDialog(item({ projectBacked: true, native: false }))
  await within(list()).findByText("You")
  const person = screen.getByLabelText("Share with")
  const level = screen.getByLabelText("Level") as HTMLSelectElement
  fireEvent.change(person, { target: { value: "user:u2" } })
  fireEvent.change(level, { target: { value: "write" } })
  fireEvent.change(person, { target: { value: "user:u3" } })
  expect([...level.options].map(o => o.value)).toEqual(["read"])
  expect(screen.getByText("This person can only view the shared version.")).toBeTruthy()
})

it("blocks a recipient with no usable level", async () => {
  flags.mock = false
  flags.fetch.mockImplementation(async (url: string) => Response.json(url.includes("/grants") ? { grants: [], recipient_levels: { u3: [] } } : { subjects: [OWNER] }))
  renderDialog()
  await within(list()).findByText("You")
  fireEvent.change(screen.getByLabelText("Share with"), { target: { value: "user:u3" } })
  expect(screen.getByText("You can’t share this document with this person.")).toBeTruthy()
  expect((screen.getByRole("button", { name: "Share" }) as HTMLButtonElement).disabled).toBe(true)
})

it("requests levels only for the selected person when there is no bulk directory", async () => {
  flags.mock = false
  flags.fetch.mockImplementation(async (url: string) => Response.json(url.includes("recipient_id=u3")
    ? { grants: [], recipient_levels: { u3: ["read"] } } : { grants: [], subjects: [OWNER] }))
  renderDialog()
  await within(list()).findByText("You")
  expect(flags.fetch.mock.calls.some(([url]) => url.includes("recipient_id="))).toBe(false)
  fireEvent.change(screen.getByLabelText("Share with"), { target: { value: "user:u3" } })
  expect(await screen.findByText("This person can only view the shared version.")).toBeVisible()
  expect([...(screen.getByLabelText("Level") as HTMLSelectElement).options].map(o => o.value)).toEqual(["read"])
})

it.each(["revoked", "changed", "conflict"])("keeps the original direct levels when access is %s", async scenario => {
  flags.mock = false
  const direct = (level: string) => ({ subject_type: "user", subject: "ada@example.test", subject_id: "u2", level, live: true })
  const grants = [direct("write"), direct("comment"), direct("produce")]
  const replaceElsewhere = () => grants.splice(0, 2, ...(scenario === "revoked" ? [] : [direct("comment")]))
  serve(grants, () => {
    if (scenario === "conflict") replaceElsewhere()
    return Response.json({ error: "changed" }, { status: 409 })
  })
  renderDialog()
  await within(list()).findByText("ada@example.test")
  if (scenario !== "conflict") replaceElsewhere()
  fireEvent.change(within(row("ada@example.test")).getByRole("combobox"), { target: { value: "read" } })
  expect((await screen.findByRole("alert")).textContent).toMatch(/access changed/i)
  const puts = flags.fetch.mock.calls.filter(([, init]) => init?.method === "PUT")
  expect(puts).toHaveLength(scenario === "conflict" ? 1 : 0)
  if (puts.length) expect(JSON.parse(puts[0][1].body).replace_levels).toEqual(["write", "comment"])
  await waitFor(() => {
    if (scenario === "revoked") expect(within(list()).queryByText("ada@example.test")).toBeNull()
    else expect((within(row("ada@example.test")).getByRole("combobox") as HTMLSelectElement).value).toBe("comment")
  })
})

it("clears a conflicting selection and waits for a new choice after refreshing", async () => {
  flags.mock = false
  const direct = { subject_type: "user", subject: "ada@example.test", subject_id: "u2", level: "write", live: true }
  let attempts = 0
  serve([direct, { ...direct, level: "produce" }], () => {
    if (++attempts === 1) {
      direct.level = "comment"
      return Response.json({ error: "changed" }, { status: 409 })
    }
    direct.level = "read"
    return undefined
  })
  renderDialog()
  await within(list()).findByText(direct.subject)
  const picker = screen.getByLabelText("Share with") as HTMLSelectElement
  const submit = screen.getByRole("button", { name: "Share" }) as HTMLButtonElement
  const choose = () => fireEvent.change(picker, { target: { value: "user:u2" } })
  choose()
  fireEvent.click(submit)
  await screen.findByRole("alert")
  await waitFor(() => expect((within(row(direct.subject)).getByRole("combobox") as HTMLSelectElement).value).toBe("comment"))
  expect(picker.value).toBe("")
  expect(submit.disabled).toBe(true)
  expect(attempts).toBe(1)
  choose()
  fireEvent.click(submit)
  await waitFor(() => expect((within(row(direct.subject)).getByRole("combobox") as HTMLSelectElement).value).toBe("read"))
  expect(flags.fetch.mock.calls.filter(([, init]) => init?.method === "PUT").map(([, init]) => JSON.parse(init.body).replace_levels)).toEqual([["write"], ["comment"]])
})

it("waits for the initial access snapshot before accepting a selection", async () => {
  flags.mock = false
  let release!: () => void
  const pending = new Promise<void>(resolve => { release = resolve })
  flags.fetch.mockImplementation(async (url: string) => {
    await pending
    return Response.json(url.includes("/grants") ? { grants: [] } : { subjects: [OWNER] })
  })
  renderDialog()
  const picker = screen.getByLabelText("Share with") as HTMLSelectElement
  expect(picker.disabled).toBe(true)
  release()
  await waitFor(() => expect(picker.disabled).toBe(false))
})
