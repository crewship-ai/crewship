import { describe, it, expect, vi, beforeEach, afterEach } from "vitest"
import { submitCrew } from "../submit"
import { INITIAL_STATE, type WizardState } from "../types"

// submit.ts now fires toast.warning on PATCH override failure. Stub sonner so
// tests don't crash on missing toaster context.
vi.mock("sonner", () => ({
  toast: { warning: vi.fn(), error: vi.fn(), success: vi.fn(), info: vi.fn() },
}))

// =============================================================================
// fetch helper — single source of truth for what each call returned, so a
// failed assertion can show "deploy returned 500, then patch returned 404".
// =============================================================================

interface MockCall {
  url: string
  method: string
  body: Record<string, unknown> | undefined
}

function setupFetchMock() {
  const calls: MockCall[] = []
  const responses: Array<{ ok: boolean; status: number; body: unknown }> = []

  const fetchMock = vi.fn(async (url: string | URL, init?: RequestInit) => {
    const u = typeof url === "string" ? url : url.toString()
    let parsedBody: Record<string, unknown> | undefined
    if (init?.body && typeof init.body === "string") {
      try { parsedBody = JSON.parse(init.body) } catch { /* leave undefined */ }
    }
    calls.push({ url: u, method: init?.method ?? "GET", body: parsedBody })
    const r = responses.shift() ?? { ok: true, status: 200, body: {} }
    return {
      ok: r.ok,
      status: r.status,
      json: async () => r.body,
      text: async () => (typeof r.body === "string" ? r.body : JSON.stringify(r.body)),
    } as Response
  })

  vi.stubGlobal("fetch", fetchMock)
  return {
    calls,
    queueResponse: (r: { ok: boolean; status?: number; body: unknown }) => {
      responses.push({ ok: r.ok, status: r.status ?? 200, body: r.body })
    },
  }
}

const WS = "ws_123"

function fullState(overrides: Partial<WizardState> = {}): WizardState {
  return {
    ...INITIAL_STATE,
    provider: "OPENAI",
    name: "Engineering",
    slug: "engineering",
    description: "Backend services",
    icon: "code",
    color: "blue",
    memoryMB: 2048,
    cpus: 1,
    ttlHours: 4,
    // Pinned rather than inherited. These tests are about how submitCrew maps
    // state onto the body; which mode the wizard proposes is types.test.ts's
    // question, and inheriting it made these fail the day it changed.
    networkMode: "restricted",
    ...overrides,
  }
}

describe("submitCrew — blank mode", () => {
  let fetcher: ReturnType<typeof setupFetchMock>

  beforeEach(() => {
    fetcher = setupFetchMock()
  })
  afterEach(() => { vi.unstubAllGlobals() })

  it("POSTs to /api/v1/crews with full identity + runtime body", async () => {
    fetcher.queueResponse({
      ok: true,
      body: { id: "crew_1", slug: "engineering", name: "Engineering" },
    })

    const result = await submitCrew(WS, fullState({ mode: "empty" }))

    expect(result).toMatchObject({ id: "crew_1", slug: "engineering", name: "Engineering" })
    expect(fetcher.calls).toHaveLength(1)

    const call = fetcher.calls[0]
    expect(call.method).toBe("POST")
    expect(call.url).toContain("/api/v1/crews")
    // wsCtx middleware (RequireWorkspace) reads workspace_id from the query
    // string and rejects 400 otherwise — so this MUST be present on every
    // crew API call.
    expect(call.url).toContain(`workspace_id=${WS}`)

    expect(call.body).toMatchObject({
      name: "Engineering",
      slug: "engineering",
      icon: "code",
      color: "blue",
      description: "Backend services",
      container_memory_mb: 2048,
      container_cpus: 1,
      container_ttl_hours: 4,
      network_mode: "restricted",
    })
  })

  it("omits description when blank (don't write empty string to DB)", async () => {
    fetcher.queueResponse({ ok: true, body: { id: "x", slug: "x", name: "X" } })

    await submitCrew(WS, fullState({ mode: "empty", description: "   " }))

    expect(fetcher.calls[0].body).not.toHaveProperty("description")
  })

  // This used to assert the opposite — that null (the "Never" chip) omitted the
  // field. Omitting it means NULL in the column, which the server reads as
  // "never configured" and resolves to the 4 h default, so the one chip that
  // promises not to stop the crew was the one that stopped it. 0 is the
  // never-stop sentinel. Full coverage in submit-ttl-never.test.ts.
  it("sends container_ttl_hours: 0 when ttl is null (Never)", async () => {
    fetcher.queueResponse({ ok: true, body: { id: "x", slug: "x", name: "X" } })

    await submitCrew(WS, fullState({ mode: "empty", ttlHours: null }))

    expect(fetcher.calls[0].body).toHaveProperty("container_ttl_hours", 0)
  })

  it("omits allowed_domains when network_mode is free", async () => {
    fetcher.queueResponse({ ok: true, body: { id: "x", slug: "x", name: "X" } })

    await submitCrew(WS, fullState({
      mode: "empty",
      networkMode: "free",
      allowedDomains: ["github.com"], // shouldn't leak when mode is free
    }))

    expect(fetcher.calls[0].body).not.toHaveProperty("allowed_domains")
  })

  it("includes allowed_domains when network_mode is restricted", async () => {
    fetcher.queueResponse({ ok: true, body: { id: "x", slug: "x", name: "X" } })

    await submitCrew(WS, fullState({
      mode: "empty",
      networkMode: "restricted",
      allowedDomains: ["github.com", "*.npmjs.org"],
    }))

    expect(fetcher.calls[0].body).toMatchObject({
      network_mode: "restricted",
      allowed_domains: ["github.com", "*.npmjs.org"],
    })
  })

  it("trims whitespace from name / slug / description", async () => {
    fetcher.queueResponse({ ok: true, body: { id: "x", slug: "x", name: "X" } })

    await submitCrew(WS, fullState({
      mode: "empty",
      name: "  Padded Name  ",
      slug: "  padded  ",
      description: "  some desc  ",
    }))

    expect(fetcher.calls[0].body).toMatchObject({
      name: "Padded Name",
      slug: "padded",
      description: "some desc",
    })
  })

  it("throws with backend error text on non-2xx", async () => {
    fetcher.queueResponse({ ok: false, status: 409, body: "slug already exists" })

    await expect(submitCrew(WS, fullState({ mode: "empty" }))).rejects.toThrow(/slug already exists/)
  })
})

describe("submitCrew — browse (template) mode", () => {
  let fetcher: ReturnType<typeof setupFetchMock>

  beforeEach(() => {
    fetcher = setupFetchMock()
  })
  afterEach(() => { vi.unstubAllGlobals() })

  it("deploys the template, then PATCHes the resulting crew with overrides", async () => {
    fetcher.queueResponse({
      ok: true,
      body: { crew_id: "crew_42", crew_name: "Engineering", crew_slug: "engineering" },
    })
    fetcher.queueResponse({ ok: true, body: {} }) // PATCH
    fetcher.queueResponse({ ok: true, body: [] }) // the new crew's agents

    const result = await submitCrew(WS, fullState({
      mode: "browse",
      pickedTemplateSlug: "software-development",
    }))

    expect(result).toMatchObject({ id: "crew_42", slug: "engineering", name: "Engineering" })
    expect(fetcher.calls).toHaveLength(3)

    // Call 1: POST /api/v1/crew-templates/{slug}/deploy
    expect(fetcher.calls[0].url).toContain("/api/v1/crew-templates/software-development/deploy")
    expect(fetcher.calls[0].method).toBe("POST")
    expect(fetcher.calls[0].body).toEqual({
      crew_name: "Engineering",
      crew_slug: "engineering",
      llm_provider: "OPENAI", cli_adapter: "CODEX_CLI", llm_model: expect.any(String),
    })

    // Call 2: PATCH /api/v1/crews/{id} with identity + runtime overrides
    expect(fetcher.calls[1].url).toContain("/api/v1/crews/crew_42")
    expect(fetcher.calls[1].method).toBe("PATCH")
    expect(fetcher.calls[1].body).toMatchObject({
      icon: "code",
      color: "blue",
      description: "Backend services",
      container_memory_mb: 2048,
      container_cpus: 1,
      container_ttl_hours: 4,
      network_mode: "restricted",
    })

    // Call 3: the template's agents, to store their avatar renders (#2876).
    expect(fetcher.calls[2].method).toBe("GET")
    expect(fetcher.calls[2].url).toContain("/api/v1/agents?workspace_id=ws_123")
    expect(fetcher.calls[2].url).toContain("crew_id=crew_42")
  })

  // #2876 — the template created the agents server-side, which cannot draw
  // their faces. The person creating the crew stores them, so nobody's later
  // page view has to.
  it("stores avatar renders for the agents the template created", async () => {
    fetcher.queueResponse({ ok: true, body: { crew_id: "crew_42", crew_name: "Engineering", crew_slug: "engineering" } })
    fetcher.queueResponse({ ok: true, body: {} }) // PATCH
    // ag_3 has no style, so it draws the default, Voxel Bot, which is always
    // drawn live and never stored (#3789).
    fetcher.queueResponse({ ok: true, body: [{ id: "ag_1", slug: "lead", avatar_style: "lorelei" }, { id: "ag_2", slug: "dev", avatar_url: "/stored" }, { id: "ag_3", slug: "qa" }] })
    fetcher.queueResponse({ ok: true, body: { avatar_url: "/x" } }) // PUT

    await submitCrew(WS, fullState({ mode: "browse", pickedTemplateSlug: "software-development" }))

    const puts = fetcher.calls.filter((c) => c.method === "PUT")
    expect(puts.map((c) => c.url)).toEqual(["/api/v1/agents/ag_1/avatar?workspace_id=ws_123"])
    expect(String(puts[0].body?.svg)).toMatch(/^<svg/)
  })

  it("URL-encodes the template slug to defend against weird chars", async () => {
    fetcher.queueResponse({
      ok: true,
      body: { crew_id: "x", crew_name: "X", crew_slug: "x" },
    })
    fetcher.queueResponse({ ok: true, body: {} })

    await submitCrew(WS, fullState({
      mode: "browse",
      pickedTemplateSlug: "ops/team",
    }))

    expect(fetcher.calls[0].url).toContain("ops%2Fteam/deploy")
  })

  it("refuses a template deployment before a provider has been chosen", async () => {
    await expect(submitCrew(WS, fullState({ mode: "browse", pickedTemplateSlug: "software-development", provider: null }))).rejects.toThrow("Choose a provider")
    expect(fetcher.calls).toHaveLength(0)
  })

  it("rejects with helpful error when no template was picked", async () => {
    await expect(submitCrew(WS, fullState({
      mode: "browse",
      pickedTemplateSlug: null,
    }))).rejects.toThrow(/No template selected/)
  })

  it("propagates deploy failure (template not found, slug conflict, etc.)", async () => {
    fetcher.queueResponse({ ok: false, status: 404, body: "Template not found" })

    await expect(submitCrew(WS, fullState({
      mode: "browse",
      pickedTemplateSlug: "nonexistent",
    }))).rejects.toThrow(/Template not found/)
  })

  it("treats fetch transport errors on PATCH as partial success (does NOT throw)", async () => {
    const warn = vi.spyOn(console, "warn").mockImplementation(() => {})
    const { toast } = await import("sonner")
    fetcher.queueResponse({
      ok: true,
      body: { crew_id: "crew_42", crew_name: "X", crew_slug: "x" },
    })
    // Simulate fetch rejection on the second call (PATCH).
    const realFetch = globalThis.fetch as unknown as ReturnType<typeof vi.fn>
    let n = 0
    realFetch.mockImplementation(async (url: string | URL, init?: RequestInit) => {
      n++
      if (n === 2) throw new TypeError("Failed to fetch")
      const u = typeof url === "string" ? url : url.toString()
      let body: Record<string, unknown> | undefined
      if (init?.body && typeof init.body === "string") {
        try { body = JSON.parse(init.body) } catch { /* ignore */ }
      }
      fetcher.calls.push({ url: u, method: init?.method ?? "GET", body })
      return {
        ok: true, status: 200,
        json: async () => ({ crew_id: "crew_42", crew_name: "X", crew_slug: "x" }),
        text: async () => "",
      } as Response
    })

    const result = await submitCrew(WS, fullState({ mode: "browse", pickedTemplateSlug: "any" }))

    expect(result.id).toBe("crew_42")
    expect(result.partial).toBe(true)
    expect(toast.warning).toHaveBeenCalled()
    warn.mockRestore()
  })

  it("does NOT throw if PATCH override fails — crew exists with template defaults", async () => {
    const warn = vi.spyOn(console, "warn").mockImplementation(() => {})
    fetcher.queueResponse({
      ok: true,
      body: { crew_id: "crew_42", crew_name: "X", crew_slug: "x" },
    })
    fetcher.queueResponse({ ok: false, status: 500, body: "boom" })

    const result = await submitCrew(WS, fullState({
      mode: "browse",
      pickedTemplateSlug: "any",
    }))

    expect(result.id).toBe("crew_42")
    expect(warn).toHaveBeenCalled()
    warn.mockRestore()
  })
})

// =============================================================================
// Container fields (Step 4)
// =============================================================================

describe("submitCrew — container fields (image, devcontainer, mise, MCP)", () => {
  let fetcher: ReturnType<typeof setupFetchMock>
  beforeEach(() => { fetcher = setupFetchMock() })
  afterEach(() => { vi.unstubAllGlobals() })

  it("blank mode: passes runtime_image / devcontainer_config / mise_config on initial POST", async () => {
    fetcher.queueResponse({ ok: true, body: { id: "x", slug: "x", name: "X" } })

    await submitCrew(WS, fullState({
      mode: "empty",
      runtimeImage: "ubuntu:22.04",
      devcontainerConfig: '{"image":"ubuntu:22.04","features":{"ghcr.io/devcontainers/features/git:1":{}}}',
      miseConfig: '[tools]\npython = "3.12"',
    }))

    expect(fetcher.calls[0].body).toMatchObject({
      runtime_image: "ubuntu:22.04",
      devcontainer_config: '{"image":"ubuntu:22.04","features":{"ghcr.io/devcontainers/features/git:1":{}}}',
      mise_config: '[tools]\npython = "3.12"',
    })
  })

  it("blank mode: omits container fields when blank (don't send empty strings)", async () => {
    fetcher.queueResponse({ ok: true, body: { id: "x", slug: "x", name: "X" } })

    await submitCrew(WS, fullState({ mode: "empty" }))

    expect(fetcher.calls[0].body).not.toHaveProperty("runtime_image")
    expect(fetcher.calls[0].body).not.toHaveProperty("devcontainer_config")
    expect(fetcher.calls[0].body).not.toHaveProperty("mise_config")
  })

  it("blank mode: PATCHes mcp_config_json after POST when set (POST doesn't accept it)", async () => {
    fetcher.queueResponse({ ok: true, body: { id: "crew_1", slug: "x", name: "X" } })
    fetcher.queueResponse({ ok: true, body: {} })

    await submitCrew(WS, fullState({
      mode: "empty",
      mcpConfig: '{"mcpServers":{"github":{"command":"npx","args":["@modelcontextprotocol/server-github"]}}}',
    }))

    expect(fetcher.calls).toHaveLength(2)
    expect(fetcher.calls[0].method).toBe("POST")
    expect(fetcher.calls[0].body).not.toHaveProperty("mcp_config_json")
    expect(fetcher.calls[1].method).toBe("PATCH")
    expect(fetcher.calls[1].url).toContain("/api/v1/crews/crew_1")
    expect(fetcher.calls[1].body).toMatchObject({
      mcp_config_json: '{"mcpServers":{"github":{"command":"npx","args":["@modelcontextprotocol/server-github"]}}}',
    })
  })

  it("blank mode: skips PATCH entirely when no MCP config set", async () => {
    fetcher.queueResponse({ ok: true, body: { id: "x", slug: "x", name: "X" } })

    await submitCrew(WS, fullState({ mode: "empty" }))

    expect(fetcher.calls).toHaveLength(1)
    expect(fetcher.calls[0].method).toBe("POST")
  })

  it("browse mode: PATCH override includes container fields + MCP", async () => {
    fetcher.queueResponse({ ok: true, body: { crew_id: "crew_1", crew_name: "X", crew_slug: "x" } })
    fetcher.queueResponse({ ok: true, body: {} })

    await submitCrew(WS, fullState({
      mode: "browse",
      pickedTemplateSlug: "any",
      runtimeImage: "alpine:3.19",
      devcontainerConfig: '{"image":"alpine:3.19","features":{}}',
      miseConfig: '[tools]\nnode = "20"',
      mcpConfig: '{"mcpServers":{"slack":{"type":"http","url":"https://example/sse"}}}',
    }))

    expect(fetcher.calls[1].method).toBe("PATCH")
    expect(fetcher.calls[1].body).toMatchObject({
      runtime_image: "alpine:3.19",
      devcontainer_config: '{"image":"alpine:3.19","features":{}}',
      mise_config: '[tools]\nnode = "20"',
      mcp_config_json: '{"mcpServers":{"slack":{"type":"http","url":"https://example/sse"}}}',
    })
  })

  it("browse mode: omits container fields from PATCH when blank", async () => {
    fetcher.queueResponse({ ok: true, body: { crew_id: "crew_1", crew_name: "X", crew_slug: "x" } })
    fetcher.queueResponse({ ok: true, body: {} })

    await submitCrew(WS, fullState({ mode: "browse", pickedTemplateSlug: "any" }))

    const patchBody = fetcher.calls[1].body
    expect(patchBody).not.toHaveProperty("runtime_image")
    expect(patchBody).not.toHaveProperty("devcontainer_config")
    expect(patchBody).not.toHaveProperty("mise_config")
    expect(patchBody).not.toHaveProperty("mcp_config_json")
  })
})

describe("submitCrew — dispatcher", () => {
  let fetcher: ReturnType<typeof setupFetchMock>

  beforeEach(() => {
    fetcher = setupFetchMock()
  })
  afterEach(() => { vi.unstubAllGlobals() })

  it("routes 'browse' to template flow (deploy + patch + avatar list = 3 calls)", async () => {
    fetcher.queueResponse({ ok: true, body: { crew_id: "x", crew_name: "X", crew_slug: "x" } })
    fetcher.queueResponse({ ok: true, body: {} })
    fetcher.queueResponse({ ok: true, body: [] })

    await submitCrew(WS, fullState({ mode: "browse", pickedTemplateSlug: "any" }))

    expect(fetcher.calls).toHaveLength(3)
    expect(fetcher.calls[0].url).toContain("/crew-templates/")
  })

  it("routes 'empty' to blank-create (1 call)", async () => {
    fetcher.queueResponse({ ok: true, body: { id: "x", slug: "x", name: "X" } })

    await submitCrew(WS, fullState({ mode: "empty" }))

    expect(fetcher.calls).toHaveLength(1)
    expect(fetcher.calls[0].url).toContain("/api/v1/crews")
    expect(fetcher.calls[0].url).not.toContain("/crew-templates/")
  })
})

describe("submitCrew — suggested lineup", () => {
  let fetcher: ReturnType<typeof setupFetchMock>
  beforeEach(() => { fetcher = setupFetchMock() })
  afterEach(() => { vi.unstubAllGlobals() })

  it("asks the server to assign matching credentials to every suggested agent", async () => {
    fetcher.queueResponse({ ok: true, body: { id: "crew_7", slug: "engineering", name: "Engineering" } })
    await submitCrew(WS, fullState({
      mode: "suggest",
      suggested: [
        { name: "Lead", slug: "lead", agent_role: "LEAD", role_title: "Lead", system_prompt: "" },
        { name: "Dev", slug: "dev", agent_role: "AGENT", role_title: "Dev", system_prompt: "" },
      ] as WizardState["suggested"],
    }))
    const agents = fetcher.calls.filter((c) => c.method === "POST" && c.url.includes("/api/v1/agents?"))
    expect(agents).toHaveLength(2)
    for (const call of agents) expect(call.body).toMatchObject({ assign_credentials: true, crew_id: "crew_7" })
  })
})
