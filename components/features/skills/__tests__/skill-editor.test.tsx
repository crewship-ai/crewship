import { beforeEach, describe, expect, it, vi } from "vitest"
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { SkillEditor, type SkillEditorTarget } from "@/components/features/skills/skill-editor"
import type { SkillDetail } from "@/components/features/skills/skills-model"

const apiFetch = vi.fn()
vi.mock("@/lib/api-fetch", async (importActual) => ({
  ...(await importActual<typeof import("@/lib/api-fetch")>()),
  apiFetch: (...a: unknown[]) => apiFetch(...a),
}))
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn(), warning: vi.fn() } }))

const ok = (body: unknown, status = 200) => Promise.resolve(new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } }))

function setup(target: SkillEditorTarget, taken: string[] = []) {
  const onSaved = vi.fn()
  const onClose = vi.fn()
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { mutations: { retry: false } } })}>
      <SkillEditor target={target} workspaceId="ws_1" takenSlugs={new Set(taken)} onClose={onClose} onSaved={onSaved} />
    </QueryClientProvider>,
  )
  return { onSaved, onClose }
}

const sentContent = (call: number) => JSON.parse(apiFetch.mock.calls[call][1].body).content as string

const skill: SkillDetail = {
  id: "sk_1", name: "File Crafter", slug: "file-crafter", display_name: "File Crafter", description: "Create files",
  version: "1.2.0", author: "ops", category: "CODING", source: "CUSTOM", icon: "terminal", tags: '["files"]',
  needs_credentials: ["GH_TOKEN"], content: "## Instructions\n1. Write it", license: "MIT", agent_count: 0,
}

describe("SkillEditor", () => {
  beforeEach(() => { apiFetch.mockReset() })

  it("writes a skill by hand with the icon and domain picked here", async () => {
    apiFetch.mockImplementation(() => ok({ skill_id: "sk_new", slug: "invoice-matcher", name: "Invoice Matcher", created: true }, 201))
    const { onSaved } = setup({ kind: "new" })

    fireEvent.click(screen.getByRole("radio", { name: /Write it/ }))
    fireEvent.change(screen.getByPlaceholderText("Invoice matcher"), { target: { value: "Invoice Matcher" } })
    fireEvent.click(screen.getByRole("radio", { name: "Finance" }))
    fireEvent.change(screen.getByLabelText(/When should agents use it/), { target: { value: "Match payments: by amount" } })
    fireEvent.change(screen.getByLabelText(/Credentials it needs/), { target: { value: "FAKTUROID_TOKEN" } })

    fireEvent.click(screen.getByRole("button", { name: "Change skill icon" }))
    fireEvent.click(screen.getByRole("radio", { name: "Receipt" }))
    fireEvent.click(screen.getByRole("button", { name: "Use this icon" }))

    fireEvent.click(screen.getByRole("button", { name: "Create skill" }))
    await waitFor(() => expect(onSaved).toHaveBeenCalledWith("sk_new"))

    expect(apiFetch).toHaveBeenCalledTimes(1)
    expect(apiFetch.mock.calls[0][0]).toBe("/api/v1/workspaces/ws_1/skills/import")
    const md = sentContent(0)
    expect(md).toMatch(/^---\nname: invoice-matcher\ndisplay_name: "Invoice Matcher"\ndescription: "Match payments: by amount"\n/)
    expect(md).toContain("category: FINANCE\nicon: receipt\ncredential_requirements:\n  - FAKTUROID_TOKEN\n---")
    expect(md).toContain("## When to Activate")
  })

  it("opens a chat's proposal written out, prefilled, and saves it as a new skill (K4 Edit first)", async () => {
    apiFetch.mockImplementation(() => ok({ skill_id: "sk_wd", slug: "weekly-digest", name: "Weekly digest", created: true }, 201))
    const { onSaved } = setup({ kind: "prefill", name: "Weekly digest", description: "Summarize the week", body: "# Weekly digest\n1. Collect links\n2. Write summary" })
    expect(screen.queryByRole("radio", { name: /Describe it/ })).toBeNull()
    expect(screen.getByPlaceholderText("Invoice matcher")).toHaveValue("Weekly digest")
    expect(screen.getByLabelText(/When should agents use it/)).toHaveValue("Summarize the week")
    expect((screen.getByLabelText(/^Instructions/) as HTMLTextAreaElement).value).toContain("1. Collect links")
    fireEvent.click(screen.getByRole("button", { name: "Create skill" }))
    await waitFor(() => expect(onSaved).toHaveBeenCalledWith("sk_wd"))
    expect(sentContent(0)).toMatch(/^---\nname: weekly-digest\n/)
    expect(sentContent(0)).toContain("2. Write summary")
  })

  it("has Claude write it, then saves the icon and domain the generator ignores", async () => {
    apiFetch
      .mockImplementationOnce(() => ok({ skill_id: "sk_gen", slug: "invoice-matcher", content: "---\nname: Invoice matcher\ndescription: Match\ncategory: DATA\n---\n# Invoice matcher\n" }, 201))
      .mockImplementationOnce(() => ok({ skill_id: "sk_gen", slug: "invoice-matcher", name: "Invoice Matcher", created: false }, 201))
    const { onSaved } = setup({ kind: "new" })

    fireEvent.change(screen.getByPlaceholderText("Invoice matcher"), { target: { value: "Invoice Matcher" } })
    fireEvent.click(screen.getByRole("radio", { name: "Finance" }))
    fireEvent.change(screen.getByLabelText(/What should it do/), { target: { value: "Match incoming payments to open invoices by amount." } })
    fireEvent.click(screen.getByRole("button", { name: "Write skill" }))

    await waitFor(() => expect(onSaved).toHaveBeenCalledWith("sk_gen"))
    expect(apiFetch.mock.calls[0][0]).toBe("/api/v1/workspaces/ws_1/skills/generate")
    expect(JSON.parse(apiFetch.mock.calls[0][1].body)).toEqual({ slug: "invoice-matcher", prompt: "Match incoming payments to open invoices by amount." })
    expect(apiFetch.mock.calls[1][0]).toBe("/api/v1/workspaces/ws_1/skills/import")
    expect(sentContent(1)).toBe('---\nname: invoice-matcher\ndescription: Match\ncategory: FINANCE\ndisplay_name: "Invoice Matcher"\n---\n# Invoice matcher\n')
  })

  it("will not let a new skill silently update one that exists", () => {
    setup({ kind: "new" }, ["file-crafter"])
    fireEvent.change(screen.getByPlaceholderText("Invoice matcher"), { target: { value: "File Crafter" } })
    fireEvent.change(screen.getByLabelText(/What should it do/), { target: { value: "Create files and directories for the task." } })
    expect(screen.getByText("A skill called file-crafter already exists. Pick another name.")).toBeInTheDocument()
    expect(screen.getByRole("button", { name: "Write skill" })).toBeDisabled()
  })

  it("edits under the same slug and keeps what the form does not show", async () => {
    apiFetch.mockImplementation(() => ok({ skill_id: "sk_1", slug: "file-crafter", name: "File Crafter", created: false }, 201))
    const { onSaved } = setup({ kind: "edit", skill })

    expect(screen.queryByRole("radio", { name: /Describe it/ })).not.toBeInTheDocument()
    fireEvent.change(screen.getByPlaceholderText("Invoice matcher"), { target: { value: "File Smith" } })
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }))
    await waitFor(() => expect(onSaved).toHaveBeenCalledWith("sk_1"))

    const md = sentContent(0)
    expect(md).toContain("name: file-crafter\ndisplay_name: \"File Smith\"")
    expect(md).toContain("version: 1.2.0\nauthor: ops\nlicense: MIT\ncategory: CODING\nicon: terminal")
    expect(md).toContain("credential_requirements:\n  - GH_TOKEN\ntags:\n  - files")
    expect(md.endsWith("## Instructions\n1. Write it\n")).toBe(true)
  })

  it("shows the importer's refusal instead of closing", async () => {
    apiFetch.mockImplementation(() => ok({ detail: "skill \"file-crafter\" is BUNDLED" }, 409))
    const { onSaved } = setup({ kind: "edit", skill })
    fireEvent.change(screen.getByPlaceholderText("Invoice matcher"), { target: { value: "File Smith" } })
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }))
    expect(await screen.findByText(/is BUNDLED/)).toBeInTheDocument()
    expect(onSaved).not.toHaveBeenCalled()
  })

  it("rejects a credential that is not an environment variable name", () => {
    setup({ kind: "edit", skill })
    fireEvent.change(screen.getByLabelText(/Credentials it needs/), { target: { value: "gh-token" } })
    expect(screen.getByText(/gh-token is not an environment variable name/)).toBeInTheDocument()
    expect(screen.getByRole("button", { name: "Save changes" })).toBeDisabled()
  })

  describe("typing while it saves", () => {
    /** The next request answers only once `land` is called. */
    const slow = (body: unknown) => {
      let land!: () => void
      const gate = new Promise<void>((resolve) => { land = resolve })
      apiFetch.mockImplementationOnce(async () => { await gate; return ok(body) })
      return async () => { await act(async () => { land(); await new Promise((r) => setTimeout(r)) }) }
    }
    const name = () => screen.getByPlaceholderText("Invoice matcher")
    const type = (field: HTMLElement, value: string) => fireEvent.change(field, { target: { value } })
    const imported = { skill_id: "sk_1", slug: "file-crafter", name: "First", created: false }

    it.each([
      ["newer instructions", "Later"],
      ["the old instructions put back", "## Instructions\n1. Write it"],
    ])("an edited skill stays open with %s, and the next save sends them", async (_, later) => {
      const land = slow(imported)
      const { onSaved, onClose } = setup({ kind: "edit", skill })
      const body = () => screen.getByLabelText(/^Instructions/)
      type(body(), "First")
      fireEvent.click(screen.getByRole("button", { name: "Save changes" }))
      await waitFor(() => expect(sentContent(0)).toContain("First"))
      type(body(), later)
      await land()

      expect(onSaved).not.toHaveBeenCalled()
      expect(onClose).not.toHaveBeenCalled()
      expect(body()).toHaveValue(later)
      expect(screen.getByText("Saved. What you changed meanwhile is not saved yet.")).toBeInTheDocument()

      apiFetch.mockImplementation(() => ok(imported))
      fireEvent.click(screen.getByRole("button", { name: "Save changes" }))
      await waitFor(() => expect(onSaved).toHaveBeenCalledWith("sk_1"))
      expect(sentContent(1).trimEnd().endsWith(later)).toBe(true)
    })

    it("a new skill renamed while it is created is saved again as the same skill", async () => {
      const made = { skill_id: "sk_new", slug: "first", name: "First", created: true }
      const land = slow(made)
      const { onSaved } = setup({ kind: "prefill", name: "First", description: "Use it", body: "Text" })
      fireEvent.click(screen.getByRole("button", { name: "Create skill" }))
      await waitFor(() => expect(apiFetch).toHaveBeenCalledTimes(1))
      type(name(), "Later")
      await land()
      expect(onSaved).not.toHaveBeenCalled()
      expect(name()).toHaveValue("Later")

      apiFetch.mockImplementation(() => ok(made))
      fireEvent.click(screen.getByRole("button", { name: "Save changes" }))
      await waitFor(() => expect(onSaved).toHaveBeenCalledWith("sk_new"))
      expect(sentContent(1)).toContain("name: first\ndisplay_name: Later")
    })

    it("closing during the save asks before it drops the old name put back", async () => {
      const land = slow(imported)
      const { onClose, onSaved } = setup({ kind: "edit", skill })
      type(name(), "First")
      fireEvent.click(screen.getByRole("button", { name: "Save changes" }))
      await waitFor(() => expect(apiFetch).toHaveBeenCalledTimes(1))
      type(name(), "File Crafter")
      fireEvent.keyDown(screen.getByRole("dialog"), { key: "Escape" })
      fireEvent.click(await screen.findByRole("button", { name: "Keep editing" }))
      await land()
      expect(onClose).not.toHaveBeenCalled()
      expect(onSaved).not.toHaveBeenCalled()
      expect(name()).toHaveValue("File Crafter")
    })

    it.each([
      ["the first name", false],
      ["a later name", true],
    ])("a skill Claude has written stays open when %s is refused", async (_, renamed) => {
      const saved = { skill_id: "sk_gen", slug: "first", name: "First", created: false }
      const land = slow({ skill_id: "sk_gen", slug: "first", content: "---\nname: first\n---\n# Written\n" })
      if (renamed) apiFetch.mockImplementationOnce(() => ok(saved))
      apiFetch.mockImplementationOnce(() => ok({ error: "Refused by policy" }, 403))
      const { onSaved } = setup({ kind: "new" })
      type(name(), "First")
      type(screen.getByLabelText(/What should it do/), "Match incoming payments to open invoices by amount.")
      fireEvent.click(screen.getByRole("button", { name: "Write skill" }))
      await waitFor(() => expect(apiFetch).toHaveBeenCalledTimes(1))
      if (renamed) type(name(), "Later")
      await land()
      if (renamed) fireEvent.click(await screen.findByRole("button", { name: "Save changes" }))

      expect(await screen.findByText(/Refused by policy/)).toBeInTheDocument()
      expect(onSaved).not.toHaveBeenCalled()
      expect(name()).toHaveValue(renamed ? "Later" : "First")

      apiFetch.mockImplementation(() => ok(saved))
      fireEvent.click(screen.getByRole("button", { name: "Save changes" }))
      await waitFor(() => expect(onSaved).toHaveBeenCalledWith("sk_gen"))
      expect(apiFetch.mock.calls.filter(([url]) => String(url).endsWith("/generate"))).toHaveLength(1)
    })

    it("a new skill whose later edits are thrown away still opens", async () => {
      const land = slow({ skill_id: "sk_new", slug: "first", name: "First", created: true })
      const { onSaved, onClose } = setup({ kind: "prefill", name: "First", description: "Use it", body: "Text" })
      fireEvent.click(screen.getByRole("button", { name: "Create skill" }))
      await waitFor(() => expect(apiFetch).toHaveBeenCalledTimes(1))
      type(name(), "Later")
      await land()
      fireEvent.click(screen.getByRole("button", { name: "Cancel" }))
      fireEvent.click(await screen.findByRole("button", { name: "Discard" }))
      await waitFor(() => expect(onSaved).toHaveBeenCalledWith("sk_new"))
      expect(onClose).not.toHaveBeenCalled()
    })

    it("a skill Claude has written is not written again for a later rename", async () => {
      const land = slow({ skill_id: "sk_gen", slug: "first", content: "---\nname: first\n---\n# Written by Claude\n" })
      apiFetch.mockImplementation(() => ok({ skill_id: "sk_gen", slug: "first", name: "First", created: false }))
      const { onSaved } = setup({ kind: "new" })
      type(name(), "First")
      type(screen.getByLabelText(/What should it do/), "Match incoming payments to open invoices by amount.")
      fireEvent.click(screen.getByRole("button", { name: "Write skill" }))
      await waitFor(() => expect(apiFetch).toHaveBeenCalledTimes(1))
      expect(screen.getByLabelText(/What should it do/)).toHaveAttribute("readonly")
      type(name(), "Later")
      await land()
      await waitFor(() => expect(apiFetch).toHaveBeenCalledTimes(2))
      expect(onSaved).not.toHaveBeenCalled()

      fireEvent.click(await screen.findByRole("button", { name: "Save changes" }))
      await waitFor(() => expect(onSaved).toHaveBeenCalledWith("sk_gen"))
      expect(apiFetch.mock.calls.map(([url]) => String(url).split("/").pop())).toEqual(["generate", "import", "import"])
      expect(sentContent(2)).toContain("display_name: Later")
      expect(sentContent(2)).toContain("# Written by Claude")
    })
  })

  describe("when the answer to a finished save breaks off", () => {
    const cutOff = () => Promise.resolve(new Response('{"skill_id":"sk', { status: 201 }))
    const create = () => {
      const view = setup({ kind: "prefill", name: "First", description: "Use it", body: "Text" })
      fireEvent.click(screen.getByRole("button", { name: "Create skill" }))
      return view
    }

    it.each([
      ["the list has it", [{ id: "sk_new", slug: "first", name: "First", display_name: "First", description: "Use it" }]],
      ["the list does not have it", []],
    ])("does not create a second one, nor take one over, when %s", async (_, rows) => {
      apiFetch.mockImplementationOnce(cutOff).mockImplementation(() => ok(rows))
      const { onSaved } = create()
      expect(await screen.findByText(/Check the Skills page before creating it again/)).toBeInTheDocument()
      fireEvent.change(screen.getByPlaceholderText("Invoice matcher"), { target: { value: "Later" } })
      expect(screen.getByRole("button", { name: "Create skill" })).toBeDisabled()
      expect(onSaved).not.toHaveBeenCalled()
      expect(apiFetch.mock.calls.filter(([, init]) => init?.method === "POST")).toHaveLength(1)
    })

    it("does not have Claude write a second one, nor change one that has its slug", async () => {
      const theirs = { id: "other", slug: "first", name: "First", content: "---\nname: first\n---\n# Theirs\n" }
      apiFetch.mockImplementationOnce(cutOff).mockImplementation((url: string) => ok(url.includes("/skills/other") ? theirs : [theirs]))
      setup({ kind: "new" })
      fireEvent.change(screen.getByPlaceholderText("Invoice matcher"), { target: { value: "First" } })
      fireEvent.change(screen.getByLabelText(/What should it do/), { target: { value: "Match incoming payments to open invoices by amount." } })
      fireEvent.click(screen.getByRole("button", { name: "Write skill" }))
      expect(await screen.findByText(/Check the Skills page before creating it again/)).toBeInTheDocument()
      expect(screen.getByRole("button", { name: "Write skill" })).toBeDisabled()
      expect(apiFetch.mock.calls.filter(([, init]) => init?.method === "POST")).toHaveLength(1)
    })

    it("an edited skill can be saved again", async () => {
      apiFetch.mockImplementationOnce(cutOff)
        .mockImplementation(() => ok({ skill_id: "sk_1", slug: "file-crafter", name: "File Crafter", created: false }))
      const { onSaved } = setup({ kind: "edit", skill })
      fireEvent.change(screen.getByLabelText(/^Instructions/), { target: { value: "First" } })
      fireEvent.click(screen.getByRole("button", { name: "Save changes" }))
      await screen.findByText(/couldn’t confirm the save/)
      fireEvent.change(screen.getByLabelText(/^Instructions/), { target: { value: skill.content } })
      fireEvent.click(screen.getByRole("button", { name: "Save changes" }))
      await waitFor(() => expect(onSaved).toHaveBeenCalledWith("sk_1"))
      expect(sentContent(1).trimEnd().endsWith("1. Write it")).toBe(true)
    })
  })
})
