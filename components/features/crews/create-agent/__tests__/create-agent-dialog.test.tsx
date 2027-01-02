import { readFileSync } from "node:fs"
import path from "node:path"

import { describe, it, expect, vi, beforeEach, afterEach } from "vitest"
import { render, screen, fireEvent, waitFor, cleanup, within } from "@testing-library/react"
import { _resetWorkspaceStoreForTests, refreshWorkspaceSettings } from "@/hooks/use-workspace"
import { CreateAgentDialog } from "../create-agent-dialog"

/** New agent is a wizard: Create agent lives on its last step. */
function createButton() {
  const jump = screen.queryByRole("button", { name: "Step 4: Instructions" })
  if (jump) fireEvent.click(jump)
  return screen.getByRole("button", { name: /create agent/i })
}


// These standalone dialogs normally run under the dashboard workspace loader.
// Load the real store rather than disabling the transport availability gate.
beforeEach(async () => {
  cleanup()
  _resetWorkspaceStoreForTests()
  const bootstrap = vi.spyOn(global, "fetch").mockImplementation(async (input) =>
    String(input) === "/api/v1/workspaces"
      ? new Response(JSON.stringify([{ id: "ws-1", name: "Test workspace", slug: "test-workspace", currentUserRole: "OWNER", currentUserCapabilities: [] }]))
      : new Response("{}", { status: 404 }),
  )
  await refreshWorkspaceSettings()
  bootstrap.mockRestore()
})

// Stub next/navigation — the dialog calls router.replace on success.
vi.mock("next/navigation", () => ({
  useRouter: () => ({ replace: vi.fn(), push: vi.fn() }),
}))

// Stub sonner toasts so we can assert without rendering them.
vi.mock("sonner", () => ({
  toast: { success: vi.fn(), error: vi.fn() },
}))

// Avoid loading the real DiceBear styles (large) — getAgentAvatarUrl is fine
// to call, it just returns a data URI; nothing to mock.

const CREWS = [
  { id: "c1", slug: "engineering", name: "Engineering" },
  { id: "c2", slug: "research", name: "Research" },
]

/**
 * The dialog reads two catalogues on mount — GET /api/v1/integrations and
 * GET /api/v1/notification-channels — for the Tools & notifications section.
 * vitest.setup.ts fails any unmocked network call, so every test needs an
 * answer for them whether or not it cares about the section.
 *
 * Answering them here rather than per-test also keeps the submit assertions
 * honest: they are about the POST /api/v1/agents call, not about the dialog
 * happening to make exactly one request in its whole life.
 */
function catalogueResponse(url: string): Response | null {
  if (url.includes("/api/v1/integrations")) {
    return new Response("[]", { status: 200, headers: { "Content-Type": "application/json" } })
  }
  if (url.includes("/api/v1/notification-channels")) {
    return new Response('{"channels":[]}', { status: 200, headers: { "Content-Type": "application/json" } })
  }
  return null
}

/** Stub fetch: catalogues answered, everything else served by `rest`. */
function stubFetch(rest: () => Response | Promise<Response>) {
  return vi.spyOn(global, "fetch").mockImplementation(async (url) => {
    return catalogueResponse(String(url)) ?? (await rest())
  })
}

/** The POST the dialog exists to make, picked out of the catalogue traffic. */
function agentsPost(spy: ReturnType<typeof stubFetch>) {
  return spy.mock.calls.find(
    ([url, init]) => String(url).includes("/api/v1/agents") && init?.method === "POST",
  )
}

describe("CreateAgentDialog", () => {
  beforeEach(() => {
    vi.restoreAllMocks()
    // Default: catalogues answered, anything else is a test that forgot to
    // say what it expects.
    stubFetch(() => new Response("{}", { status: 200 }))
  })
  afterEach(() => {
    vi.restoreAllMocks()
  })

  function renderDialog(
    overrides: Partial<Parameters<typeof CreateAgentDialog>[0]> = {},
    chooseProvider = true,
  ) {
    const props = {
      workspaceId: "ws-1",
      open: true,
      onOpenChange: vi.fn(),
      defaultCrewSlug: "engineering",
      crews: CREWS,
      onCreated: vi.fn(),
      ...overrides,
    }
    const utils = render(<CreateAgentDialog {...props} />)
    if (!props.agent && chooseProvider) {
      fireEvent.click(screen.getByRole("button", { name: "Step 2: Model" }))
      fireEvent.click(screen.getByRole("radio", { name: "Anthropic" }))
      fireEvent.click(screen.getByRole("button", { name: "Step 1: Who" }))
    }
    return { ...utils, props }
  }

  it("requires an explicit provider choice before creating, including the keyboard shortcut", async () => {
    const spy = stubFetch(() => new Response(JSON.stringify({ id: "a1", name: "Test", slug: "test" }), { status: 201 }))
    renderDialog({}, false)
    fireEvent.change(screen.getByPlaceholderText("Filip"), { target: { value: "Test" } })
    // On the last step without a provider: Create is disabled, and the
    // shortcut sends the person back to Model instead of creating.
    expect(createButton()).toBeDisabled()
    fireEvent.keyDown(document.querySelector('[data-slot="dialog-content"]')!, { key: "Enter", ctrlKey: true })
    expect(agentsPost(spy)).toBeUndefined()
    expect(screen.queryAllByRole("radio", { checked: true }).filter((r) => ["Anthropic", "OpenAI", "Google"].includes(r.getAttribute("aria-label") ?? r.textContent ?? ""))).toHaveLength(0)
    fireEvent.click(screen.getByRole("radio", { name: "OpenAI" }))
    expect(screen.getByRole("radio", { name: /Codex/ })).toHaveAttribute("aria-checked", "true")
    fireEvent.click(createButton())
    await waitFor(() => expect(agentsPost(spy)).toBeDefined())
    expect(JSON.parse(agentsPost(spy)![1]!.body as string)).toMatchObject({ llm_provider: "OPENAI", cli_adapter: "CODEX_CLI" })
  })

  it("renders header + footer with disabled Create when name is empty", () => {
    renderDialog()
    expect(screen.getByText("New agent in Engineering")).toBeInTheDocument()
    const createBtn = createButton()
    expect(createBtn).toBeDisabled()
  })

  it("shows the empty-crews banner when crews list is empty", () => {
    renderDialog({ crews: [], defaultCrewSlug: null })
    expect(screen.getByText(/no crews yet/i)).toBeInTheDocument()
  })

  it("does NOT show empty-crews banner when crews are present", () => {
    renderDialog()
    expect(screen.queryByText(/no crews yet/i)).not.toBeInTheDocument()
  })

  // ── The shared shell ────────────────────────────────────────────────
  // This surface used to draw its own modal: a bare DialogContent pinned
  // to sm:max-w-[640px] with a hand-rolled header, a scrollport that
  // swallowed the footer's height budget, and a window-level ⌘↵ listener.
  // It now mounts components/layout/create-surface.tsx like every other
  // create door, so the assertions below are about the SHELL, not about
  // anything this dialog draws itself.
  it("mounts the shared CreateSurface shell at size md (New agent is M 640)", () => {
    renderDialog()
    const content = document.querySelector('[data-slot="dialog-content"]')
    expect(content).not.toBeNull()
    const cls = content!.className
    // The shell's own geometry: the surface group, the fixed lg width,
    // and the bottom-sheet breakpoint it brings for free.
    expect(cls).toContain("group/surface")
    expect(cls).toContain("sm:max-w-[640px]")
    expect(cls).toContain("max-sm:rounded-t-2xl")
  })

  it("still issues the same POST from inside the shell", async () => {
    const fetchSpy = stubFetch(() =>
      new Response(JSON.stringify({ id: "a1", name: "Filip", slug: "filip" }), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      }),
    )
    renderDialog()

    // The primary lives in the shell's footer now, outside the scrollport.
    const content = document.querySelector('[data-slot="dialog-content"]')!
    fireEvent.change(screen.getByPlaceholderText("Filip"), { target: { value: "Filip" } })
    const createBtn = createButton()
    expect(content.contains(createBtn)).toBe(true)
    fireEvent.click(createBtn)

    await waitFor(() => expect(agentsPost(fetchSpy)).toBeDefined())
    const [url, init] = agentsPost(fetchSpy)!
    expect(String(url)).toContain("/api/v1/agents")
    expect((init as RequestInit).method).toBe("POST")
  })

  it("shows a refusal band — not just a toast — when the server says no", async () => {
    stubFetch(() => new Response("slug taken", { status: 409 }))
    renderDialog()
    fireEvent.change(screen.getByPlaceholderText("Filip"), { target: { value: "Filip" } })
    fireEvent.click(createButton())

    // The band sits between the body and the footer, so it cannot be
    // scrolled past the way the old toast could be missed entirely.
    const band = await screen.findByRole("alert")
    expect(band).toHaveTextContent(/slug taken/i)
  })

  // #2862: a refusal that names a field is shown under that field, in the
  // server's words — not as a toast of the raw JSON body.
  it("shows a slug conflict under the Slug field instead of toasting JSON", async () => {
    const { toast } = await import("sonner")
    stubFetch(() => new Response(JSON.stringify({
      error: "Agent slug already taken in this workspace", code: "agent_slug_taken", field: "slug",
    }), { status: 409 }))
    const { props } = renderDialog()
    fireEvent.change(screen.getByPlaceholderText("Filip"), { target: { value: "Filip" } })
    fireEvent.click(createButton())

    const slug = screen.getByLabelText("Slug")
    await waitFor(() => expect(slug).toHaveAttribute("aria-invalid", "true"))
    const message = document.getElementById("agent-slug-error")
    expect(message).toHaveTextContent("Agent slug already taken in this workspace")
    expect(slug).toHaveAttribute("aria-describedby", "agent-slug-error")
    expect(vi.mocked(toast.error)).not.toHaveBeenCalled()
    expect(document.body.textContent).not.toContain('{"error"')
    expect(props.onOpenChange).not.toHaveBeenCalled()

    // A new slug is a new question: the message goes with the old one.
    fireEvent.change(slug, { target: { value: "filip-2" } })
    await waitFor(() => expect(document.getElementById("agent-slug-error")).toBeNull())
  })

  it("shows a second-lead refusal under the Role field", async () => {
    stubFetch(() => new Response(JSON.stringify({
      error: "Crew already has a lead agent", code: "crew_lead_exists", field: "agent_role",
    }), { status: 409 }))
    renderDialog()
    fireEvent.change(screen.getByPlaceholderText("Filip"), { target: { value: "Filip" } })
    fireEvent.click(createButton())
    expect(await screen.findByText("Crew already has a lead agent")).toBeInTheDocument()
  })

  it("asks before throwing away typed input on Esc", async () => {
    const onOpenChange = vi.fn()
    renderDialog({ onOpenChange })
    fireEvent.change(screen.getByPlaceholderText("Filip"), { target: { value: "Filip" } })

    fireEvent.keyDown(document.body, { key: "Escape", code: "Escape" })

    // The shell's discard guard: the dialog does not close until confirmed.
    await screen.findByText(/unsaved input/i)
    expect(onOpenChange).not.toHaveBeenCalledWith(false)
  })

  it("shows validation hint when name is too short", () => {
    renderDialog()
    const nameInput = screen.getByPlaceholderText("Filip") as HTMLInputElement
    fireEvent.change(nameInput, { target: { value: "X" } })
    expect(screen.getByText(/at least 2 characters/i)).toBeInTheDocument()
  })

  it("auto-derives slug from name", () => {
    renderDialog()
    const nameInput = screen.getByPlaceholderText("Filip") as HTMLInputElement
    fireEvent.change(nameInput, { target: { value: "Filip Test" } })
    const slugInput = screen.getByPlaceholderText("filip") as HTMLInputElement
    expect(slugInput.value).toBe("filip-test")
  })

  it("preserves user-typed slug when manually edited", () => {
    renderDialog()
    const slugInput = screen.getByPlaceholderText("filip") as HTMLInputElement
    fireEvent.change(slugInput, { target: { value: "manual-slug" } })
    const nameInput = screen.getByPlaceholderText("Filip") as HTMLInputElement
    fireEvent.change(nameInput, { target: { value: "Different Name" } })
    expect(slugInput.value).toBe("manual-slug")
  })

  it("submits the right body shape and signals onCreated on success", async () => {
    const fetchSpy = stubFetch(() =>
      new Response(JSON.stringify({ id: "a1", name: "Filip", slug: "filip" }), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      }),
    )

    const { props } = renderDialog()

    // Fill the minimum required fields.
    const nameInput = screen.getByPlaceholderText("Filip") as HTMLInputElement
    fireEvent.change(nameInput, { target: { value: "Filip" } })

    // Submit.
    const createBtn = createButton()
    expect(createBtn).not.toBeDisabled()
    fireEvent.click(createBtn)

    await waitFor(() => expect(agentsPost(fetchSpy)).toBeDefined())

    const [url, rawInit] = agentsPost(fetchSpy)!
    const init = rawInit as RequestInit
    expect(String(url)).toContain("/api/v1/agents")
    expect(String(url)).toContain("workspace_id=ws-1")
    expect(init.method).toBe("POST")

    const body = JSON.parse(init.body as string)
    // The drift-detector list — must exactly match agents_create.go's JSON
    // tags. Same set as in agent-draft.test.ts but verified at the
    // component layer through a real submit.
    expect(Object.keys(body).sort()).toEqual([
      "agent_role",
      "avatar_seed",
      "avatar_style",
      "cli_adapter",
      "crew_id",
      "description",
      "lead_mode",
      "llm_model",
      "llm_provider",
      "memory_enabled",
      "name",
      "role_title",
      "slug",
      "system_prompt",
      "timeout_seconds",
      "tool_profile",
    ])
    expect(body.name).toBe("Filip")
    expect(body.slug).toBe("filip")
    expect(body.crew_id).toBe("c1") // resolved from defaultCrewSlug "engineering"
    expect(body.agent_role).toBe("AGENT")
    expect(body.lead_mode).toBeNull() // not LEAD → null
    await waitFor(() => expect(props.onCreated).toHaveBeenCalledWith("filip"))
    expect(props.onOpenChange).toHaveBeenCalledWith(false)
  })

  it("creates a workspace-wide Agent when no crew exists", async () => {
    const fetchSpy = stubFetch(() =>
      new Response(JSON.stringify({ id: "a1", name: "Solo", slug: "solo" }), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      }),
    )
    renderDialog({ crews: [], defaultCrewSlug: null })

    fireEvent.change(screen.getByPlaceholderText("Filip"), { target: { value: "Solo" } })
    const createBtn = createButton()
    expect(createBtn).toBeEnabled()
    fireEvent.click(createBtn)

    await waitFor(() => expect(agentsPost(fetchSpy)).toBeDefined())
    const [, init] = agentsPost(fetchSpy)!
    expect(JSON.parse((init as RequestInit).body as string)).toMatchObject({
      agent_role: "AGENT",
      crew_id: null,
    })
  })

  it("still requires a crew for Lead", async () => {
    renderDialog({ crews: [], defaultCrewSlug: null })
    fireEvent.click(await screen.findByRole("radio", { name: /^Lead/ }))
    fireEvent.change(screen.getByPlaceholderText("Filip"), { target: { value: "Lead" } })

    expect(createButton()).toBeDisabled()
    expect(screen.getByText(/create a crew first — leads need one/i)).toBeInTheDocument()
  })

  it("does NOT submit when validation fails (name too short)", () => {
    const fetchSpy = stubFetch(() => new Response("{}", { status: 200 }))
    renderDialog()
    const nameInput = screen.getByPlaceholderText("Filip") as HTMLInputElement
    fireEvent.change(nameInput, { target: { value: "X" } })
    const createBtn = createButton()
    expect(createBtn).toBeDisabled()
    fireEvent.click(createBtn)
    // The catalogue reads fire on mount regardless; what must not happen is
    // the create.
    expect(agentsPost(fetchSpy)).toBeUndefined()
  })

  it("does NOT close on backend 4xx — keeps the form so the user can retry", async () => {
    stubFetch(() => new Response("slug taken", { status: 409 }))
    const { props } = renderDialog()
    const nameInput = screen.getByPlaceholderText("Filip") as HTMLInputElement
    fireEvent.change(nameInput, { target: { value: "Filip" } })
    fireEvent.click(createButton())
    await waitFor(() => {
      expect(props.onCreated).not.toHaveBeenCalled()
      expect(props.onOpenChange).not.toHaveBeenCalled()
    })
  })

  // -- Role is a choice, not a dropdown -----------------------------------
  //
  // Two options, both short. The kit's own note on CreateSurfaceChoice says
  // that beats a <select>: every option is visible without opening anything,
  // and on a phone the target is the whole chip rather than a 16px caret.
  // Tool profile further down this same form already used it, so the form
  // disagreed with itself — and the specimen for this door
  // (docs/prd/create-surface-parity.md §6.5) shows the chip row.
  describe("the Role control", () => {
    it("offers both roles as visible options rather than a dropdown", async () => {
      renderDialog()
      await waitFor(() => expect(screen.getByRole("radio", { name: /^Agent$/ })).toBeInTheDocument())

      expect(screen.getByRole("radio", { name: /^Agent$/ })).toHaveAttribute("aria-checked", "true")
      expect(screen.getByRole("radio", { name: /^Lead/ })).toHaveAttribute("aria-checked", "false")
      // The <select> it replaces.
      expect(document.querySelector("#agent-role")).toBeNull()
    })

    it("says what each role does instead of parenthesising a limit", async () => {
      renderDialog()
      const lead = await screen.findByRole("radio", { name: /^Lead/ })
      // CreateSurfaceChoice carries a hint as `title`, so this is a tooltip
      // rather than visible text — a real limitation on touch, but it is the
      // kit's behaviour for all twelve doors and not something to fork here.
      // What matters for this door is that the hint states the capability;
      // "Lead (1 per crew)" stated the limit and not what a Lead can do.
      expect(lead).toHaveAttribute("title", expect.stringMatching(/plan and delegate/i))
    })

    it("switches role on click", async () => {
      renderDialog()
      fireEvent.click(await screen.findByRole("radio", { name: /^Lead/ }))
      await waitFor(() =>
        expect(screen.getByRole("radio", { name: /^Lead/ })).toHaveAttribute("aria-checked", "true"),
      )
    })
  })

  // -- The note under Advanced must not send anyone somewhere ------------
  //
  // #1781: this note used to end "— set on the agent canvas after create."
  // The canvas deliberately does not carry those fields (see the header
  // comment in agent-canvas-tabs/config-tab.tsx) because no handler exposes
  // them: they are columns in the v01 migration with zero read and zero
  // write sites. So the sentence sent a user to a tab that will never grow
  // the control. Whatever the enforce-or-remove decision turns out to be,
  // this door must not name another screen as the place to set them.
  it("keeps model and duration edits when changing sections and sends them only on submit", async () => {
    const spy = stubFetch(() => new Response(JSON.stringify({ id: "a1", name: "Ada", slug: "ada" })))
    renderDialog()
    fireEvent.change(screen.getByPlaceholderText("Filip"), { target: { value: "Ada" } })
    fireEvent.click(screen.getByRole("button", { name: "Step 2: Model" }))
    fireEvent.click(within(screen.getByRole("radiogroup", { name: "Model provider" })).getByRole("radio", { name: "OpenAI" }))
    fireEvent.click(screen.getByRole("radio", { name: "Set a limit" }))
    fireEvent.change(screen.getByLabelText("Limit in minutes"), { target: { value: "15" } })
    fireEvent.click(screen.getByRole("button", { name: "Step 4: Instructions" }))
    fireEvent.change(screen.getByRole("textbox", { name: "Agent system prompt" }), { target: { value: "Review documents carefully." } })
    fireEvent.click(screen.getByRole("button", { name: "Step 2: Model" }))
    expect(screen.getByRole("radio", { name: /^Codex CLI/ })).toHaveAttribute("aria-checked", "true")
    expect(screen.getByLabelText("Limit in minutes")).toHaveValue(15)
    expect(agentsPost(spy)).toBeUndefined()
    fireEvent.click(createButton())
    await waitFor(() => expect(agentsPost(spy)).toBeDefined())
    expect(JSON.parse(String((agentsPost(spy)![1] as RequestInit).body))).toMatchObject({ cli_adapter: "CODEX_CLI", llm_provider: "OPENAI", timeout_seconds: 900, system_prompt: "Review documents carefully." })
  })

  it("does not show obsolete settings as instructions to the user", () => {
    renderDialog()
    expect(screen.queryByText("temperature")).not.toBeInTheDocument()
    expect(screen.queryByText("max_tokens")).not.toBeInTheDocument()
    expect(screen.queryByRole("button", { name: /advanced/i })).not.toBeInTheDocument()
  })

  // -- The crew field is a picker, not a native list ----------------------
  //
  // It was a <select> of every crew in the workspace: one alphabetical
  // column of names, no icon, no colour, no search. A dev box accumulates
  // dozens of crews and they are told apart everywhere else in the product
  // by exactly the two things this control dropped.
  describe("the Crew picker", () => {
    it("is a searchable combobox rather than a <select>", async () => {
      renderDialog()
      await waitFor(() =>
        expect(screen.getByRole("combobox", { name: "Crew" })).toBeInTheDocument(),
      )
      expect(document.querySelector("select#agent-crew")).toBeNull()
    })

    it("separates crews that have agents from empty ones", async () => {
      renderDialog({
        defaultCrewSlug: null,
        crews: [
          { id: "c1", slug: "engineering", name: "Engineering", agentCount: 3 },
          { id: "c2", slug: "e2e-empty", name: "E2E Empty", agentCount: 0 },
        ],
      })
      fireEvent.click(await screen.findByRole("combobox", { name: "Crew" }))

      // Without the split, an operator's real crews sit interleaved with a
      // hundred throwaway ones in alphabetical order.
      expect(await screen.findByText("With agents")).toBeInTheDocument()
      expect(screen.getByText("Empty")).toBeInTheDocument()
    })

    it("stays one flat list when no caller supplied counts", async () => {
      renderDialog({ defaultCrewSlug: null })
      fireEvent.click(await screen.findByRole("combobox", { name: "Crew" }))

      await waitFor(() => expect(screen.getByPlaceholderText(/search crews/i)).toBeInTheDocument())
      // A heading that always says the same thing is noise.
      expect(screen.queryByText("With agents")).toBeNull()
    })

    it("selects a crew by slug, which is what the draft keys on", async () => {
      renderDialog({ defaultCrewSlug: null })
      fireEvent.click(await screen.findByRole("combobox", { name: "Crew" }))
      fireEvent.click(await screen.findByText("Research"))

      await waitFor(() =>
        expect(screen.getByRole("combobox", { name: "Crew" }).textContent).toContain("Research"),
      )
    })

    it("lets an Agent clear a preselected crew to become workspace-wide", async () => {
      renderDialog()
      fireEvent.click(await screen.findByRole("combobox", { name: "Crew" }))
      fireEvent.click(await screen.findByText("Workspace-wide (no crew)"))

      await waitFor(() =>
        expect(screen.getByRole("combobox", { name: "Crew" }).textContent).toContain("Workspace-wide"),
      )
    })
  })

  // -- The copy must not promise a role this door can't deliver ----------
  //
  // #2166: the empty-workspace banner, the crew-required validation hint,
  // and the crew-field hint (unreachable at the time, behind a `requiresCrew`
  // that was a literal `true` until #2170) all told the user about a
  // "Coordinator" role — workspace-wide, no
  // crew needed. The Role control just above has never offered more than
  // Agent and Lead. A user in a brand-new workspace — the exact moment the
  // banner fires — followed the product's own instructions into a dead end.
  //
  // These assertions are derived from the Role control's actual rendered
  // options rather than hardcoded to "Coordinator", so they keep guarding
  // the real property (copy matches the picker) if the wording changes
  // again, rather than being a snapshot of today's sentence.
  // Every role name this product has used, and where each one comes from.
  //
  // #2190: the first version of this guard parsed one sentence for one
  // capitalized word and separately grepped the source for the literal
  // "Coordinator". Both only caught the exact wording that had already been
  // fixed — "as a coordinator" in lower case, or any newly invented role,
  // walked straight through, which is the same way the original bug survived.
  //
  // So the guard is a containment check over a vocabulary instead of a parse:
  //   AGENT, LEAD  — the dialog's own options, and what the API accepts
  //                  (internal/api/agents.go)
  //   COORDINATOR  — retired in v0.1; still referenced by the CLI's refusal
  //                  path (cmd/crewship/cmd_agent.go, #2189) and by
  //                  docs/concepts.mdx's replacement record
  const KNOWN_ROLE_NAMES = ["Agent", "Lead", "Coordinator"] as const

  describe("role copy matches what the Role control actually offers", () => {
    /** The roles the Role control actually lets you pick, read from the DOM. */
    async function offeredRoles(): Promise<string[]> {
      await waitFor(() => expect(screen.getByRole("radio", { name: /^Agent$/ })).toBeInTheDocument())
      return within(screen.getByRole("radiogroup", { name: "Agent role" })).getAllByRole("radio").map((r) => r.textContent!.trim())
    }

    const notOffered = (offered: string[]) =>
      KNOWN_ROLE_NAMES.filter((r) => !offered.includes(r))

    it("the vocabulary covers every role the control offers", async () => {
      renderDialog({ crews: [], defaultCrewSlug: null })
      // Without this, adding a role to the control would silently shrink what
      // the checks below can catch: an unlisted role is neither offered nor
      // searched for. Failing here is the prompt to extend KNOWN_ROLE_NAMES.
      for (const role of await offeredRoles()) {
        expect(KNOWN_ROLE_NAMES).toContain(role)
      }
    })

    it("the offered roles are still rendered", async () => {
      renderDialog({ crews: [], defaultCrewSlug: null })
      expect(await offeredRoles()).toEqual(expect.arrayContaining(["Agent", "Lead"]))
    })

    it("no visible copy names a role the Role control does not offer", async () => {
      renderDialog({ crews: [], defaultCrewSlug: null })
      const offered = await offeredRoles()

      // The whole dialog, not one sentence: the banner, the validation hint
      // and every label are equally capable of promising a role. Matching is
      // case-insensitive and word-bounded, so "coordinator" is caught and a
      // word that merely contains a role name is not.
      const nameInput = screen.getByPlaceholderText("Filip") as HTMLInputElement
      fireEvent.change(nameInput, { target: { value: "Filip" } })
      const copy = document.body.textContent ?? ""

      for (const role of notOffered(offered)) {
        expect(copy).not.toMatch(new RegExp(`\\b${role}\\b`, "i"))
      }
    })

    // Some copy is role-conditional, so reading the source complements the
    // rendered checks and guards both the Agent and Lead branches.
    it("the component source names no role the Role control does not offer", async () => {
      renderDialog({ crews: [], defaultCrewSlug: null })
      const offered = await offeredRoles()
      const src = readFileSync(path.join(__dirname, "..", "create-agent-dialog.tsx"), "utf8")

      for (const role of notOffered(offered)) {
        expect(src).not.toMatch(new RegExp(`\\b${role}\\b`, "i"))
      }
    })
  })
})

it('edits only changed fields and preserves an unlisted saved model', async () => {
  const agent = {
    id: 'existing', workspace_id: 'ws-1', crew_id: 'c1', name: 'Alice', slug: 'alice',
    description: null, role_title: null, agent_role: 'AGENT', lead_mode: null,
    status: 'IDLE', cli_adapter: 'CLAUDE_CODE', llm_provider: 'ANTHROPIC', llm_model: 'private-model-v9',
    system_prompt: null, timeout_seconds: 1800, tool_profile: 'CODING', memory_enabled: true,
    avatar_seed: null, avatar_style: null, updated_at: '2026-09-08T00:00:00Z', crew: null,
  }
  const spy = vi.spyOn(global, 'fetch').mockImplementation(async (url, init) => {
    if (init?.method === 'PATCH') return new Response(JSON.stringify({ ...agent, name: 'Alice revised' }))
    return catalogueResponse(String(url)) ?? new Response('{}')
  })
  render(<CreateAgentDialog workspaceId="ws-1" agent={agent} open onOpenChange={vi.fn()} defaultCrewSlug="engineering" crews={CREWS} onCreated={vi.fn()} />)
  const name = screen.getByLabelText(/name/i, { selector: 'input' })
  fireEvent.change(name, { target: { value: 'Alice revised' } }); fireEvent.blur(name)
  expect(spy.mock.calls.some(([, init]) => init?.method === 'PATCH')).toBe(false)
  fireEvent.click(screen.getByRole('button', { name: 'Save changes' }))
  await waitFor(() => expect(spy.mock.calls.some(([, init]) => init?.method === 'PATCH')).toBe(true))
  const patch = spy.mock.calls.find(([, init]) => init?.method === 'PATCH')!
  expect(JSON.parse(String(patch[1]?.body))).toEqual({ name: 'Alice revised' })
  expect(spy.mock.calls.some(([, init]) => init?.method === 'POST')).toBe(false)
  vi.restoreAllMocks()
})

// #2876 — an agent's face is stored by the person who creates or edits it,
// not left for whoever views the agent first.
describe("stored avatar render", () => {
  afterEach(() => vi.restoreAllMocks())

  function avatarPuts(spy: { mock: { calls: unknown[][] } }) {
    return (spy.mock.calls as Array<[RequestInfo | URL, RequestInit | undefined]>).filter(
      ([url, init]) => init?.method === "PUT" && String(url).includes("/avatar"),
    )
  }

  it("is stored right after the agent is created", async () => {
    const onCreated = vi.fn()
    const spy = vi.spyOn(global, "fetch").mockImplementation(async (url, init) => {
      if (init?.method === "POST") {
        return new Response(JSON.stringify({ id: "new-1", name: "Filip", slug: "filip", avatar_seed: null, avatar_style: "bottts-neutral" }), { status: 201 })
      }
      if (init?.method === "PUT") return new Response('{"avatar_url":"/x"}')
      return catalogueResponse(String(url)) ?? new Response("{}")
    })
    render(<CreateAgentDialog workspaceId="ws-1" open onOpenChange={vi.fn()} defaultCrewSlug="engineering" crews={CREWS} onCreated={onCreated} />)
    fireEvent.click(screen.getByRole("button", { name: "Step 2: Model" }))
    fireEvent.click(screen.getByRole("radio", { name: "Anthropic" }))
    fireEvent.click(screen.getByRole("button", { name: "Step 1: Who" }))
    fireEvent.change(screen.getByPlaceholderText("Filip"), { target: { value: "Filip" } })
    fireEvent.click(createButton())

    await waitFor(() => expect(onCreated).toHaveBeenCalledWith("filip"))
    const puts = avatarPuts(spy)
    expect(puts).toHaveLength(1)
    expect(String(puts[0][0])).toContain("/api/v1/agents/new-1/avatar?workspace_id=ws-1")
    expect(JSON.parse(String(puts[0][1]?.body)).svg).toMatch(/^<svg/)
  })

  it("is not re-sent when an edit leaves the stored render in place", async () => {
    const agent = {
      id: "existing", workspace_id: "ws-1", crew_id: "c1", name: "Alice", slug: "alice",
      description: null, role_title: null, agent_role: "AGENT", lead_mode: null,
      status: "IDLE", cli_adapter: "CLAUDE_CODE", llm_provider: "ANTHROPIC", llm_model: "private-model-v9",
      system_prompt: null, timeout_seconds: 1800, tool_profile: "CODING", memory_enabled: true,
      avatar_seed: null, avatar_style: null, updated_at: "2026-09-08T00:00:00Z", crew: null,
    }
    const onCreated = vi.fn()
    const spy = vi.spyOn(global, "fetch").mockImplementation(async (url, init) => {
      if (init?.method === "PATCH") {
        return new Response(JSON.stringify({ ...agent, name: "Alice revised", avatar_url: "/api/v1/agents/existing/avatar?v=1&workspace_id=ws-1" }))
      }
      return catalogueResponse(String(url)) ?? new Response("{}")
    })
    render(<CreateAgentDialog workspaceId="ws-1" agent={agent} open onOpenChange={vi.fn()} defaultCrewSlug="engineering" crews={CREWS} onCreated={onCreated} />)
    const name = screen.getByLabelText(/name/i, { selector: "input" })
    fireEvent.change(name, { target: { value: "Alice revised" } })
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }))
    await waitFor(() => expect(onCreated).toHaveBeenCalled())
    expect(avatarPuts(spy)).toEqual([])
  })
})

// #5442 — moving an agent onto or off a Bedrock account in Edit.
describe("Bedrock account in Edit", () => {
  afterEach(() => vi.restoreAllMocks())

  const bedrockAgent = {
    id: "existing", workspace_id: "ws-1", crew_id: "c1", name: "Alice", slug: "alice",
    description: null, role_title: null, agent_role: "AGENT", lead_mode: null,
    status: "IDLE", cli_adapter: "OPENCODE", llm_provider: "AWS_BEDROCK", llm_model: "amazon-bedrock/eu.anthropic.claude-opus-5-5",
    system_prompt: null, timeout_seconds: 1800, tool_profile: "CODING", memory_enabled: true,
    avatar_seed: null, avatar_style: null, updated_at: "2026-09-08T00:00:00Z", crew: null,
    pays_with: { credential_id: "c_eu", name: "Bedrock EU" },
  }
  const account = (id: string, name: string, models: string[]) => ({
    id, name, provider: "AWS_BEDROCK", status: "ACTIVE",
    login: { mode: "api_key", provider: "AWS_BEDROCK", plan: null, plan_label: null, owner_user_id: null, owner_email: null, expires_at: null,
      refresh: { supported: false, status: "none", last_at: null, next_at: null, error: null }, quota: null,
      delivery: { kind: "sidecar", target: "AWS_BEARER_TOKEN_BEDROCK" }, pays_for: { agents: 1, crews: 0 },
      bedrock: { region: "eu-central-1", models, auth_method: "bedrock_api_key", eu_only: true } },
  })
  const accounts = [account("c_eu", "Bedrock EU", ["eu.anthropic.claude-opus-5-5"]), account("c_lab", "Bedrock lab", ["eu.anthropic.claude-sonnet-5-5"])]
  const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } })
  const calls = (spy: { mock: { calls: unknown[][] } }) =>
    (spy.mock.calls as Array<[RequestInfo | URL, RequestInit | undefined]>).map(([u, i]) => `${i?.method ?? "GET"} ${String(u).split("?")[0]}`)

  function openModel() {
    const model = screen.queryByRole("button", { name: /Model/ })
    if (model) fireEvent.click(model)
  }

  it("releases the Bedrock account after the agent moves to another provider", async () => {
    const spy = vi.spyOn(global, "fetch").mockImplementation(async (url, init) => {
      const u = String(url)
      if (init?.method === "PATCH") return json({ ...bedrockAgent, llm_provider: "ANTHROPIC" })
      if (u.includes("/api/v1/credentials/bindings?")) return json({ bindings: [{ id: "b1", credential_id: "c_eu", scope: "AGENT", agent_id: "existing", slot: "AWS_BEARER_TOKEN_BEDROCK" }] })
      if (init?.method === "DELETE") return json({})
      if (u.includes("/api/v1/credentials?")) return json(accounts)
      return catalogueResponse(u) ?? json({})
    })
    render(<CreateAgentDialog workspaceId="ws-1" agent={bedrockAgent} open onOpenChange={vi.fn()} defaultCrewSlug="engineering" crews={CREWS} onCreated={vi.fn()} />)
    openModel()
    fireEvent.click(within(screen.getByRole("radiogroup", { name: "Model provider" })).getByRole("radio", { name: "Anthropic" }))
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }))
    await waitFor(() => expect(calls(spy)).toContain("DELETE /api/v1/credentials/bindings/b1"))
    const order = calls(spy).filter((c) => c.startsWith("PATCH") || c.startsWith("DELETE"))
    expect(order).toEqual(["PATCH /api/v1/agents/existing", "DELETE /api/v1/credentials/bindings/b1"])
  })

  it("assigns another Bedrock account before the PATCH, and saves nothing when the assignment is refused", async () => {
    const spy = vi.spyOn(global, "fetch").mockImplementation(async (url, init) => {
      const u = String(url)
      if (u.includes("/bedrock-assign")) return json({ error: "Bedrock account expired or selected model is not permitted" }, 400)
      if (init?.method === "PATCH") return json(bedrockAgent)
      if (u.includes("/api/v1/credentials/bindings?")) return json({ bindings: [{ id: "b1", credential_id: "c_eu", scope: "AGENT", agent_id: "existing", slot: "AWS_BEARER_TOKEN_BEDROCK" }] })
      if (init?.method === "DELETE") return json({})
      if (init?.method === "POST" && u.includes("/api/v1/credentials/bindings")) return json({ id: "b1" }, 201)
      if (u.includes("/api/v1/credentials?")) return json(accounts)
      return catalogueResponse(u) ?? json({})
    })
    render(<CreateAgentDialog workspaceId="ws-1" agent={bedrockAgent} open onOpenChange={vi.fn()} defaultCrewSlug="engineering" crews={CREWS} onCreated={vi.fn()} />)
    openModel()
    const group = await screen.findByRole("radiogroup", { name: "Bedrock account" })
    fireEvent.click(within(group).getByRole("radio", { name: /Bedrock lab/ }))
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }))
    await waitFor(() => expect(calls(spy)).toContain("POST /api/v1/credentials/c_lab/bedrock-assign"))
    await waitFor(() => expect(calls(spy).filter((c) => c === "POST /api/v1/credentials/bindings")).toHaveLength(1))
    expect(calls(spy)).not.toContain("PATCH /api/v1/agents/existing")
  })
})

// #5446 — a crew's Bedrock account rule is the new agent's default, and
// choosing another provider stays an explicit choice.
describe("crew Bedrock account rule in New agent", () => {
  afterEach(() => vi.restoreAllMocks())
  const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } })
  const ruleAccount = {
    id: "c_rule", name: "Crew Bedrock", provider: "AWS_BEDROCK", status: "ACTIVE",
    login: { mode: "api_key", provider: "AWS_BEDROCK", plan: null, plan_label: null, owner_user_id: null, owner_email: null, expires_at: null,
      refresh: { supported: false, status: "none", last_at: null, next_at: null, error: null }, quota: null,
      delivery: { kind: "sidecar", target: "AWS_BEARER_TOKEN_BEDROCK" }, pays_for: { agents: 0, crews: 1 },
      bedrock: { region: "eu-central-1", models: ["eu.anthropic.claude-opus-5-5", "eu.anthropic.claude-sonnet-5-5"], auth_method: "bedrock_api_key", eu_only: true } },
  }
  function stub() {
    return vi.spyOn(global, "fetch").mockImplementation(async (url, init) => {
      const u = String(url)
      if (init?.method === "POST" && u.includes("/api/v1/agents")) return json({ id: "new-1", slug: "filip", name: "Filip" }, 201)
      if (u.includes("/api/v1/credentials/bindings?") && u.includes("scope=CREW") && u.includes("crew_id=c1"))
        return json({ bindings: [{ id: "rule", credential_id: "c_rule", scope: "CREW", crew_id: "c1", agent_id: null, slot: "AWS_BEARER_TOKEN_BEDROCK", bedrock_model: "eu.anthropic.claude-sonnet-5-5" }] })
      if (u.includes("/api/v1/credentials?")) return json([ruleAccount])
      if (init?.method === "PUT") return json({})
      return catalogueResponse(u) ?? json({})
    })
  }
  const posted = (spy: ReturnType<typeof stub>) =>
    JSON.parse(String(spy.mock.calls.find(([u, i]) => String(u).includes("/api/v1/agents") && i?.method === "POST")![1]!.body))

  it("preselects the crew's account and model, and creates the agent on them", async () => {
    const spy = stub()
    render(<CreateAgentDialog workspaceId="ws-1" open onOpenChange={vi.fn()} defaultCrewSlug="engineering" crews={CREWS} onCreated={vi.fn()} />)
    fireEvent.click(screen.getByRole("button", { name: "Step 2: Model" }))
    const account = await screen.findByRole("radiogroup", { name: "Bedrock account" })
    expect(within(account).getByRole("radio", { name: /Crew Bedrock/ })).toHaveAttribute("aria-checked", "true")
    expect(within(screen.getByRole("radiogroup", { name: "Bedrock model" })).getByRole("radio", { name: /Claude Sonnet 5\.5/ })).toHaveAttribute("aria-checked", "true")
    fireEvent.click(screen.getByRole("button", { name: "Step 1: Who" }))
    fireEvent.change(screen.getByPlaceholderText("Filip"), { target: { value: "Filip" } })
    fireEvent.click(createButton())
    await waitFor(() => expect(spy.mock.calls.some(([u, i]) => String(u).includes("/api/v1/agents") && i?.method === "POST")).toBe(true))
    expect(posted(spy)).toMatchObject({ llm_provider: "AWS_BEDROCK", cli_adapter: "OPENCODE", llm_model: "amazon-bedrock/eu.anthropic.claude-sonnet-5-5" })
    // The account comes from the crew rule on the server; no second assignment.
    expect(spy.mock.calls.some(([u]) => String(u).includes("/bedrock-assign"))).toBe(false)
  })

  it("keeps another provider the person chose", async () => {
    const spy = stub()
    render(<CreateAgentDialog workspaceId="ws-1" open onOpenChange={vi.fn()} defaultCrewSlug="engineering" crews={CREWS} onCreated={vi.fn()} />)
    fireEvent.click(screen.getByRole("button", { name: "Step 2: Model" }))
    await screen.findByRole("radiogroup", { name: "Bedrock account" })
    fireEvent.click(within(screen.getByRole("radiogroup", { name: "Model provider" })).getByRole("radio", { name: "Anthropic" }))
    fireEvent.click(screen.getByRole("button", { name: "Step 1: Who" }))
    fireEvent.change(screen.getByPlaceholderText("Filip"), { target: { value: "Filip" } })
    fireEvent.click(createButton())
    await waitFor(() => expect(spy.mock.calls.some(([u, i]) => String(u).includes("/api/v1/agents") && i?.method === "POST")).toBe(true))
    expect(posted(spy).llm_provider).toBe("ANTHROPIC")
  })
})
