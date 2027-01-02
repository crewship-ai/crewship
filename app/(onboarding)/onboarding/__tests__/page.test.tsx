import type { ComponentProps } from "react"
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import type { OnboardingProposal } from "@/components/features/onboarding/setup-agent-api"
import type { OnboardingSetupChat } from "@/components/features/onboarding/onboarding-setup-chat"
import type { OnboardingCreatedPanel } from "@/components/features/onboarding/onboarding-created-panel"
import type { ToolchainPicker } from "@/components/features/onboarding/toolchain-picker"

const mocks = vi.hoisted(() => ({
  api: vi.fn(), server: vi.fn(), resume: vi.fn(), resolve: vi.fn(), workspace: vi.fn(), validate: vi.fn(), create: vi.fn(), update: vi.fn(),
  router: { push: vi.fn(), replace: vi.fn() }, reducedMotion: false,
}))
vi.mock("motion/react", async (original) => ({ ...await original<typeof import("motion/react")>(), useReducedMotion: () => mocks.reducedMotion }))
vi.mock("next/navigation", () => ({ useRouter: () => mocks.router }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: mocks.api }))
// The pairing poll answers from the test's own fetch; everything else from mocks.server.
vi.mock("@/lib/server-base", () => ({ serverFetch: (path: string, ...rest: unknown[]) =>
  path.startsWith("/api/v1/auth/pair/poll?") ? (fetch as (...args: unknown[]) => Promise<Response>)(path, ...rest) : mocks.server(path, ...rest) }))
vi.mock("@/components/features/onboarding/setup-agent-api", () => ({
  loadOnboardingResumeState: mocks.resume, resolveOnboardingWorkspaceId: mocks.resolve,
  updateOnboardingWorkspace: mocks.workspace, validateWorkspaceModelCredential: mocks.validate,
  createWorkspaceModelCredential: mocks.create, updateWorkspaceModelCredential: mocks.update,
}))
vi.mock("@/components/features/onboarding/toolchain-picker", () => ({ ToolchainPicker: ({ onChange }: ComponentProps<typeof ToolchainPicker>) => <div><button onClick={() => onChange("CODEX")}>Select Codex</button><button onClick={() => onChange("CLAUDE_CODE")}>Select Claude</button></div> }))
vi.mock("@/components/features/onboarding/onboarding-created-panel", () => ({ OnboardingCreatedPanel: ({ onCrewsFound }: ComponentProps<typeof OnboardingCreatedPanel>) => <button onClick={() => onCrewsFound?.(2)}>Restore existing crews</button> }))
vi.mock("@/components/features/onboarding/onboarding-proposal-summary", () => ({ OnboardingProposalSummary: ({ created }: { created?: boolean }) => <div>{created ? "Created proposal" : "Prepared proposal"}</div> }))
vi.mock("@/components/features/onboarding/onboarding-setup-chat", () => ({ OnboardingSetupChat: (p: ComponentProps<typeof OnboardingSetupChat>) => <section aria-label="Guide">
  <button onClick={() => p.onUnavailable?.("unavailable")}>Guide offline</button>
  <button onClick={() => p.onUnavailable?.("credential_required")}>Guide needs credential</button>
  <button onClick={() => p.onProposalPrepared?.(proposal)}>Prepare proposal</button>
  <button onClick={() => p.onProposalApplied?.({ crewName: "Renamed crew" }, proposal)}>Apply proposal</button>
  <button onClick={() => p.onProposalApplied?.({}, { ...proposal, id: "p2", crewName: "Second crew" })}>Apply second proposal</button>
</section> }))
import Page from "../page"
const proposal: OnboardingProposal = { id: "p1", crewName: "First crew", crewSlug: "first", templateSlug: "software-development", agents: [{ name: "Ada", role: "Developer", model: "sonnet" }], tools: [], egressDomains: [], status: "prepared", crewIcon: "code", crewColor: "blue" }
const reply = (data: unknown, status = 200) => new Response(JSON.stringify(data), { status })
const snapshot = { workspaceId: "ws-1", workspaceName: "Example", preferredLanguage: null as string | null, savedCredential: null as { id: string; provider: string } | null }
function resume(step: 1 | 2 | 3) {
  mocks.resume.mockResolvedValue({ ok: true, state: { ...snapshot, preferredLanguage: step > 1 ? "en" : null, savedCredential: step === 3 ? { id: "saved", provider: "anthropic" } : null } })
}
async function open(step: 1 | 2 | 3 = 1) {
  resume(step); render(<Page />)
  await screen.findByRole("button", { name: step === 3 ? "Launch" : "Continue" })
}
async function template() { await open(3); fireEvent.click(screen.getByRole("button", { name: "Pick a template instead" })); fireEvent.click(screen.getByRole("button", { name: /Software Development/ })) }
function token(value = "fixture-token-value") { fireEvent.change(screen.getByLabelText("Claude Code CLI token"), { target: { value } }) }
function click(name: string) { fireEvent.click(screen.getByRole("button", { name })) }
function posted(url: string) { const call = mocks.api.mock.calls.find(([path]) => path === url); expect(call).toBeDefined(); return JSON.parse(call![1].body) }
beforeEach(() => {
  vi.resetAllMocks(); mocks.reducedMotion = false
  const storage = new Map<string, string>()
  vi.mocked(localStorage.getItem).mockImplementation((key) => storage.get(key) ?? null)
  vi.mocked(localStorage.setItem).mockImplementation((key, value) => { storage.set(key, value) })
  vi.mocked(localStorage.removeItem).mockImplementation((key) => { storage.delete(key) })
  mocks.api.mockImplementation(async (path: string) => reply(path.endsWith("/status") ? { completed: false } : {}))
  mocks.server.mockImplementation(async (path: string) => reply(path.endsWith("/runtime") ? { available: true, in_use: true } : { enabled: false }))
  mocks.resolve.mockResolvedValue("ws-1"); mocks.workspace.mockResolvedValue({ ok: true }); mocks.validate.mockResolvedValue({ ok: true })
  mocks.create.mockResolvedValue({ ok: true, credentialId: "new-credential" }); mocks.update.mockResolvedValue({ ok: true, credentialId: "saved" })
  resume(1)
})
afterEach(() => { cleanup(); vi.useRealTimers(); vi.restoreAllMocks(); vi.unstubAllGlobals() })

it("persists workspace before credentials, reuses unchanged tokens and patches replacements", async () => {
  await open(); fireEvent.change(screen.getByPlaceholderText("e.g. Acme Engineering"), { target: { value: "a" } })
  expect(screen.getByRole("button", { name: "Continue" })).toBeDisabled()
  fireEvent.change(screen.getByPlaceholderText("e.g. Acme Engineering"), { target: { value: "Acme" } }); click("Continue")
  await screen.findByLabelText("Claude Code CLI token")
  expect(mocks.workspace).toHaveBeenCalledWith({ workspaceId: "ws-1", name: "Acme", preferredLanguage: "English" })
  expect(screen.getByRole("button", { name: "Continue" })).toBeDisabled()
  token(); click("Show token"); expect(screen.getByLabelText("Claude Code CLI token")).toHaveAttribute("type", "text"); click("Hide token")
  click("Continue"); await screen.findByRole("region", { name: "Guide" })
  expect(mocks.validate).toHaveBeenCalledWith({ provider: "ANTHROPIC", value: "fixture-token-value" })
  expect(mocks.create).toHaveBeenCalledOnce()
  click("Back"); await screen.findByLabelText("Claude Code CLI token"); click("Continue"); await screen.findByRole("region", { name: "Guide" })
  expect(mocks.create).toHaveBeenCalledOnce(); expect(mocks.validate).toHaveBeenCalledOnce()
  click("Back"); await screen.findByLabelText("Claude Code CLI token"); token("replacement-token"); click("Continue")
  await screen.findByRole("region", { name: "Guide" })
  expect(mocks.update).toHaveBeenCalledWith({ workspaceId: "ws-1", credentialId: "new-credential", value: "replacement-token" })
})
it.each([401, 500])("fails closed on status HTTP %i, then retries", async (status) => {
  mocks.api.mockResolvedValueOnce(reply({}, status)); render(<Page />)
  expect(await screen.findByText(`Could not verify onboarding status (HTTP ${status}).`)).toBeVisible()
  expect(mocks.resume).not.toHaveBeenCalled(); click("Retry"); await screen.findByPlaceholderText("e.g. Acme Engineering")
})
it("redirects completed onboarding without loading credentials", async () => {
  mocks.api.mockResolvedValueOnce(reply({ completed: true })); render(<Page />)
  await waitFor(() => expect(mocks.router.replace).toHaveBeenCalledWith("/")); expect(mocks.resume).not.toHaveBeenCalled()
})
it.each(["network", "resume"]) ("surfaces %s bootstrap failure", async (kind) => {
  if (kind === "network") mocks.api.mockRejectedValueOnce(new Error("offline"))
  else mocks.resume.mockResolvedValueOnce({ ok: false, error: "Workspace unavailable" })
  render(<Page />); await screen.findByRole("button", { name: "Retry" }); expect(screen.queryByRole("button", { name: "Continue" })).toBeNull()
})
it.each(["validation", "create"]) ("keeps model step editable when %s fails", async (kind) => {
  (kind === "validation" ? mocks.validate : mocks.create).mockResolvedValueOnce({ ok: false, error: "Token rejected" })
  await open(2); token(); click("Continue"); await waitFor(() => expect(screen.getByText("Token rejected")).toBeVisible())
  expect(screen.getByRole("button", { name: "Continue" })).toBeEnabled(); click("Continue"); await screen.findByRole("region", { name: "Guide" })
})
it("does not advance when workspace persistence fails and allows retry", async () => {
  mocks.workspace.mockResolvedValueOnce({ ok: false, error: "Workspace locked" }); await open(); click("Continue")
  await waitFor(() => expect(screen.getByText("Workspace locked")).toBeVisible()); click("Continue"); await screen.findByLabelText("Claude Code CLI token")
})
it("rechecks an unknown runtime without diagnosing Docker or resaving a credential", async () => {
  mocks.server.mockImplementation(async (path: string) => reply({}, path.endsWith("/runtime") ? 503 : 200))
  await open(2); token()
  const check = await screen.findByRole("button", { name: "Check again" })
  expect(screen.getByTestId("onboarding-runtime-blocker")).toHaveTextContent("We couldn’t check whether this server can start agents")
  expect(screen.getByRole("button", { name: "Continue" })).toBeDisabled()
  mocks.server.mockResolvedValue(reply({ available: true, in_use: true }))
  expect(screen.getByTestId("onboarding-blocking-reason")).toHaveTextContent("Check the runtime again")
  mocks.server.mockClear()
  fireEvent.click(check)
  await waitFor(() => expect(screen.getByRole("button", { name: "Continue" })).toBeEnabled())
  expect(mocks.server).toHaveBeenCalledWith("/api/v1/system/runtime", expect.anything())
  expect(screen.queryByTestId("onboarding-runtime-blocker")).not.toBeInTheDocument()
  expect(mocks.create).not.toHaveBeenCalled()
})

it("bounds a stalled runtime check on resume and rechecks without writing", async () => {
  mocks.server.mockImplementation(async (path: string) => path.endsWith("/runtime") ? new Promise<Response>(() => {}) : reply({}))
  vi.useFakeTimers({ shouldAdvanceTime: true })
  await open(2)
  await act(async () => vi.advanceTimersByTimeAsync(10_001))
  expect(screen.getByRole("button", { name: "Check again" })).toBeEnabled()
  expect(mocks.create).not.toHaveBeenCalled()
  expect(mocks.update).not.toHaveBeenCalled()
})

it.each([false, true])("blocks absent runtime (Docker available=%s) until re-check", async (available) => {
  mocks.server.mockImplementation(async (path: string) => reply(path.endsWith("/runtime") ? { available, in_use: false } : {}))
  await open(2); token(); expect(screen.getByRole("button", { name: "Continue" })).toBeDisabled()
  expect(screen.getByTestId("onboarding-runtime-blocker")).toHaveTextContent(available
    ? "it was started without a container runtime. Start it again without --no-docker, then check again."
    : "Docker isn't reachable, so agents can't start. Install or start Docker, start Crewship again without --no-docker, then check again.")
  expect(screen.getByTestId("onboarding-runtime-blocker")).not.toHaveTextContent("Check your connection")
  mocks.server.mockResolvedValue(reply({ available: true, in_use: true })); click("Check again")
  await waitFor(() => expect(screen.getByRole("button", { name: "Continue" })).toBeEnabled())
})
it("explains experimental adapter and token type gates", async () => {
  await open(2); token("sk-ant-api-test-fixture"); expect(screen.getByTestId("onboarding-token-hint")).toHaveTextContent("account API key")
  token("sk-ant-oat-test-fixture"); expect(screen.getByTestId("onboarding-token-hint")).toHaveTextContent("CLI token")
  click("Select Codex"); expect(screen.getByRole("button", { name: "Continue" })).toBeDisabled()
  expect(screen.getByTestId("onboarding-blocking-reason")).toHaveTextContent("Choose Claude Code")
  click("Select Claude"); expect(screen.getByRole("button", { name: "Continue" })).toBeEnabled()
})
it.each(["Guide offline", "Guide needs credential"])("offers a template after %s", async (name) => {
  await open(3); click(name); await screen.findByRole("heading", { name: "Pick your first crew" })
  expect(screen.getByRole("button", { name: "Launch" })).toBeDisabled()
  const back = screen.queryByRole("button", { name: /Talk to Crewship Guide/ })
  if (name === "Guide offline") expect(back).toBeNull()
  else { await waitFor(() => expect(back).toBeVisible()); fireEvent.click(back!); await screen.findByRole("region", { name: "Guide" }) }
})
it("launches a template with a saved credential and resolves the chat slug", async () => {
  mocks.api.mockImplementation(async (path: string) => reply(path.endsWith("/setup") ? { agent_id: "agent/id", workspace_id: "ws/id" } : { completed: false }))
  mocks.server.mockImplementation(async (path: string) => reply(path.includes("/agents/") ? { slug: "hello/world" } : { available: true, in_use: true }))
  await template(); click("Launch"); await screen.findByRole("heading", { name: "Your crew is ready" })
  expect(posted("/api/v1/onboarding/setup")).toMatchObject({ crew_template_slug: "software-development", credential_value: "" })
  expect(localStorage.getItem("crewship.firstAgentSlug")).toBe("hello/world")
  click("Start chatting"); expect(mocks.router.push).toHaveBeenCalledWith("/chat/hello%2Fworld")
  click("Go to dashboard"); expect(mocks.router.push).toHaveBeenLastCalledWith("/")
})
it("records multiple applied proposals only once and submits the latest id", async () => {
  await open(3); click("Prepare proposal"); await waitFor(() => expect(screen.getByText("Prepared proposal")).toBeVisible())
  click("Apply proposal"); click("Apply proposal"); await waitFor(() => expect(screen.queryByText("Prepared proposal")).toBeNull())
  click("Apply second proposal"); click("Launch")
  await screen.findByRole("heading", { name: "Your 2 crews are ready" })
  expect(posted("/api/v1/onboarding/setup")).toMatchObject({ applied_proposal_id: "p2" })
  await waitFor(() => expect(screen.getByText("Renamed crew")).toBeVisible()); click("Go to dashboard"); expect(mocks.router.push).toHaveBeenCalledWith("/")
})
it.each([200, 409])("completes restored crews without creating another (HTTP %i)", async (status) => {
  mocks.api.mockImplementation(async (path: string) => reply({}, path.endsWith("/complete") ? status : 200))
  localStorage.setItem("crewship.firstAgentSlug", "old"); await open(3); click("Restore existing crews"); click("Launch")
  await screen.findByRole("heading", { name: "Setup is complete" })
  expect(posted("/api/v1/onboarding/complete")).toEqual({ skipped: false })
  expect(mocks.api.mock.calls.some(([path]) => path.endsWith("/setup"))).toBe(false)
  expect(localStorage.getItem("crewship.firstAgentSlug")).toBeNull()
})
it.each(["setup", "complete"])("preserves retry after %s is rejected", async (endpoint) => {
  mocks.api.mockImplementation(async (path: string) => reply(path.endsWith(`/${endpoint}`) ? { error: "Try later" } : {}, path.endsWith(`/${endpoint}`) ? 503 : 200))
  if (endpoint === "setup") await template(); else { await open(3); click("Restore existing crews") }
  click("Launch"); await waitFor(() => expect(screen.getByText("Try later")).toBeVisible()); expect(screen.getByRole("button", { name: "Launch" })).toBeEnabled()
})
it.each([200, 409, 503])("skip explicitly records the decision and handles HTTP %i", async (status) => {
  mocks.api.mockImplementation(async (path: string) => reply({ error: "Skip unavailable" }, path.endsWith("/complete") ? status : 200))
  await open(); click("Skip setup"); click("Keep going"); expect(mocks.api).toHaveBeenCalledTimes(1)
  click("Skip setup"); click("Skip anyway")
  await waitFor(() => expect(posted("/api/v1/onboarding/complete")).toEqual({ skipped: true }))
  if (status === 503) { await waitFor(() => expect(screen.getByText("Skip unavailable")).toBeVisible()); expect(mocks.router.push).not.toHaveBeenCalled() }
  else await waitFor(() => expect(mocks.router.push).toHaveBeenCalledWith("/"))
})

it.each(["empty", "network", "invalid"])("finishes safely when agent lookup is %s", async (kind) => {
  mocks.api.mockImplementation(async (path: string) => reply(path.endsWith("/setup") ? { agent_id: "a1", workspace_id: "ws1" } : {}))
  mocks.server.mockImplementation(async (path: string) => {
    if (!path.includes("/agents/")) return reply({ available: true, in_use: true })
    if (kind === "network") throw new Error("lookup offline")
    return reply({ slug: 42 }, kind === "empty" ? 404 : 200)
  })
  localStorage.setItem("crewship.firstAgentSlug", "stale")
  await template(); click("Launch"); await screen.findByRole("button", { name: "Go to dashboard" })
  expect(localStorage.getItem("crewship.firstAgentSlug")).toBeNull()
  expect(localStorage.getItem("crewship.firstAgentId")).toBe("a1")
})
it.each(["setup", "skip"])("recovers from a network error during %s", async (action) => {
  mocks.api.mockImplementation(async (path: string) => {
    if (path.endsWith("/status")) return reply({})
    throw new Error("offline")
  })
  if (action === "setup") { await template(); click("Launch") }
  else { await open(); click("Skip setup"); click("Skip anyway") }
  await waitFor(() => expect(screen.getByRole("alert")).toHaveTextContent("Couldn't reach the server"))
  expect(mocks.router.push).not.toHaveBeenCalled()
  expect(screen.getByRole("button", { name: "Skip setup" })).toBeEnabled()
})
it("keeps a template conflict open and retries with another name", async () => {
  mocks.api.mockImplementation(async (path: string) => reply({ code: "crew_slug_conflict" }, path.endsWith("/setup") ? 409 : 200))
  await template(); click("Launch")
  const input = await screen.findByLabelText("Different crew name")
  expect(mocks.router.push).not.toHaveBeenCalled()
  expect(screen.getByRole("button", { name: "Launch" })).toBeDisabled()
  fireEvent.change(input, { target: { value: "New team" } })
  mocks.api.mockImplementation(async () => reply({}))
  click("Launch")
  await screen.findByRole("heading", { name: "Your crew is ready" })
  const requests = mocks.api.mock.calls.filter(([path]) => path.endsWith("/setup"))
  expect(requests).toHaveLength(2)
  expect(JSON.parse(requests[1][1].body)).toMatchObject({ crew_name: "New team" })
})
it("does not interpret an unknown conflict as completion", async () => {
  mocks.api.mockImplementation(async (path: string) => reply({}, path.endsWith("/setup") ? 409 : 200))
  await template(); click("Launch")
  await screen.findByRole("alert")
  expect(mocks.router.push).not.toHaveBeenCalled()
})
it("redirects when another tab completed setup first", async () => {
  mocks.api.mockImplementation(async (path: string) => reply({ code: "onboarding_completed" }, path.endsWith("/setup") ? 409 : 200))
  await template(); click("Launch"); await waitFor(() => expect(mocks.router.push).toHaveBeenCalledWith("/"))
})
it.each(["workspace", "credential"])("disables navigation while %s is being persisted", async (kind) => {
  let finish!: (v: unknown) => void
  const pending = new Promise((resolve) => { finish = resolve })
  if (kind === "workspace") mocks.workspace.mockReturnValueOnce(pending)
  else mocks.validate.mockReturnValueOnce(pending)
  await open(kind === "workspace" ? 1 : 2); if (kind === "credential") token(); click("Continue")
  // Step 1 has no Back at all; step 2's is locked while the token is verified.
  if (kind === "workspace") expect(screen.queryByRole("button", { name: "Back" })).toBeNull()
  else expect(screen.getByRole("button", { name: "Back" })).toBeDisabled()
  expect(screen.getByRole("button", { name: /Saving|Verifying token/ })).toBeDisabled()
  expect(screen.getByRole("button", { name: "Skip setup" })).toBeDisabled()
  await act(async () => finish({ ok: true }))
  if (kind === "workspace") await screen.findByLabelText("Claude Code CLI token")
  else await screen.findByRole("region", { name: "Guide" })
})
it.each(["workspace", "credential"])("requires a resolved workspace before writing %s", async (kind) => {
  mocks.resume.mockResolvedValue({ ok: true, state: { ...snapshot, workspaceId: null, preferredLanguage: kind === "credential" ? "English" : null } })
  mocks.resolve.mockResolvedValue(null); render(<Page />); await screen.findByRole("button", { name: "Continue" })
  if (kind === "credential") token(); click("Continue")
  await waitFor(() => expect(screen.getByText(/Could not find your workspace/)).toBeVisible())
  expect(mocks.workspace).not.toHaveBeenCalled(); expect(mocks.create).not.toHaveBeenCalled()
})
it.each(["cs-CZ", "xx-unknown", ""])("defaults agent replies to English for browser locale %s", async (locale) => {
  vi.spyOn(navigator, "language", "get").mockReturnValue(locale)
  await open(); click("Continue"); await screen.findByLabelText("Claude Code CLI token")
  expect(mocks.workspace).toHaveBeenCalledWith(expect.objectContaining({ preferredLanguage: "English" }))
})
it("keeps English controls when Czech is selected for agent replies", async () => {
  await open(); click("Pick a language")
  fireEvent.change(screen.getByPlaceholderText("Search language…"), { target: { value: "Čeština" } })
  fireEvent.click(await screen.findByRole("option", { name: /Czech/ }))
  expect(screen.getByRole("button", { name: "Pick a language" })).toHaveTextContent("Czech")
  expect(screen.getByRole("button", { name: "Continue" })).toBeEnabled()
  click("Continue"); await screen.findByLabelText("Claude Code CLI token")
  expect(mocks.workspace).toHaveBeenCalledWith(expect.objectContaining({ preferredLanguage: "Czech" }))
})
it.each(["http", "network"])("allows manual retry after pairing %s failure", async (kind) => {
  let attempts = 0
  mocks.server.mockImplementation(async (path: string) => {
    if (!path.endsWith("/pair/start")) return reply({ available: true, in_use: true })
    if (++attempts === 1) { if (kind === "network") throw new Error("offline"); return reply({ error: "Pair denied" }, 503) }
    return reply({ code: "PAIR-FIXTURE", expires_at: new Date(Date.now() + 120000).toISOString() })
  })
  await open(2); click("Also pair my CLI Optional — signs your terminal in too.")
  await screen.findByRole("button", { name: "Retry" }); expect(attempts).toBe(1); click("Retry")
  await screen.findByRole("button", { name: "Copy command" }); expect(attempts).toBe(2)
  expect(screen.getByText(/crewship login --pair --code=PAIR-FIXTURE/)).toHaveTextContent(`--server=${window.location.origin}`)
  expect(screen.getByRole("button", { name: "Continue" })).toBeDisabled()
})
it.each(["consumed", "expired"])("observes a pairing code becoming %s", async (status) => {
  mocks.server.mockImplementation(async (path: string) => reply(path.endsWith("/pair/start") ? { code: "PAIR-CODE", expires_at: new Date(Date.now() + 120000).toISOString() } : { available: true, in_use: true }))
  const fetchMock = vi.fn(async (path: string) => reply(path.includes("/poll?") ? { status } : { credentials: [{ provider: "anthropic", status: "ACTIVE" }] }))
  vi.stubGlobal("fetch", fetchMock)
  await open(2); vi.useFakeTimers({ toFake: ["setInterval", "clearInterval", "Date"] })
  await act(async () => { click("Also pair my CLI Optional — signs your terminal in too.") })
  mocks.resume.mockResolvedValue({ ok: true, state: { ...snapshot, savedCredential: { id: "paired-token", provider: "ANTHROPIC" } } })
  await act(async () => { await vi.advanceTimersByTimeAsync(2000) })
  if (status === "consumed") {
    expect(screen.getByText("CLI paired and model token received.")).toBeInTheDocument()
    expect(mocks.resume).toHaveBeenCalledTimes(2)
    expect(screen.getByRole("button", { name: "Continue" })).toBeEnabled()
    await act(async () => { click("Continue") })
    expect(mocks.create).not.toHaveBeenCalled()
    expect(mocks.validate).not.toHaveBeenCalled()
  } else {
    expect(screen.getByText("The code expired.")).toBeInTheDocument()
    await act(async () => { click("New code") })
    expect(mocks.server.mock.calls.filter(([path]) => path.endsWith("/pair/start"))).toHaveLength(2)
  }
})
it.each(["other-workspace", "other-provider", "missing", "failed"])("does not accept a paired credential from %s", async (kind) => {
  mocks.server.mockImplementation(async (path: string) => reply(path.endsWith("/pair/start") ? { code: "PAIR-CODE", expires_at: new Date(Date.now() + 120000).toISOString() } : { available: true, in_use: true }))
  vi.stubGlobal("fetch", vi.fn(async () => reply({ status: "consumed" })))
  await open(2); vi.useFakeTimers({ toFake: ["setInterval", "clearInterval", "Date"] })
  await act(async () => { click("Also pair my CLI Optional — signs your terminal in too.") })
  mocks.resume.mockResolvedValue(kind === "failed" ? { ok: false, error: "Try again" } : { ok: true, state: { ...snapshot, workspaceId: kind === "other-workspace" ? "ws-other" : "ws-1", savedCredential: kind === "missing" ? null : { id: "paired", provider: kind === "other-provider" ? "OPENAI" : "ANTHROPIC" } } })
  await act(async () => { await vi.advanceTimersByTimeAsync(2000) })
  expect(screen.getByRole("button", { name: "Continue" })).toBeDisabled()
  expect(screen.getByText("CLI paired.")).toBeInTheDocument()
  mocks.resume.mockResolvedValue({ ok: true, state: { ...snapshot, savedCredential: { id: "paired", provider: "ANTHROPIC" } } })
  await act(async () => { await vi.advanceTimersByTimeAsync(2500) })
  expect(screen.getByRole("button", { name: "Continue" })).toBeEnabled()
})
it("omits telemetry consent in the final request with reduced motion enabled", async () => {
  mocks.reducedMotion = true
  await open(3); click("Back"); await screen.findByLabelText("Claude Code CLI token")
  expect(screen.queryByRole("checkbox")).toBeNull()
  click("Continue")
  await screen.findByRole("region", { name: "Guide" }); click("Apply proposal"); click("Prepare proposal")
  expect(await screen.findByText(/one more waiting/)).toBeInTheDocument()
  click("Launch"); await screen.findByRole("heading", { name: "Your crew is ready" })
  expect(posted("/api/v1/onboarding/setup")).not.toHaveProperty("telemetry_opt_in")
})
it("expires pairing locally, copies the complete command, and stops polling in browser mode", async () => {
  const clipboard = vi.spyOn(navigator.clipboard, "writeText").mockResolvedValue(undefined)
  vi.stubGlobal("isSecureContext", true)
  mocks.server.mockImplementation(async (path: string) => reply(path.endsWith("/pair/start") ? { code: "SHORT-CODE", expires_at: new Date(Date.now() + 3000).toISOString() } : { available: true, in_use: true }))
  const fetchMock = vi.fn().mockRejectedValue(new Error("transient")); vi.stubGlobal("fetch", fetchMock)
  await open(2); vi.useFakeTimers({ toFake: ["setInterval", "clearInterval", "Date"] })
  await act(async () => { click("Also pair my CLI Optional — signs your terminal in too.") })
  await act(async () => { click("Copy command") })
  expect(clipboard).toHaveBeenCalledWith(`crewship login --pair --code=SHORT-CODE --server=${window.location.origin}`)
  await act(async () => { await vi.advanceTimersByTimeAsync(3000) })
  expect(screen.getByRole("button", { name: "New code" })).toBeInTheDocument()
  await act(async () => { click("New code") })
  await act(async () => { fireEvent.click(screen.getByRole("button", { name: /Chat in browser/ })) })
  const count = fetchMock.mock.calls.length
  expect(count).toBeGreaterThan(0)
  await act(async () => { await vi.advanceTimersByTimeAsync(2000) })
  expect(fetchMock).toHaveBeenCalledTimes(count)
})
it("clears pending copied-command feedback before the browser environment is torn down", async () => {
  vi.spyOn(navigator.clipboard, "writeText").mockResolvedValue(undefined)
  vi.stubGlobal("isSecureContext", true)
  mocks.server.mockImplementation(async (path: string) => reply(path.endsWith("/pair/start") ? { code: "COPY-CODE", expires_at: new Date(Date.now() + 120000).toISOString() } : { available: true, in_use: true }))
  vi.stubGlobal("fetch", vi.fn(async () => reply({ status: "pending" })))
  await open(2)
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "setInterval", "clearInterval", "Date"] })
  await act(async () => { click("Also pair my CLI Optional — signs your terminal in too.") })
  await act(async () => { click("Copy command") })
  expect(screen.getByRole("button", { name: "Copy command" })).toHaveTextContent("Copied")
  // Repeated copies must not leave a second delayed update behind either.
  await act(async () => { click("Copy command") })
  cleanup()
  expect(vi.getTimerCount()).toBe(0)
  // The real CI failure was React accessing window after happy-dom teardown.
  vi.stubGlobal("window", undefined)
  try { await vi.advanceTimersByTimeAsync(2000) }
  finally { vi.unstubAllGlobals() }
})
it("ignores a credential response after leaving CLI mode", async () => {
  mocks.server.mockImplementation(async (path: string) => reply(path.endsWith("/pair/start") ? { code: "PAIR-CODE", expires_at: new Date(Date.now() + 120000).toISOString() } : { available: true, in_use: true }))
  vi.stubGlobal("fetch", vi.fn(async () => reply({ status: "consumed" })))
  await open(2); vi.useFakeTimers({ toFake: ["setInterval", "clearInterval", "Date"] })
  let finish!: (value: unknown) => void
  mocks.resume.mockReturnValue(new Promise((resolve) => { finish = resolve }))
  await act(async () => { click("Also pair my CLI Optional — signs your terminal in too.") })
  const asked = mocks.resume.mock.calls.length
  await act(async () => { await vi.advanceTimersByTimeAsync(2000) })
  expect(mocks.resume.mock.calls.length).toBeGreaterThan(asked)
  await act(async () => { fireEvent.click(screen.getByRole("button", { name: /Chat in browser/ })) })
  await act(async () => { finish({ ok: true, state: { ...snapshot, savedCredential: { id: "late", provider: "ANTHROPIC" } } }) })
  expect(screen.getByRole("button", { name: "Continue" })).toBeDisabled()
  expect(screen.queryByText("Your saved Anthropic credential will be reused.")).toBeNull()
})

// Harbor 2 (#3409): the setup card, its states and the kit pieces it uses.
it("checking renders the wizard skeleton, no Spinner", async () => {
  mocks.api.mockReturnValue(new Promise(() => {}))
  const { container } = render(<Page />)
  expect(screen.getByRole("status", { name: "Loading setup" })).toHaveAttribute("aria-busy", "true")
  expect(screen.getByTestId("setup-skeleton")).toBeInTheDocument()
  expect(container.querySelector(".animate-spin")).toBeNull()
  expect(screen.queryByRole("button", { name: "Continue" })).toBeNull()
})
it("resume failure renders error card with Retry; Retry calls bootstrapOnboarding again", async () => {
  mocks.resume.mockResolvedValueOnce({ ok: false, error: "Workspace unavailable" })
  const { container } = render(<Page />)
  expect(await screen.findByText("We couldn't restore your setup")).toBeVisible()
  expect(screen.getByText("Workspace unavailable")).toBeVisible()
  expect(container.querySelector('[data-state="error"]')).not.toBeNull()
  click("Retry")
  await screen.findByRole("button", { name: "Continue" })
  expect(mocks.resume).toHaveBeenCalledTimes(2)
  expect(mocks.api.mock.calls.filter(([path]) => path === "/api/v1/onboarding/status")).toHaveLength(2)
})
it("step 1 is the setup card: kit step bar, title as h1, no Back", async () => {
  await open()
  expect(screen.getByRole("heading", { level: 1, name: "Set up Crewship" })).toBeVisible()
  expect(screen.getByRole("navigation", { name: "Steps" })).toBeVisible()
  expect(screen.getByText("Workspace").closest("li")).toHaveAttribute("data-state", "current")
  expect(screen.queryByRole("button", { name: "Back" })).toBeNull()
  expect(screen.queryByRole("button", { name: "Close" })).toBeNull()
})
it("Continue disabled under 2 chars and field error shown", async () => {
  await open()
  const name = screen.getByPlaceholderText("e.g. Acme Engineering")
  fireEvent.change(name, { target: { value: "a" } })
  expect(screen.getByRole("button", { name: "Continue" })).toBeDisabled()
  expect(screen.getByText("At least 2 characters")).toBeVisible()
  expect(name).toHaveAttribute("aria-invalid", "true")
  fireEvent.change(name, { target: { value: "Ab" } })
  expect(screen.queryByText("At least 2 characters")).toBeNull()
  expect(screen.getByRole("button", { name: "Continue" })).toBeEnabled()
})
it.each([
  [true, "Docker detected", "success"],
  [false, "Docker not reachable", "warn"],
])("Docker pill reflects /system/runtime (available=%s)", async (available, label, tone) => {
  mocks.server.mockImplementation(async (path: string) => reply(path.endsWith("/runtime") ? { available, in_use: available } : { enabled: false }))
  await open()
  await waitFor(() => expect(screen.getByTestId("onboarding-docker-pill")).toHaveTextContent(label))
  expect(screen.getByTestId("onboarding-docker-pill")).toHaveAttribute("data-tone", tone)
})
it("pair pending renders the waiting note with the code's countdown", async () => {
  mocks.server.mockImplementation(async (path: string) => reply(path.endsWith("/pair/start") ? { code: "PAIR-CODE", expires_at: new Date(Date.now() + 581000).toISOString() } : { available: true, in_use: true }))
  vi.stubGlobal("fetch", vi.fn(async () => reply({ status: "pending" })))
  await open(2); click("Also pair my CLI Optional — signs your terminal in too.")
  await waitFor(() => expect(screen.getByText(/Waiting for the CLI/)).toHaveTextContent(/code expires in 9:\d\d/))
  expect(screen.getByRole("button", { name: "Copy command" })).toHaveTextContent("Copy")
})
it("runtimeInUse=false disables Continue and names the wait in the footer", async () => {
  mocks.server.mockImplementation(async (path: string) => reply(path.endsWith("/runtime") ? { available: false, in_use: false } : {}))
  await open(2); token()
  await screen.findByRole("button", { name: "Check again" })
  expect(screen.getByRole("button", { name: "Continue" })).toBeDisabled()
  expect(screen.getByTestId("onboarding-blocking-reason")).toHaveTextContent("Waiting for a container runtime")
})
it("unavailable switches to template mode with banner; credential_required keeps Guide link", async () => {
  await open(3); click("Guide offline")
  expect(await screen.findByTestId("onboarding-guide-unavailable")).toHaveTextContent("can't be reached")
  expect(screen.queryByRole("button", { name: /Talk to Crewship Guide/ })).toBeNull()
  cleanup()
  await open(3); click("Guide needs credential")
  expect(await screen.findByTestId("onboarding-guide-needs-token")).toHaveTextContent("model token from step 2")
  expect(screen.getByRole("button", { name: /Talk to Crewship Guide/ })).toBeVisible()
  click("Back to step 2"); await screen.findByLabelText("Claude Code CLI token")
})
it("template step lists five tiles and what the picked one brings and needs", async () => {
  await open(3); click("Pick a template instead")
  expect(screen.getAllByRole("button", { pressed: false })).toHaveLength(5)
  expect(screen.getByText(/Pick a template to see its agents/)).toBeVisible()
  fireEvent.click(screen.getByRole("button", { name: /DevOps \/ SRE/ }))
  expect(screen.getByRole("button", { name: /DevOps \/ SRE/ })).toHaveAttribute("aria-pressed", "true")
  expect(screen.getAllByTestId("onboarding-template-agent")).toHaveLength(4)
  expect(screen.getByText("From step 2")).toBeVisible()
  expect(screen.getByRole("button", { name: "Launch" })).toBeEnabled()
})
it("crew step grows the card to XL; the form steps stay L", async () => {
  const { container } = (resume(3), render(<Page />))
  await screen.findByRole("button", { name: "Launch" })
  expect(container.querySelector('[data-slot="setup-card"]')).toHaveAttribute("data-size", "xl")
  click("Back"); await screen.findByLabelText("Claude Code CLI token")
  expect(container.querySelector('[data-slot="setup-card"]')).toHaveAttribute("data-size", "lg")
})
it("Skip asks for confirmation; Keep going is the default focus; Skip anyway calls /onboarding/complete skip", async () => {
  await open(); click("Skip setup")
  const keep = await screen.findByRole("button", { name: "Keep going" })
  expect(screen.getByText(/this setup does not open again/)).toBeVisible()
  await waitFor(() => expect(keep).toHaveFocus())
  click("Skip anyway")
  await waitFor(() => expect(posted("/api/v1/onboarding/complete")).toEqual({ skipped: true }))
  await waitFor(() => expect(mocks.router.push).toHaveBeenCalledWith("/"))
})
it("launch summary with 0 created crews says Setup is complete, no empty list", async () => {
  mocks.api.mockImplementation(async (path: string) => reply(path.endsWith("/setup") ? {} : { completed: false }))
  await template(); click("Launch")
  await screen.findByRole("heading", { name: "Your crew is ready" })
  expect(screen.getByText(/Setup is complete/)).toBeVisible()
  expect(document.querySelector('[data-slot="setup-card-body"] ul')).toBeNull()
  expect(screen.queryByRole("button", { name: "Skip setup" })).toBeNull()
  expect(screen.queryByRole("button", { name: "Back" })).toBeNull()
  expect(screen.getAllByRole("button", { name: "Go to dashboard" })).toHaveLength(1)
})
it("resume with credential lands on step 3, steps 1–2 marked done and clickable", async () => {
  await open(3)
  const one = screen.getByRole("button", { name: "Step 1: Workspace" })
  expect(screen.getByRole("button", { name: "Step 2: Model" })).toBeVisible()
  expect(one.closest("li")).toHaveAttribute("data-state", "done")
  fireEvent.click(one)
  expect(await screen.findByPlaceholderText("e.g. Acme Engineering")).toHaveValue("Example")
})
it("a saved token reads Token saved with Replace and is never shown", async () => {
  await open(3); click("Step 2: Model")
  const field = await screen.findByLabelText("Claude Code CLI token")
  expect(field).toBeDisabled(); expect(field).toHaveValue("")
  expect(field).toHaveAttribute("placeholder", "Token saved — encrypted on the server")
  expect(screen.getByRole("button", { name: "Continue" })).toBeEnabled()
  click("Replace")
  expect(screen.getByLabelText("Claude Code CLI token")).toBeEnabled()
  expect(screen.getByLabelText("Claude Code CLI token")).toHaveAttribute("placeholder", "Saved token — leave blank to reuse")
})

it("opens Chat from restored setup without promising an agent is ready", async () => {
  await open(3); click("Restore existing crews"); click("Launch")
  await screen.findByText(/Open Chat and choose an agent/)
  expect(screen.queryByText(/ready to talk/)).toBeNull()
  click("Open Chat")
  expect(mocks.router.push).toHaveBeenCalledWith("/chat?new=1")
})

it("shows an inconclusive token check only after the credential was saved", async () => {
  mocks.validate.mockResolvedValue({ ok: true, unconfirmed: true })
  await open(2); token("sk-ant-oat-test-fixture"); click("Continue")
  await screen.findByRole("button", { name: "Launch" })
  expect(screen.getByText(/Your token was saved, but Anthropic couldn’t confirm it yet/)).toBeVisible()
  expect(mocks.create).toHaveBeenCalledOnce()
})
