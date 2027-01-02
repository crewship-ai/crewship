import { describe, it, expect, vi, beforeEach } from "vitest"
import { render, screen, fireEvent, waitFor, cleanup, within } from "@testing-library/react"
import { KeeperJudgeCard } from "../keeper-judge-card"

// The card exists because this page could previously only DIAGNOSE a dead
// credential-access judge. What it must get right, in order of how badly each
// one bites: the engine + endpoint + model commit as ONE write (Keeper is
// fail-closed, so enabling without a judge cannot be a separate step), a value's
// provenance is visible (otherwise "disabled" and "somebody turned this off
// here" look the same), and a refused write keeps the draft.

const apiFetch = vi.fn()
vi.mock("@/lib/api-fetch", () => ({
  apiFetch: (...args: unknown[]) => apiFetch(...args),
}))

let canManage = true
vi.mock("@/hooks/use-abilities", () => ({
  useAbilities: () => ({
    abilities: { can: () => canManage },
    role: canManage ? "OWNER" : "MEMBER",
    loading: false,
  }),
}))

const toastSuccess = vi.fn()
const toastError = vi.fn()
// The judge is an instance-wide setting: who may edit it is the instance
// admin (review R2), so "canManage" here stands for that.
vi.mock("@/hooks/use-auth", () => ({ useIsInstanceAdmin: () => canManage }))
vi.mock("sonner", () => ({
  toast: {
    success: (...args: unknown[]) => toastSuccess(...args),
    error: (...args: unknown[]) => toastError(...args),
    warning: vi.fn(),
  },
}))

function jsonResponse(body: unknown, status = 200) {
  return { ok: status < 400, status, json: async () => body }
}

type Source = "instance" | "env" | "default"

function config(over: {
  enabled?: [boolean, Source]
  endpoint?: [string, Source]
  model?: [string, Source]
  overridden?: boolean
} = {}) {
  const [enabled, enabledSrc] = over.enabled ?? [false, "env" as Source]
  const [endpoint, endpointSrc] = over.endpoint ?? ["", "default" as Source]
  const [model, modelSrc] = over.model ?? ["", "default" as Source]
  return {
    enabled: { value: enabled, source: enabledSrc, editable: true },
    judge_provider: { value: "ollama", source: "default", editable: false },
    judge_endpoint_url: { value: endpoint, source: endpointSrc, editable: true },
    judge_wire: { value: "ollama", source: "default", editable: false },
    judge_model: { value: model, source: modelSrc, editable: true },
  judge_timeout_ms: { value: 20000, source: "default", editable: true },
    overridden: over.overridden ?? false,
    judge_configured: endpoint !== "" && model !== "",
  }
}

/**
 * Models the endpoints: a PUT applies its fields and returns the whole config,
 * and the judge check/discovery answer from `judge` (overridable per test).
 */
function mockRoutes(
  initial: ReturnType<typeof config>,
  judge: { models?: string[]; test?: unknown; modelsError?: string } = {},
) {
  let current = initial
  apiFetch.mockImplementation(async (url: string, init?: RequestInit) => {
    if (url.includes("/admin/keeper/judge/models")) {
      return jsonResponse({ endpoint: "http://x", models: judge.models ?? [], error: judge.modelsError })
    }
    if (url.includes("/admin/keeper/judge/test")) {
      return jsonResponse(judge.test ?? { ok: false, endpoint: "http://x", stages: [] })
    }
    if (!url.includes("/admin/keeper/config")) throw new Error(`unexpected fetch: ${url}`)
    if (init?.method === "PUT") {
      const body = JSON.parse(String(init.body)) as {
        enabled?: boolean
        judge_endpoint_url?: string
        judge_model?: string
        judge_timeout_ms?: number
      }
      const text = (sent: string | undefined, was: { value: string; source: string }): [string, Source] =>
        sent === undefined ? [was.value, was.source as Source] : [sent, sent ? "instance" : "default"]
      const timeout = body.judge_timeout_ms === undefined
        ? current.judge_timeout_ms
        : { value: body.judge_timeout_ms, source: "instance", editable: true }
      current = {
        ...config({
          enabled: body.enabled === undefined ? [current.enabled.value, current.enabled.source] : [body.enabled, "instance"],
          endpoint: text(body.judge_endpoint_url, current.judge_endpoint_url),
          model: text(body.judge_model, current.judge_model),
          overridden: true,
        }),
        judge_timeout_ms: timeout,
      }
      return jsonResponse(current)
    }
    if (init?.method === "DELETE") {
      current = initial
      return jsonResponse(current)
    }
    return jsonResponse(current)
  })
}

function putBodies(): Record<string, unknown>[] {
  return apiFetch.mock.calls
    .filter(([, init]) => (init as RequestInit)?.method === "PUT")
    .map(([, init]) => JSON.parse(String((init as RequestInit).body)) as Record<string, unknown>)
}

describe("KeeperJudgeCard", () => {
  beforeEach(() => {
    apiFetch.mockReset()
    toastSuccess.mockReset()
    toastError.mockReset()
    canManage = true
  })

  it("hydrates the effective values and says where each came from", async () => {
    mockRoutes(config({
      enabled: [true, "env"],
      endpoint: ["http://127.0.0.1:11434", "env"],
      model: ["qwen2.5:7b", "instance"],
    }))
    render(<KeeperJudgeCard workspaceId="ws1" />)

    expect(await screen.findByTestId("keeper-judge-endpoint")).toHaveValue("http://127.0.0.1:11434")
    expect(screen.getByTestId("keeper-judge-model")).toHaveValue("qwen2.5:7b")
    expect(screen.getByTestId("keeper-judge-enabled")).toHaveAttribute("aria-checked", "true")
    // Provenance, not decoration: two "from server config" (engine, endpoint)
    // and one "instance override" (model).
    expect(screen.getAllByText(/from the server's settings/i)).toHaveLength(2)
    expect(screen.getByText("Set here")).toBeInTheDocument()
    // Nothing edited → no Save on offer.
    expect(screen.queryByTestId("keeper-judge-save")).not.toBeInTheDocument()
  })

  // #1558: one question — "which model judges credential access?" — is answered
  // by two cards, and until this landed the only thing that taught an operator
  // which one they were on was a validation error from the server. The scope
  // note is documentation read BEFORE the mistake, so it has to be on the card
  // whether or not anything is configured.
  it("says what it governs, at which scope, and where the other case lives", async () => {
    mockRoutes(config())
    render(<KeeperJudgeCard workspaceId="ws1" />)

    const scope = await screen.findByTestId("keeper-judge-scope")
    // Scope: every workspace on this server.
    expect(scope).toHaveTextContent(/instance-wide/i)
    expect(scope).toHaveTextContent(/every workspace/i)
    // The constraint the server enforces in keepercfg.validate().
    expect(scope).toHaveTextContent(/ollama/i)
    // The pointer at the other card, named as it is titled.
    expect(scope).toHaveTextContent(/its own judge/i)
    // And why the split exists, not just that it does.
    expect(scope).toHaveTextContent(/api key/i)
  })

  it("turns Keeper on and names the judge in a single write", async () => {
    // A fresh instance: nothing configured, engine off. This is the flow the
    // whole slice exists for.
    mockRoutes(config())
    render(<KeeperJudgeCard workspaceId="ws1" />)

    fireEvent.change(await screen.findByTestId("keeper-judge-endpoint"), {
      target: { value: "  http://192.168.1.40:11434 " },
    })
    fireEvent.change(screen.getByTestId("keeper-judge-model"), { target: { value: "qwen2.5:7b" } })
    fireEvent.click(screen.getByTestId("keeper-judge-enabled"))

    const save = screen.getByRole("button", { name: /^save$/i })
    expect(save).toBeEnabled()
    fireEvent.click(save)

    await waitFor(() => expect(putBodies()).toHaveLength(1))
    expect(putBodies()[0]).toEqual({
      enabled: true,
      // Trimmed — a pasted URL routinely carries whitespace.
      judge_endpoint_url: "http://192.168.1.40:11434",
      judge_model: "qwen2.5:7b",
      // The time limit was not touched, so it is not written: sending it would
      // pin the server's own value here.
    })
    expect(await screen.findByText(/^saved$/i)).toBeInTheDocument()
  })

  it("refuses to submit the engine on with no judge, and says why", async () => {
    mockRoutes(config())
    render(<KeeperJudgeCard workspaceId="ws1" />)

    fireEvent.click(await screen.findByTestId("keeper-judge-enabled"))

    // Scoped to the switch's own row: the budget field's help text also says
    // "fail-closed", which is correct there and would otherwise make this match
    // two elements.
    expect(screen.getByText(/every credential\s+request is denied/i)).toBeInTheDocument()
    expect(screen.getByRole("button", { name: /^save$/i })).toBeDisabled()
    expect(putBodies()).toHaveLength(0)
  })

  it("keeps the draft and shows the server's message when the write is refused", async () => {
    apiFetch.mockImplementation(async (url: string, init?: RequestInit) => {
      if (!url.includes("/admin/keeper/config")) throw new Error(`unexpected fetch: ${url}`)
      if (init?.method === "PUT") {
        return jsonResponse({ error: "judge endpoint needs an http:// or https:// scheme — try http://host:11434" }, 400)
      }
      return jsonResponse(config({ enabled: [false, "env"], model: ["qwen2.5:7b", "env"] }))
    })
    render(<KeeperJudgeCard workspaceId="ws1" />)

    fireEvent.change(await screen.findByTestId("keeper-judge-endpoint"), {
      target: { value: "192.168.1.40:11434" },
    })
    fireEvent.click(screen.getByRole("button", { name: /^save$/i }))

    expect(await screen.findByText(/needs an http:\/\/ or https:\/\/ scheme/i)).toBeInTheDocument()
    // The value someone typed survives a refusal — retyping a URL to read the
    // error again is how people give up on a form.
    expect(screen.getByTestId("keeper-judge-endpoint")).toHaveValue("192.168.1.40:11434")
  })

  it("offers Reset only when something is overridden, and clears it", async () => {
    mockRoutes(config({
      enabled: [true, "instance"],
      endpoint: ["http://10.0.0.5:11434", "instance"],
      model: ["qwen3:4b", "instance"],
      overridden: true,
    }))
    render(<KeeperJudgeCard workspaceId="ws1" />)

    fireEvent.click(await screen.findByTestId("keeper-judge-reset"))
    // Destructive: it asks first, naming what comes back.
    expect(apiFetch.mock.calls.some(([, init]) => (init as RequestInit)?.method === "DELETE")).toBe(false)
    fireEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Reset everything" }))

    await waitFor(() =>
      expect(apiFetch.mock.calls.some(([, init]) => (init as RequestInit)?.method === "DELETE")).toBe(true),
    )
    await waitFor(() => expect(toastSuccess).toHaveBeenCalled())
  })

  it("shows the three steps as a stepper, marking what is done", async () => {
    mockRoutes(config({ enabled: [false, "env"], endpoint: ["http://127.0.0.1:11434", "env"], model: ["qwen2.5:7b", "env"] }))
    render(<KeeperJudgeCard workspaceId="ws1" />)
    const steps = await screen.findByTestId("keeper-judge-steps")
    const items = within(steps).getAllByRole("listitem")
    expect(items.map((i) => i.textContent?.replace(/^\d/, ""))).toEqual(["Model server (done)", "Model (done)", "Turn it on"])
    expect(items[2]).toHaveAttribute("aria-current", "step")
  })

  it("hides Reset when nothing is overridden", async () => {
    mockRoutes(config({ endpoint: ["http://127.0.0.1:11434", "env"], model: ["qwen2.5:7b", "env"] }))
    render(<KeeperJudgeCard workspaceId="ws1" />)

    await screen.findByTestId("keeper-judge-endpoint")
    expect(screen.queryByTestId("keeper-judge-reset")).not.toBeInTheDocument()
  })

  it("is read-only for someone who is not an instance admin", async () => {
    canManage = false
    mockRoutes(config({
      enabled: [true, "instance"],
      endpoint: ["http://127.0.0.1:11434", "instance"],
      model: ["qwen2.5:7b", "instance"],
      overridden: true,
    }))
    render(<KeeperJudgeCard workspaceId="ws1" />)

    expect(await screen.findByTestId("keeper-judge-endpoint")).toBeDisabled()
    // No listing yet, so the model is still the free-text field.
    expect(screen.getByTestId("keeper-judge-model")).toBeDisabled()
    expect(screen.getByTestId("keeper-judge-enabled")).toBeDisabled()
    // No Reset either: it is a write.
    expect(screen.queryByTestId("keeper-judge-reset")).not.toBeInTheDocument()
  })

  it("reports a failed read instead of rendering an empty form", async () => {
    // An empty, editable form on a 503 would invite an edit whose save vanishes.
    apiFetch.mockImplementation(async () => jsonResponse({ error: "Keeper configuration is not available" }, 503))
    render(<KeeperJudgeCard workspaceId="ws1" />)

    expect(await screen.findByText(/keeper configuration is not available/i)).toBeInTheDocument()
    expect(screen.getByRole("button", { name: /retry/i })).toBeInTheDocument()
    expect(screen.queryByTestId("keeper-judge-endpoint")).not.toBeInTheDocument()
  })

  // Step 1 of the flow: "is anything there", asked explicitly, before choosing a
  // model. A background effect is not an answer — pressing a button and being
  // told yes or no is.
  it("connects on demand and reports what the server has", async () => {
    mockRoutes(config(), { models: ["qwen2.5:7b", "llama3:8b"] })
    render(<KeeperJudgeCard workspaceId="ws1" />)

    fireEvent.change(await screen.findByTestId("keeper-judge-endpoint"), {
      target: { value: "http://192.168.1.222:11434" },
    })
    fireEvent.click(screen.getByTestId("keeper-judge-connect"))

    const result = await screen.findByTestId("keeper-judge-connect-result")
    expect(result).toHaveTextContent(/connected · 2 models available/i)
    // The listed models become a dropdown. Chips were fine for two and a wall
    // for the ten a real endpoint returns.
    expect(await screen.findByTestId("keeper-judge-model-select")).toBeTruthy()
  })

  // One candidate and nothing chosen: picking it for them is the difference
  // between a setup and a form.
  it("adopts the only model on offer", async () => {
    mockRoutes(config(), { models: ["qwen2.5:3b"] })
    render(<KeeperJudgeCard workspaceId="ws1" />)

    fireEvent.change(await screen.findByTestId("keeper-judge-endpoint"), {
      target: { value: "http://localhost:11434" },
    })
    fireEvent.click(screen.getByTestId("keeper-judge-connect"))

    // A single candidate is adopted for them — the difference between a setup and
    // a form. It shows in the dropdown's trigger.
    await waitFor(() =>
      expect(screen.getByTestId("keeper-judge-model-select")).toHaveTextContent("qwen2.5:3b"),
    )
  })

  it("says so when the server answers but has nothing pulled", async () => {
    mockRoutes(config(), { models: [] })
    render(<KeeperJudgeCard workspaceId="ws1" />)

    fireEvent.change(await screen.findByTestId("keeper-judge-endpoint"), {
      target: { value: "http://localhost:11434" },
    })
    fireEvent.click(screen.getByTestId("keeper-judge-connect"))

    const result = await screen.findByTestId("keeper-judge-connect-result")
    expect(result).toHaveTextContent(/no models pulled/i)
    expect(result).toHaveTextContent(/ollama pull/i)
  })

  it("reports a refused connection at the field", async () => {
    mockRoutes(config(), { modelsError: "nothing is listening there. If Ollama runs on another machine, it must be bound to that machine's address (OLLAMA_HOST)" })
    render(<KeeperJudgeCard workspaceId="ws1" />)

    fireEvent.change(await screen.findByTestId("keeper-judge-endpoint"), {
      target: { value: "http://127.0.0.1:1" },
    })
    fireEvent.click(screen.getByTestId("keeper-judge-connect"))

    expect(await screen.findByTestId("keeper-judge-connect-result")).toHaveTextContent(/OLLAMA_HOST/)
  })

  // The most common real misconfiguration, caught while it is still one click
  // from being right instead of at the first denied credential request.
  // A saved model that the endpoint does not have is the single most common real
  // failure and it is silent until a credential request denies. The dropdown
  // cannot show it as selected — it is not one of the options — so the warning is
  // what keeps the mistake visible instead of the field just looking empty.
  it("warns when the configured model is not on that server", async () => {
    mockRoutes(
      config({ endpoint: ["http://localhost:11434", "env"], model: ["qwen2.5:7b", "instance"] }),
      { models: ["qwen2.5:3b"] },
    )
    render(<KeeperJudgeCard workspaceId="ws1" />)

    await screen.findByTestId("keeper-judge-model-select", {}, { timeout: 3000 })
    expect(screen.getByTestId("keeper-judge-model-missing")).toHaveTextContent(/is not on that server/i)
  })

  // The flow the user asked for, end to end: paste an address, press Test, be
  // told in words whether it works.
  it("runs the three-stage check and reports each stage", async () => {
    mockRoutes(config({ endpoint: ["http://127.0.0.1:11434", "env"], model: ["qwen2.5:7b", "env"] }), {
      test: {
        ok: true,
        endpoint: "http://127.0.0.1:11434",
        model: "qwen2.5:7b",
        decision: "ALLOW",
        models: ["qwen2.5:7b", "llama3:8b"],
        stages: [
          { name: "reach", label: "Reach the endpoint", ok: true, detail: "answering · 2 models available", latency_ms: 12 },
          { name: "model", label: "Model is available", ok: true, detail: "qwen2.5:7b is pulled and ready" },
          { name: "verdict", label: "Returns a verdict", ok: true, detail: "verdict: ALLOW", latency_ms: 900 },
        ],
      },
    })
    render(<KeeperJudgeCard workspaceId="ws1" />)

    fireEvent.click(await screen.findByTestId("keeper-judge-test"))

    const result = await screen.findByTestId("keeper-judge-test-result")
    expect(result).toHaveTextContent(/this judge works/i)
    expect(result).toHaveTextContent(/answering · 2 models available/i)
    expect(result).toHaveTextContent(/is pulled and ready/i)
    expect(result).toHaveTextContent(/verdict: ALLOW/i)
    await waitFor(() => expect(toastSuccess).toHaveBeenCalled())
  })

  // A failed check must say WHICH stage failed and leave the skipped ones
  // visibly skipped — "no verdict" reads as a broken model until you notice the
  // endpoint never answered.
  it("distinguishes a failed stage from the stages it skipped", async () => {
    mockRoutes(config({ endpoint: ["http://127.0.0.1:1", "instance"], model: ["qwen2.5:7b", "instance"], overridden: true }), {
      test: {
        ok: false,
        endpoint: "http://127.0.0.1:1",
        model: "qwen2.5:7b",
        stages: [
          { name: "reach", label: "Reach the endpoint", ok: false, detail: "nothing is listening there" },
          { name: "model", label: "Model is available", ok: false, skipped: true, detail: "not checked — the endpoint did not answer" },
          { name: "verdict", label: "Returns a verdict", ok: false, skipped: true, detail: "not checked — the endpoint did not answer" },
        ],
      },
    })
    render(<KeeperJudgeCard workspaceId="ws1" />)

    fireEvent.click(await screen.findByTestId("keeper-judge-test"))

    const result = await screen.findByTestId("keeper-judge-test-result")
    expect(result).toHaveTextContent(/not usable yet/i)
    expect(result).toHaveTextContent(/nothing is listening there/i)
    expect(result).toHaveTextContent(/not checked/i)
    // Not a success, so no green toast.
    expect(toastSuccess).not.toHaveBeenCalled()
  })

  // The models the endpoint actually serves, one click to use — the thing that
  // removes "type the model name from memory" from the setup.
  it("offers the endpoint's own models as a dropdown", async () => {
    mockRoutes(
      config({ endpoint: ["http://127.0.0.1:11434", "env"] }),
      { models: ["qwen2.5:7b", "llama3:8b"] },
    )
    render(<KeeperJudgeCard workspaceId="ws1" />)
    await screen.findByTestId("keeper-judge-endpoint")

    // Discovery is debounced against the endpoint draft. Once it lands, the model
    // control becomes a dropdown over what the server actually has — the whole
    // point being that a tag is picked rather than typed from memory, since a
    // typo here is a fail-closed DENY on every credential request.
    const select = await screen.findByTestId("keeper-judge-model-select", {}, { timeout: 3000 })
    expect(select).toBeTruthy()
    // The free-text fallback is gone once there is a list to choose from.
    expect(screen.queryByTestId("keeper-judge-model")).toBeNull()
  })

  it("offers no Test button to someone who is not an instance admin", async () => {
    canManage = false
    mockRoutes(config({ endpoint: ["http://127.0.0.1:11434", "env"], model: ["qwen2.5:7b", "env"] }))
    render(<KeeperJudgeCard workspaceId="ws1" />)

    await screen.findByTestId("keeper-judge-endpoint")
    expect(screen.queryByTestId("keeper-judge-test")).not.toBeInTheDocument()
  })

  it("renders nothing without a workspace", () => {
    const { container } = render(<KeeperJudgeCard workspaceId={null} />)
    expect(container).toBeEmptyDOMElement()
    expect(apiFetch).not.toHaveBeenCalled()
  })
})

// The budget, from what the check measured.
//
// Keeper is fail-closed, so a judge slower than the budget denies every request.
// The check already measures the exact number the setting wants; making the
// operator read a latency out of a sentence and type a bigger one into a box is a
// decision we can take off them entirely.
describe("KeeperJudgeCard — the time budget follows the measurement", () => {
  beforeEach(() => { cleanup(); apiFetch.mockReset() })

  function testResult(latencyMS: number, passed = true) {
    return {
      ok: passed,
      endpoint: "http://localhost:11434",
      model: "qwen2.5:7b",
      decision: "ALLOW",
      stages: [
        { name: "reach", label: "Reach the endpoint", ok: true, detail: "answering" },
        { name: "model", label: "Model is available", ok: true, detail: "ready" },
        { name: "verdict", label: "Returns a verdict", ok: true, detail: "verdict: ALLOW", latency_ms: latencyMS },
      ],
    }
  }

  function routeWithTest(result: unknown) {
    mockRoutes(
      config({
        enabled: [true, "instance"],
        endpoint: ["http://localhost:11434", "instance"],
        model: ["qwen2.5:7b", "instance"],
      }),
      { models: ["qwen2.5:7b"], test: result },
    )
  }

  it("offers a budget the measurement says would hold", async () => {
    // 19.8s measured against the 20s default: it fits today and will not survive
    // a cold model load, which is the case that produces a mystery DENY later.
    routeWithTest(testResult(19805))
    render(<KeeperJudgeCard workspaceId="ws1" />)

    fireEvent.click(await screen.findByTestId("keeper-judge-test"))
    const apply = await screen.findByTestId("keeper-judge-apply-budget")
    // Doubled and rounded, not "measured + a bit": the first request after an
    // idle period pays for a cold load, which on a 7B model is not a small delta.
    expect(apply.textContent).toMatch(/40s/)

    fireEvent.click(apply)
    expect(screen.getByTestId("keeper-judge-timeout")).toHaveValue(40)
  })

  it("stays quiet when the current budget is already comfortable", async () => {
    // 1.2s against a 20s budget needs no advice, and a suggestion that LOWERED a
    // deliberately generous budget would be worse than none.
    routeWithTest(testResult(1200))
    render(<KeeperJudgeCard workspaceId="ws1" />)

    fireEvent.click(await screen.findByTestId("keeper-judge-test"))
    await screen.findByTestId("keeper-judge-test-result")
    expect(screen.queryByTestId("keeper-judge-apply-budget")).toBeNull()
  })
})

describe("KeeperJudgeCard saves only what was changed", () => {
  beforeEach(() => { apiFetch.mockReset(); canManage = true })
  const judge = () => config({ enabled: [true, "env"], endpoint: ["http://127.0.0.1:11434", "env"], model: ["qwen2.5:7b", "env"] })

  it("a changed time limit does not write the judge or the switch back", async () => {
    mockRoutes(judge())
    render(<KeeperJudgeCard workspaceId="ws1" />)
    fireEvent.change(await screen.findByTestId("keeper-judge-timeout"), { target: { value: "45" } })
    fireEvent.click(screen.getByRole("button", { name: /^save$/i }))
    await waitFor(() => expect(putBodies()).toEqual([{ judge_timeout_ms: 45000 }]))
    // Still from the server's settings, not set here.
    expect(await screen.findByText(/^saved$/i)).toBeInTheDocument()
    expect(screen.getByTestId("keeper-judge-endpoint")).toHaveValue("http://127.0.0.1:11434")
  })

  it("a changed model goes together with its address", async () => {
    mockRoutes(judge())
    render(<KeeperJudgeCard workspaceId="ws1" />)
    fireEvent.change(await screen.findByTestId("keeper-judge-model"), { target: { value: "llama3" } })
    fireEvent.click(screen.getByRole("button", { name: /^save$/i }))
    await waitFor(() => expect(putBodies()).toEqual([{ judge_endpoint_url: "http://127.0.0.1:11434", judge_model: "llama3" }]))
  })

  it("says a save whose answer broke off is not confirmed, and offers it again", async () => {
    apiFetch.mockImplementation(async (_url: string, init?: RequestInit) =>
      init?.method === "PUT" ? new Response('{"enab', { status: 200 }) : jsonResponse(judge()))
    render(<KeeperJudgeCard workspaceId="ws1" />)
    fireEvent.change(await screen.findByTestId("keeper-judge-timeout"), { target: { value: "45" } })
    fireEvent.click(screen.getByRole("button", { name: /^save$/i }))
    expect(await screen.findByText(/We couldn’t confirm the save/)).toBeInTheDocument()
    expect(screen.getByTestId("keeper-judge-timeout")).toHaveValue(45)
    fireEvent.click(screen.getByRole("button", { name: /^save$/i }))
    await waitFor(() => expect(putBodies()).toEqual([{ judge_timeout_ms: 45000 }, { judge_timeout_ms: 45000 }]))
  })
})
