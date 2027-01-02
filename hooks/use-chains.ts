"use client"

import { useCallback, useEffect, useRef, useState } from "react"
import { apiFetch } from "@/lib/api-fetch"
import { listAnswer } from "@/lib/list-answer"

/**
 * One row of GET /api/v1/chains — a single run of a workflow.
 *
 * Mirrors internal/api.ChainSummary. A chain is every piece of work that shares
 * one `chain_origin`: the rule or person that started it, the routine runs it
 * caused, and the agent work those dispatched. Grouping by cause rather than by
 * type is the whole point — "what did the agents do today" is not answerable
 * from a list of issues beside a list of routines.
 */
export interface ChainSummary {
  origin: string
  /** "automation" | "issue" | "run" | "user" | "schedule" | "webhook" | "unknown" */
  started_by_kind: string
  started_by_id?: string
  started_by_key?: string
  /** Human label for whoever started it. */
  started_by: string
  triggered_via?: string
  routine_id?: string
  routine_slug?: string
  runs: number
  max_chain_depth: number
  failed_runs: number
  failed: boolean
  /**
   * Runs of this chain still going, and runs still asking a person.
   *
   * These are what make "Active now" a state the rail can render rather than a
   * guess from a timestamp. A chain whose last activity was three days ago but
   * which still holds an approval is the most urgent row on the page; without
   * these two counts it is indistinguishable from one that finished then.
   *
   * Optional on the type — not on the wire — so a client compiled against a
   * newer server than it talks to degrades to the `failed` flag rather than
   * reading `undefined` as 0. See chainStatus in lib/activity-lenses.
   */
  running_runs?: number
  waiting_runs?: number
  /**
   * Terminal outcomes besides failed (#2981). Optional for the same reason as
   * the live counts: an older server does not send them. Cancelled (somebody
   * stopped it) and interrupted (the process died) are kept apart.
   */
  /**
   * What the chain is rooted in (#2989): "run" for a routine run and what it
   * caused, "assignment" for agent work started outside any routine. Absent
   * from an older server, which only ever sent run chains.
   */
  kind?: "run" | "assignment"
  /** An assignment root's task — the name of agent work. */
  task?: string
  completed_runs?: number
  cancelled_runs?: number
  interrupted_runs?: number
  first_activity: string
  last_activity: string
  /**
   * Wall clock from `first_activity` to `last_activity`, in milliseconds.
   *
   * `null` when there is nothing to measure between — one datable moment, which
   * on this endpoint means a single run that has not ended yet. Render that as
   * "running", never as 0: 0 asserts the work was instant.
   *
   * The server computes it exactly the way `chainElapsedMs` does in
   * lib/activity-stream — wall clock, NOT the sum of the runs' own durations,
   * which reads 0 for agentless work and double-counts nested spans.
   */
  duration_ms: number | null
  /**
   * The issues this chain created or changed, and how many there are in total.
   *
   * `issues` is capped server-side (5 per row); `issue_count` is the full
   * number, so `issue_count > issues.length` is the "+N more" case. Both absent
   * arrays and a zero count mean the chain touched no issue.
   */
  issues?: ChainIssueRef[]
  issue_count: number
  /** The agents this chain put to work. Same cap and same total rule as `issues`. */
  agents?: ChainAgentRef[]
  agent_count: number
  /**
   * Skills this chain's agents called while on its work (a join on agent and
   * assignment window, not a recorded link). Capped server-side (24);
   * `skill_count` is the full total. Absent on a server without the field.
   */
  skills?: ChainSkillRef[]
  skill_count?: number
}

/** One skill a chain used. Mirrors internal/api.ChainSkillRef. */
export interface ChainSkillRef {
  id: string
  slug: string
  name: string
  /** Calls inside the chain's assignment windows. */
  uses: number
}

/** One issue a chain touched. Mirrors internal/api.ChainIssueRef. */
export interface ChainIssueRef {
  id: string
  /** "ENG-7" — what a human recognises, and a valid anchor for the walk. */
  identifier?: string
  /** User- and agent-written. Escape before rendering. */
  title?: string
  /**
   * The chain AUTHORED this issue, rather than merely moving one that already
   * existed. Read from `missions.author_run_id`; absent means "changed", which
   * is a weaker and different claim.
   */
  created?: boolean
}

/** One agent a chain dispatched. Mirrors internal/api.ChainAgentRef. */
export interface ChainAgentRef {
  id: string
  slug?: string
  /** User-written. Escape before rendering. */
  name?: string
  /** Pieces of work this agent took in THIS chain — "ada ×3" on the row. */
  assignments: number
}

interface UseChainsResult {
  chains: ChainSummary[]
  loading: boolean
  error: string | null
  /**
   * True when the workspace holds runs from before chain recording existed.
   *
   * Surfaced rather than swallowed: those runs cannot be grouped — the link was
   * never written and cannot be derived — so an index that quietly omitted them
   * would read as "nothing ever ran here" on a workspace with months of
   * history. The rail says so instead.
   */
  hasUnrecordedRuns: boolean
  /**
   * The workspace holds more chains than this window returned.
   *
   * Everything the Activity page counts — the four status segments, the four
   * lens tabs, every KPI on every lens dashboard — is derived from `chains`,
   * which is ONE PAGE of the index. Without this flag those numbers read as
   * facts about the workspace while being facts about the newest 25 rows, and
   * "Agents 4" over a thousand workflows is not a narrowed claim but a
   * different one. The server has sent `has_more` since the route was written;
   * nothing read it until the counts started depending on it.
   *
   * Defaults to TRUE, including on an error and on a server that omits the
   * field. "We cannot say" and "there are more" both want the caveat rendered;
   * only an explicit `has_more: false` earns dropping it. An unnecessary
   * caveat costs one line, and a missing one costs the reader's trust in every
   * number above it.
   */
  hasMore: boolean
  refresh: () => Promise<void>
}

/**
 * Lists the workflow runs in a workspace, newest first.
 *
 * Deliberately NOT streamed. The rail is a place you return to between actions,
 * not a tape you watch: re-fetching on demand keeps one query per look instead
 * of one per event, and a chain that finishes a second after you glanced is a
 * cheaper miss than a rail that re-sorts under the cursor.
 */
export function useChains(workspaceId: string | null, limit = 25): UseChainsResult {
  const [chains, setChains] = useState<ChainSummary[]>([])
  const [loading, setLoading] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const [hasUnrecordedRuns, setHasUnrecordedRuns] = useState(false)
  // See UseChainsResult.hasMore for why the safe value is `true`.
  const [hasMore, setHasMore] = useState(true)
  // Guards against an older response landing after a newer one and overwriting
  // it — the same reason use-journal-list keeps a request id.
  const reqIdRef = useRef(0)
  const scopeRef = useRef<{ workspaceId: string | null; limit: number } | null>(null)
  const invalidatePending = useCallback(() => {
    scopeRef.current = null
    reqIdRef.current++
  }, [])

  const refresh = useCallback(async () => {
    if (!scopeRef.current || scopeRef.current.workspaceId !== workspaceId || scopeRef.current.limit !== limit) return
    if (!workspaceId) {
      setLoading(false)
      setError(null)
      return
    }
    const reqId = ++reqIdRef.current
    // The last failure stays on screen until this read answers.
    setLoading(true)
    try {
      const res = await apiFetch(
        `/api/v1/chains?workspace_id=${encodeURIComponent(workspaceId)}&limit=${limit}`,
      )
      if (reqId !== reqIdRef.current) return
      if (!res.ok) {
        // Refused: what was read before is no longer this person's to see.
        if (res.status === 401 || res.status === 403 || res.status === 404) {
          setChains([])
          setHasUnrecordedRuns(false)
        }
        throw new Error(`HTTP ${res.status}`)
      }
      const body = (await res.json()) as {
        chains?: ChainSummary[]
        has_more?: boolean
        has_unrecorded_runs?: boolean
      }
      if (reqId !== reqIdRef.current) return
      setChains(listAnswer<ChainSummary>(body, "workflows", "chains"))
      setError(null)
      setHasUnrecordedRuns(body.has_unrecorded_runs === true)
      // Only an explicit false earns dropping the window caveat; an older
      // server that omits the field has not said the page is complete.
      setHasMore(body.has_more !== false)
    } catch (e: unknown) {
      if (reqId !== reqIdRef.current) return
      setError(e instanceof Error ? e.message : "could not load workflows")
      setHasMore(true)
    } finally {
      if (reqId === reqIdRef.current) setLoading(false)
    }
  }, [workspaceId, limit])

  useEffect(() => {
    scopeRef.current = { workspaceId, limit }
    setChains([])
    setError(null)
    setHasMore(true)
    setHasUnrecordedRuns(false)
    void refresh()
    return invalidatePending
  }, [refresh, workspaceId, limit, invalidatePending])

  return { chains, loading, error, hasUnrecordedRuns, hasMore, refresh }
}
