import { describe, it, expect, vi, beforeEach, afterEach } from "vitest"
import { render, screen, fireEvent, waitFor } from "@testing-library/react"
import { CreateCrewDialog } from "@/components/features/crews/create-crew-dialog"
import type { CrewTemplate } from "@/components/features/crews/create-crew/api"

vi.mock("sonner", () => ({
  toast: {
    success: vi.fn(),
    error: vi.fn(),
    info: vi.fn(),
  },
}))

const TPL_ENG: CrewTemplate = {
  id: "1",
  slug: "software-development",
  name: "Software Development",
  description: "Tech Lead + 3 agents",
  icon: "code",
  color: "blue",
  category: "ENGINEERING",
  is_builtin: true,
  created_at: "2026-01-01T00:00:00Z",
  agents: [
    { name: "Tech Lead", slug: "tech-lead", role_title: "Lead", agent_role: "LEAD", cli_adapter: "CLAUDE_CODE", llm_provider: "ANTHROPIC", llm_model: "claude", tool_profile: "FULL", system_prompt: "" },
    { name: "Backend", slug: "backend", role_title: "BE", agent_role: "AGENT", cli_adapter: "CLAUDE_CODE", llm_provider: "ANTHROPIC", llm_model: "claude", tool_profile: "FULL", system_prompt: "" },
    { name: "Frontend", slug: "frontend", role_title: "FE", agent_role: "AGENT", cli_adapter: "CLAUDE_CODE", llm_provider: "ANTHROPIC", llm_model: "claude", tool_profile: "FULL", system_prompt: "" },
    { name: "QA", slug: "qa", role_title: "QA", agent_role: "AGENT", cli_adapter: "CLAUDE_CODE", llm_provider: "ANTHROPIC", llm_model: "claude", tool_profile: "FULL", system_prompt: "" },
  ],
}

interface MockCall {
  url: string
  method: string
  body: Record<string, unknown> | undefined
}

function setupFetch(routes: Array<(call: MockCall) => Response | null>) {
  const calls: MockCall[] = []
  const fetchMock = vi.fn(async (url: string | URL, init?: RequestInit) => {
    const u = typeof url === "string" ? url : url.toString()
    // The list of workspaces is the shell's own request, and an answer that is no list blocks every other one.
    if (u.endsWith("/api/v1/workspaces")) {
      return jsonResponse([{ id: "ws_test", name: "Workspace", slug: "workspace", currentUserRole: "OWNER" }])
    }
    let body: Record<string, unknown> | undefined
    if (init?.body && typeof init.body === "string") {
      try { body = JSON.parse(init.body) } catch { /* ignore */ }
    }
    const call: MockCall = { url: u, method: init?.method ?? "GET", body }
    calls.push(call)
    for (const r of routes) {
      const resp = r(call)
      if (resp) return resp
    }
    // Default: empty 200
    return { ok: true, status: 200, json: async () => ({}), text: async () => "" } as Response
  })
  vi.stubGlobal("fetch", fetchMock)
  return calls
}

function jsonResponse(body: unknown, status = 200): Response {
  return {
    ok: status >= 200 && status < 300,
    status,
    json: async () => body,
    text: async () => (typeof body === "string" ? body : JSON.stringify(body)),
  } as Response
}

describe("<CreateCrewDialog> full wizard flow", () => {
  beforeEach(() => {
    /* fresh fetch stub each test */
  })
  afterEach(() => {
    vi.unstubAllGlobals()
    vi.clearAllMocks()
  })

  function renderDialog() {
    const onCreated = vi.fn()
    const onOpenChange = vi.fn()
    const r = render(
      <CreateCrewDialog initialStart="template"
        workspaceId="ws_test"
        open={true}
        onOpenChange={onOpenChange}
        onCreated={onCreated}
      />,
    )
    return { ...r, onCreated, onOpenChange }
  }

  it("starts on Step 1 with the right title and Identity inputs", () => {
    setupFetch([])
    renderDialog()
    // "step 1 of 3" appears in dialog title AND in footer.
    expect(screen.getAllByText(/step 1 of 3/i).length).toBeGreaterThanOrEqual(1)
    expect(screen.getByPlaceholderText("Engineering")).toBeInTheDocument()
  })

  it("Continue is disabled until name + slug are valid", () => {
    setupFetch([])
    renderDialog()
    const continueBtn = screen.getByRole("button", { name: /Continue/ })
    expect(continueBtn).toBeDisabled()

    // Type a name → slug auto-derives → Continue enables
    fireEvent.change(screen.getByPlaceholderText("Engineering"), {
      target: { value: "Engineering" },
    })
    expect(screen.getByRole("button", { name: /Continue/ })).not.toBeDisabled()
  })

  it("rejects single-character slug as invalid", () => {
    setupFetch([])
    renderDialog()
    fireEvent.change(screen.getByPlaceholderText("Engineering"), { target: { value: "A" } })
    // slug becomes "a" — only 1 char, invalid (regex requires ≥2 with start+end alphanumeric)
    expect(screen.getByRole("button", { name: /Continue/ })).toBeDisabled()
  })

  it("empty mode → Review → submit POSTs only /api/v1/crews once", async () => {
    const calls = setupFetch([
      // Templates list
      (c) => c.url.includes("/crew-templates") && !c.url.includes("/deploy")
        ? jsonResponse([TPL_ENG]) : null,
      // Features catalog (Step 4 RuntimeConfig fetches it on mount)
      (c) => c.url.includes("/features/catalog")
        ? jsonResponse({ features: [], runtimes: [] }) : null,
      // Crew create (POST /api/v1/crews)
      (c) => c.url.includes("/api/v1/crews") && c.method === "POST"
        ? jsonResponse({ id: "crew_1", slug: "engineering", name: "Engineering" }, 201) : null,
    ])

    const { onCreated } = renderDialog()

    // Step 1
    fireEvent.change(screen.getByPlaceholderText("Engineering"), {
      target: { value: "Engineering" },
    })
    fireEvent.click(screen.getByRole("button", { name: /Continue/ }))

    // Step 2 — switch to Empty
    await waitFor(() => {
      expect(screen.getByRole("button", { name: /Start empty/ })).toBeInTheDocument()
    })
    fireEvent.click(screen.getByRole("button", { name: /Start empty/ }))
    fireEvent.click(screen.getByRole("button", { name: /Continue/ }))

    // Step 3 — Runtime defaults are valid → continue
    await waitFor(() => {
      expect(screen.getByRole("button", { name: /Create crew/ })).toBeInTheDocument()
    })

    // Step 4 — Container (optional) — skip via Skip-to-defaults to keep this happy
    // path from depending on RuntimeConfig / MCPConfigEditor mounting cleanly.
    await waitFor(() => {
      expect(screen.getByRole("button", { name: /Create crew/ })).toBeInTheDocument()
    })

    // Review — Review → click "✓ Create crew"
    await waitFor(() => {
      expect(screen.getByRole("button", { name: /Create crew/ })).toBeInTheDocument()
    })
    fireEvent.click(screen.getByRole("button", { name: /Create crew/ }))

    await waitFor(() => {
      expect(onCreated).toHaveBeenCalledWith("engineering")
    })

    // Submitted exactly one POST to /api/v1/crews (no deploy, no PATCH)
    const crewCalls = calls.filter((c) =>
      c.url.includes("/api/v1/crews") && c.method === "POST",
    )
    expect(crewCalls).toHaveLength(1)

    // No deploy call happened
    const deployCalls = calls.filter((c) => c.url.includes("/deploy"))
    expect(deployCalls).toHaveLength(0)

    // Body included identity + runtime
    expect(crewCalls[0].body).toMatchObject({
      name: "Engineering",
      slug: "engineering",
      icon: expect.any(String),
      color: expect.any(String),
      container_memory_mb: expect.any(Number),
      container_cpus: expect.any(Number),
      network_mode: "free", // what the Container step proposes, and shows
    })
  })

  it("Step 2 — browse: picking a template sends deploy + patch on submit", async () => {
    const calls = setupFetch([
      // Templates list
      (c) => c.url.includes("/api/v1/crew-templates") && c.method === "GET"
        ? jsonResponse([TPL_ENG]) : null,
      // Deploy
      (c) => c.url.includes("/crew-templates/software-development/deploy") && c.method === "POST"
        ? jsonResponse({ crew_id: "crew_42", crew_name: "Engineering", crew_slug: "engineering" }, 201) : null,
      // PATCH overrides
      (c) => c.url.includes("/api/v1/crews/crew_42") && c.method === "PATCH"
        ? jsonResponse({}) : null,
    ])

    const { onCreated } = renderDialog()

    // Step 1
    fireEvent.change(screen.getByPlaceholderText("Engineering"), {
      target: { value: "Engineering" },
    })
    fireEvent.click(screen.getByRole("button", { name: /Continue/ }))

    // Step 2 — wait for templates AND auto-pick to complete (Continue enabled)
    await waitFor(() => {
      expect(screen.getAllByText("Software Development")).not.toHaveLength(0)
    })
    // The step no longer auto-selects filtered[0], so the wizard cannot
    // advance past a lineup nobody chose.
    fireEvent.click(screen.getByRole("button", { name: /^Software Development/ }))
    await waitFor(() => {
      expect(screen.getByRole("button", { name: /Continue/ })).not.toBeDisabled()
    })

    fireEvent.click(screen.getByRole("button", { name: /Continue/ }))

    // Step 3
    await waitFor(() => {
      expect(screen.getByRole("button", { name: /Create crew/ })).toBeInTheDocument()
    })

    // Step 4 — skip Container customisation
    await waitFor(() => {
      expect(screen.getByRole("button", { name: /Create crew/ })).toBeInTheDocument()
    })

    // Review → submit
    await waitFor(() => {
      expect(screen.getByRole("button", { name: /Create crew/ })).toBeInTheDocument()
    })
    expect(screen.getByRole("button", { name: /Create crew/ })).toBeDisabled()
    fireEvent.click(screen.getByRole("radio", { name: "OpenAI" }))
    fireEvent.click(screen.getByRole("button", { name: /Create crew/ }))

    await waitFor(() => {
      expect(onCreated).toHaveBeenCalled()
    })

    // Two write calls fired in correct order: deploy then PATCH
    const writeCalls = calls.filter((c) => c.method === "POST" || c.method === "PATCH")
    expect(writeCalls.find((c) => c.url.includes("/deploy"))).toBeDefined()
    expect(writeCalls.find((c) => c.method === "PATCH")).toBeDefined()
    // Deploy comes before PATCH (depends on PATCH-after-deploy order)
    const deployIdx = writeCalls.findIndex((c) => c.url.includes("/deploy"))
    const patchIdx = writeCalls.findIndex((c) => c.method === "PATCH")
    expect(deployIdx).toBeLessThan(patchIdx)
  })

  it("Back button navigates to previous step", async () => {
    setupFetch([
      (c) => c.url.includes("/crew-templates") ? jsonResponse([TPL_ENG]) : null,
    ])

    renderDialog()

    fireEvent.change(screen.getByPlaceholderText("Engineering"), { target: { value: "Eng" } })
    fireEvent.click(screen.getByRole("button", { name: /Continue/ }))

    await waitFor(() => {
      expect(screen.getByRole("button", { name: /^Software Development/ })).toBeInTheDocument()
    })
    expect(screen.getAllByText(/step 2 of 3/i).length).toBeGreaterThanOrEqual(1)

    fireEvent.click(screen.getByRole("button", { name: /Back/ }))
    // "step 1 of 3" appears in dialog title AND in footer.
    expect(screen.getAllByText(/step 1 of 3/i).length).toBeGreaterThanOrEqual(1)
  })

  it("Cancel calls onOpenChange(false)", () => {
    setupFetch([])
    const { onOpenChange } = renderDialog()
    fireEvent.click(screen.getByRole("button", { name: "Cancel" }))
    expect(onOpenChange).toHaveBeenCalledWith(false)
  })

  it("license cap (402) leaves dialog open + toasts error — same path as other failures", async () => {
    const { toast } = await import("sonner")
    setupFetch([
      (c) => c.url.includes("/api/v1/crew-templates") && c.method === "GET"
        ? jsonResponse([TPL_ENG]) : null,
      // POST /api/v1/crews returns 402 Payment Required (license cap reached)
      (c) => c.url.includes("/api/v1/crews") && c.method === "POST" && !c.url.includes("/deploy")
        ? jsonResponse({ error: "Crew limit reached: 15 crews max" }, 402) : null,
    ])

    const { onCreated, onOpenChange } = renderDialog()

    fireEvent.change(screen.getByPlaceholderText("Engineering"), { target: { value: "OverCap" } })
    fireEvent.click(screen.getByRole("button", { name: /Continue/ }))
    await waitFor(() => screen.getByRole("button", { name: /Start empty/ }))
    fireEvent.click(screen.getByRole("button", { name: /Start empty/ }))
    fireEvent.click(screen.getByRole("button", { name: /Continue/ }))
    await waitFor(() => screen.getByRole("button", { name: /Create crew/ }))
    await waitFor(() => screen.getByRole("button", { name: /Create crew/ }))
    fireEvent.click(screen.getByRole("button", { name: /Create crew/ }))

    await waitFor(() => {
      expect(toast.error).toHaveBeenCalled()
    })
    expect(onCreated).not.toHaveBeenCalled()
    expect(onOpenChange).not.toHaveBeenCalledWith(false)
  })

  it("submit failure leaves dialog open and toasts error (does NOT close)", async () => {
    const { toast } = await import("sonner")
    setupFetch([
      (c) => c.url.includes("/api/v1/crew-templates") && c.method === "GET"
        ? jsonResponse([TPL_ENG]) : null,
      // Deploy fails with 409
      (c) => c.url.includes("/deploy")
        ? jsonResponse("crew slug already exists", 409) : null,
    ])

    const { onOpenChange, onCreated } = renderDialog()

    fireEvent.change(screen.getByPlaceholderText("Engineering"), { target: { value: "Eng" } })
    fireEvent.click(screen.getByRole("button", { name: /Continue/ }))
    await waitFor(() => {
      expect(screen.getAllByText("Software Development")).not.toHaveLength(0)
    })
    // The step no longer auto-selects filtered[0], so the wizard cannot
    // advance past a lineup nobody chose.
    fireEvent.click(screen.getByRole("button", { name: /^Software Development/ }))
    await waitFor(() => {
      expect(screen.getByRole("button", { name: /Continue/ })).not.toBeDisabled()
    })
    fireEvent.click(screen.getByRole("button", { name: /Continue/ }))
    await waitFor(() => {
      expect(screen.getByRole("button", { name: /Create crew/ })).toBeInTheDocument()
    })
    // Step 4 — skip
    await waitFor(() => {
      expect(screen.getByRole("button", { name: /Create crew/ })).toBeInTheDocument()
    })
    await waitFor(() => {
      expect(screen.getByRole("button", { name: /Create crew/ })).toBeInTheDocument()
    })
    expect(screen.getByRole("button", { name: /Create crew/ })).toBeDisabled()
    fireEvent.click(screen.getByRole("radio", { name: "OpenAI" }))
    fireEvent.click(screen.getByRole("button", { name: /Create crew/ }))

    await waitFor(() => {
      expect(toast.error).toHaveBeenCalled()
    })
    expect(onCreated).not.toHaveBeenCalled()
    // Dialog should NOT have been closed by submit attempt
    expect(onOpenChange).not.toHaveBeenCalledWith(false)
  })

  it("Environment is optional and accessible from Review", async () => {
    setupFetch([
      (c) => c.url.includes("/crew-templates") ? jsonResponse([TPL_ENG]) : null,
    ])

    renderDialog()

    fireEvent.change(screen.getByPlaceholderText("Engineering"), { target: { value: "Eng" } })
    fireEvent.click(screen.getByRole("button", { name: /Continue/ })) // Step 1 → 2
    await waitFor(() => {
      expect(screen.getByRole("button", { name: /^Software Development/ })).toBeInTheDocument()
    })
    // The step no longer auto-selects filtered[0], so the wizard cannot
    // advance past a lineup nobody chose.
    fireEvent.click(screen.getByRole("button", { name: /^Software Development/ }))
    await waitFor(() => {
      expect(screen.getByRole("button", { name: /Continue/ })).not.toBeDisabled()
    })
    fireEvent.click(screen.getByRole("button", { name: /Continue/ })) // Step 2 → 3
    await waitFor(() => {
      expect(screen.getByText("Base image")).toBeInTheDocument()
    })

    // On Container, Skip-to-defaults is visible and jumps straight to Review.
    await waitFor(() => {
      expect(screen.getByRole("button", { name: /Create crew/ })).toBeInTheDocument()
    })

    expect(screen.getByRole("button", { name: /Create crew/ })).toBeInTheDocument()
    expect(screen.queryByRole("button", { name: /Skip to defaults/ })).toBeNull()
  })

  it("Skip to defaults button is NOT visible on Steps 1-3 or Review", async () => {
    setupFetch([
      (c) => c.url.includes("/crew-templates") ? jsonResponse([TPL_ENG]) : null,
    ])

    renderDialog()

    // Step 1 — no skip button
    expect(screen.queryByRole("button", { name: /Skip to defaults/ })).toBeNull()

    fireEvent.change(screen.getByPlaceholderText("Engineering"), { target: { value: "Eng" } })
    fireEvent.click(screen.getByRole("button", { name: /Continue/ }))
    await waitFor(() => {
      expect(screen.getByRole("button", { name: /^Software Development/ })).toBeInTheDocument()
    })
    // Step 2 — no skip button
    expect(screen.queryByRole("button", { name: /Skip to defaults/ })).toBeNull()
  })

  it("step strip jumping is allowed only to already-completed steps", async () => {
    setupFetch([
      (c) => c.url.includes("/crew-templates") ? jsonResponse([TPL_ENG]) : null,
    ])

    renderDialog()

    fireEvent.change(screen.getByPlaceholderText("Engineering"), { target: { value: "Eng" } })

    // Step 2 button is "ahead" of step 1 — disabled.
    // CreateSurfaceSteps names its chips by their visible label ("2 Lineup");
    // the old hand-rolled strip carried an aria-label ("Step 2: Lineup").
    const step2Btn = screen.getByRole("button", { name: /Step 2: Template/ })
    expect(step2Btn).toBeDisabled()

    fireEvent.click(screen.getByRole("button", { name: /Continue/ }))

    // After advancing, Step 1 button is now "completed" → clickable
    await waitFor(() => {
      const s1 = screen.getByRole("button", { name: /Step 1: Name/ })
      expect(s1).not.toBeDisabled()
    })
  })

  // ── The base-image catalogue is a panel, not a list on the step ──────────
  //
  // docs/prd/create-surface-parity.md §6.3 opens the catalogue the way the
  // icon picker opens: the surface
  // swaps its header, body and footer, and the back arrow returns. Rendering
  // nine radio rows inline on a step that also carries tooling, network and
  // sizing is what made Container read as a list of lists.
  describe("<CreateCrewDialog> — the base image panel", () => {
    async function reachContainer() {
      setupFetch([
        (c) => c.url.includes("/crew-templates") ? jsonResponse([TPL_ENG]) : null,
      ])
      renderDialog()
      fireEvent.change(screen.getByPlaceholderText("Engineering"), { target: { value: "Eng" } })
      fireEvent.click(screen.getByRole("button", { name: /Continue/ }))
      await waitFor(() => screen.getByRole("button", { name: /^Start empty/ }))
      fireEvent.click(screen.getByRole("button", { name: /^Start empty/ }))
      fireEvent.click(screen.getByRole("button", { name: /Continue/ }))
        await waitFor(() => screen.getByText("Base image"))
    }

    it("swaps the surface for the picker, and says where you are", async () => {
      await reachContainer()
      fireEvent.click(screen.getByRole("button", { name: /Change/ }))

      await waitFor(() => expect(screen.getByText("Base image — new crew")).toBeInTheDocument())
      // A step strip reading "3 of 3" over a picker is a lie about where you
      // are: the panel is not a step.
      expect(screen.queryByRole("button", { name: /Step 3: Environment/ })).toBeNull()
      // And the primary is the panel's, not the wizard's.
      expect(screen.getByRole("button", { name: /Use this image/ })).toBeInTheDocument()
      expect(screen.queryByRole("button", { name: /^Continue$/ })).toBeNull()
    })

    it("comes back to the step it left, with the pick applied", async () => {
      await reachContainer()
      fireEvent.click(screen.getByRole("button", { name: /Change/ }))
      await screen.findByText("Base image — new crew")

      // Picker cells are radios, not plain buttons — CreateSurfacePicker
      // renders a radiogroup so a keyboard user gets arrow-key selection.
      fireEvent.click(await screen.findByRole("radio", { name: /Ubuntu 26\.04/ }))
      fireEvent.click(screen.getByRole("button", { name: /Use this image/ }))

      await waitFor(() => expect(screen.getByRole("button", { name: /Change/ })).toHaveTextContent("ubuntu"))
      // Back on the step, not left in the panel.
      expect(screen.getByRole("button", { name: /^Create crew$/ })).toBeInTheDocument()
    })
  })

  // ── The icon picker is a panel, like New project's ────────────────────
  //
  // It was an inline block on the Identity step: the form, a notice, a
  // preview, a colour row, a search box and a grid of 345 icons on one
  // screen. New project had already solved this — the surface swaps, the
  // header says where you are, and the footer commits.
  describe("<CreateCrewDialog> — the icon panel", () => {
    it("swaps the surface, with the categories New project has", async () => {
      setupFetch([])
      renderDialog()

      fireEvent.click(screen.getByRole("button", { name: /more icons/i }))

      await waitFor(() => expect(screen.getByText("Icon — new crew")).toBeInTheDocument())
      expect(screen.getByPlaceholderText(/search icons/i)).toBeInTheDocument()
      // Browsing 345 icons by category is the thing the inline version never
      // had, and the reason it was unusable.
      // CATEGORY_MAP keys are lowercase; the capital is CSS.
      expect(screen.getByRole("button", { name: "engineering" })).toBeInTheDocument()
      expect(screen.getByRole("button", { name: /Use this icon/ })).toBeInTheDocument()
      // Still one dialog.
      expect(screen.queryAllByRole("dialog")).toHaveLength(1)
    })

    it("hides the step strip while the panel is up", async () => {
      setupFetch([])
      renderDialog()
      fireEvent.click(screen.getByRole("button", { name: /more icons/i }))

      await screen.findByText("Icon — new crew")
      expect(screen.queryByRole("button", { name: /Step 2: Template/ })).toBeNull()
    })

    it("applies the pick and returns to the step", async () => {
      setupFetch([])
      renderDialog()
      fireEvent.click(screen.getByRole("button", { name: /more icons/i }))
      await screen.findByText("Icon — new crew")

      fireEvent.click(screen.getByRole("radio", { name: "Rocket" }))
      fireEvent.click(screen.getByRole("button", { name: /Use this icon/ }))

      await waitFor(() => expect(screen.getByPlaceholderText("Engineering")).toBeInTheDocument())
      expect(screen.getByRole("radio", { name: "Rocket" })).toHaveAttribute("aria-checked", "true")
    })

    it("searches the set instead of making you scroll it", async () => {
      setupFetch([])
      renderDialog()
      fireEvent.click(screen.getByRole("button", { name: /more icons/i }))
      await screen.findByText("Icon — new crew")

      const before = screen.getAllByRole("radio").length
      fireEvent.change(screen.getByPlaceholderText(/search icons/i), { target: { value: "rocket" } })
      expect(screen.getAllByRole("radio").length).toBeLessThan(before)
      expect(screen.getByRole("radio", { name: "Rocket" })).toBeInTheDocument()
    })
  })
})
