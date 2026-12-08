import { toast } from "@/lib/toast"
import { apiFetch } from "@/lib/api-fetch"
import { toApiError } from "@/lib/api-error"
import { backfillAgentAvatars } from "@/lib/agent-avatar-persist"
import { devWarn } from "@/lib/client-log"
import { DEFAULT_RUNNER } from "../create-agent/provider-options"
import { defaultModelForProvider } from "../create-agent/llm-models"
import type { WizardState } from "./types"

export interface SubmitResult {
  id: string
  slug: string
  name: string
  /** True when the crew was created but a follow-up override PATCH failed (icon /
   *  color / runtime / mcp). The crew exists with whatever defaults the create
   *  call applied. Caller should surface this to the user. */
  partial?: boolean
}

// workspace_id MUST be passed as a query parameter — the wsCtx middleware
// (RequireWorkspace) reads it from r.URL.Query() / r.PathValue and rejects
// 400 "workspace_id is required" otherwise.
export async function submitCrew(workspaceId: string, state: WizardState): Promise<SubmitResult> {
  if (state.mode === "browse") return submitFromTemplate(workspaceId, state)
  if (state.mode === "suggest") return submitSuggested(workspaceId, state)
  return submitBlank(workspaceId, state)
}

/**
 * The suggested lineup: the crew first, then one POST /agents per proposed
 * agent (the same call as `crewship agent create`). Not atomic — when an agent
 * is refused the crew stays, the toast says how many were not created, and
 * the crew opens so they can be added there.
 */
async function submitSuggested(workspaceId: string, state: WizardState): Promise<SubmitResult> {
  if (!state.provider) throw new Error("Choose a provider for the agents")
  const crew = await submitBlank(workspaceId, state)
  const provider = state.provider
  // A crew has one lead: the first the lineup names, the rest are agents.
  let leadSeen = false
  let failed = 0
  for (const a of state.suggested) {
    const lead = a.agent_role === "LEAD" && !leadSeen
    if (lead) leadSeen = true
    try {
      const res = await apiFetch(`/api/v1/agents?workspace_id=${encodeURIComponent(workspaceId)}`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          name: a.name.trim(),
          slug: a.slug.trim(),
          agent_role: lead ? "LEAD" : "AGENT",
          crew_id: crew.id,
          role_title: a.role_title?.trim() || null,
          system_prompt: a.system_prompt || null,
          llm_provider: provider,
          cli_adapter: DEFAULT_RUNNER[provider],
          llm_model: defaultModelForProvider(provider),
          // The review step promises matching credentials; ask for them.
          assign_credentials: true,
        }),
      })
      if (!res.ok) failed += 1
    } catch {
      failed += 1
    }
  }
  await backfillAgentAvatars(workspaceId, { crewId: crew.id }).catch(() => undefined)
  if (failed > 0) {
    const made = state.suggested.length - failed
    toast.warning(`${crew.name} created · ${made} of ${state.suggested.length} agents`, {
      description: "Add the missing agents from the crew's Team tab.",
    })
    return { ...crew, partial: true }
  }
  return crew
}

function runtimeBody(state: WizardState): Record<string, unknown> {
  const body: Record<string, unknown> = {
    container_memory_mb: state.memoryMB,
    container_cpus: state.cpus,
    network_mode: state.networkMode,
  }
  // #1662, dashboard half: the "Never" chip stores null, and an ABSENT
  // container_ttl_hours is not "never" to the server — crews_create.go leaves
  // the column NULL, which resolveCrewContainerTTLHours() reads as "never
  // configured" and answers with the 4 h default. The never-stop sentinel is an
  // explicit 0 (the reaper skips it), accepted the same way by POST and by the
  // template path's PATCH. So the field always goes out, and "Never" goes out
  // as 0 — the rule cmd_crew_manage.go already follows for `--ttl 0`.
  //
  // Clamped at 0 because both handlers 400 on a negative and neither has a
  // ceiling; nothing in the wizard can produce one today, but ttlHours is a
  // plain `number | null` and a 400 here costs the user the whole wizard.
  body.container_ttl_hours = state.ttlHours === null ? 0 : Math.max(0, state.ttlHours)
  if (state.networkMode === "restricted" && state.allowedDomains.length > 0) {
    body.allowed_domains = state.allowedDomains
  }
  return body
}

// Container fields accepted by POST /api/v1/crews — runtime_image, devcontainer_config,
// mise_config (mcp_config_json is PATCH-only on the backend, see hasMCPOverride).
function containerCreateBody(state: WizardState): Record<string, unknown> {
  const body: Record<string, unknown> = {}
  if (state.runtimeImage.trim()) body.runtime_image = state.runtimeImage.trim()
  if (state.devcontainerConfig.trim()) body.devcontainer_config = state.devcontainerConfig
  if (state.miseConfig.trim()) body.mise_config = state.miseConfig
  return body
}

function identityBody(state: WizardState): Record<string, unknown> {
  const body: Record<string, unknown> = {
    name: state.name.trim(),
    slug: state.slug.trim(),
    icon: state.icon,
    color: state.color,
  }
  if (state.description.trim()) body.description = state.description.trim()
  return body
}

function hasMCPOverride(state: WizardState): boolean {
  return state.mcpConfig.trim() !== ""
}

async function submitBlank(workspaceId: string, state: WizardState): Promise<SubmitResult> {
  const res = await apiFetch(`/api/v1/crews?workspace_id=${encodeURIComponent(workspaceId)}`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({
      ...identityBody(state),
      ...runtimeBody(state),
      ...containerCreateBody(state),
    }),
  })
  if (!res.ok) throw await toApiError(res, `HTTP ${res.status}`)
  const created = await res.json() as { id: string; slug: string; name: string }

  // POST doesn't accept mcp_config_json — patch it after create when set.
  let partial = false
  if (hasMCPOverride(state)) {
    partial = !(await applyOverrides(workspaceId, created.id, { mcp_config_json: state.mcpConfig }))
  }

  return { id: created.id, slug: created.slug, name: created.name, partial }
}

// Two-step: template deploy creates crew + agents; we then PATCH for any identity / runtime /
// container / MCP fields the user customized (deploy ignores those overrides today).
async function submitFromTemplate(workspaceId: string, state: WizardState): Promise<SubmitResult> {
  if (!state.pickedTemplateSlug) {
    throw new Error("No template selected")
  }
  if (!state.provider) throw new Error("Choose a provider for the agents")
  const deployRes = await apiFetch(
    `/api/v1/crew-templates/${encodeURIComponent(state.pickedTemplateSlug)}/deploy?workspace_id=${encodeURIComponent(workspaceId)}`,
    {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ crew_name: state.name.trim(), crew_slug: state.slug.trim(), llm_provider: state.provider, cli_adapter: DEFAULT_RUNNER[state.provider], llm_model: defaultModelForProvider(state.provider) }),
    },
  )
  if (!deployRes.ok) throw await toApiError(deployRes, `HTTP ${deployRes.status}`)
  const deployed = await deployRes.json() as { crew_id: string; crew_name: string; crew_slug: string }

  const patchBody: Record<string, unknown> = {
    icon: state.icon,
    color: state.color,
    ...runtimeBody(state),
  }
  if (state.description.trim()) patchBody.description = state.description.trim()
  if (state.runtimeImage.trim()) patchBody.runtime_image = state.runtimeImage.trim()
  if (state.devcontainerConfig.trim()) patchBody.devcontainer_config = state.devcontainerConfig
  if (state.miseConfig.trim()) patchBody.mise_config = state.miseConfig
  if (hasMCPOverride(state)) patchBody.mcp_config_json = state.mcpConfig

  const ok = await applyOverrides(workspaceId, deployed.crew_id, patchBody)
  // The template created the agents server-side, which cannot draw their
  // faces; store them now, as part of this create (#2876). A failure only
  // leaves them generated from their seeds.
  await backfillAgentAvatars(workspaceId, { crewId: deployed.crew_id }).catch(() => undefined)

  return {
    id: deployed.crew_id,
    slug: deployed.crew_slug,
    name: deployed.crew_name,
    partial: !ok,
  }
}

// applyOverrides PATCHes a freshly-created crew. Returns true on success and
// false on HTTP failure OR transport failure (network drop, abort) — both are
// non-fatal because the crew already exists with whatever defaults the create
// call applied. Toast is fired here so callers that don't read .partial still
// surface the regression. Error bodies are NEVER logged: a 422 from the
// devcontainer / mise / mcp_config_json validators may echo back the user's
// raw config, which can contain credential references or PII.
async function applyOverrides(
  workspaceId: string,
  crewId: string,
  body: Record<string, unknown>,
): Promise<boolean> {
  if (Object.keys(body).length === 0) return true

  let status: number | "transport-error" = "transport-error"
  try {
    const res = await apiFetch(
      `/api/v1/crews/${encodeURIComponent(crewId)}?workspace_id=${encodeURIComponent(workspaceId)}`,
      {
        method: "PATCH",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(body),
      },
    )
    if (res.ok) return true
    status = res.status
  } catch (e) {
    // fetch() rejects on network errors / aborts. Capture the message but not
    // the original error object (no stack with potentially-sensitive context).
    devWarn("crew override PATCH transport error:", e instanceof Error ? e.name : "unknown")
  }

  // One dev-only log line, metadata only — no body, no headers.
  devWarn("crew override PATCH non-OK", { crewId, status })
  toast.warning("Crew created, but some customizations didn't apply", {
    description: "Open crew settings to retry icon, color, runtime or MCP overrides.",
  })
  return false
}
