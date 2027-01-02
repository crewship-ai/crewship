import { useState } from "react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { toast } from "sonner"

import { PageSaveBar, PageSaveProvider } from "@/components/ui/page-save-bar"
import type { AgentRecord } from "../../agent-canvas-tabs/types"
import { AgentPageForm } from "../agent-page-form"
import { CreateAgentDialog } from "../create-agent-dialog"

// The agent form stays editable while it is being saved. What is typed then is
// not part of that save and must still be there afterwards, as unsaved.

const router = vi.hoisted(() => ({ replace: vi.fn(), push: vi.fn() }))
vi.mock("next/navigation", () => ({ useRouter: () => router }))
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn(), warning: vi.fn() } }))
vi.mock("@/hooks/use-abilities", () => ({
  useAbilities: () => ({ abilities: { can: () => true }, role: "OWNER", capabilities: [], hasCapability: () => false, loading: false }),
}))

const CREWS = [{ id: "c1", slug: "engineering", name: "Engineering" }]
const agent = {
  id: "a1", workspace_id: "ws-1", crew_id: "c1", name: "Alice", slug: "alice",
  description: null, role_title: null, agent_role: "AGENT", lead_mode: null,
  status: "IDLE", cli_adapter: "CLAUDE_CODE", llm_provider: "ANTHROPIC", llm_model: "claude-sonnet-4-5",
  system_prompt: "Original", timeout_seconds: 1800, tool_profile: "CODING", memory_enabled: true,
  avatar_seed: null, avatar_style: null, updated_at: "v1", crew: null, pays_with: null,
} as unknown as AgentRecord

/** The server did the work, but its answer broke off on the way. */
const cutOff = (status: number) => new Response('{"id":"a', { status, headers: { "Content-Type": "application/json" } })

/** The server: what it stores, what it was sent, and the answer it holds back. */
let stored: AgentRecord
let writes: { method: string; body: Record<string, unknown> }[]
let gate: Promise<void> | null
let answer: (() => Response) | null
/** Answers the next write with this, after storing it. */
let broken: Response | null
let personaWrites: string[]

const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } })

/** Hold the next write back until the returned function is called. */
function holdSave() {
  let land!: () => void
  gate = new Promise<void>((resolve) => { land = resolve })
  return async () => { await act(async () => { land(); await new Promise((r) => setTimeout(r, 0)) }) }
}

beforeEach(() => {
  stored = agent
  writes = []
  personaWrites = []
  gate = null
  answer = null
  broken = null
  vi.spyOn(global, "fetch").mockImplementation(async (input, init) => {
    const url = String(input)
    const method = init?.method ?? "GET"
    if (url.includes("/persona")) {
      if (method === "PUT") personaWrites.push(JSON.parse(String(init?.body)).content)
      return json({ content: "Calm", layer: "agent", from_default: false })
    }
    if (/\/api\/v1\/agents(\/a1)?\?/.test(url) && (method === "PATCH" || method === "POST")) {
      const body = JSON.parse(String(init?.body))
      writes.push({ method, body })
      const wait = gate
      gate = null
      await wait
      const instead = answer
      answer = null
      if (instead) return instead()
      stored = { ...stored, ...body, updated_at: `v${writes.length + 1}` }
      const cut = broken
      broken = null
      if (cut) return cut
      return json({ ...stored, avatar_url: "/a.svg" })
    }
    if (url.includes("/api/v1/agents?")) return json([stored])
    if (url.includes("/api/v1/integrations")) return json([])
    if (url.includes("/api/v1/notification-channels")) return json({ channels: [] })
    if (url.includes("/learning")) return json({ agent_id: "a1", enabled: false })
    return json([])
  })
})
afterEach(() => vi.restoreAllMocks())

const name = () => screen.getByPlaceholderText("Filip")
const prompt = () => screen.getByLabelText("Agent system prompt")
const type = (field: HTMLElement, value: string) => fireEvent.change(field, { target: { value } })
const press = (label: string) => fireEvent.click(screen.getByRole("button", { name: label }))
const sent = (n: number) => waitFor(() => expect(writes).toHaveLength(n))

describe("the agent dialog", () => {
  const renderDialog = (edited?: AgentRecord) => {
    const props = { onOpenChange: vi.fn(), onCreated: vi.fn() }
    render(<CreateAgentDialog workspaceId="ws-1" agent={edited} open defaultCrewSlug="engineering" crews={CREWS} {...props} />)
    return props
  }
  const LATE = /What you changed meanwhile is not saved yet/

  it.each([
    ["a newer name", "Later"],
    ["the old name put back", "Alice"],
  ])("stays open with %s, and the next save sends only that", async (_, later) => {
    const { onOpenChange, onCreated } = renderDialog(agent)
    const land = holdSave()
    type(name(), "First")
    press("Save changes")
    await sent(1)
    type(name(), later)
    await land()

    expect(onOpenChange).not.toHaveBeenCalled()
    expect(name()).toHaveValue(later)
    expect(screen.getByText(LATE)).toBeInTheDocument()

    press("Save changes")
    await waitFor(() => expect(onOpenChange).toHaveBeenCalledWith(false))
    expect(writes.map((w) => w.body)).toEqual([{ name: "First" }, { name: later }])
    expect(onCreated).toHaveBeenCalledTimes(1)
  })

  it("closing during the save asks before it drops the old name put back", async () => {
    const { onOpenChange } = renderDialog(agent)
    const land = holdSave()
    type(name(), "First")
    press("Save changes")
    await sent(1)
    type(name(), "Alice")
    fireEvent.keyDown(screen.getByRole("dialog"), { key: "Escape" })
    fireEvent.click(await screen.findByRole("button", { name: "Keep editing" }))
    await land()
    expect(onOpenChange).not.toHaveBeenCalled()
    expect(name()).toHaveValue("Alice")
  })

  it("closes when nothing was typed during the save", async () => {
    const { onOpenChange } = renderDialog(agent)
    type(name(), "First")
    press("Save changes")
    await waitFor(() => expect(onOpenChange).toHaveBeenCalledWith(false))
    expect(writes).toHaveLength(1)
  })

  it("sends the old name again when the answer to the new one was lost", async () => {
    const { onOpenChange } = renderDialog(agent)
    answer = () => { throw new TypeError("connection lost") }
    type(name(), "First")
    press("Save changes")
    await screen.findByText(/connection lost/)
    type(name(), "Alice")
    press("Save changes")
    await waitFor(() => expect(onOpenChange).toHaveBeenCalledWith(false))
    expect(writes.map((w) => w.body)).toEqual([{ name: "First" }, { name: "Alice" }])
  })

  it("sends the old name again when the answer to a finished save broke off", async () => {
    const { onOpenChange } = renderDialog(agent)
    broken = cutOff(200)
    type(name(), "First")
    press("Save changes")
    await screen.findByText(/couldn’t confirm the save/)
    type(name(), "Alice")
    press("Save changes")
    await waitFor(() => expect(onOpenChange).toHaveBeenCalledWith(false))
    expect(writes.map((w) => w.body)).toEqual([{ name: "First" }, { name: "Alice" }])
  })

  const startCreating = async () => {
    const props = renderDialog()
    press("Step 2: Model")
    fireEvent.click(screen.getByRole("radio", { name: "Anthropic" }))
    press("Step 1: Who")
    type(name(), "Filip")
    press("Step 4: Instructions")
    type(prompt(), "First")
    const land = holdSave()
    press("Create agent")
    await sent(1)
    type(prompt(), "Later")
    await land()
    return props
  }

  it("creates no second agent when the answer broke off, and takes none over from the list", async () => {
    broken = cutOff(201)
    const { onCreated } = await startCreating()
    // Said once, in the band above the buttons, which cannot be put away.
    expect(await screen.findByRole("alert")).toHaveTextContent(/Check the list of agents before creating it again/)
    expect(screen.getAllByText(/Check the list of agents before creating it again/)).toHaveLength(1)
    expect(screen.queryByRole("button", { name: "Dismiss" })).toBeNull()
    expect(toast.error).not.toHaveBeenCalled()
    expect(prompt()).toHaveValue("Later")
    expect(screen.getByRole("button", { name: "Create agent" })).toBeDisabled()
    fireEvent.keyDown(prompt(), { key: "Enter", metaKey: true })
    expect(writes).toHaveLength(1)
    expect(vi.mocked(global.fetch).mock.calls.filter(([url]) => String(url).includes("/api/v1/agents?") && String(url).includes("&q="))).toEqual([])
    expect(onCreated).not.toHaveBeenCalled()
  })

  it("lets a new agent be created again when the network failed", async () => {
    answer = () => { throw new TypeError("connection lost") }
    const { onCreated } = await startCreating()
    await screen.findByText(/connection lost/)
    press("Create agent")
    await waitFor(() => expect(onCreated).toHaveBeenCalledWith("filip"))
    expect(writes.map((w) => w.method)).toEqual(["POST", "POST"])
  })

  it("a new agent is changed by the next save, not created a second time", async () => {
    const { onOpenChange, onCreated } = await startCreating()
    expect(onOpenChange).not.toHaveBeenCalled()
    expect(prompt()).toHaveValue("Later")

    press("Save changes")
    await waitFor(() => expect(onCreated).toHaveBeenCalledWith("filip"))
    expect(writes.map((w) => w.method)).toEqual(["POST", "PATCH"])
    expect(writes[1].body).toEqual({ system_prompt: "Later" })
    expect(onOpenChange).toHaveBeenCalledWith(false)
  })

  it("a new agent still opens when its later edits are thrown away", async () => {
    const { onCreated } = await startCreating()
    press("Cancel")
    fireEvent.click(await screen.findByRole("button", { name: "Discard" }))
    await waitFor(() => expect(onCreated).toHaveBeenCalledWith("filip"))
    expect(writes).toHaveLength(1)
  })
})

describe("the form on the agent's page", () => {
  /** The page: reads the agent again after a save, as the canvas does. */
  function Page({ sections }: { sections: ("identity" | "instructions")[] }) {
    const [record, setRecord] = useState(agent)
    return (
      <PageSaveProvider>
        <button onClick={() => setRecord(stored)}>read again</button>
        <AgentPageForm key={record.id} workspaceId="ws-1" agent={record} defaultCrewSlug="engineering" crews={CREWS}
          inlineSections={sections} inlineLabel="Agent" onCreated={() => setRecord(stored)} />
        <PageSaveBar />
      </PageSaveProvider>
    )
  }

  it.each([
    ["newer instructions", "Later"],
    ["the old instructions put back", "Original"],
  ])("keeps %s when the page reads the saved agent", async (_, later) => {
    render(<Page sections={["instructions"]} />)
    const land = holdSave()
    type(prompt(), "First")
    fireEvent.click(await screen.findByRole("button", { name: "Save" }))
    await sent(1)
    type(prompt(), later)
    await land()

    expect(prompt()).toHaveValue(later)
    expect(screen.getByRole("region", { name: "Unsaved changes" })).toBeVisible()
    fireEvent.click(await screen.findByRole("button", { name: "Save" }))
    await sent(2)
    expect(writes[1].body).toEqual({ system_prompt: later })
    await waitFor(() => expect(prompt()).toHaveValue(later))
  })

  it("keeps unsaved text when the agent changes elsewhere, and shows that change after Discard", async () => {
    render(<Page sections={["identity"]} />)
    type(name(), "Mine")
    stored = { ...agent, name: "Theirs", updated_at: "v9" }
    press("read again")
    expect(name()).toHaveValue("Mine")
    fireEvent.click(await screen.findByRole("button", { name: "Discard" }))
    await waitFor(() => expect(name()).toHaveValue("Theirs"))
  })

  it("keeps a persona typed during the save of another", async () => {
    render(<Page sections={["instructions"]} />)
    const persona = () => screen.getByLabelText("Persona override")
    await waitFor(() => expect(persona()).toHaveValue("Calm"))
    const land = holdSave()
    type(persona(), "First")
    fireEvent.click(await screen.findByRole("button", { name: "Save" }))
    await sent(1)
    type(persona(), "Calm")
    await land()
    await waitFor(() => expect(personaWrites).toEqual(["First"]))
    expect(persona()).toHaveValue("Calm")
    fireEvent.click(await screen.findByRole("button", { name: "Save" }))
    await waitFor(() => expect(personaWrites).toEqual(["First", "Calm"]))
  })
})
