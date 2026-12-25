vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: "guest" } } }) }))
import { SharedArtifactPreview } from "../shared-artifact-preview"
import React from "react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { afterEach, expect, it, vi } from "vitest"
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import { RestrictedArtifacts } from "../restricted-artifacts"
import PagesPage from "@/app/(dashboard)/pages/page"
import { answerConfirm, mountConfirmHost } from "@/components/ui/__tests__/confirm-test-utils"

const api = vi.hoisted(() => vi.fn())
vi.mock("@/lib/api-fetch", () => ({ apiFetch: api, AUTH_EVENT: "test-auth", broadcastSessionExpired: vi.fn() }))
const workspace = vi.hoisted(() => ({ mode: "restricted" }))
vi.mock("@/hooks/use-workspace", async (importOriginal) => ({
  ...await importOriginal<typeof import("@/hooks/use-workspace")>(),
  useWorkspace: () => ({ workspaceId: "workspace", workspace: { currentUserAccessMode: workspace.mode }, workspaces: [{ id: "workspace", currentUserAccessMode: workspace.mode }], loading: false }),
}))
vi.mock("@/components/features/pages/pages-layout", () => ({ PagesLayout: () => <div>Trusted Page editor</div> }))
const nav = vi.hoisted(() => ({ replace: vi.fn() }))
vi.mock("next/navigation", () => ({ useRouter: () => ({ replace: nav.replace, push: vi.fn() }), useSearchParams: () => new URLSearchParams(), usePathname: () => window.location.pathname }))
function Allowed() { return <RestrictedArtifacts workspaceId="workspace" focus="allowed" hrefFor={slug => `/artifacts?item=${slug}`} homeHref="/artifacts" /> }
afterEach(() => { cleanup(); sessionStorage.clear(); api.mockReset(); nav.replace.mockReset(); vi.restoreAllMocks();  workspace.mode = "restricted" })
const catalog = [{ id: "page-allowed", slug: "allowed", name: "Allowed Page", publication: 7, actions: [{ intent_hash: "frozen-intent", panel_id: "panel", id: "work", label: "Allowed action", inputs: [{ name: "task", type: "text", required: true }], confirm: { title: "Confirm work", body: "Run this declared action?" } }] }]
const key = JSON.stringify(["page-allowed", "panel", "work", "frozen-intent"])
function response(body: unknown, status = 200) { return new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } }) }

it("submits a publication-bound declared action after host confirmation and polls only its private result", async () => {
  mountConfirmHost()
  api.mockImplementation(async (url: string, init?: RequestInit) => {
    if (url.endsWith("/restricted-pages?include_shared=true")) return response(catalog)
    if (init?.method === "POST") return response({ run_id: "private-run", status: "SCHEDULED" }, 202)
    if (url.endsWith("/restricted-routine-runs/private-run")) return response({ run_id: "private-run", status: "completed", step_outputs: { answer: "OWN_PAGE_RESULT" } })
    throw new Error("Unexpected shared request")
  })
  render(<Allowed />)
  await screen.findByRole("option", { name: "Allowed action" })
  fireEvent.change(screen.getByRole("combobox", { name: "Action" }), { target: { value: key } })
  fireEvent.change(screen.getByRole("textbox", { name: "task" }), { target: { value: "private input" } })
  fireEvent.click(screen.getByRole("button", { name: "Run action" }))
  expect(await screen.findByRole("alertdialog", { name: "Confirm work" })).toHaveTextContent("Run this declared action?")
  await answerConfirm("Run action")
  await screen.findByText("OWN_PAGE_RESULT")
  const submit = api.mock.calls.find(([, init]) => init?.method === "POST")!
  expect(submit[0]).toBe("/api/v1/pages/allowed/application/actions/panel/work?workspace_id=workspace")
  expect(JSON.parse(submit[1].body)).toEqual({ inputs: { task: "private input" }, publication: 7, expected_intent_hash:"frozen-intent" })
  expect(submit[1].headers["Idempotency-Key"]).toBeTruthy()
  expect(api.mock.calls.some(([url]) => url.includes("/journal") || url.includes("/assets") || url.endsWith("/pages") || url.includes("/panels/panel/data"))).toBe(false)
})

it("sends nothing when the declared action is not confirmed", async () => {
  mountConfirmHost()
  api.mockImplementation(async (url: string) => {
    if (url.endsWith("/restricted-pages?include_shared=true")) return response(catalog)
    throw new Error("Unexpected request")
  })
  render(<Allowed />)
  await screen.findByRole("option", { name: "Allowed action" })
  fireEvent.change(screen.getByRole("combobox", { name: "Action" }), { target: { value: key } })
  fireEvent.change(screen.getByRole("textbox", { name: "task" }), { target: { value: "private input" } })
  fireEvent.click(screen.getByRole("button", { name: "Run action" }))
  await answerConfirm("Cancel")
  expect(api.mock.calls.some(([, init]) => init?.method === "POST")).toBe(false)
  expect(screen.getByRole("button", { name: "Run action" })).toBeEnabled()
})

it("retries the same frozen Page admission and clears a revoked private result", async () => {
  mountConfirmHost()
  let submitted = 0
  let polls = 0
  api.mockImplementation(async (url: string, init?: RequestInit) => {
    if (url.endsWith("/restricted-pages?include_shared=true")) return response(catalog)
    if (init?.method === "POST") { if (++submitted === 1) throw new TypeError("network disconnected"); return response({ run_id: "private-run", status: "DEDUPED" }, 202) }
    if (url.endsWith("/restricted-routine-runs/private-run")) { if (++polls === 1) return response({ run_id: "private-run", status: "running", step_outputs: { answer: "REVOKED_PAGE_RESULT" } }); return response({ error: "unavailable" }, 404) }
    throw new Error("Unexpected shared request")
  })
  render(<Allowed />)
  await screen.findByRole("option", { name: "Allowed action" })
  fireEvent.change(screen.getByRole("combobox", { name: "Action" }), { target: { value: key } })
  fireEvent.change(screen.getByRole("textbox", { name: "task" }), { target: { value: "private input" } })
  fireEvent.click(screen.getByRole("button", { name: "Run action" }))
  await answerConfirm("Run action")
  await screen.findByText(/Could not confirm the outcome/)
  fireEvent.click(screen.getByRole("button", { name: "Retry request" }))
  await screen.findByText("REVOKED_PAGE_RESULT")
  await screen.findByText("This run is no longer available.", {}, { timeout: 3000 })
  await waitFor(() => expect(screen.queryByText("REVOKED_PAGE_RESULT")).toBeNull())
  const submits = api.mock.calls.filter(([, init]) => init?.method === "POST")
  expect(submits[0][1].body).toBe(submits[1][1].body)
  expect(submits[0][1].headers["Idempotency-Key"]).toBe(submits[1][1].headers["Idempotency-Key"])
})

it("ordinary Pages moves a restricted member to Artifacts, and a trusted member to the library", async () => {
  window.history.replaceState(null, "", "/pages")
  api.mockResolvedValue(response([]))
  render(<PagesPage />)
  expect(nav.replace).toHaveBeenCalledWith("/artifacts")
  expect(api).not.toHaveBeenCalled()
  expect(screen.queryByText("Trusted Page editor")).toBeNull()
  cleanup()
  nav.replace.mockReset()
  workspace.mode = "trusted"
  render(<PagesPage />)
  expect(nav.replace).toHaveBeenCalledWith("/artifacts")
  expect(screen.queryByText("Trusted Page editor")).toBeNull()
})

it("names neither a missing artifact nor the catalog behind the gate", async () => {
  api.mockImplementation(async (url: string) => {
    if (url.endsWith("/restricted-pages?include_shared=true")) return response(catalog)
    throw new Error("Unexpected request")
  })
  render(<RestrictedArtifacts workspaceId="workspace" focus="secret-brief" hrefFor={slug => `/artifacts?item=${slug}`} homeHref="/artifacts?workspace_id=workspace" />)
  expect(await screen.findByText("This artifact isn’t part of your access")).toBeTruthy()
  expect(document.body.textContent).not.toMatch(/secret-brief|Allowed Page|Allowed action/)
  expect(screen.getByRole("link", { name: "Go to Artifacts" }).getAttribute("href")).toBe("/artifacts?workspace_id=workspace")
})

const at = (focus: string) => <RestrictedArtifacts workspaceId="workspace" focus={focus} hrefFor={slug => `/artifacts?item=${slug}`} homeHref="/artifacts" />
const two = [...catalog, { id: "page-other", slug: "other", name: "Other", actions: [{ intent_hash: "o", panel_id: "panel", id: "go", label: "Other action", inputs: [] }] }]
const otherKey = JSON.stringify(["page-other", "panel", "go", "o"])

it("a pending action on one artifact neither locks nor lands on the next one", async () => {
  mountConfirmHost()
  let finish: (value: Response) => void = () => {}
  api.mockImplementation(async (url: string, init?: RequestInit) => {
    if (url.endsWith("/restricted-pages?include_shared=true")) return response(two)
    if (init?.method === "POST") return new Promise<Response>(resolve => { finish = resolve })
    throw new Error("Unexpected request")
  })
  const view = render(at("allowed"))
  await screen.findByRole("option", { name: "Allowed action" })
  fireEvent.change(screen.getByRole("combobox", { name: "Action" }), { target: { value: key } })
  fireEvent.change(screen.getByRole("textbox", { name: "task" }), { target: { value: "x" } })
  fireEvent.click(screen.getByRole("button", { name: "Run action" }))
  await answerConfirm("Run action")
  await screen.findByRole("button", { name: "Submitting…" })
  await waitFor(() => expect(api.mock.calls.filter(([, init]) => init?.method === "POST")).toHaveLength(1))
  // Same instance, another artifact: the URL changed under it.
  view.rerender(at("other"))
  await screen.findByRole("option", { name: "Other action" })
  expect(screen.getByRole("combobox", { name: "Action" })).toBeEnabled()
  finish(response({ run_id: "late-run", status: "SCHEDULED" }, 202))
  await new Promise(resolve => setTimeout(resolve, 20))
  expect(screen.queryByText(/Status:/)).toBeNull()
  expect(screen.getByRole("combobox", { name: "Action" })).toBeEnabled()
  fireEvent.change(screen.getByRole("combobox", { name: "Action" }), { target: { value: otherKey } })
  expect(screen.getByRole("button", { name: "Run action" })).toBeEnabled()
})

it("a confirmation accepted after moving to another artifact sends nothing and leaves no retry behind", async () => {
  mountConfirmHost()
  const posts: string[] = []
  api.mockImplementation(async (url: string, init?: RequestInit) => {
    if (url.endsWith("/restricted-pages?include_shared=true")) return response(two)
    if (init?.method === "POST") { posts.push(url); return response({ run_id: "run", status: "completed" }, 202) }
    throw new Error("Unexpected request")
  })
  const view = render(at("allowed"))
  await screen.findByRole("option", { name: "Allowed action" })
  fireEvent.change(screen.getByRole("combobox", { name: "Action" }), { target: { value: key } })
  fireEvent.change(screen.getByRole("textbox", { name: "task" }), { target: { value: "x" } })
  fireEvent.click(screen.getByRole("button", { name: "Run action" }))
  await screen.findByRole("alertdialog", { name: "Confirm work" })
  view.rerender(at("other"))
  await answerConfirm("Run action")
  await new Promise(resolve => setTimeout(resolve, 20))
  expect(posts).toEqual([])
  await screen.findByRole("option", { name: "Other action" })
  fireEvent.change(screen.getByRole("combobox", { name: "Action" }), { target: { value: otherKey } })
  expect(screen.queryByRole("button", { name: "Retry request" })).toBeNull()
  fireEvent.click(screen.getByRole("button", { name: "Run action" }))
  await waitFor(() => expect(posts).toEqual(["/api/v1/pages/other/panels/panel/actions/go?workspace_id=workspace"]))
})

const share = { id: "page-design", slug: "design", name: "Brand guide", shared_version: 2, actions: [] }
const pinned = {
  page_id: share.id, can_write: false, shared_version: 2, latest_version: 3,
  manifest: { version: 2, entrypoint: "index.html", files: [
    { path: "index.html", media_type: "text/html", content: "<h1>Shared cover</h1>" },
    { path: "colors.html", media_type: "text/html", content: "<h1>Shared colors</h1>" },
  ] },
}
const guest = (focus: string | null, workspaceId = "workspace") => <RestrictedArtifacts workspaceId={workspaceId}
  focus={focus} byId={focus !== null} hrefFor={slug => `/artifacts?item=${slug}`} homeHref="/artifacts" />
const directory = "/api/v1/workspaces/workspace/restricted-pages?include_shared=true"
const detail = "/api/v1/pages/%40page-design/artifact?workspace_id=workspace&version=2"
const mixed = { ...share, actions: [{ intent_hash: "design-v1", panel_id: "panel", id: "work", label: "Review design", inputs: [] }] }
const mixedKey = JSON.stringify([share.id, "panel", "work", "design-v1"])

function showTab() {
  vi.spyOn(document, "visibilityState", "get").mockReturnValue("visible")
  fireEvent(document, new Event("visibilitychange"))
}

it("keeps the pin readable when independently authorized actions need a missing runtime", async () => {
  const partial = response([share])
  partial.headers.set("X-Crewship-Action-Status", "restricted_runtime_unavailable")
  api.mockResolvedValueOnce(partial).mockResolvedValueOnce(response(pinned)).mockResolvedValueOnce(response([share]))
  render(guest(share.id))
  const preview = await screen.findByTitle("Preview of Brand guide")
  expect(screen.getByText(/Private execution isn't installed/)).toBeVisible()
  expect(screen.queryByRole("combobox", { name: "Action" })).toBeNull()
  showTab()
  await waitFor(() => expect(screen.queryByText(/Private execution isn't installed/)).toBeNull())
  expect(screen.getByTitle("Preview of Brand guide")).toBe(preview)
})

it.each([
  ["runtime missing", { code: "restricted_runtime_unavailable" }, "Check again"],
  ["temporary outage", {}, "Try again"],
] as const)("rechecks the catalog after %s without losing a pending request ID", async (_reason, failure, button) => {
  api.mockResolvedValueOnce(response([mixed])).mockResolvedValueOnce(response(pinned))
    .mockRejectedValueOnce(new TypeError("disconnected"))
    .mockResolvedValueOnce(response(failure, 503))
    .mockResolvedValueOnce(response([mixed])).mockResolvedValueOnce(response(pinned))
    .mockResolvedValueOnce(response({ run_id: "restored", status: "completed" }))
  render(guest(share.id))
  await screen.findByTitle("Preview of Brand guide")
  fireEvent.change(screen.getByRole("combobox", { name: "Action" }), { target: { value: mixedKey } })
  fireEvent.click(screen.getByRole("button", { name: "Run action" }))
  await screen.findByRole("button", { name: "Retry request" })
  showTab()
  await waitFor(() => expect(screen.queryByTitle("Preview of Brand guide")).toBeNull())
  const check = await screen.findByRole("button", { name: button })
  expect(check).toBeEnabled()
  fireEvent.click(check)
  await screen.findByTitle("Preview of Brand guide")
  expect(api.mock.calls.filter(([, init]) => init?.method === "POST")).toHaveLength(1)
  fireEvent.click(screen.getByRole("button", { name: "Retry request" }))
  await waitFor(() => expect(api.mock.calls.filter(([, init]) => init?.method === "POST")).toHaveLength(2))
  const [first, retry] = api.mock.calls.filter(([, init]) => init?.method === "POST")
  expect(retry[1].body).toBe(first[1].body)
  expect(retry[1].headers["Idempotency-Key"]).toBe(first[1].headers["Idempotency-Key"])
})

it("preserves an identical frozen retry across tab refresh, then unlocks the pin when its action is withdrawn", async () => {
  api.mockResolvedValueOnce(response([mixed])).mockResolvedValueOnce(response(pinned))
    .mockRejectedValueOnce(new TypeError("disconnected"))
    .mockResolvedValueOnce(response([{ ...mixed, name: "New title" }]))
    .mockRejectedValueOnce(new TypeError("disconnected"))
    .mockResolvedValueOnce(response([share]))
  render(guest(share.id))
  await screen.findByTitle("Preview of Brand guide")
  fireEvent.change(screen.getByRole("combobox", { name: "Action" }), { target: { value: mixedKey } })
  fireEvent.click(screen.getByRole("button", { name: "Run action" }))
  await screen.findByRole("button", { name: "Retry request" })
  showTab()
  await screen.findByRole("heading", { name: "New title" })
  fireEvent.click(screen.getByRole("button", { name: "Retry request" }))
  await screen.findByRole("button", { name: "Retry request" })
  const posts = api.mock.calls.filter(([, init]) => init?.method === "POST")
  expect(posts).toHaveLength(2)
  expect(posts[0][1].body).toBe(posts[1][1].body)
  expect(posts[0][1].headers["Idempotency-Key"]).toBe(posts[1][1].headers["Idempotency-Key"])
  showTab()
  await screen.findByRole("link", { name: "All artifacts" })
  expect(screen.getByTitle("Preview of Brand guide")).toBeVisible()
  expect(screen.queryByText(/Could not confirm the outcome/)).toBeNull()
  expect(screen.queryByRole("combobox", { name: "Action" })).toBeNull()
  expect(screen.getByRole("button", { name: "Check again" })).toBeEnabled()
})

it.each([
  ["page", { id: "new-page" }, {}],
  ["panel", {}, { panel_id: "new-panel" }],
  ["action", {}, { id: "new-action" }],
  ["intent", {}, { intent_hash: "new-intent" }],
] as const)("discards the previous run when refresh changes the %s under the same slug", async (_part, page, action) => {
  const next = { ...mixed, ...page, shared_version: undefined, actions: [{ ...mixed.actions[0], ...action, label: "Replacement" }] }
  api.mockResolvedValueOnce(response([{ ...mixed, shared_version: undefined }]))
    .mockResolvedValueOnce(response({ run_id: "previous", status: "completed" }, 202))
    .mockResolvedValueOnce(response([next]))
  render(at(share.slug))
  fireEvent.change(await screen.findByRole("combobox", { name: "Action" }), { target: { value: mixedKey } })
  fireEvent.click(screen.getByRole("button", { name: "Run action" }))
  await screen.findByText("Status: completed")
  showTab()
  await screen.findByRole("option", { name: "Replacement" })
  expect(screen.getByRole("combobox", { name: "Action" })).toHaveValue("")
  expect(screen.queryByText(/Status:/)).toBeNull()
  expect(screen.queryByRole("button", { name: "Run action" })).toBeNull()
})

it("ignores an in-flight submission after a tab refresh replaces the action on the same pin", async () => {
  let finish: (value: Response) => void = () => {}
  const next = { ...mixed, actions: [{ ...mixed.actions[0], intent_hash: "design-v2", label: "Replacement" }] }
  api.mockResolvedValueOnce(response([mixed])).mockResolvedValueOnce(response(pinned))
    .mockImplementationOnce(() => new Promise<Response>(resolve => { finish = resolve }))
    .mockResolvedValueOnce(response([next]))
  render(guest(share.id))
  await screen.findByTitle("Preview of Brand guide")
  fireEvent.change(screen.getByRole("combobox", { name: "Action" }), { target: { value: mixedKey } })
  fireEvent.click(screen.getByRole("button", { name: "Run action" }))
  await screen.findByRole("button", { name: "Submitting…" })
  await waitFor(() => expect(api.mock.calls.filter(([, init]) => init?.method === "POST")).toHaveLength(1))
  showTab()
  const option = await screen.findByRole("option", { name: "Replacement" })
  const select = screen.getByRole("combobox", { name: "Action" })
  expect(select).toBeEnabled()
  fireEvent.change(select, { target: { value: option.getAttribute("value") } })
  await act(async () => { finish(response({ run_id: "late", status: "SCHEDULED" }, 202)) })
  expect(screen.getByRole("button", { name: "Run action" })).toBeEnabled()
  expect(screen.queryByText(/Status:/)).toBeNull()
})

it("lists only named pins under Shared with me, separately from granted actions", async () => {
  api.mockResolvedValueOnce(response([share, ...catalog, { ...share, id: "unshared", name: "No pin", shared_version: 0 }]))
  render(guest(null))
  const list = within(await screen.findByRole("region", { name: "Shared with me" }))
  expect(list.getAllByRole("link")).toHaveLength(1)
  expect(list.getByRole("link", { name: /Brand guide.*Read only.*Version 2/ })).toHaveAttribute("href", "/artifacts/page-design?workspace_id=workspace")
  expect(screen.getByRole("link", { name: /Allowed Page/ })).toBeVisible()
  expect(screen.queryByText("No pin")).toBeNull()
  expect(api.mock.calls.map(([url]) => url)).toEqual([directory])
})

it("opens only the catalog pin in the sandbox and removes the entire preview after revocation", async () => {
  api.mockResolvedValueOnce(response([share])).mockResolvedValueOnce(response(pinned)).mockResolvedValueOnce(response([]))
  render(guest(share.id))
  const preview = await screen.findByTitle("Preview of Brand guide")
  expect(preview).toHaveAttribute("sandbox", "allow-scripts")
  expect(preview.getAttribute("srcdoc")).toContain("Shared cover")
  fireEvent.change(screen.getByRole("combobox", { name: "Screen" }), { target: { value: "colors.html" } })
  expect(preview.getAttribute("srcdoc")).toContain("Shared colors")
  expect(screen.queryByRole("combobox", { name: "Action" })).toBeNull()
  expect(api.mock.calls.map(([url]) => url)).toEqual([directory, detail])
  const visible = vi.spyOn(document, "visibilityState", "get").mockReturnValue("visible")
  fireEvent(document, new Event("visibilitychange"))
  await screen.findByText("This artifact isn’t part of your access")
  expect(screen.getByText("Check your workspace or ask the sender for a link you can open.")).toBeVisible()
  expect(document.body.innerHTML).not.toContain(share.name)
  expect(document.querySelector("iframe")).toBeNull()
  expect(api.mock.calls.map(([url]) => url)).toEqual([directory, detail, directory])
  visible.mockRestore()
})

it.each([
  ["revoked", {}, 404],
  ["different artifact", { ...pinned, page_id: "other" }, 200],
  ["changed pin", { ...pinned, shared_version: 3 }, 200],
  ["different version", { ...pinned, manifest: { ...pinned.manifest, version: 3 } }, 200],
] as const)("discards the name and content when the detail is %s", async (_reason, body, status) => {
  api.mockResolvedValueOnce(response([share])).mockResolvedValueOnce(response(body, status))
  render(guest(share.id))
  await screen.findByText("This artifact isn’t part of your access")
  expect(document.body.innerHTML).not.toContain(share.name)
  expect(document.querySelector("iframe")).toBeNull()
})

it("does not restore an old workspace preview when its response arrives late", async () => {
  let finish: (value: Response) => void = () => {}
  api.mockResolvedValueOnce(response([share])).mockImplementationOnce(() => new Promise<Response>(resolve => { finish = resolve }))
    .mockResolvedValueOnce(response([]))
  const view = render(guest(share.id))
  await screen.findByText("Opening shared version…")
  view.rerender(guest(null, "other"))
  expect(screen.queryByText(share.name)).toBeNull()
  await screen.findByText("No artifacts shared with you yet")
  await act(async () => { finish(response(pinned)) })
  expect(document.body.innerHTML).not.toContain(share.name)
  expect(document.querySelector("iframe")).toBeNull()
  expect(api.mock.calls.map(([url]) => url)).toEqual([directory, detail, "/api/v1/workspaces/other/restricted-pages?include_shared=true"])
})

it.each([
  { manifest: { ...pinned.manifest, files: pinned.manifest.files.map(file => ({ ...file, content: file.content + "<script>run()</script>" })) } },
  { manifest: { ...pinned.manifest, files: [...pinned.manifest.files, { path: "interactive.json", media_type: "application/json", content: "{}" }] } },
])("shows a Guest the static view and says why its buttons do not work", async marker => {
  api.mockResolvedValueOnce(response([share])).mockResolvedValueOnce(response({ ...pinned, ...marker }))
  render(guest(share.id))
  await screen.findByText(/This is a static view: the app's own code can't run here/)
  // The advice on fixing it is for people who can.
  expect(screen.queryByText("Why?")).toBeNull()
  expect(document.querySelector("iframe")).toHaveAttribute("sandbox", "allow-scripts")
  expect(api.mock.calls.map(([url]) => url)).toEqual([directory, detail])
})

it("retains the generic Guest preview notice for slides", async () => {
  api.mockResolvedValueOnce(response([share])).mockResolvedValueOnce(response({ ...pinned, artifact_kind: "slides" }))
  render(guest(share.id))
  await screen.findByText("This artifact has no preview available for guests.")
  expect(document.querySelector("iframe")).toBeNull()
})

it("checks an interrupted run after reload without another submission", async () => {
  let complete = false
  api.mockImplementation(async (url: string, init?: RequestInit) => {
    if (url.endsWith("/restricted-pages?include_shared=true")) return response(catalog)
    if (init?.method === "POST") return response({ run_id: "resume-me", status: "SCHEDULED" }, 202)
    if (url.endsWith("/restricted-routine-runs/resume-me")) return complete
      ? response({ run_id: "resume-me", status: "completed", step_outputs: { answer: "Recovered result" } })
      : response({}, 503)
    throw new Error("Unexpected request")
  })
  mountConfirmHost()
  const page = render(<Allowed />)
  await screen.findByRole("option", { name: "Allowed action" })
  fireEvent.change(screen.getByRole("combobox", { name: "Action" }), { target: { value: key } })
  fireEvent.change(screen.getByRole("textbox", { name: "task" }), { target: { value: "private input" } })
  fireEvent.click(screen.getByRole("button", { name: "Run action" }))
  await screen.findByRole("alertdialog")
  await answerConfirm("Run action")
  await screen.findByRole("button", { name: "Check status" })
  expect(screen.getByRole("button", { name: "Run action" })).toBeDisabled()
  expect(JSON.stringify(sessionStorage)).not.toContain("private input")
  page.unmount()
  render(<Allowed />)
  const retry = await screen.findByRole("button", { name: "Check status" })
  expect(screen.getByRole("button", { name: "Run action" })).toBeDisabled()
  complete = true
  fireEvent.click(retry)
  await screen.findByText("Recovered result")
  expect(api.mock.calls.filter(([, init]) => init?.method === "POST")).toHaveLength(1)
  expect(JSON.stringify(sessionStorage)).not.toContain("resume-me")
})

it.each([true, false])("opens a shared App with read-only questions and no writes (full=%s)", async full => {
  const app = { schema_version: 1, title: "Work", screens: [{ id: "week", title: "Week", blocks: [
    { id: "intro", type: "text", content: [{ paragraph: "Welcome" }] },
    { id: "visit", type: "form", title: "New visit", collection: "rows", submit: "Save visit", fields: [{ name: "house", label: "House", kind: "text" }] },
    { id: "wishes", type: "form", title: "Wishes", answers: true, fields: [{ name: "style", label: "Style", kind: "text" }] },
  ] }] }
  if (!full) api.mockResolvedValueOnce(response([share]))
  api.mockResolvedValueOnce(response({ ...pinned, manifest: { version: 2, entrypoint: "app.json", files: [
    { path: "app.json", media_type: "application/json", content: JSON.stringify(app) },
    { path: "dashboard.json", media_type: "application/json", content: JSON.stringify({ schema_version: 1, collections: ["rows"] }) },
  ] } }))
  render(<QueryClientProvider client={new QueryClient()}>
    {full ? <SharedArtifactPreview workspaceId="workspace" id={share.id} name={share.name} version={2} full onDenied={vi.fn()} /> : guest(share.id)}
  </QueryClientProvider>)
  expect(await screen.findByText("You can view this App. You can’t submit answers here.")).toBeVisible()
  expect(screen.getByText("Read only · Version 2")).toBeVisible()
  const question = await screen.findByLabelText("Style", {}, { timeout: 5000 })
  expect(question).toBeDisabled()
  expect(screen.getByText("Welcome")).toBeVisible()
  expect(screen.queryByText(/your client|New visit|House/i)).toBeNull()
  expect(screen.queryByRole("button", { name: /save|send|submit/i })).toBeNull()
  fireEvent.keyDown(question, { key: "Enter" })
  expect(screen.queryByText(/^(saved|sent|submitted)[.!]?$/i)).toBeNull()
  expect(api.mock.calls.map(([, init]) => init?.method ?? "GET")).toEqual(full ? ["GET"] : ["GET", "GET"])
})
