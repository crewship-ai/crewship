import { apiFetch } from "@/lib/api-fetch"
import type { AskAdvice } from "./frame/types"

/** Why no agent can read the artifact for this person (server: pages_ask_in_chat.go), in words. */
const REFUSAL: Record<string, string> = {
  agent_access_off: "Agents can't read this artifact from chat: agent access to it is turned off in this workspace. A workspace admin can turn it on.",
  agent_policy: "The workspace policy doesn't let any of your agents' crews use artifacts. A workspace admin can change it.",
  unsupported: "Agents can read this page only when it is shared with them. Share it with an agent to ask about it.",
  personal_only: "None of your agents has access to this document. Its owner can give one access in Share.",
  role_only: "You see this artifact only as a workspace admin. That access is not passed to an agent. Ask its owner to share it with you.",
  no_agents: "You have no agent to ask yet.",
}

export function askAdvice(value: unknown): AskAdvice {
  const ask = value && typeof value === "object" ? (value as { ask?: unknown }).ask : null
  const { agents, reason } = (ask && typeof ask === "object" ? ask : {}) as { agents?: unknown; reason?: unknown }
  if (!Array.isArray(agents)) throw new Error("ask_unconfirmed")
  const known = agents.flatMap(agent => {
    const { slug, name } = (agent ?? {}) as { slug?: unknown; name?: unknown }
    return typeof slug === "string" && slug ? [{ slug, name: typeof name === "string" && name ? name : slug }] : []
  })
  return { agents: known, refusal: known.length ? null : REFUSAL[String(reason)] ?? "No agent can read this artifact for you." }
}

/** Advice only: the send and every read of the agent are checked again. */
export async function readAskAdvice(workspaceId: string, ref: string, signal: AbortSignal): Promise<AskAdvice> {
  const response = await apiFetch(`/api/v1/pages/${encodeURIComponent(ref)}/access/me?workspace_id=${encodeURIComponent(workspaceId)}`, { signal, cache: "no-store" })
  if (!response.ok) throw new Error("ask_unconfirmed")
  return askAdvice(await response.json())
}
