"use client"

import { useMutation, useQueries, useQuery, useQueryClient, type QueryFunctionContext } from "@tanstack/react-query"

import { apiFetch } from "@/lib/api-fetch"
import { dropRefused } from "@/lib/drop-refused"
import { listAnswer } from "@/lib/list-answer"
import { createdUnseen, readAnswer, savedUnseen, UnconfirmedWrite } from "@/lib/uncertain-write"
import { useRealtimeEventSafe } from "@/hooks/use-realtime"
import type {
  ProposedSkill,
  SkillDetail,
  SkillRow,
  SkillsAgent,
  SkillsCrew,
} from "@/components/features/skills/skills-model"

// Data for the Skills page (#3033): the catalog with this workspace's
// holders and usage (#3032), the workspace's agents and crews for the
// explorer, staged proposals per crew, and the writes the page makes.

export const skillsKeys = {
  all: (ws: string) => ["skills", ws] as const,
  list: (ws: string) => ["skills", ws, "list"] as const,
  detail: (ws: string, id: string) => ["skills", ws, "detail", id] as const,
  agents: (ws: string) => ["skills", ws, "agents"] as const,
  crews: (ws: string) => ["skills", ws, "crews"] as const,
  proposed: (ws: string, crewId: string) => ["skills", ws, "proposed", crewId] as const,
}

const ws = (id: string) => `workspace_id=${encodeURIComponent(id)}`

/** A failed write, worded for a toast: the server's detail when it sent one. */
export async function skillsErrorMessage(res: Response, fallback: string): Promise<string> {
  try {
    const body = await res.json()
    return body?.detail || body?.error || body?.message || fallback
  } catch {
    return fallback
  }
}

async function getJSON<T>(path: string, signal?: AbortSignal): Promise<T> {
  const res = await apiFetch(path, { signal })
  if (!res.ok) throw new Error(`HTTP ${res.status}`)
  return (await res.json()) as T
}

export function useSkillsList(workspaceId: string | null | undefined) {
  const queryClient = useQueryClient()
  // Another tab or the CLI assigning a skill changes holders and counts.
  useRealtimeEventSafe("agent.skill_assigned", () => {
    if (workspaceId) void queryClient.invalidateQueries({ queryKey: skillsKeys.all(workspaceId) })
  })
  useRealtimeEventSafe("agent.skill_unassigned", () => {
    if (workspaceId) void queryClient.invalidateQueries({ queryKey: skillsKeys.all(workspaceId) })
  })
  return useQuery({
    queryKey: skillsKeys.list(workspaceId ?? ""),
    enabled: !!workspaceId,
    queryFn: ({ signal }) => getJSON<unknown>(`/api/v1/skills?${ws(workspaceId!)}`, signal).then((r) => listAnswer<SkillRow>(r, "skills")),
  })
}

export function useSkillDetail(workspaceId: string | null | undefined, skillId: string | null) {
  return useQuery({
    queryKey: skillsKeys.detail(workspaceId ?? "", skillId ?? ""),
    enabled: !!workspaceId && !!skillId,
    queryFn: ({ signal }) =>
      getJSON<SkillDetail>(`/api/v1/skills/${encodeURIComponent(skillId!)}?${ws(workspaceId!)}`, signal),
    // A missing skill is gone, not slow: say so at once instead of showing a
    // skeleton through three back-off retries. Other failures still retry.
    retry: (count, err) => !/\bHTTP 404\b/.test(err instanceof Error ? err.message : "") && count < 3,
  })
}

export function useSkillsAgents(workspaceId: string | null | undefined) {
  return useQuery({
    queryKey: skillsKeys.agents(workspaceId ?? ""),
    enabled: !!workspaceId,
    queryFn: ({ signal }) => getJSON<unknown>(`/api/v1/agents?${ws(workspaceId!)}`, signal).then((r) => listAnswer<SkillsAgent>(r, "agents")),
  })
}

export function useSkillsCrews(workspaceId: string | null | undefined) {
  return useQuery({
    queryKey: skillsKeys.crews(workspaceId ?? ""),
    enabled: !!workspaceId,
    queryFn: ({ signal }) => getJSON<unknown>(`/api/v1/crews?${ws(workspaceId!)}`, signal).then((r) => listAnswer<SkillsCrew>(r, "crews")),
  })
}

/**
 * Staged proposals across the workspace's crews. Reviewing them needs a
 * manager role, so the page asks only for those who have it. A crew that
 * could not be read is an error, not a crew with nothing proposed.
 */
export function useProposedSkills(workspaceId: string | null | undefined, crewIds: string[]) {
  const results = useQueries({
    queries: crewIds.map((crewId) => ({
      queryKey: skillsKeys.proposed(workspaceId ?? "", crewId),
      enabled: !!workspaceId,
      // A refusal is an answer: say so at once instead of asking three more times.
      retry: (count: number, err: Error) => !/\bHTTP 40[134]\b/.test(err.message) && count < 3,
      queryFn: async (query: QueryFunctionContext) => {
        const res = await apiFetch(`/api/v1/skills/proposed?crew_id=${encodeURIComponent(crewId)}&${ws(workspaceId!)}`, { signal: query.signal })
        dropRefused(res, query)
        if (!res.ok) throw new Error(`HTTP ${res.status}`)
        const rows = listAnswer<Omit<ProposedSkill, "crew_id">>(await res.json(), "proposed skills")
        return rows.map((r) => ({ ...r, crew_id: crewId }))
      },
    })),
  })
  return {
    proposed: results.flatMap((r) => r.data ?? []),
    loading: results.some((r) => r.isLoading),
    failed: results.some((r) => r.isError),
    retry: () => { for (const r of results) if (r.isError) void r.refetch() },
  }
}

/** Give a skill to an agent, or take it away. */
export function useSetSkillAssignment(workspaceId: string | null | undefined) {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async ({ agentId, skillId, on }: { agentId: string; skillId: string; on: boolean }) => {
      const base = `/api/v1/agents/${encodeURIComponent(agentId)}/skills`
      const res = on
        ? await apiFetch(`${base}?${ws(workspaceId!)}`, {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({ skill_id: skillId }),
          })
        : await apiFetch(`${base}/${encodeURIComponent(skillId)}?${ws(workspaceId!)}`, { method: "DELETE" })
      // Already in the state asked for is not a failure.
      if (!res.ok && res.status !== 409 && !(res.status === 404 && !on)) {
        throw new Error(await skillsErrorMessage(res, on ? "Could not assign the skill" : "Could not remove the skill"))
      }
    },
    onSettled: () => {
      if (workspaceId) void queryClient.invalidateQueries({ queryKey: skillsKeys.all(workspaceId) })
    },
  })
}

/** Approve or reject a staged proposal. */
export function useReviewProposedSkill(workspaceId: string | null | undefined) {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async ({ proposal, approve }: { proposal: ProposedSkill; approve: boolean }) => {
      const res = await apiFetch(`/api/v1/skills/proposed/${approve ? "approve" : "reject"}?${ws(workspaceId!)}`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ crew_id: proposal.crew_id, file_name: proposal.file_name }),
      })
      if (!res.ok) throw new Error(await skillsErrorMessage(res, approve ? "Could not approve the proposal" : "Could not reject the proposal"))
    },
    onSettled: () => {
      if (workspaceId) void queryClient.invalidateQueries({ queryKey: skillsKeys.all(workspaceId) })
    },
  })
}

/** Write a new skill with the workspace's Anthropic key (POST …/skills/generate). */
export function useGenerateSkill(workspaceId: string | null | undefined) {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async ({ slug, prompt }: { slug: string; prompt: string }) => {
      const res = await apiFetch(`/api/v1/workspaces/${encodeURIComponent(workspaceId!)}/skills/generate`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ slug, prompt }),
      })
      if (!res.ok) throw new Error(await skillsErrorMessage(res, "Could not write the skill"))
      const made = await readAnswer<{ skill_id: string; slug: string; content: string }>(res)
      if (made?.skill_id) return made
      throw createdUnseen("skill", "the Skills page")
    },
    onSuccess: () => {
      if (workspaceId) void queryClient.invalidateQueries({ queryKey: skillsKeys.all(workspaceId) })
    },
    onError: (e) => {
      if (workspaceId && e instanceof UnconfirmedWrite) void queryClient.invalidateQueries({ queryKey: skillsKeys.all(workspaceId) })
    },
  })
}

/**
 * Save a SKILL.md into the catalog (POST …/skills/import with `content`).
 *
 * The importer upserts by the frontmatter `name`, so the same call creates a
 * skill, edits one the workspace imported or generated, and sets the icon and
 * domain the generator does not. It refuses to overwrite a built-in skill and
 * re-runs the import scan on every save.
 */
export function useImportSkill(workspaceId: string | null | undefined) {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async ({ content, exists, allowUnsafeLicense }: {
      content: string
      /** The skill is there already: after a broken-off answer it is only saved again. */
      exists?: boolean
      allowUnsafeLicense?: boolean
    }) => {
      const res = await apiFetch(`/api/v1/workspaces/${encodeURIComponent(workspaceId!)}/skills/import`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(allowUnsafeLicense ? { content, allow_unsafe_license: true } : { content }),
      })
      if (!res.ok) throw new Error(await skillsErrorMessage(res, "Could not save the skill"))
      const stored = await readAnswer<{ skill_id: string; slug: string; name: string; created: boolean }>(res)
      if (stored?.skill_id) return stored
      throw exists ? savedUnseen() : createdUnseen("skill", "the Skills page")
    },
    onSuccess: () => {
      if (workspaceId) void queryClient.invalidateQueries({ queryKey: skillsKeys.all(workspaceId) })
    },
    onError: (e) => {
      if (workspaceId && e instanceof UnconfirmedWrite) void queryClient.invalidateQueries({ queryKey: skillsKeys.all(workspaceId) })
    },
  })
}

export interface BulkImportRequest {
  gitUrl: string
  gitRef?: string
  paths?: string[]
  allowUnsafeLicense?: boolean
  dryRun?: boolean
}

export interface BulkImportResult {
  source: string
  total_found: number
  total_imported: number
  imported: { skill_id: string; slug: string; created: boolean }[]
  skipped: { path: string; slug?: string; reason: string }[]
  truncated?: boolean
}

/**
 * Walk a git repository for SKILL.md files (POST …/skills/bulk-import). With
 * `dryRun` nothing is written: every skill the licence gate lets through comes
 * back in `skipped` with the reason "dry-run", the refused ones with theirs.
 */
export function useBulkImportSkills(workspaceId: string | null | undefined) {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async (req: BulkImportRequest) => {
      const res = await apiFetch(`/api/v1/workspaces/${encodeURIComponent(workspaceId!)}/skills/bulk-import`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          git_url: req.gitUrl,
          ...(req.gitRef ? { git_ref: req.gitRef } : {}),
          ...(req.paths?.length ? { paths: req.paths } : {}),
          ...(req.allowUnsafeLicense ? { allow_unsafe_license: true } : {}),
          ...(req.dryRun ? { dry_run: true } : {}),
        }),
      })
      if (!res.ok) throw new Error(await skillsErrorMessage(res, `The repository could not be read (HTTP ${res.status})`))
      const body = (await res.json()) as BulkImportResult
      return { ...body, imported: body.imported ?? [], skipped: body.skipped ?? [] }
    },
    onSuccess: (_r, req) => {
      if (workspaceId && !req.dryRun) void queryClient.invalidateQueries({ queryKey: skillsKeys.all(workspaceId) })
    },
  })
}

/** Move a skill into or out of the Archived view (OWNER/ADMIN; built-ins cannot be archived). */
export function useSetSkillLifecycle(workspaceId: string | null | undefined) {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async ({ skillId, action }: { skillId: string; action: "archive" | "restore" }) => {
      const res = await apiFetch(`/api/v1/workspaces/${encodeURIComponent(workspaceId!)}/skills/${encodeURIComponent(skillId)}/${action}`, {
        method: "POST",
      })
      if (!res.ok) throw new Error(await skillsErrorMessage(res, action === "archive" ? "Could not archive the skill" : "Could not restore the skill"))
    },
    onSettled: () => {
      if (workspaceId) void queryClient.invalidateQueries({ queryKey: skillsKeys.all(workspaceId) })
    },
  })
}

/** Remove a skill from the workspace catalog (not possible for built-ins). */
export function useDeleteSkill(workspaceId: string | null | undefined) {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async (skillId: string) => {
      const res = await apiFetch(`/api/v1/workspaces/${encodeURIComponent(workspaceId!)}/skills/${encodeURIComponent(skillId)}`, {
        method: "DELETE",
      })
      if (!res.ok) throw new Error(await skillsErrorMessage(res, "Could not delete the skill"))
    },
    onSettled: () => {
      if (workspaceId) void queryClient.invalidateQueries({ queryKey: skillsKeys.all(workspaceId) })
    },
  })
}
