// UI lifecycle tests use a cipher seam; real browser tests cover encryption/admission.
vi.mock("@/lib/local-draft-seal", () => ({
 createLocalDraftCipher: async () => ({ seal: async (text:string) => text, open: async (text:string) => text, close() {} }),
 forgetLocalDraftPage() {}, isSealedLocalDraft: () => true, LocalDraftReadRevoked: class extends Error {},
}))
import React from "react"
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { setArtifactDraftStore } from "@/lib/artifact-drafts"
const state = vi.hoisted(() => ({ user: "owner", save: vi.fn(), comment: vi.fn(), dispatch: vi.fn(), data: { page_id:"demo", can_write: true, can_comment: false, can_share: true, can_restore: true, can_send_to_agent: true, latest_version: 2, shared_version: 1, manifest: { version: 2, entrypoint: "index.html", files: [{ path: "index.html", content: "<h1>Hello</h1>", media_type: "text/html" }, { path: "details.html", content: "<h1>Details</h1>", media_type: "text/html" }] }, versions: [{ version: 2 }, { version: 1 }], quota: { used_bytes: 10, limit_bytes: 100, warning: false }, comments: [] }, restore: vi.fn(), share: vi.fn() }))
vi.mock("@/hooks/use-artifact-agent-dispatch", () => ({ useArtifactAgentDispatch: () => ({ dispatch: state.dispatch, ready: false }) }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: state.user } } }) }))
vi.mock("@/hooks/use-artifact-project", () => ({ useArtifactProject: () => ({ query: { data: state.data }, restore: { mutate: state.restore }, share: { mutate: state.share }, comment: { mutate: state.comment }, save: { mutate: state.save } }) }))
vi.mock("@/components/features/chat/artifact-context/viewer/artifact-slides-preview", () => ({ ArtifactSlidesPreview: ({selectMode,onSelect}:{selectMode:boolean;onSelect:(value:{selector:string;quote:string})=>void}) => <div>Typed Page Slides<button disabled={!selectMode} onClick={() => onSelect({selector:"#typed",quote:"Typed heading"})}>Pick typed element</button></div> }))
vi.mock("@/components/features/chat/artifact-context/viewer/artifact-dashboard-preview", () => ({ ArtifactDashboardPreview: ({selectMode,onSelect}:{selectMode:boolean;onSelect:(value:{selector:string;quote:string})=>void}) => <button disabled={!selectMode} onClick={() => onSelect({selector:"#typed",quote:"Typed heading"})}>Pick typed element</button> }))
import { INTERACTIVE_REQUEST } from "@/lib/pages/interactive-artifact"
import { apiFetch } from "@/lib/api-fetch"
vi.mock("@/lib/api-fetch", async original => ({ ...await original<typeof import("@/lib/api-fetch")>(), apiFetch: vi.fn() }))
import { ArtifactProject } from "../artifact-project"
// Durable draft storage: a put lands on "disk" only when released (strict IndexedDB commit).
const disk = new Map<string,string>()
const held: (() => void)[] = []
let hold = false
const release = () => { for (const done of held.splice(0)) done() }
const row = (human:string, kind:string) => JSON.stringify([human, kind, "w", "demo"])
beforeEach(() => {
 disk.clear(); held.length = 0; hold = false
 setArtifactDraftStore({
  capture: async () => [], removeCaptured: async rows => { for(const row of rows) disk.delete(JSON.stringify(row.row)) },
  get: async key => disk.get(JSON.stringify(key)),
  migrate: async (key, expected, text, _revision, current) => {
   if (disk.get(JSON.stringify(key)) !== expected?.text || !current()) return false
   disk.set(JSON.stringify(key), text)
   return true
  },
  put: (key, text) => new Promise<void>(resolve => { const done = () => { disk.set(JSON.stringify(key), text); resolve() }; if (hold) held.push(done); else done() }),
  delete: async key => { disk.delete(JSON.stringify(key)) },
  purge: async () => { disk.clear() },
 })
})
// Edit source is enabled once the kept source draft has been read.
async function editSource() {
 await waitFor(() => expect(screen.getByRole("button",{name:"Edit source"})).toBeEnabled())
 fireEvent.click(screen.getByRole("button",{name:"Edit source"}))
}
afterEach(() => { cleanup(); vi.clearAllMocks(); state.data.can_write = true; state.user = "owner"; localStorage.clear(); setArtifactDraftStore(undefined) })
it.each([[true, "Version 1 · was shared", "Open the version that was shared: 1"], [false, "Version 1 · shared", "Open shared version 1"]])("names the version marked as shared by whether the snapshot is private: %s", (isPrivate, option, link) => {
 const previous = state.data
 state.data = { ...previous, private_audience: isPrivate } as typeof previous
 try {
  render(<ArtifactProject workspaceId="w" slug="demo" />)
  expect(screen.getByRole("link", { name: link })).toBeInTheDocument()
  expect(screen.getByRole("option", { name: option })).toBeInTheDocument()
 } finally { state.data = previous }
})
it("switches screens, restores with the latest base and shares only the selected version", async () => {
 vi.mocked(apiFetch).mockImplementation(async url => String(url).includes("/artifact/share?")
  ? Response.json({ ends_private: true, version: 1, latest_version: 2, subjects: [{ subject_type: "user", label: "Ada", sees: "shared", can_edit: false, can_comment: false, via_folder: false }], withheld_crews: false, withheld_can_edit: false, folder_agents: "none", public_links: [], client_links: [], keep_public_links: false, keep_client_links: false, review_token: "list-1" })
  : Response.json({ manifest: { version: 1, entrypoint: "index.html", files: [{ path: "index.html", media_type: "text/html", content: "<h1>x</h1>" }] }, attached_files: [{ path: "photos/team.jpg", sha256: "a".repeat(64), size: 2048, media_type: "image/jpeg", inline: true }] }))
 render(<QueryClientProvider client={new QueryClient()}><ArtifactProject workspaceId="w" slug="demo" /></QueryClientProvider>)
 fireEvent.click(screen.getByRole("button", { name: "details.html" }))
 expect(screen.getByRole("button", { name: "details.html" })).toHaveAttribute("data-variant", "secondary")
 fireEvent.change(screen.getByLabelText("Version"), { target: { value: "1" } })
 fireEvent.click(screen.getByRole("button", { name: "Restore version 1" }))
 expect(state.restore).toHaveBeenCalledWith({ version: 1, base_version: 2 }, expect.objectContaining({ onSuccess: expect.any(Function) }))
 fireEvent.click(screen.getByRole("button", { name: "Share version 1" }))
 expect(await screen.findByText("Includes 1 attached file")).toBeInTheDocument()
 expect(vi.mocked(apiFetch).mock.calls.map(call => call[0])).toEqual(["/api/v1/pages/%40demo/artifact?workspace_id=w&version=1", "/api/v1/pages/%40demo/artifact/share?workspace_id=w"])
 expect(await screen.findByText("Ada")).toBeInTheDocument()
 expect(state.share).not.toHaveBeenCalled()
 await waitFor(() => expect(screen.getByRole("button", { name: "Share v1" })).toBeEnabled())
 fireEvent.click(screen.getByRole("button", { name: "Share v1" }))
 expect(state.share.mock.calls.map(call => call[0])).toEqual([{ version: 1, base_version: 2, confirm: true, review_token: "list-1" }])
})
it("previews an App exactly as it opens: its own body, photo and file link, with nothing of ours added", () => {
 const previous = state.data
 const file = (path: string, media_type: string) => ({ path, media_type, sha256: "a".repeat(64), size: 9, inline: true })
 state.data = Object.assign({}, previous, { attached_files: [file("photos/team.jpg", "image/jpeg"), file("docs/plan.pdf", "application/pdf")], manifest: { ...previous.manifest, files: [
  { path: "index.html", media_type: "text/html", content: '<body class="shop" style="margin:0"><h1 id="title">Shop</h1><img src="photos/team.jpg" alt="Team"><a href="docs/plan.pdf">Plan</a></body>' }] } })
 try {
  render(<ArtifactProject workspaceId="w" slug="demo" />)
  const shown = new DOMParser().parseFromString(screen.getByTitle("Artifact preview").getAttribute("srcdoc")!, "text/html")
  expect(shown.body).toHaveClass("shop")
  expect(shown.body).toHaveAttribute("style", "margin:0")
  expect(shown.querySelector("#title")).toHaveTextContent("Shop")
  expect(shown.querySelector("style")).toBeNull()
  // The attached-files bridge is there, so photos load and file links open. Its marks need a real browser (artifact-version-files.browser.test.ts).
  expect(shown.documentElement.innerHTML).toContain("crewship-artifact-file-open")
 } finally { state.data = previous }
})
it("keeps all write controls unavailable to a reader", async () => {
 state.data.can_write = false
 render(<ArtifactProject workspaceId="w" slug="demo" />)
 expect(screen.queryByRole("button", { name: /Restore version/ })).toBeNull()
 expect(screen.queryByRole("button", { name: /Share version/ })).toBeNull()
 expect(screen.queryByRole("button", { name: "Send to agent" })).toBeNull()
 expect(screen.getByText("Read only")).toBeTruthy()
 expect(screen.queryByRole("button", {name:"Select an element"})).toBeNull()
 expect(screen.queryByRole("textbox")).toBeNull()
})

it("never moves an unsent draft into another user browser scope", async () => {
 const view=render(<ArtifactProject workspaceId="w" slug="demo" />)
 await waitFor(()=>expect(screen.getByLabelText("Comment for agent")).not.toBeDisabled()); fireEvent.change(screen.getByLabelText("Comment for agent"),{target:{value:"Owner private draft"}})
 await waitFor(() => expect(disk.get(row("owner","artifact-comment"))).toBe("Owner private draft"))
 state.user="reader"
 view.rerender(<ArtifactProject workspaceId="w" slug="demo" />)
 expect(screen.getByLabelText("Comment for agent")).toHaveValue("")
 await act(async () => {})
 expect(screen.getByLabelText("Comment for agent")).toHaveValue("")
 expect(disk.has(row("reader","artifact-comment"))).toBe(false)
 view.unmount()
 state.user="owner"
 render(<ArtifactProject workspaceId="w" slug="demo" />)
 await waitFor(() => expect(screen.getByLabelText("Comment for agent")).toHaveValue("Owner private draft"))
})

it("retains 500 Unicode codepoints in a normalized selected quote sent to the agent", async () => {
 render(<ArtifactProject workspaceId="w" slug="demo" />)
 fireEvent.click(screen.getByRole("button", { name: "Select an element" }))
 const frame = screen.getByTitle("Artifact preview") as HTMLIFrameElement
 const quote = "  \ufeffŽluťoučký\u0085  kůň\u00a0pěl\nďábelské\tódy  " + "🙂".repeat(520)
 fireEvent(window, new MessageEvent("message", { origin: "null", source: frame.contentWindow, data: { type: "crewship-artifact-select", selector: "#artifact-unicode-quote", quote } }))
 await waitFor(()=>expect(screen.getByLabelText("Comment for agent")).not.toBeDisabled()); fireEvent.change(screen.getByLabelText("Comment for agent"), { target: { value: "Uprav nadpis" } })
 fireEvent.click(screen.getByRole("button", { name: "Send to agent" }))
 const expected = Array.from("\ufeffŽluťoučký kůň pěl ďábelské ódy " + "🙂".repeat(520)).slice(0,500).join("")
 expect(state.comment.mock.calls[0][0].quote).toBe(expected)
 expect(state.comment.mock.calls[0][0].send_to_agent).toBe(true)
})

it.each([["slides", "typed"], [undefined, "unsupported"]] as const)("keeps the Pages Slides route safe with kind %s", async (kind, mode) => {
 const previous = state.data
 state.data = Object.assign({}, previous, { artifact_kind: kind, page_id: "page", manifest: { ...previous.manifest, files: [...previous.manifest.files, { path: "deck.json", media_type: "application/json", content: '{}' }] } })
 try {
  render(<ArtifactProject workspaceId="w" slug="demo" />)
  expect(screen.getByText(mode === "typed" ? "Typed Page Slides" : "This Slides format is unsupported.")).toBeInTheDocument()
  expect(screen.queryByTitle("Artifact preview")).toBeNull()
 } finally { state.data = previous; vi.unstubAllEnvs() }
})

function selectAnchor() {
 fireEvent.click(screen.getByRole("button", { name: "Select an element" }))
 const frame = screen.getByTitle("Artifact preview") as HTMLIFrameElement
 fireEvent(window, new MessageEvent("message", { origin: "null", source: frame.contentWindow, data: { type: "crewship-artifact-select", selector: "#shared", quote: "Shared heading" } }))
}
function sharedCommenter() {
 state.data = { ...state.data, can_write: false, can_comment: true, manifest: { ...state.data.manifest, version: 1 }, versions: [{version: 1}] }
}
it("allows a pinned shared commenter to select and post feedback without agent execution", async () => {
 const previous = state.data
 try {
  sharedCommenter()
  state.data = Object.assign({}, state.data, {origin:{chat_id:"owner-chat",agent_id:"owner-agent"}})
  render(<ArtifactProject workspaceId="w" slug="demo" />)
  selectAnchor()
  await waitFor(()=>expect(screen.getByLabelText("Comment")).not.toBeDisabled()); fireEvent.change(screen.getByLabelText("Comment"), {target:{value:"Shared feedback"}})
  fireEvent.click(screen.getByRole("button", {name:"Post comment"}))
  expect(state.comment).toHaveBeenCalledWith({version:1,path:"index.html",selector:"#shared",quote:"Shared heading",text:"Shared feedback",send_to_agent:false},expect.anything())
  expect(screen.queryByRole("button",{name:/Restore version|Share version|Send to agent/})).toBeNull()
  await act(async () => { await state.comment.mock.calls[0][1].onSuccess({id:"comment",version:1}) })
  expect(state.dispatch).not.toHaveBeenCalled()
 } finally { state.data = previous }
})
it("rejects commenter selection outside the shared pin", async () => {
 const previous = state.data
 try {
  state.data = {...state.data, can_write:false, can_comment:true}
  render(<ArtifactProject workspaceId="w" slug="demo" />)
  expect(screen.queryByRole("button",{name:"Select an element"})).toBeNull()
  expect(screen.queryByRole("textbox")).toBeNull()
 } finally { state.data = previous }
})
it.each(["revoke","user","workspace","slug"])("retires selected comment anchors on %s while preserving the scoped draft", async change => {
 const previous = state.data
 try {
  sharedCommenter()
  const view=render(<ArtifactProject workspaceId="w" slug="demo" />)
  selectAnchor()
  await waitFor(()=>expect(screen.getByLabelText("Comment")).not.toBeDisabled()); fireEvent.change(screen.getByLabelText("Comment"),{target:{value:"Keep this feedback"}})
  if(change==="revoke")state.data={...state.data,can_comment:false}
  if(change==="user")state.user="other"
  view.rerender(<ArtifactProject workspaceId={change==="workspace"?"other":"w"} slug={change==="slug"?"other":"demo"} />)
  const post=screen.queryByRole("button",{name:"Post comment"})
  if(post) { expect(post).toBeDisabled(); fireEvent.click(post) }
  expect(state.comment).not.toHaveBeenCalled()
  if(change==="revoke") {
   state.data={...state.data,can_comment:true}
   view.rerender(<ArtifactProject workspaceId="w" slug="demo" />)
   expect(screen.getByLabelText("Comment")).toHaveValue("Keep this feedback")
   expect(screen.getByRole("button",{name:"Post comment"})).toBeDisabled()
  }
 } finally { state.data=previous }
})

it.each(["slides","dashboard"])("allows shared Comment selection in the typed %s preview", async kind => {
 const previous=state.data
 try {
  sharedCommenter()
  state.data=Object.assign({},state.data,{artifact_kind:kind==="slides"?"slides":undefined,manifest:{...state.data.manifest,files:[...state.data.manifest.files,{path:kind==="slides"?"deck.json":"dashboard.json",media_type:"application/json",content:"{}"}]}})
  render(<ArtifactProject workspaceId="w" slug="demo" />)
  expect(screen.getByRole("button",{name:"Pick typed element"})).toBeDisabled()
  fireEvent.click(screen.getByRole("button",{name:"Select an element"}))
  fireEvent.click(screen.getByRole("button",{name:"Pick typed element"}))
  await waitFor(()=>expect(screen.getByLabelText("Comment")).not.toBeDisabled()); fireEvent.change(screen.getByLabelText("Comment"),{target:{value:"Typed feedback"}})
  fireEvent.click(screen.getByRole("button",{name:"Post comment"}))
  expect(state.comment.mock.calls[0][0]).toMatchObject({version:1,selector:"#typed",send_to_agent:false})
 } finally { state.data=previous; vi.unstubAllEnvs() }
})

it.each(["user","workspace","slug","revoke","new-input"])("ignores an old comment success after %s", async change => {
 const previous=state.data
 try {
  sharedCommenter()
  const view=render(<ArtifactProject workspaceId="w" slug="demo" />)
  selectAnchor()
  await waitFor(()=>expect(screen.getByLabelText("Comment")).not.toBeDisabled()); fireEvent.change(screen.getByLabelText("Comment"),{target:{value:"Submitted feedback"}})
  fireEvent.click(screen.getByRole("button",{name:"Post comment"}))
  const success=state.comment.mock.calls[0][1].onSuccess
  if(change==="user")state.user="new-user"
  if(change==="revoke") {
   state.data={...state.data,can_comment:false}
   view.rerender(<ArtifactProject workspaceId="w" slug="demo" />)
   state.data={...state.data,can_comment:true}
  }
  view.rerender(<ArtifactProject workspaceId={change==="workspace"?"next":"w"} slug={change==="slug"?"next":"demo"} />)
  await waitFor(()=>expect(screen.getByLabelText("Comment")).not.toBeDisabled()); fireEvent.change(screen.getByLabelText("Comment"),{target:{value:"Newer feedback"}})
  await act(async()=>{await success({id:"old",version:1})})
  expect(screen.getByLabelText("Comment")).toHaveValue("Newer feedback")
  if(change==="new-input")expect(screen.getByRole("button",{name:"Post comment"})).toBeEnabled()
  expect(state.dispatch).not.toHaveBeenCalled()
 }finally{state.data=previous}
})
it("retires an owner submission before its success can dispatch after downgrade to Comment", async () => {
 const previous=state.data
 try {
  state.data=Object.assign({},state.data,{origin:{chat_id:"owner-chat",agent_id:"owner-agent"}})
  const view=render(<ArtifactProject workspaceId="w" slug="demo" />)
  selectAnchor()
  await waitFor(()=>expect(screen.getByLabelText("Comment for agent")).not.toBeDisabled()); fireEvent.change(screen.getByLabelText("Comment for agent"),{target:{value:"Owner feedback"}})
  fireEvent.click(screen.getByRole("button",{name:"Send to agent"}))
  const success=state.comment.mock.calls[0][1].onSuccess
  sharedCommenter()
  view.rerender(<ArtifactProject workspaceId="w" slug="demo" />)
  await waitFor(()=>expect(screen.getByLabelText("Comment")).not.toBeDisabled()); fireEvent.change(screen.getByLabelText("Comment"),{target:{value:"Commenter feedback"}})
  await act(async()=>{await success({id:"owner-old",version:2})})
  expect(state.dispatch).not.toHaveBeenCalled()
  expect(screen.getByLabelText("Comment")).toHaveValue("Commenter feedback")
 }finally{state.data=previous}
})

it("lets an editor save a whole manifest while withholding owner controls", async () => {
 const previous=state.data
 try {
  state.data={...state.data,can_share:false,can_restore:false,can_send_to_agent:false}
  render(<ArtifactProject workspaceId="w" slug="demo" />)
  expect(screen.queryByRole("button",{name:/Restore version|Share version|Send to agent/})).toBeNull()
  await editSource()
  fireEvent.change(screen.getByLabelText("Source file"),{target:{value:"<h1>Edited by human</h1>"}})
  fireEvent.click(screen.getByRole("button",{name:"Save project"}))
  expect(state.save).toHaveBeenCalledWith({base_version:2,entrypoint:"index.html",files:[{path:"index.html",media_type:"text/html",content:"<h1>Edited by human</h1>"},previous.manifest.files[1]]},expect.anything())
 } finally {state.data=previous}
})
it("keeps the preview and the source draft when history quota is full",async()=>{
 render(<ArtifactProject workspaceId="w" slug="demo" />)
 await editSource()
 fireEvent.change(screen.getByLabelText("Source file"),{target:{value:"Work kept at full quota"}})
 fireEvent.click(screen.getByRole("button",{name:"Save project"}))
 await act(async()=>state.save.mock.calls[0][1].onError(Object.assign(Error("Project history quota is full."),{status:413})))
 expect(screen.getByTitle("Artifact preview")).toBeInTheDocument()
 expect(screen.getByLabelText("Source file")).toHaveValue("Work kept at full quota")
 expect(screen.getByRole("alert")).toHaveTextContent("quota is full")
})

it("keeps a conflicting source draft and requires an explicit retry",async()=>{
 render(<ArtifactProject workspaceId="w" slug="demo" />)
 await editSource()
 fireEvent.change(screen.getByLabelText("Source file"),{target:{value:"Private source draft"}})
 fireEvent.click(screen.getByRole("button",{name:"Save project"}))
 await act(async()=>state.save.mock.calls[0][1].onError(Object.assign(Error("Changed"),{status:409})))
 expect(screen.getByLabelText("Source file")).toHaveValue("Private source draft")
 expect(state.save).toHaveBeenCalledOnce()
})
it("never carries source drafts across identities or accepts an old save after A to B to A",async()=>{
 const view=render(<ArtifactProject workspaceId="w" slug="demo" />)
 await editSource()
 fireEvent.change(screen.getByLabelText("Source file"),{target:{value:"A private draft"}})
 fireEvent.click(screen.getByRole("button",{name:"Save project"}))
 const success=state.save.mock.calls[0][1].onSuccess
 state.user="B";view.rerender(<ArtifactProject workspaceId="w" slug="demo" />)
 expect(screen.queryByLabelText("Source file")).toBeNull()
 state.user="owner";view.rerender(<ArtifactProject workspaceId="w" slug="demo" />)
 // A's unsaved draft is kept in this browser and offered back, never edited over.
 fireEvent.click(await screen.findByRole("button",{name:"Restore source draft"}))
 fireEvent.change(screen.getByLabelText("Source file"),{target:{value:"New A draft"}})
 await act(async()=>success({version:3}))
 expect(screen.getByLabelText("Source file")).toHaveValue("New A draft")
})
it("keeps the original CAS base when a background refetch finds a newer manifest",async()=>{
 const previous=state.data
 try {
  const view=render(<ArtifactProject workspaceId="w" slug="demo" />)
  await editSource()
  fireEvent.change(screen.getByLabelText("Source file"),{target:{value:"Keep version two draft"}})
  state.data={...state.data,latest_version:3,manifest:{...state.data.manifest,version:3}}
  view.rerender(<ArtifactProject workspaceId="w" slug="demo" />)
  fireEvent.click(screen.getByRole("button",{name:"Save project"}))
  expect(state.save.mock.calls[0][0].base_version).toBe(2)
  expect(state.save.mock.calls[0][0].files[0].content).toBe("Keep version two draft")
 }finally{state.data=previous}
})
it("removes the private iframe after a refused source save",async()=>{
 render(<ArtifactProject workspaceId="w" slug="demo" />)
 await editSource()
 fireEvent.change(screen.getByLabelText("Source file"),{target:{value:"Private draft"}})
 fireEvent.click(screen.getByRole("button",{name:"Save project"}))
 await act(async()=>state.save.mock.calls[0][1].onError(Object.assign(Error("Revoked"),{status:403})))
 expect(screen.queryByTitle("Artifact preview")).toBeNull()
 expect(screen.getByLabelText("Source file")).toHaveValue("Private draft")
})

it("offers an unsaved source draft back after the browser was killed, once its strict write committed, and forgets it after save",async()=>{
 hold=true
 const first=render(<ArtifactProject workspaceId="w" slug="demo" />)
 await editSource()
 fireEvent.change(screen.getByLabelText("Source file"),{target:{value:"Typed before the crash"}})
 await waitFor(() => expect(held.length).toBeGreaterThan(0))
 // Nothing is on disk until the durable commit completes; localStorage is not used.
 expect(disk.has(row("owner","artifact-source"))).toBe(false)
 await waitFor(() => { release(); expect(disk.get(row("owner","artifact-source"))).toContain("Typed before the crash") })
 expect(localStorage.setItem).not.toHaveBeenCalled()
 hold=false
 first.unmount()
 render(<ArtifactProject workspaceId="w" slug="demo" />)
 fireEvent.click(await screen.findByRole("button",{name:"Restore source draft"}))
 expect(screen.getByLabelText("Source file")).toHaveValue("Typed before the crash")
 fireEvent.click(screen.getByRole("button",{name:"Save project"}))
 await act(async()=>state.save.mock.calls[0][1].onSuccess({version:3}))
 await waitFor(() => expect(disk.has(row("owner","artifact-source"))).toBe(false))
})

it("offers a source draft kept in localStorage by an older build and moves it into durable storage",async()=>{
 const legacy=JSON.stringify({path:"index.html",body:{base_version:2,entrypoint:"index.html",files:[{path:"index.html",media_type:"text/html",content:"Legacy draft"}]}})
 vi.mocked(localStorage.getItem).mockImplementation(key => key==="artifact-source:owner:w:demo" ? legacy : null)
 render(<ArtifactProject workspaceId="w" slug="demo" />)
 fireEvent.click(await screen.findByRole("button",{name:"Restore source draft"}))
 expect(screen.getByLabelText("Source file")).toHaveValue("Legacy draft")
 await waitFor(() => expect(localStorage.removeItem).toHaveBeenCalledWith("artifact-source:owner:w:demo"))
 expect(JSON.parse(disk.get(row("owner","artifact-source"))!).body.files[0].content).toBe("Legacy draft")
 vi.mocked(localStorage.getItem).mockReset().mockReturnValue(null)
})

const keptSource=(content:string)=>JSON.stringify({path:"index.html",body:{base_version:2,entrypoint:"index.html",files:[{path:"index.html",media_type:"text/html",content}]}})
it("never replaces a crash-recovery source draft when the person starts a fresh edit",async()=>{
 disk.set(row("owner","artifact-source"),keptSource("Recovered after crash"))
 render(<ArtifactProject workspaceId="w" slug="demo" />)
 await screen.findByRole("button",{name:"Restore source draft"})
 // Only Restore or Discard are offered while a kept draft waits; Edit source would overwrite it.
 expect(screen.queryByRole("button",{name:"Edit source"})).toBeNull()
 fireEvent.click(screen.getByRole("button",{name:"Discard it"}))
 await editSource()
 expect(screen.getByLabelText("Source file")).toHaveValue("<h1>Hello</h1>")
})
it("does not let Edit source write over a kept draft that is still being read",async()=>{
 disk.set(row("owner","artifact-source"),keptSource("Recovered after crash"))
 render(<ArtifactProject workspaceId="w" slug="demo" />)
 const edit=screen.queryByRole("button",{name:"Edit source"})
 if(edit)fireEvent.click(edit)
 await screen.findByRole("button",{name:"Restore source draft"})
 await act(async()=>{})
 expect(JSON.parse(disk.get(row("owner","artifact-source"))!).body.files[0].content).toBe("Recovered after crash")
})
it("keeps the durable copy of source edits typed after a save was submitted",async()=>{
 render(<ArtifactProject workspaceId="w" slug="demo" />)
 await editSource()
 fireEvent.change(screen.getByLabelText("Source file"),{target:{value:"Submitted"}})
 fireEvent.click(screen.getByRole("button",{name:"Save project"}))
 fireEvent.change(screen.getByLabelText("Source file"),{target:{value:"Submitted, then typed more"}})
 await waitFor(()=>expect(disk.get(row("owner","artifact-source"))).toContain("then typed more"))
 await act(async()=>state.save.mock.calls[0][1].onSuccess({version:3}))
 await act(async()=>{})
 expect(screen.getByLabelText("Source file")).toHaveValue("Submitted, then typed more")
 expect(disk.get(row("owner","artifact-source"))).toContain("then typed more")
})
it("never deletes a stored comment draft when reading it fails",async()=>{
 disk.set(row("owner","artifact-comment"),"Unsent private comment")
 setArtifactDraftStore({
  capture: async () => [], removeCaptured: async rows => { for(const row of rows) disk.delete(JSON.stringify(row.row)) },
  get: async () => { throw new Error("IndexedDB open timed out") },
  put: async (key, text) => { disk.set(JSON.stringify(key), text) },
  delete: async key => { disk.delete(JSON.stringify(key)) },
  purge: async () => { disk.clear() },
 })
 render(<ArtifactProject workspaceId="w" slug="demo" />)
 await screen.findByText("Browser storage unavailable. Copy your draft before leaving.")
 await act(async()=>{})
 expect(disk.get(row("owner","artifact-comment"))).toBe("Unsent private comment")
})

// Codex #4690 B3: a slug is not a Page identity. A slug-keyed copy left by an older
// build is never adopted into the Page that now holds the slug, and is not deleted.
it("does not adopt a slug-keyed draft from an older build into the Page that now uses the slug (Codex #4690 B3)",async()=>{
 const previous=state.data.page_id; state.data.page_id="page-123"
 const store=new Map<string,string>([["artifact-source:owner:w:demo",keptSource("Old page draft")],["artifact-comment:owner:w:demo","Old page comment"]])
 vi.mocked(localStorage.getItem).mockImplementation(key => store.get(key) ?? null)
 vi.mocked(localStorage.removeItem).mockImplementation(key => { store.delete(key) })
 try{
  render(<ArtifactProject workspaceId="w" slug="demo" />)
  await waitFor(() => expect(screen.getByRole("button",{name:"Edit source"})).toBeEnabled())
  expect(screen.queryByRole("button",{name:"Restore source draft"})).toBeNull()
  expect(screen.getByLabelText("Comment for agent")).toHaveValue("")
  expect(store.get("artifact-comment:owner:w:demo")).toBe("Old page comment")
  expect(disk.get(JSON.stringify(["owner","artifact-source","w","page-123"]))).toBeUndefined()
 }finally{state.data.page_id=previous;vi.mocked(localStorage.getItem).mockReset().mockReturnValue(null)}
})

// G4 B23: not confirmed on main. Evidence: forgetSource/send clear by the revision captured at submit time.
it("keeps a draft typed while a save is pending (G4 B23, already guarded)",async()=>{
 render(<ArtifactProject workspaceId="w" slug="demo" />)
 await editSource()
 fireEvent.change(screen.getByLabelText("Source file"),{target:{value:"Draft A"}})
 await waitFor(() => expect(disk.get(row("owner","artifact-source"))).toContain("Draft A"))
 fireEvent.click(screen.getByRole("button",{name:"Save project"}))
 fireEvent.change(screen.getByLabelText("Source file"),{target:{value:"Draft B"}})
 await waitFor(() => expect(disk.get(row("owner","artifact-source"))).toContain("Draft B"))
 await act(async()=>state.save.mock.calls[0][1].onSuccess({version:3}))
 expect(screen.getByLabelText("Source file")).toHaveValue("Draft B")
 expect(disk.get(row("owner","artifact-source"))).toContain("Draft B")
})
it("does not offer one Page's draft to a different Page that reuses the slug (G4 B23, already keyed by Page ID)",async()=>{
 disk.set(JSON.stringify(["owner","artifact-source","w","deleted-page"]),keptSource("Deleted page draft"))
 const previous=state.data.page_id; state.data.page_id="new-page"
 try{
  render(<ArtifactProject workspaceId="w" slug="demo" />)
  await waitFor(() => expect(screen.getByRole("button",{name:"Edit source"})).toBeEnabled())
  expect(screen.queryByRole("button",{name:"Restore source draft"})).toBeNull()
 }finally{state.data.page_id=previous}
})

// Hosted in the Artifacts frame (owner, 8 Nov 2026): no link to Pages, and read-only leaves out every write.
it("hosted read-only in the Artifacts frame: no Pages link, no source, restore or share, and it reports can_write", async () => {
 const onCanWrite = vi.fn()
 const { container } = render(<ArtifactProject workspaceId="w" slug="@demo" hosted={{ readOnly: true, versionHref: version => `/artifacts/demo?workspace_id=w&version=${version}`, onCanWrite }} />)
 expect(container.querySelector('a[href^="/pages"]')).toBeNull()
 expect(screen.queryByRole("link", { name: "Back to Page" })).toBeNull()
 expect(screen.getByRole("link", { name: "Open shared version 1" })).toHaveAttribute("href", "/artifacts/demo?workspace_id=w&version=1")
 expect(screen.queryByRole("button", { name: /Restore version|Share version/ })).toBeNull()
 expect(screen.queryByRole("region", { name: "Project source" })).toBeNull()
 expect(screen.queryByRole("button", { name: "Edit source" })).toBeNull()
 await waitFor(() => expect(onCanWrite).toHaveBeenLastCalledWith(true))
})
it("hosted for editing in the Artifacts frame: the same source editor and write controls, still no Pages link", async () => {
 const { container } = render(<ArtifactProject workspaceId="w" slug="@demo" hosted={{ readOnly: false, versionHref: version => `/artifacts/demo?version=${version}` }} />)
 expect(container.querySelector('a[href^="/pages"]')).toBeNull()
 expect(screen.getByRole("button", { name: "Restore version 2" })).toBeTruthy()
 await editSource()
 expect(screen.getByRole("textbox", { name: "Source file" })).toBeTruthy()
})
it("hosted for a reader: the editor address still shows no write control and reports can_write false", async () => {
 state.data.can_write = false
 const onCanWrite = vi.fn()
 render(<ArtifactProject workspaceId="w" slug="@demo" hosted={{ readOnly: false, versionHref: String, onCanWrite }} />)
 expect(screen.queryByRole("button", { name: "Edit source" })).toBeNull()
 expect(screen.getByText("Read only")).toBeTruthy()
 await waitFor(() => expect(onCanWrite).toHaveBeenLastCalledWith(false))
})

it.each([
 { readOnly: true, owner: true, version: 2, writes: false },
 { readOnly: false, owner: false, version: 2, writes: false },
 { readOnly: false, owner: true, version: 1, writes: false },
 { readOnly: false, owner: true, version: 2, writes: true },
])("uses the hosted App broker with %o", async ({ readOnly, owner, version, writes }) => {
 let port: MessagePort | undefined
 state.data.can_write = owner
 state.data.manifest.version = version
 vi.mocked(apiFetch).mockImplementation(async () => Response.json({ collection: "orders", code_version: version, documents: [] }))
 const runtime = { runtime_url: "https://apps.example.net/api/v1/pages/runtime/bootstrap", development_same_origin: false, collections: ["orders"] }
 const files = state.data.manifest.files
 const original = navigator.userAgent
 Object.defineProperty(navigator, "userAgent", { configurable: true, value: "Chrome/130.0" })
 try {
  Object.assign(state.data, { interactive: runtime })
  state.data.manifest.files = [...files,
    { path: "interactive.json", media_type: "application/json", content: '{"schema_version":1}' },
    { path: "dashboard.json", media_type: "application/json", content: '{"schema_version":1,"collections":["orders"]}' },
  ]
  render(<ArtifactProject workspaceId="w" slug="@demo" initialVersion={version} hosted={{ readOnly, versionHref: String }} />)
  const frame = screen.getByTitle("Artifact preview")
  expect(frame).toHaveAttribute("src", runtime.runtime_url)
  const post = vi.fn()
  Object.defineProperty(frame, "contentWindow", { configurable: true, value: { postMessage: post } })
  fireEvent.load(frame)
  const channel: MessagePort = post.mock.calls[0][2][0]
  port = channel
  const replies = new Map<number, unknown>()
  channel.onmessage = event => replies.set(event.data.id, event.data)
  channel.postMessage({ type: INTERACTIVE_REQUEST, id: 1, method: "data.get", params: { collection: "orders" } })
  await vi.waitFor(() => expect(replies.get(1)).toMatchObject({ result: { collection: "orders" } }))
  channel.postMessage({ type: INTERACTIVE_REQUEST, id: 2, method: "data.batch", params: { collection: "orders", documents: [{ id: "first", ifVersion: 0, value: {} }] } })
  await vi.waitFor(() => expect(replies.get(2)).toMatchObject(writes ? { result: { collection: "orders" } } : { code: "forbidden" }))
  expect(vi.mocked(apiFetch).mock.calls.map(call => call[1]?.method)).toEqual(writes ? ["GET", "POST"] : ["GET"])
  if (!owner || version !== 2) return
  expect(screen.getByTitle("Artifact preview")).not.toHaveAttribute("srcdoc")
  fireEvent.click(screen.getByRole("button", { name: "Select an element" }))
  // Selecting shows the inert bound Dashboard, never the running app.
  expect(screen.queryByTitle("Artifact preview")).toBeNull()
  expect(screen.getByRole("button", { name: "Pick typed element" })).toBeEnabled()
  fireEvent.click(screen.getByRole("button", { name: "Cancel selection" }))
  expect(screen.getByTitle("Artifact preview")).toHaveAttribute("src", runtime.runtime_url)
 } finally {
  port?.close()
  vi.mocked(apiFetch).mockReset()
  state.data.manifest.version = 2
  Reflect.deleteProperty(state.data, "interactive")
  state.data.manifest.files = files
  Object.defineProperty(navigator, "userAgent", { configurable: true, value: original })
 }
})

it("lets a commenter use either recovered copy without changing either store", async () => {
 const previous = state.data
 const name = "artifact-comment:owner:w:demo"
 try {
  sharedCommenter()
  disk.set(row("owner","artifact-comment"),"Saved in the database")
  vi.mocked(localStorage.getItem).mockImplementation(key => key === name ? "Saved locally" : null)
  render(<ArtifactProject workspaceId="w" slug="demo" />)
  selectAnchor()
  expect(await screen.findByDisplayValue("Saved locally")).toHaveAttribute("readonly")
  expect(screen.getByDisplayValue("Saved in the database")).toHaveAttribute("readonly")
  fireEvent.click(screen.getByRole("button",{name:"Use copy 2"}))
  expect(screen.getByLabelText("Comment")).toHaveValue("Saved in the database")
  fireEvent.change(screen.getByLabelText("Comment"), {target:{value:"Edited"}})
  fireEvent.click(screen.getByRole("button", {name:"Post comment"}))
  await act(async () => { await state.comment.mock.calls[0][1].onSuccess({id:"comment",version:1}) })
  expect(disk.get(row("owner","artifact-comment"))).toBe("Saved in the database")
  expect(localStorage.removeItem).not.toHaveBeenCalledWith(name)
 } finally { state.data = previous; vi.mocked(localStorage.getItem).mockReturnValue(null) }
})
