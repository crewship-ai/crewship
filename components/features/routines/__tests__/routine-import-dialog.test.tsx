import { describe, it, expect, vi, beforeEach } from "vitest"
import { act, render, screen, fireEvent, waitFor, within } from "@testing-library/react"
import { toast } from "sonner"
import { ImportRoutineDialog, definitionAgents } from "../routine-import-dialog"

const h = vi.hoisted(() => ({ fetcher: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: h.fetcher }))
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn(), warning: vi.fn() } }))
vi.mock("@/hooks/use-workspace-agent-directory", () => ({
  useWorkspaceAgentDirectory: () => ({ agents: [{ id: "a1", slug: "scout", name: "Scout", crew_id: "crew_research" }], error: false }),
}))

const json = (body: unknown, status = 200) => ({ ok: status < 400, status, json: async () => body, clone() { return this }, text: async () => JSON.stringify(body) })
const bundle = JSON.stringify({
  format: "crewship-pipeline-bundle/v1",
  pipeline: { slug: "weekly-scan", name: "Weekly scan", description: "Scans", definition: { name: "weekly-scan", steps: [{ id: "a", type: "agent_run", agent_slug: "scout", prompt: "x" }, { id: "b", type: "agent_run", agent_slug: "writer", prompt: "y" }] } },
})
const crews = [
  { id: "crew_research", name: "Research" },
  { id: "crew_ops", name: "Ops" },
]

beforeEach(() => h.fetcher.mockReset())

describe("definitionAgents", () => {
  it("names the agents of the steps and loop bodies", () => {
    expect(definitionAgents({ steps: [{ id: "a", agent_slug: "x" }, { id: "l", type: "foreach", foreach: { steps: [{ id: "c", agent_slug: "y" }] } }] })).toEqual(["x", "y"])
  })
})

describe("<ImportRoutineDialog>", () => {
  it("JSON bundle becomes a draft in the chosen crew, never a live routine", async () => {
    h.fetcher.mockImplementation(async (url: string, init?: RequestInit) => {
      if (String(url).endsWith("/pipelines/drafts") && init?.method === "POST") return json({ ...JSON.parse(String(init.body)), id: "d1", revision: 1 })
      return json([])
    })
    const imported = vi.fn()
    render(<ImportRoutineDialog workspaceId="ws" crews={crews} onClose={() => {}} onImported={imported} />)
    const save = screen.getByRole("button", { name: "Import as draft" })
    fireEvent.change(screen.getByLabelText("Or paste it"), { target: { value: bundle } })
    // Crew is required and not picked for you.
    expect(save).toBeDisabled()
    fireEvent.click(screen.getByRole("radio", { name: "Research" }))
    const checks = within(screen.getByTestId("import-checks"))
    expect(checks.getByText(/Valid routine · Weekly scan · 2 steps/)).toBeInTheDocument()
    expect(checks.getByText(/writer is not in Research/)).toBeInTheDocument()
    fireEvent.click(save)
    await waitFor(() => expect(imported).toHaveBeenCalledWith("weekly-scan"))
    const urls = h.fetcher.mock.calls.map(([u]) => String(u))
    expect(urls.some((u) => u.endsWith("/pipelines/import"))).toBe(false)
    const post = h.fetcher.mock.calls.find(([, init]) => init?.method === "POST")!
    const body = JSON.parse(String(post[1].body))
    expect(body).toMatchObject({ id: "", revision: 0, slug: "weekly-scan", document: { slug: "weekly-scan", name: "Weekly scan", author_crew_id: "crew_research", definition: { name: "weekly-scan" } } })
  })

  it("warns when the imported draft could not be published", async () => {
    h.fetcher.mockImplementation(async (_url: string, init?: RequestInit) =>
      init?.method === "POST" ? json({ ...JSON.parse(String(init.body)), id: "d1", revision: 1, warning: "It uses a GitHub token" }) : json([]))
    const imported = vi.fn()
    render(<ImportRoutineDialog workspaceId="ws" crews={crews} defaultCrewId="crew_research" onClose={() => {}} onImported={imported} />)
    fireEvent.change(screen.getByLabelText("Or paste it"), { target: { value: bundle } })
    fireEvent.click(screen.getByRole("button", { name: "Import as draft" }))
    await waitFor(() => expect(imported).toHaveBeenCalledWith("weekly-scan"))
    expect(toast.warning).toHaveBeenCalledWith(expect.any(String), { description: "It uses a GitHub token" })
  })

  it("409 shows a rename field and the reason in words, not a raw status", async () => {
    h.fetcher.mockImplementation(async (_url: string, init?: RequestInit) => {
      if (init?.method !== "POST") return json([])
      const sent = JSON.parse(String(init?.body))
      if (sent.slug === "weekly-scan") return json({ error: "conflict" }, 409)
      return json({ ...sent, id: "d2", revision: 1 })
    })
    const imported = vi.fn()
    render(<ImportRoutineDialog workspaceId="ws" crews={crews} defaultCrewId="crew_ops" onClose={() => {}} onImported={imported} />)
    fireEvent.change(screen.getByLabelText("Or paste it"), { target: { value: bundle } })
    fireEvent.click(screen.getByRole("button", { name: "Import as draft" }))
    expect(await screen.findByText("A routine called “weekly-scan” already exists. Pick another ID.")).toBeInTheDocument()
    expect(screen.queryByText(/409/)).toBeNull()
    fireEvent.change(screen.getByLabelText("ID"), { target: { value: "weekly-scan-2" } })
    fireEvent.click(screen.getByRole("button", { name: "Import as draft" }))
    await waitFor(() => expect(imported).toHaveBeenCalledWith("weekly-scan-2"))
  })

  // The import never replaces: an ID in use is refused and nothing saved is
  // overwritten. The shell carries the same breadcrumb as every other door.
  it("does not promise a replace, and carries the breadcrumb", () => {
    render(<ImportRoutineDialog workspaceId="ws" crews={crews} onClose={() => {}} onImported={() => {}} />)
    const body = document.querySelector('[data-slot="dialog-content"]')?.textContent ?? ""
    expect(body).not.toMatch(/existing routine is replaced/i)
    expect(body).toMatch(/nothing already saved is overwritten/i)
    expect(screen.getByText("Routines")).toBeInTheDocument()
  })

  it("explains a paste that is not a routine", () => {
    render(<ImportRoutineDialog workspaceId="ws" crews={crews} onClose={() => {}} onImported={() => {}} />)
    fireEvent.change(screen.getByLabelText("Or paste it"), { target: { value: "not json" } })
    expect(screen.getByText(/This is not valid JSON/)).toBeInTheDocument()
    expect(screen.getByRole("button", { name: "Import as draft" })).toBeDisabled()
  })

  describe("editing while it imports", () => {
    const later = bundle.replace("Weekly scan", "Later scan").replaceAll("weekly-scan", "later-scan")
    const setup = () => {
      let land!: () => void
      let gate: Promise<void> | null = new Promise<void>((resolve) => { land = resolve })
      const sent: Record<string, unknown>[] = []
      h.fetcher.mockImplementation(async (_url: string, init?: RequestInit) => {
        if (init?.method !== "POST") return json([])
        const body = JSON.parse(String(init.body))
        sent.push(body)
        await gate
        gate = null
        return json({ ...body, id: "d1", revision: body.revision + 1 })
      })
      const calls = { onImported: vi.fn(), onSaved: vi.fn(), onClose: vi.fn() }
      const view = render(<ImportRoutineDialog workspaceId="ws" crews={crews} defaultCrewId="crew_ops" {...calls} />)
      fireEvent.change(screen.getByLabelText("Or paste it"), { target: { value: bundle } })
      fireEvent.click(screen.getByRole("button", { name: "Import as draft" }))
      return { ...calls, sent, view, land: () => act(async () => { land(); await new Promise((r) => setTimeout(r, 0)) }) }
    }

    it("closing asks before it drops a bundle cleared during the import", async () => {
      const { sent, land, onClose } = setup()
      await waitFor(() => expect(sent).toHaveLength(1))
      fireEvent.change(screen.getByLabelText("Or paste it"), { target: { value: "" } })
      fireEvent.keyDown(screen.getByRole("dialog"), { key: "Escape" })
      expect(await screen.findByText("Discard this bundle?")).toBeInTheDocument()
      expect(onClose).not.toHaveBeenCalled()
      await land()
    })

    it("closing asks before it drops the first bundle put back while a newer one is saved", async () => {
      const { sent, land, onImported } = setup()
      await waitFor(() => expect(sent).toHaveLength(1))
      const field = () => screen.getByLabelText("Or paste it")
      fireEvent.change(field(), { target: { value: later } })
      await land()
      let finish!: () => void
      const gate = new Promise<void>((resolve) => { finish = resolve })
      h.fetcher.mockImplementation(async (_url: string, init?: RequestInit) => {
        if (init?.method !== "POST") return json([])
        const body = JSON.parse(String(init.body))
        sent.push(body)
        await gate
        return json({ ...body, revision: body.revision + 1 })
      })
      fireEvent.click(screen.getByRole("button", { name: "Save changes" }))
      await waitFor(() => expect(sent).toHaveLength(2))
      fireEvent.change(field(), { target: { value: bundle } })
      fireEvent.keyDown(screen.getByRole("dialog"), { key: "Escape" })
      expect(await screen.findByText("Discard this bundle?")).toBeInTheDocument()
      fireEvent.click(screen.getByRole("button", { name: "Keep editing" }))
      await act(async () => { finish(); await new Promise((r) => setTimeout(r, 0)) })
      expect(onImported).not.toHaveBeenCalled()
      expect(field()).toHaveValue(bundle)
    })

    it("keeps a newer bundle and saves it into the same draft", async () => {
      const { sent, land, onImported, onSaved } = setup()
      await waitFor(() => expect(sent).toHaveLength(1))
      fireEvent.change(screen.getByLabelText("Or paste it"), { target: { value: later } })
      await land()
      expect(onImported).not.toHaveBeenCalled()
      expect(onSaved).toHaveBeenCalledTimes(1)
      expect(screen.getByLabelText("Or paste it")).toHaveValue(later)

      fireEvent.click(screen.getByRole("button", { name: "Save changes" }))
      await waitFor(() => expect(onImported).toHaveBeenCalledWith("later-scan"))
      expect(sent[1]).toMatchObject({ id: "d1", revision: 1, slug: "later-scan", document: { slug: "later-scan", name: "Later scan" } })
    })

    it("saves a draft again under the same ID and revision when the answer to its second save broke off", async () => {
      const { sent, land, onImported } = setup()
      await waitFor(() => expect(sent).toHaveLength(1))
      fireEvent.change(screen.getByLabelText("Or paste it"), { target: { value: later } })
      await land()
      const urls: string[] = []
      h.fetcher.mockImplementation(async (url: string, init?: RequestInit) => {
        if (init?.method !== "POST") { urls.push(String(url)); return json([]) }
        sent.push(JSON.parse(String(init.body)))
        // The second save went through, so the third finds a newer revision.
        return sent.length === 2 ? { ...json(null), json: async () => { throw new SyntaxError("cut off") } } : json({ error: "conflict" }, 409)
      })
      fireEvent.click(screen.getByRole("button", { name: "Save changes" }))
      expect(await screen.findByText(/couldn’t confirm the save.*Save again/)).toBeInTheDocument()
      expect(screen.getByLabelText("Or paste it")).toHaveValue(later)

      fireEvent.click(screen.getByRole("button", { name: "Save changes" }))
      expect(await screen.findByText(/may have gone through. Close this and open the draft/)).toBeInTheDocument()
      expect(sent.slice(1).map(({ id, revision }) => ({ id, revision }))).toEqual([{ id: "d1", revision: 1 }, { id: "d1", revision: 1 }])
      expect(urls.filter((url) => url.endsWith("/draft"))).toEqual([])
      expect(onImported).not.toHaveBeenCalled()
    })

    // The save may have given the draft another ID: the old one opens nothing, or somebody else's routine.
    it.each([
      ["Cancel", "right away"], ["Escape", "right away"], ["Cancel", "after a 409"], ["Escape", "after a 409"],
    ])("opens nothing when it is closed with %s %s, once a save was not confirmed", async (how, when) => {
      const { sent, land, onImported, onClose } = setup()
      await waitFor(() => expect(sent).toHaveLength(1))
      fireEvent.change(screen.getByLabelText("Or paste it"), { target: { value: later } })
      await land()
      h.fetcher.mockImplementation(async (_url: string, init?: RequestInit) => {
        if (init?.method !== "POST") return json([])
        sent.push(JSON.parse(String(init.body)))
        return sent.length === 2 ? { ...json(null), json: async () => { throw new SyntaxError("cut off") } } : json({ error: "conflict" }, 409)
      })
      fireEvent.click(screen.getByRole("button", { name: "Save changes" }))
      await screen.findByText(/couldn’t confirm the save.*Save again/)
      if (when === "after a 409") {
        fireEvent.click(screen.getByRole("button", { name: "Save changes" }))
        await screen.findByText(/may have gone through/)
      }
      if (how === "Cancel") fireEvent.click(screen.getByRole("button", { name: "Cancel" }))
      else fireEvent.keyDown(screen.getByLabelText("Or paste it"), { key: "Escape" })
      fireEvent.click(await screen.findByRole("button", { name: "Discard" }))
      await waitFor(() => expect(onClose).toHaveBeenCalledTimes(1))
      expect(onImported).not.toHaveBeenCalled()
    })

    it("opens the imported draft when the newer bundle is thrown away", async () => {
      const { sent, land, onImported, onClose } = setup()
      await waitFor(() => expect(sent).toHaveLength(1))
      fireEvent.change(screen.getByLabelText("Or paste it"), { target: { value: later } })
      await land()
      fireEvent.click(screen.getByRole("button", { name: "Cancel" }))
      fireEvent.click(await screen.findByRole("button", { name: "Discard" }))
      await waitFor(() => expect(onImported).toHaveBeenCalledWith("weekly-scan"))
      expect(onClose).not.toHaveBeenCalled()
    })

    it("opens nothing when the dialog was closed before the import finished", async () => {
      const { sent, land, onImported, onSaved, view } = setup()
      await waitFor(() => expect(sent).toHaveLength(1))
      view.unmount()
      await land()
      expect(onSaved).toHaveBeenCalledTimes(1)
      expect(onImported).not.toHaveBeenCalled()
    })
  })

  it("does not import a second draft, nor take one over, when the answer broke off", async () => {
    let posts = 0
    h.fetcher.mockImplementation(async (url: string, init?: RequestInit) => {
      if (init?.method === "POST") { posts++; return { ...json(null), json: async () => { throw new SyntaxError("cut off") } } }
      if (String(url).endsWith("/weekly-scan/draft")) return json({ id: "d1", slug: "weekly-scan", revision: 1, document: {} })
      return json([])
    })
    const imported = vi.fn()
    render(<ImportRoutineDialog workspaceId="ws" crews={crews} defaultCrewId="crew_ops" onClose={() => {}} onImported={imported} />)
    fireEvent.change(screen.getByLabelText("Or paste it"), { target: { value: bundle } })
    fireEvent.click(screen.getByRole("button", { name: "Import as draft" }))
    expect(await screen.findByText(/Check the list of routines before creating it again/)).toBeInTheDocument()
    // Another ID would make a second draft: it is not offered either.
    fireEvent.change(screen.getByLabelText(/^ID/), { target: { value: "another-id" } })
    expect(screen.getByRole("button", { name: "Import as draft" })).toBeDisabled()
    fireEvent.keyDown(screen.getByRole("dialog"), { key: "Enter", metaKey: true })
    expect(imported).not.toHaveBeenCalled()
    expect(screen.getByLabelText("Or paste it")).toHaveValue(bundle)
    expect(posts).toBe(1)
  })
})
