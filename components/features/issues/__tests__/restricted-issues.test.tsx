import { afterEach, describe, expect, it, vi } from "vitest"
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { RestrictedIssues, sharedSearchRetrySeconds } from "../restricted-issues"

const fetchMock = vi.hoisted(() => vi.fn())
const identity = vi.hoisted(() => ({ user: "guest", workspace: "w" }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: fetchMock }))
vi.mock("@/hooks/use-workspace", () => ({ useWorkspace: () => ({ workspaceId: identity.workspace, workspace: { name: "Workspace" } }) }))
vi.mock("@/hooks/use-auth", () => ({ useSession: () => ({ data: { user: { id: identity.user } } }), useSessionSafe: () => ({ data: null }) }))
vi.mock("@/hooks/use-access-mode", () => ({ useRestrictedSurfaces: () => ["issues", "account_security"] }))
afterEach(() => { cleanup(); fetchMock.mockReset(); identity.user = "guest"; identity.workspace = "w" })
const row = { id: "issue-1", identifier: "CLIENT-1", title: "Shared issue", status: "TODO", project_id: "project-1", project_name: "Client project", can_read: true, can_contribute: false }
const project = { id: "project-1", name: "Client project", can_contribute: true, intake_ready: true }
const response = (data: unknown, status = 200) => new Response(JSON.stringify(data), { status })
/** With the staleTime of the application (components/providers.tsx): a list that was just read is not read again. */
function show(identifier?: string) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: 30_000 }, mutations: { retry: false } } })
  const view = render(<QueryClientProvider client={client}><RestrictedIssues identifier={identifier} /></QueryClientProvider>)
  return { client, rerender: () => view.rerender(<QueryClientProvider client={client}><RestrictedIssues identifier={identifier} /></QueryClientProvider>) }
}

it("submits a literal search from the first page and can clear the filter", async () => {
  fetchMock.mockImplementation(async (path: string) => {
    if (path.includes("restricted-issue-projects")) return response([])
    const params = new URL(path, "http://fixture.test").searchParams
    if (params.get("q")) return response([{ ...row, title: "Matched request" }])
    if (params.get("offset") === "100") return response([{ ...row, title: "Second page" }])
    return response(Array.from({ length: 100 }, (_, index) => ({ ...row, id: `row-${index}`, title: `Row ${index}` })))
  })
  show()
  await screen.findByRole("link", { name: "Row 0" })
  fireEvent.click(screen.getByRole("button", { name: "Next" }))
  await screen.findByRole("link", { name: "Second page" })
  fireEvent.change(screen.getByLabelText("Search shared issues"), { target: { value: "CLIENT & %_" } })
  expect(fetchMock.mock.calls.some(([path]) => new URL(path, "http://fixture.test").searchParams.has("q"))).toBe(false)
  fireEvent.click(screen.getByRole("button", { name: "Search" }))
  await screen.findByRole("link", { name: "Matched request" })
  const searched = fetchMock.mock.calls.map(([path]) => new URL(path, "http://fixture.test")).find(url => url.searchParams.has("q"))!
  expect(searched.searchParams.get("q")).toBe("CLIENT & %_")
  expect(searched.searchParams.get("offset")).toBe("0")
  expect(screen.queryByRole("link", { name: "Second page" })).toBeNull()
  fireEvent.click(screen.getByRole("button", { name: "Clear search" }))
  await screen.findByRole("link", { name: "Row 0" })
  expect(screen.getByLabelText("Search shared issues")).toHaveValue("")
})

it("does not present an empty search as an access denial", async () => {
  fetchMock.mockImplementation(async () => response([]))
  show()
  fireEvent.change(screen.getByLabelText("Search shared issues"), { target: { value: "missing" } })
  fireEvent.click(screen.getByRole("button", { name: "Search" }))
  await screen.findByText(/No matching shared issues/)
  expect(screen.queryByText("No issues shared here")).toBeNull()
})

it("keeps an unsubmitted new issue draft when searching the catalog", async () => {
  fetchMock.mockImplementation(async (path: string) => response(path.includes("restricted-issue-projects") ? [project] : path.includes("q=") ? [] : [row]))
  show()
  fireEvent.click(await screen.findByText("New issue"))
  fireEvent.change(screen.getByLabelText("Project", { exact: true }), { target: { value: "project-1" } })
  fireEvent.change(screen.getByLabelText("Title", { exact: true }), { target: { value: "Keep my request" } })
  fireEvent.change(screen.getByLabelText("Description", { exact: true }), { target: { value: "Keep my brief" } })
  fireEvent.change(screen.getByLabelText("Search shared issues"), { target: { value: "another request" } })
  fireEvent.click(screen.getByRole("button", { name: "Search" }))
  await screen.findByText(/No matching shared issues/)
  expect(screen.getByLabelText("Title", { exact: true })).toHaveValue("Keep my request")
  expect(screen.getByLabelText("Description", { exact: true })).toHaveValue("Keep my brief")
  expect(screen.getByLabelText("Project", { exact: true })).toHaveValue("project-1")
  expect(fetchMock.mock.calls.some(([, init]) => init?.method === "POST")).toBe(false)
})

it("confirms a created issue even when it does not match the current search", async () => {
  fetchMock.mockImplementation(async (path: string, init?: RequestInit) => init?.method === "POST" ? response(row, 201) : response(path.includes("restricted-issue-projects") ? [project] : []))
  show()
  fireEvent.click(await screen.findByText("New issue"))
  fireEvent.change(screen.getByLabelText("Project", { exact: true }), { target: { value: "project-1" } })
  fireEvent.change(screen.getByLabelText("Title", { exact: true }), { target: { value: "Shared issue" } })
  fireEvent.change(screen.getByLabelText("Search shared issues"), { target: { value: "Unrelated filter" } })
  fireEvent.click(screen.getByRole("button", { name: "Search" }))
  await screen.findByText(/No matching shared issues/)
  fireEvent.click(screen.getByRole("button", { name: "Create issue" }))
  await screen.findByText("Created CLIENT-1.")
  expect(screen.getByRole("link", { name: "Open CLIENT-1" })).toHaveAttribute("href", "/issues/CLIENT-1")
  expect(screen.getByLabelText("Search shared issues")).toHaveValue("Unrelated filter")
  expect(screen.getByLabelText("Title", { exact: true })).toHaveValue("")
})

it.each([{ id: "partial" }, { ...row, project_id: "foreign-project", project_name: "FOREIGN_PROJECT_METADATA" }])("retains an uncertain creation draft and reuses its operation key on retry", async invalid => {
  let malformed = true
  fetchMock.mockImplementation(async (path: string, init?: RequestInit) => init?.method === "POST" ? response(malformed ? invalid : row, 201) : response(path.includes("restricted-issue-projects") ? [project] : []))
  show()
  fireEvent.click(await screen.findByText("New issue"))
  fireEvent.change(screen.getByLabelText("Project", { exact: true }), { target: { value: "project-1" } })
  fireEvent.change(screen.getByLabelText("Title", { exact: true }), { target: { value: "Uncertain request" } })
  fireEvent.click(screen.getByRole("button", { name: "Create issue" }))
  await screen.findByText(/Could not confirm the created issue/)
  expect(screen.getByLabelText("Title", { exact: true })).toHaveValue("Uncertain request")
  expect(screen.queryByText("FOREIGN_PROJECT_METADATA")).toBeNull()
  expect(screen.queryByRole("link", { name: /^Open CLIENT/ })).toBeNull()
  malformed = false
  fireEvent.click(screen.getByRole("button", { name: "Create issue" }))
  await screen.findByText("Created CLIENT-1.")
  const writes = fetchMock.mock.calls.filter(([, init]) => init?.method === "POST")
  expect(writes).toHaveLength(2)
  expect(new Headers(writes[0][1].headers).get("Idempotency-Key")).toBe(new Headers(writes[1][1].headers).get("Idempotency-Key"))
})

it("does not offer a created-issue link when the response denies reading", async () => {
  fetchMock.mockImplementation(async (path: string, init?: RequestInit) => init?.method === "POST" ? response({ ...row, can_read: false }, 201) : response(path.includes("restricted-issue-projects") ? [project] : []))
  show()
  fireEvent.click(await screen.findByText("New issue"))
  fireEvent.change(screen.getByLabelText("Project", { exact: true }), { target: { value: "project-1" } })
  fireEvent.change(screen.getByLabelText("Title", { exact: true }), { target: { value: "Shared issue" } })
  fireEvent.click(screen.getByRole("button", { name: "Create issue" }))
  await screen.findByText("Created CLIENT-1.")
  expect(screen.queryByRole("link", { name: "Open CLIENT-1" })).toBeNull()
})

it("does not retain another account or workspace's search input", async () => {
  fetchMock.mockImplementation(async (path: string) => response(path.includes("restricted-issue-projects") ? [] : [row]))
  const { rerender } = show()
  await screen.findByRole("link", { name: "Shared issue" })
  fireEvent.change(screen.getByLabelText("Search shared issues"), { target: { value: "Client confidential term" } })
  fireEvent.click(screen.getByRole("button", { name: "Search" }))
  await waitFor(() => expect(fetchMock.mock.calls.some(([path]) => path.includes("q="))).toBe(true))
  identity.user = "second-guest"
  identity.workspace = "other-workspace"
  rerender()
  expect(screen.getByLabelText("Search shared issues")).toHaveValue("")
  await waitFor(() => expect(fetchMock.mock.calls.some(([path]) => path === "/api/v1/workspaces/other-workspace/restricted-issues?limit=100&offset=0")).toBe(true))
})

it("does not show old search results when a different search fails", async () => {
  fetchMock.mockImplementation(async (path: string) => path.includes("restricted-issue-projects") ? response([]) : path.includes("q=") ? response({}, 503) : response([row]))
  show()
  await screen.findByRole("link", { name: "Shared issue" })
  fireEvent.change(screen.getByLabelText("Search shared issues"), { target: { value: "another filter" } })
  fireEvent.click(screen.getByRole("button", { name: "Search" }))
  await screen.findByRole("alert")
  expect(screen.queryByRole("link", { name: "Shared issue" })).toBeNull()
})
it("uses filtered projections and clears data on a rejected refresh", async () => {
  let refused = false
  fetchMock.mockImplementation(async (path: string) => path.includes("restricted-issue-projects") ? response([]) : refused ? response({}, 404) : response([row]))
  show()
  await screen.findByRole("link", { name: "Shared issue" })
  expect(fetchMock.mock.calls[0][0]).toBe("/api/v1/workspaces/w/restricted-issues?limit=100&offset=0")
  refused = true
  fireEvent.click(screen.getByRole("button", { name: "Refresh" }))
  await screen.findByText("Issues unavailable")
  expect(screen.queryByText(/this is not about your access/)).toBeNull()
  expect(screen.getByText(/Your workspace administrator decides/)).toBeInTheDocument()
  expect(screen.queryByRole("link", { name: "Shared issue" })).toBeNull()
})
it("does not offer details without project read access", async () => {
  fetchMock.mockImplementation(async (path: string) => response(path.includes("restricted-issue-projects") ? [] : [{ ...row, can_read: false }]))
  show()
  await screen.findByRole("heading", { name: "Shared issue" })
  expect(screen.queryByRole("link", { name: "Shared issue" })).toBeNull()
  expect(screen.queryByText("New issue")).toBeNull()
})
it("reads the requested issue and its dedicated shared thread without mutation controls", async () => {
  fetchMock.mockImplementation(async (path: string) => response(path.endsWith("/comments") ? [{ id: "c", body: "Explicit staff reply", author: "Workspace member", created_at: "2026-10-14T00:00:00Z" }] : { ...row, description: "Current project brief" }))
  show("CLIENT-1")
  await screen.findByText("Current project brief")
  await screen.findByText("Explicit staff reply")
  expect(fetchMock.mock.calls.map(([path]) => path)).toEqual(["/api/v1/workspaces/w/restricted-issues/CLIENT-1", "/api/v1/workspaces/w/restricted-issues/issue-1/comments"])
  expect(screen.queryByRole("textbox")).toBeNull()
  expect(screen.queryByRole("button", { name: /save|delete|start|post|move/i })).toBeNull()
})
it("keeps a rejected creation draft and posts only to its selected project", async () => {
  let fail = true
  fetchMock.mockImplementation(async (path: string, init?: RequestInit) => {
    if (init?.method === "POST") return fail ? response({ error: "Project intake changed" }, 409) : response({ ...row, title: "New request" }, 201)
    return response(path.includes("restricted-issue-projects") ? [project] : [])
  })
  show()
  fireEvent.click(await screen.findByText("New issue"))
  fireEvent.change(screen.getByLabelText("Project", { exact: true }), { target: { value: "project-1" } })
  fireEvent.change(screen.getByLabelText("Title", { exact: true }), { target: { value: "New request" } })
  fireEvent.change(screen.getByLabelText("Description", { exact: true }), { target: { value: "Preserved client draft" } })
  fireEvent.click(screen.getByRole("button", { name: "Create issue" }))
  await screen.findByText("Project intake changed")
  expect(screen.getByLabelText("Title", { exact: true })).toHaveValue("New request")
  expect(screen.getByLabelText("Description", { exact: true })).toHaveValue("Preserved client draft")
  const writes = fetchMock.mock.calls.filter(([, init]) => init?.method === "POST")
  expect(writes).toHaveLength(1)
  expect(JSON.parse(String(writes[0][1].body))).toEqual({ project_id: "project-1", title: "New request", description: "Preserved client draft" })
  fail = false
  fireEvent.click(screen.getByRole("button", { name: "Create issue" }))
  await waitFor(() => expect(screen.getByLabelText("Title", { exact: true })).toHaveValue(""))
})
it("explains missing intake without offering a request the server will reject", async () => {
  fetchMock.mockImplementation(async (path: string) => response(path.includes("restricted-issue-projects") ? [{ ...project, intake_ready: false }] : []))
  show()
  fireEvent.click(await screen.findByText("New issue"))
  fireEvent.change(screen.getByLabelText("Project", { exact: true }), { target: { value: "project-1" } })
  fireEvent.change(screen.getByLabelText("Title", { exact: true }), { target: { value: "Request" } })
  expect(screen.getByText(/configure this project’s issue intake crew/)).toBeInTheDocument()
  expect(screen.getByRole("button", { name: "Create issue" })).toBeDisabled()
})
it("gates contribution controls and keeps a refused shared comment draft", async () => {
  fetchMock.mockImplementation(async (path: string, init?: RequestInit) => init?.method === "POST" ? response({}, 404) : response(path.endsWith("/comments") ? [] : { ...row, can_contribute: true }))
  show("CLIENT-1")
  const input = await screen.findByLabelText("Comment shared with this project")
  fireEvent.change(input, { target: { value: "Preserve this question" } })
  fireEvent.click(screen.getByRole("button", { name: "Post comment" }))
  await screen.findByText(/Your project access changed/)
  expect(input).toHaveValue("Preserve this question")
  expect(screen.getByRole("button", { name: "Move to Backlog" })).toBeInTheDocument()
  expect(screen.queryByRole("button", { name: /delete|start|run/i })).toBeNull()
})

it("keeps a Guest draft with its original audience after a project move", async () => {
  let current={...row,can_contribute:true}
  fetchMock.mockImplementation(async (path:string,init?:RequestInit)=>response(path.endsWith("/comments")?[]:current))
  const {client}=show("CLIENT-1")
  const input=await screen.findByLabelText("Comment shared with this project")
  fireEvent.change(input,{target:{value:"Client one draft"}})
  current={...current,project_id:"p2",project_name:"Second client"}
  await act(async()=>{await client.invalidateQueries({queryKey:["restricted-issues"]})})
  await waitFor(()=>expect(screen.getByRole("button",{name:"Post comment"})).toBeDisabled())
  expect(input).toHaveValue("Client one draft")
  expect(screen.getByRole("alert")).toHaveTextContent("project changed")
})

it("preserves a comment draft through a transient issue refresh failure", async () => {
  let failed=false
  fetchMock.mockImplementation(async (path:string)=>path.endsWith("/comments")?response([]):failed?response({},503):response({...row,can_contribute:true}))
  const {client}=show("CLIENT-1")
  const input=await screen.findByLabelText("Comment shared with this project")
  fireEvent.change(input,{target:{value:"Keep this draft after polling"}})
  failed=true
  await act(async()=>{await client.invalidateQueries({queryKey:["restricted-issues"]})})
  await screen.findByText(/current view and drafts are kept/)
  expect(input).toHaveValue("Keep this draft after polling")
  expect(screen.getByRole("button",{name:"Post comment"})).toBeDisabled()
  failed=false
  await act(async()=>{await client.invalidateQueries({queryKey:["restricted-issues"]})})
  await waitFor(()=>expect(screen.getByRole("button",{name:"Post comment"})).toBeEnabled())
  expect(input).toHaveValue("Keep this draft after polling")
})

it("hides a shared detail and thread when background refresh refuses access", async () => {
  let refused=false
  fetchMock.mockImplementation(async(path:string)=>refused?response({},403):response(path.endsWith("/comments")?[{id:"c",body:"OLD_THREAD_CANARY",author:"You",created_at:"2026-10-15T00:00:00Z"}]:{...row,can_contribute:true}))
  const {client}=show("CLIENT-1")
  await screen.findByText("OLD_THREAD_CANARY")
  refused=true
  await act(async()=>{await client.invalidateQueries({queryKey:["restricted-issues"]})})
  await waitFor(()=>expect(screen.queryByText("OLD_THREAD_CANARY")).toBeNull())
  expect(screen.queryByLabelText("Comment shared with this project")).toBeNull()
})

it("retries an uncertain submission with the same operation key and resets after success", async () => {
  let fail=true
  fetchMock.mockImplementation(async(path:string,init?:RequestInit)=>{
    if(init?.method==="POST") { if(fail) throw new Error("Connection interrupted"); return response({...row,title:"New request"},201) }
    return response(path.includes("restricted-issue-projects")?[project]:[])
  })
  show()
  fireEvent.click(await screen.findByText("New issue"))
  fireEvent.change(screen.getByLabelText("Project",{exact:true}),{target:{value:"project-1"}})
  fireEvent.change(screen.getByLabelText("Title",{exact:true}),{target:{value:"Same request"}})
  fireEvent.click(screen.getByRole("button",{name:"Create issue"}))
  await screen.findByText("Connection interrupted")
  fail=false
  fireEvent.click(screen.getByRole("button",{name:"Create issue"}))
  await waitFor(()=>expect(screen.getByLabelText("Title",{exact:true})).toHaveValue(""))
  fireEvent.change(screen.getByLabelText("Title",{exact:true}),{target:{value:"Same request"}})
  fireEvent.click(screen.getByRole("button",{name:"Create issue"}))
  await waitFor(()=>expect(screen.getByLabelText("Title",{exact:true})).toHaveValue(""))
  const writes=fetchMock.mock.calls.filter(([,init])=>init?.method==="POST")
  const keys=writes.map(([,init])=>new Headers(init.headers).get("Idempotency-Key"))
  expect(keys).toHaveLength(3)
  expect(keys[0]).toMatch(/^[0-9a-f-]{36}$/)
  expect(keys[1]).toBe(keys[0])
  expect(keys[2]).not.toBe(keys[0])
})

it("keeps the current view and draft while a search budget pauses polling", async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true })
  try {
    let limited = false
    let recovered = false
    fetchMock.mockImplementation(async (path: string) => {
      if (path.includes("restricted-issue-projects")) return response([])
      if (limited && !recovered) return new Response(JSON.stringify({ error: "Shared issue searches are temporarily limited. Try again in 30s." }), { status: 429, headers: { "Retry-After": "30" } })
      return response([{ ...row, title: recovered ? "Recovered issue" : "Shared issue" }])
    })
    show()
    await screen.findByRole("link", { name: "Shared issue" })
    fireEvent.change(screen.getByLabelText("Search shared issues"), { target: { value: "Keep this draft" } })
    limited = true
    fireEvent.click(screen.getByRole("button", { name: "Refresh" }))
    await screen.findByText(/Shared issue searches are temporarily limited/)
    expect(screen.getByRole("link", { name: "Shared issue" })).toBeInTheDocument()
    expect(screen.getByLabelText("Search shared issues")).toHaveValue("Keep this draft")
    expect(screen.getByRole("button", { name: "Search" })).toBeDisabled()
    expect(screen.getByRole("button", { name: "Refresh" })).toBeDisabled()
    expect(screen.queryByText("Issues unavailable")).toBeNull()
    const before = fetchMock.mock.calls.filter(([path]) => path.includes("restricted-issues?")).length
    await act(async () => { await vi.advanceTimersByTimeAsync(15_000) })
    expect(fetchMock.mock.calls.filter(([path]) => path.includes("restricted-issues?")).length).toBe(before)
    recovered = true
    await act(async () => { await vi.advanceTimersByTimeAsync(16_000) })
    expect(await screen.findByRole("link", { name: "Recovered issue" })).toBeInTheDocument()
    expect(screen.getByRole("button", { name: "Search" })).not.toBeDisabled()
  } finally { vi.useRealTimers() }
})

it("bounds finite search Retry-After seconds", () => {
  for (const [raw, expected] of [["3", 3], ["0", 1], ["999999", 3600], ["Infinity", 60], ["-1", 60], ["2.5", 60], [null, 60]] as const) expect(sharedSearchRetrySeconds(raw)).toBe(expected)
})

it("clears rate cooldown and cached results when the account or workspace changes", async () => {
  let limited = false
  fetchMock.mockImplementation(async (path: string) => {
    if (path.includes("restricted-issue-projects")) return response([])
    if (identity.user === "other") return response([{ ...row, id: "other-issue", title: "Other audience" }])
    if (limited) return new Response("{}", { status: 429, headers: { "Retry-After": "60" } })
    return response([row])
  })
  const view = show()
  await screen.findByRole("link", { name: "Shared issue" })
  fireEvent.change(screen.getByLabelText("Search shared issues"), { target: { value: "Private draft" } })
  limited = true
  fireEvent.click(screen.getByRole("button", { name: "Refresh" }))
  await screen.findByText(/Shared issue searches are temporarily limited/)
  identity.user = "other"
  identity.workspace = "other-ws"
  view.rerender()
  expect(screen.queryByRole("link", { name: "Shared issue" })).toBeNull()
  await screen.findByRole("link", { name: "Other audience" })
  expect(screen.getByLabelText("Search shared issues")).toHaveValue("")
  expect(screen.getByRole("button", { name: "Search" })).not.toBeDisabled()
  expect(screen.queryByText(/Shared issue searches are temporarily limited/)).toBeNull()
})

it("keeps the last successful results when a new search query is limited", async () => {
  fetchMock.mockImplementation(async (path: string) => {
    if (path.includes("restricted-issue-projects")) return response([])
    if (new URL(path, "http://fixture.test").searchParams.has("q")) return new Response("{}", { status: 429, headers: { "Retry-After": "30" } })
    return response([row])
  })
  show()
  await screen.findByRole("link", { name: "Shared issue" })
  fireEvent.change(screen.getByLabelText("Search shared issues"), { target: { value: "new query" } })
  fireEvent.click(screen.getByRole("button", { name: "Search" }))
  await screen.findByText(/Shared issue searches are temporarily limited/)
  expect(screen.getByRole("link", { name: "Shared issue" })).toBeInTheDocument()
  expect(screen.getByLabelText("Search shared issues")).toHaveValue("new query")
})

for (const status of [401, 403, 404]) {
  for (const changeQuery of [false, true]) {
    it(`does not revive a denied projection after ${status} then 429 (${changeQuery ? "new query" : "same query"})`, async () => {
      let phase: "success" | "denied" | "limited" | "recovered" = "success"
      fetchMock.mockImplementation(async (path: string) => {
        if (path.includes("restricted-issue-projects")) return response([])
        if (phase === "denied") return response({}, status)
        if (phase === "limited") return new Response("{}", { status: 429, headers: { "Retry-After": "1" } })
        return response([{ ...row, title: phase === "recovered" ? "Fresh authorized issue" : "Shared issue" }])
      })
      show()
      await screen.findByRole("link", { name: "Shared issue" })
      phase = "denied"
      fireEvent.click(screen.getByRole("button", { name: "Refresh" }))
      await screen.findByText("Issues unavailable")
      expect(screen.queryByRole("link", { name: "Shared issue" })).toBeNull()
      phase = "limited"
      if (changeQuery) {
        fireEvent.change(screen.getByLabelText("Search shared issues"), { target: { value: "another query" } })
        fireEvent.click(screen.getByRole("button", { name: "Search" }))
      } else fireEvent.click(screen.getByRole("button", { name: "Refresh" }))
      await screen.findByText(/Shared issue searches are temporarily limited/)
      expect(screen.queryByRole("link", { name: "Shared issue" })).toBeNull()
      phase = "recovered"
      await screen.findByRole("link", { name: "Fresh authorized issue" }, { timeout: 3000 })
      expect(screen.queryByRole("link", { name: "Shared issue" })).toBeNull()
    })
  }
}

/** Answers each list by its search and offset, and counts how often it was read. */
function lists(answer: (key: string) => Response | Promise<Response>) {
  const reads: string[] = []
  fetchMock.mockImplementation(async (path: string) => {
    if (path.includes("restricted-issue-projects")) return response([])
    const params = new URL(path, "http://fixture.test").searchParams
    const key = `${params.get("q") ?? ""}@${params.get("offset")}`
    reads.push(key)
    return answer(key)
  })
  return reads
}
const named = (title: string) => ({ ...row, id: title, title })
const link = (name: string) => screen.queryByRole("link", { name })
function search(value: string) {
  fireEvent.change(screen.getByLabelText("Search shared issues"), { target: { value } })
  fireEvent.click(screen.getByRole("button", { name: "Search" }))
}
const clearSearch = () => fireEvent.click(screen.getByRole("button", { name: "Clear search" }))
const tooMany = () => new Response("{}", { status: 429, headers: { "Retry-After": "60" } })

it("shows the issues again at once when a search without a result is cleared", async () => {
  const reads = lists(key => response(key === "@0" ? [named("Shared issue")] : []))
  show()
  await screen.findByRole("link", { name: "Shared issue" })
  search("missing")
  await screen.findByText(/No matching shared issues/)
  clearSearch()
  expect(link("Shared issue")).toBeInTheDocument()
  expect(screen.queryByText("No issues shared here")).toBeNull()
  expect(reads).toEqual(["@0", "missing@0"])
})

it("does not say that nothing is shared while the list is still being read", async () => {
  let list = 0
  lists(key => key === "missing@0" ? response([]) : list++ ? new Promise<Response>(() => {}) : response([named("Shared issue")]))
  const { client } = show()
  await screen.findByRole("link", { name: "Shared issue" })
  search("missing")
  await screen.findByText(/No matching shared issues/)
  client.removeQueries({ type: "inactive" })
  clearSearch()
  expect(await screen.findByText("Loading shared issues…")).toBeInTheDocument()
  expect(screen.queryByText("No issues shared here")).toBeNull()
})

it("keeps the list that was shown last while a new search is being read", async () => {
  lists(key => key === "slow@0" ? new Promise<Response>(() => {}) : response([named("Shared issue")]))
  show()
  await screen.findByRole("link", { name: "Shared issue" })
  search("slow")
  expect(await screen.findByText("Loading shared issues…")).toBeInTheDocument()
  expect(link("Shared issue")).toBeInTheDocument()
})

it("shows the results of the search that is chosen when going from A to B and back to A", async () => {
  const reads = lists(key => response(key === "a@0" ? [named("Issue A")] : key === "b@0" ? [named("Issue B")] : []))
  show()
  search("a"); await screen.findByRole("link", { name: "Issue A" })
  search("b"); await screen.findByRole("link", { name: "Issue B" })
  search("a")
  expect(link("Issue A")).toBeInTheDocument(); expect(link("Issue B")).toBeNull()
  expect(reads.filter(key => key !== "@0")).toEqual(["a@0", "b@0"])
})

it("shows the first page again after Next and Previous", async () => {
  const reads = lists(key => response(key === "@0" ? Array.from({ length: 100 }, (_, index) => named(`Row ${index}`)) : [named("Second page")]))
  show()
  await screen.findByRole("link", { name: "Row 0" })
  fireEvent.click(screen.getByRole("button", { name: "Next" }))
  await screen.findByRole("link", { name: "Second page" })
  expect(link("Row 0")).toBeNull()
  fireEvent.click(screen.getByRole("button", { name: "Previous" }))
  expect(link("Row 0")).toBeInTheDocument(); expect(link("Second page")).toBeNull()
  expect(screen.getByRole("button", { name: "Next" })).toBeEnabled()
  expect(reads).toEqual(["@0", "@100"])
})

for (const status of [401, 403, 404]) for (const then of [429, 500, 0]) {
  it(`does not bring back a list read before access was refused (${status}, then ${then || "no answer"})`, async () => {
    let refused = false
    const reads = lists(key => {
      if (key === "b@0") { refused = true; return response({}, status) }
      if (!refused) return response([named("Issue A")])
      if (!then) throw new TypeError("Failed to fetch")
      return then === 429 ? tooMany() : response({}, then)
    })
    show()
    search("a"); await screen.findByRole("link", { name: "Issue A" })
    search("b"); await screen.findByText("Issues unavailable")
    expect(link("Issue A")).toBeNull()
    const before = reads.length
    search("a")
    expect(link("Issue A")).toBeNull()
    await waitFor(() => expect(reads.length).toBe(before + 1))
    await screen.findByText(then === 429 ? /temporarily limited/ : "Issues unavailable")
    expect(link("Issue A")).toBeNull()
  })
}

it("reads a refused list again before it shows a name, also after another list was allowed", async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true })
  try {
    let refused = false, back: (value: Response) => void = () => {}
    lists(key => key !== "a@0" ? response([named("Issue B")]) : refused ? new Promise<Response>(resolve => { back = resolve }) : response([named("Issue A")]))
    show()
    search("a"); await screen.findByRole("link", { name: "Issue A" })
    refused = true
    await act(async () => { await vi.advanceTimersByTimeAsync(15_000) })
    await act(async () => back(response({}, 403)))
    await screen.findByText("Issues unavailable"); expect(link("Issue A")).toBeNull()
    search("b"); await screen.findByRole("link", { name: "Issue B" })
    search("a")
    expect(link("Issue A")).toBeNull(); expect(screen.queryByText("Issues unavailable")).toBeNull()
    await act(async () => back(response([named("Issue A now")])))
    expect(await screen.findByRole("link", { name: "Issue A now" })).toBeInTheDocument()
  } finally { vi.useRealTimers() }
})

it("keeps the list that was shown last when searches are limited, also one shown again without reading it", async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true })
  try {
    let limited = false
    lists(key => limited ? tooMany() : response([named(key === "a@0" ? "Issue A" : key === "b@0" ? "Issue B" : "Shared issue")]))
    show()
    await screen.findByRole("link", { name: "Shared issue" })
    search("a"); await screen.findByRole("link", { name: "Issue A" })
    search("b"); await screen.findByRole("link", { name: "Issue B" })
    search("a"); expect(link("Issue A")).toBeInTheDocument()
    limited = true
    search("c"); await screen.findByText(/temporarily limited/)
    expect(link("Issue A")).toBeInTheDocument(); expect(link("Issue B")).toBeNull()
  } finally { vi.useRealTimers() }
})

it("keeps a list shown again without reading it when its next refresh is limited", async () => {
  let limited = false
  lists(key => limited ? tooMany() : response([named(key === "a@0" ? "Issue A" : "Issue B")]))
  show()
  search("a"); await screen.findByRole("link", { name: "Issue A" })
  search("b"); await screen.findByRole("link", { name: "Issue B" })
  search("a"); limited = true
  fireEvent.click(screen.getByRole("button", { name: "Refresh" }))
  await screen.findByText(/temporarily limited/)
  expect(link("Issue A")).toBeInTheDocument(); expect(link("Issue B")).toBeNull()
})

/** Leaves the page and comes back to it, in the same application and well within its staleTime. */
function visits(identifier?: string) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: 30_000 }, mutations: { retry: false } } })
  const page = (open: boolean) => <QueryClientProvider client={client}>{open && <RestrictedIssues identifier={identifier} />}</QueryClientProvider>
  const view = render(page(true))
  return { client, leave: () => view.rerender(page(false)), comeBack: () => view.rerender(page(true)) }
}

for (const identifier of [undefined, "CLIENT-1"]) describe(identifier ? "coming back to a shared issue" : "coming back to the shared issues", () => {
  const at = "2026-12-28T09:00:00Z"
  /** The server answers with `now` from the moment the page is opened again. */
  async function returned() {
    let back = false, reads = 0, answer: (now: Response | Error) => void = () => {}
    const waiting: (() => void)[] = []
    fetchMock.mockImplementation(async (path: string) => {
      if (path.includes("restricted-issue-projects")) return response([{ ...project, name: back ? "Project now" : "Old project" }])
      if (path.endsWith("/comments")) return response([{ id: "comment", body: back ? "Comment now" : "Old comment", author: "Ann", created_at: at }])
      if (!back) { const old = { ...row, title: "Old name" }; return response(identifier ? old : [old]) }
      reads++
      const now = await new Promise<Response | Error>(resolve => { answer = resolve; for (const done of waiting.splice(0)) done() })
      if (now instanceof Error) throw now
      return now
    })
    const page = visits(identifier)
    await screen.findByText("Old name"); if (identifier) await screen.findByText("Old comment"); else await screen.findByText("Old project")
    page.leave(); back = true
    const asked = new Promise<void>(resolve => waiting.push(resolve))
    page.comeBack()
    const nothingOld = () => { for (const old of ["Old name", "Old comment", "Old project"]) expect(screen.queryByText(old)).toBeNull() }
    nothingOld()
    await act(async () => { await asked })
    nothingOld(); expect(reads).toBe(1); expect(screen.getByText("Loading shared issues…")).toBeInTheDocument(); expect(screen.queryByText("No issues shared here")).toBeNull()
    return { ...page, nothingOld, answer: (now: Response | Error) => act(async () => answer(now)) }
  }

  it("asks the server and shows only what it answers now", async () => {
    const page = await returned()
    const now = { ...row, title: "Name now" }
    await page.answer(response(identifier ? now : [now]))
    expect(await screen.findByText("Name now")).toBeInTheDocument(); page.nothingOld()
    if (identifier) expect(await screen.findByText("Comment now")).toBeInTheDocument()
    page.nothingOld()
  })
  it.each([["401", () => response({}, 401)], ["403", () => response({}, 403)], ["404", () => response({}, 404)], ["429", tooMany], ["500", () => response({}, 500)], ["no answer", () => new TypeError("Failed to fetch")]] as const)("shows no old name after %s", async (_, now) => {
    const page = await returned()
    await page.answer(now())
    await screen.findByText(now === tooMany && !identifier ? /temporarily limited/ : "Issues unavailable")
    page.nothingOld()
  })
  it("keeps nothing it read once it is left", async () => {
    const page = await returned()
    page.leave()
    await waitFor(() => expect(page.client.getQueryCache().getAll().filter(query => String(query.queryKey[0]).startsWith("restricted-issue"))).toEqual([]))
  })
})

it("does not show the comments again that were read before they were refused", async () => {
  let status = 200
  fetchMock.mockImplementation(async (path: string) => path.endsWith("/comments") ? status === 200 ? response([{ id: "c", body: "Old comment", author: "Ann", created_at: "2026-12-28T09:00:00Z" }]) : response({}, status) : response(row))
  const { client } = show("CLIENT-1")
  await screen.findByText("Old comment")
  for (status of [403, 500]) {
    await act(async () => { await client.invalidateQueries({ queryKey: ["restricted-issue-comments"] }) })
    expect(await screen.findByText(/Shared comments are unavailable/)).toBeInTheDocument(); expect(screen.queryByText("Old comment")).toBeNull()
  }
})

it("does not show the comments again that were read before the issue was refused", async () => {
  let status = 200, slow = false
  fetchMock.mockImplementation(async (path: string) => path.endsWith("/comments") ? slow ? new Promise<Response>(() => {}) : response([{ id: "c", body: "Old comment", author: "Ann", created_at: "2026-12-28T09:00:00Z" }]) : status === 200 ? response(row) : response({}, status))
  const { client } = show("CLIENT-1")
  await screen.findByText("Old comment")
  const again = () => act(async () => { await client.invalidateQueries({ queryKey: ["restricted-issues"] }) })
  status = 403; await again(); await screen.findByText("Issues unavailable")
  status = 200; slow = true; await again()
  expect(await screen.findByText("Loading shared comments…")).toBeInTheDocument(); expect(screen.queryByText("Old comment")).toBeNull()
})

it("does not show the projects again that were read before they were refused", async () => {
  let status = 200
  fetchMock.mockImplementation(async (path: string) => path.includes("restricted-issue-projects") ? status === 200 ? response([project]) : response({}, status) : response([row]))
  const { client } = show()
  await screen.findByText("New issue")
  for (status of [403, 429, 500]) {
    await act(async () => { await client.invalidateQueries({ queryKey: ["restricted-issue-projects"] }) })
    // The page is drawn again after the answer.
    await act(() => new Promise(resolve => setTimeout(resolve, 20)))
    expect(client.getQueryCache().findAll({ queryKey: ["restricted-issue-projects"] })[0].state.error).toMatchObject({ status })
    expect(screen.queryByText("New issue")).toBeNull()
  }
})

it("shows a project's new name in the choice and on the issues as soon as it is saved", async () => {
  let name = "Client project"
  const details = () => ({ id: "project-1", name, description: "", version: (name === "Client project" ? "a" : "b").repeat(64), can_manage: true })
  const reads = { projects: 0, issues: 0 }
  fetchMock.mockImplementation(async (path: string, init?: RequestInit) => {
    if (init?.method === "PUT") { name = JSON.parse(String(init.body)).name; return response(details()) }
    if (path.includes("restricted-issue-projects")) { reads.projects++; return response([{ ...project, name, can_manage: true }]) }
    if (path.endsWith("/restricted-projects/project-1")) return response(details())
    if (path.includes("/restricted-projects/")) return response([])
    reads.issues++; return response([{ ...row, project_name: name }])
  })
  show()
  await screen.findByRole("link", { name: "Shared issue" })
  const choice = await screen.findByLabelText("Shared project")
  fireEvent.change(choice, { target: { value: "project-1" } })
  fireEvent.change(await screen.findByLabelText("Project name"), { target: { value: "Renamed project" } })
  const before = { ...reads }
  await waitFor(() => expect(screen.getByRole("button", { name: "Save project details" })).toBeEnabled())
  fireEvent.click(screen.getByRole("button", { name: "Save project details" }))
  await waitFor(() => expect(within(choice).getByRole("option", { name: "Renamed project" })).toBeInTheDocument())
  await waitFor(() => expect(screen.queryAllByText(/Client project/)).toEqual([]))
  expect(within(screen.getByRole("article")).getByText(/Renamed project/)).toBeInTheDocument()
  expect(reads).toEqual({ projects: before.projects + 1, issues: before.issues + 1 })
})
