"use client"

// The issue detail, wired.
//
// One component owns every fetch and every write for a single issue, and both
// places an issue can be opened render it:
//
//   /issues/<identifier>   the canonical deep link — the dashboard, ⌘K, the
//                          inbox, activity, crew tabs and sub-issue links all
//                          point here
//   /issues?issue=<ident>  the centre pane, beside the explorer and the board
//
// Before this they were two different screens with different chrome, a
// different rail and different capabilities, and which one a reader got
// depended on whether they had clicked a row or followed a link. Everything
// below the header is now the same file in both.
//
// The card itself (issue-card-detail.tsx) stays a renderer: it draws, it does
// not fetch. That split is why the design preview could argue the layout
// against real data without ever being able to write.

import * as React from "react"
import Link from "next/link"

import { Button } from "@/components/ui/button"
import { toast } from "@/lib/toast"

import { IssueFilesCard } from "./issue-files-card"
import { IssueSessionCard } from "./issue-session-card"
import { IssueCheckpointCard } from "./issue-checkpoint-card"
import { IssueWorkCard } from "./issue-work-card"
import { IssueWorkDialogs } from "./issue-work-dialogs"
import { sessionState } from "./issue-session"
import { useIssueWork, type IssueWork, type IssueWorkflowAction } from "@/hooks/use-issue-work"
import { apiFetch } from "@/lib/api-fetch"
import { readAnswer, savedUnseen, writeResponse } from "@/lib/uncertain-write"
import { remainingEdits } from "./detail-draft"
import { RetryKey } from "@/lib/retry-key"
import { LABEL_PRESET_COLORS } from "@/lib/colors"
import { useRealtimeEvent, type RealtimeEvent } from "@/hooks/use-realtime"
import { useIssueEventGapResync } from "@/hooks/use-issue-event-gap-resync"
import { usePipelines } from "@/hooks/use-pipelines"
import { useIssuePeople } from "@/hooks/use-issue-people"
import { useAutomations } from "@/hooks/use-automations"
import { usePipelineRunRecords } from "@/hooks/use-pipeline-run-records"
import { RoutineRunInputsDialog } from "@/components/features/routines/routine-run-inputs-dialog"
import { routineInputSpecs, type RoutineInputSpec } from "@/lib/routine-inputs"
import { Skeleton } from "@/components/ui/skeleton"
import { ConfirmDialog, type Consequence } from "@/components/ui/confirm-dialog"
import { usePageSave } from "@/components/ui/page-save-bar"
import { automationsForIssue } from "@/lib/automations"
import { statusLabel } from "@/components/features/issues/status-icon"
import { RunActivityTimeline, RUN_WORK_ENTRY_TYPES } from "@/components/features/activity/run-activity-timeline"
import { IssueCardDetail, type IssueRun } from "@/components/features/issues/issue-card-detail"
import type { IssueCardEdit } from "@/components/features/issues/issue-card-editors"
import type {
  CodeLinkAttachResult,
  CodeLinkEdit,
} from "@/components/features/issues/issue-code-links-card"
import { codeLinkProblemMessage } from "@/lib/code-links"
import type { MentionAgent } from "@/lib/mentions"
import type { IssueAction } from "@/lib/chat-entity-cards"
import type {
  IssueActivity,
  IssueCodeLink,
  IssueComment,
  IssueLabel,
  IssueRelation,
  Milestone,
  Mission,
  Project,
  RelationType,
} from "@/lib/types/mission"

interface Props {
  workspaceId: string
  /** The issue's identifier — ENG-4. What both URLs carry. */
  identifier: string
  /**
   * Whether the reader may write. False renders the same card read-only
   * rather than a different, smaller one.
   */
  editable?: boolean
  actions?: readonly IssueAction[]
  /** Embedded chat keeps work execution on the canonical issue workflow. */
  executionActions?: boolean
  /** Chat hosts reauthorize every snapshot while retaining local drafts. */
  authorizationKey?: number
  rechecking?: boolean
  onUnauthorized?: () => void
  write?: {
    resetKey?: number
    onReloaded?: () => void
    conflict?: boolean
    saved?: "PATCH" | "POST"
    savedRevision?: () => number | undefined
    blocked?: boolean
    patch: (path: string, body: Record<string, unknown>, revision: number | undefined) => Promise<boolean>
    comment: (path: string, body: Record<string, unknown>) => Promise<boolean>
  }
  feedback?: React.ReactNode
  /** Initial for the comment composer's author bubble. */
  viewerInitial?: string
  /** The signed-in user's id, so the work block can say "You". */
  viewerId?: string | null
  /** The host's list needs to know when a write landed. */
  onChanged?: () => void
  /** Called once when the identifier resolves to nothing. */
  onNotFound?: () => void
  /** A change made outside the surface (the page's ⋯ menu): reload on change. */
  reloadKey?: number
  /** The issue as loaded, for the page's ⋯ menu. */
  onLoaded?: (issue: Mission | null) => void
  /** Its sub-issues and relations as loaded, for the page's panel level (Harbor 4). */
  onLinks?: (links: IssueLinks) => void
  /** What the host's path already names (id, project); the surface does not repeat it. */
  identityInPath?: { id?: boolean; project?: boolean }
}

/** What the issue page's panel level lists besides the issue itself. */
export interface IssueLinks {
  subIssues: Mission[]
  relations: IssueRelation[]
}

/** The workspace lists the pickers choose from. Fetched once per workspace. */
interface Roster {
  agents: MentionAgent[]
  labels: IssueLabel[]
  projects: Project[]
}

const EMPTY_ROSTER: Roster = { agents: [], labels: [], projects: [] }

export function IssueDetailSurface(props: Props) {
  return <IssueDetailDraft key={JSON.stringify([props.workspaceId, props.identifier])} {...props} />
}

function IssueDetailDraft({
  workspaceId,
  identifier,
  editable = true,
  actions, executionActions = true, authorizationKey, rechecking, onUnauthorized, write, feedback,
  viewerInitial,
  viewerId = null,
  onChanged,
  onNotFound,
  reloadKey,
  onLoaded,
  onLinks,
  identityInPath,
}: Props) {
  const [issue, setIssue] = React.useState<Mission | null>(null)
  const [loading, setLoading] = React.useState(true)
  const draftBaseRevision = React.useRef<number | undefined>(undefined)
  const [commentDraft, setCommentDraft] = React.useState("")
  const [detailFetchedAt, setDetailFetchedAt] = React.useState<number | null>(null)
  const [subFetchedAt, setSubFetchedAt] = React.useState<number | null>(null)
  const [error, setError] = React.useState<string | null>(null)

  const allowed = React.useMemo(() => actions ? actions.filter((a) => issue?.allowed_actions?.includes(a)) : undefined, [actions, issue?.allowed_actions])
  const can = React.useCallback((action: IssueAction) => allowed ? allowed.includes(action) : editable, [allowed, editable])
  // Embedded hosts (chat) keep work execution on the canonical issue page.
  const workCan = React.useCallback((action: string) => executionActions && can(action as IssueAction), [executionActions, can])
  const meId = viewerId

  const [commentsHasMore, setCommentsHasMore] = React.useState(false)
  const [olderBusy, setOlderBusy] = React.useState(false)
  const [comments, setComments] = React.useState<IssueComment[]>([])
  const [activities, setActivities] = React.useState<IssueActivity[]>([])
  const [relations, setRelations] = React.useState<IssueRelation[]>([])
  const [runs, setRuns] = React.useState<IssueRun[]>([])
  const [subIssues, setSubIssues] = React.useState<Mission[]>([])
  const [codeLinks, setCodeLinks] = React.useState<IssueCodeLink[]>([])
  // Sub-resources whose fetch FAILED, by name. A 500 on comments used to
  // render "Nobody has said anything about this issue yet" — an empty state
  // standing in for an error, which the reader cannot tell apart (S6).
  const [subFailed, setSubFailed] = React.useState<string[]>([])

  const [roster, setRoster] = React.useState<Roster>(EMPTY_ROSTER)
  const [milestones, setMilestones] = React.useState<Milestone[]>([])
  const [busy, setBusy] = React.useState(false)
  const [routineRunBusy, setRoutineRunBusy] = React.useState(false)
  const [routineRunError, setRoutineRunError] = React.useState<string | null>(null)
  const [routineRunForm, setRoutineRunForm] = React.useState<{
    issueIdentifier: string
    slug: string
    name: string
    definition: Record<string, unknown>
    inputs: RoutineInputSpec[]
    headVersion?: number | null
    // The bound routine's id when the form loaded. Sent back as
    // expected_routine_id so the server can refuse the start if another
    // operator rebound the issue to a different routine in the meantime —
    // these inputs belong to the routine they were collected for.
    routineId: string | null
  } | null>(null)
  const routineRunRequest = React.useRef(0)

  const { pipelines } = usePipelines(workspaceId)
  // Owner picker (ISS-06): the issue page only — an embed with its own
  // write contract (chat) keeps Owner as text.
  const { people } = useIssuePeople(workspaceId, editable && !write)
  // The workspace's rules, narrowed to this issue inside the card — the
  // predicate belongs next to the type it reads, not here.
  const { automations, failed: automationsFailed } = useAutomations(workspaceId)
  // Recent runs of the routine bound to this issue, purely so the card can say
  // HOW they started. Null slug short-circuits inside the hook, so an issue
  // with nothing bound makes no request.
  const { records: routineRuns } = usePipelineRunRecords(workspaceId, issue?.routine_slug ?? null)

  const crewId = issue?.crew_id
  const projectId = issue?.project_id
  const qs = `workspace_id=${encodeURIComponent(workspaceId)}`
  const base = crewId
    ? `/api/v1/crews/${encodeURIComponent(crewId)}/issues/${encodeURIComponent(identifier)}`
    : null

  /* ---------------------------------------------------------------- *
   *  Reads                                                            *
   * ---------------------------------------------------------------- */

  // Sequencing guards, one per fetch group. Switching issues is a click in
  // the explorer or an arrow key on the board, and each switch is five
  // parallel requests deep — so a response for the issue you have already
  // left arriving after the one you are looking at is the ordinary case, not
  // an exotic one. Without these it wins, and you read ENG-1's comments under
  // ENG-2's title. `useIssueDetail` carried the same guards before this
  // component took the work off it.
  const issueReq = React.useRef(0)
  const subReq = React.useRef(0)

  const fetchIssue = React.useCallback(async () => {
    if (!workspaceId || !identifier) return
    const mine = ++issueReq.current
    try {
      const res = await apiFetch(`/api/v1/issues/${encodeURIComponent(identifier)}?${qs}`)
      if (mine !== issueReq.current) return
      if (!res.ok) {
        if (authorizationKey && [401, 403, 404].includes(res.status)) {
          setIssue(null)
          onUnauthorized?.()
        }
        setError(res.status === 404 ? "Issue not found" : "Failed to load issue")
        onNotFound?.()
        return
      }
      const body = await res.json()
      // Re-checked after the parse too. The headers can arrive before the
      // reader navigates and the body after — the check above is at the
      // wrong await for that, and it is the longer of the two gaps.
      if (mine !== issueReq.current) return
      setIssue(body)
      setDetailFetchedAt(Date.now())
      setError(null)
      return true
    } catch {
      if (mine !== issueReq.current) return
      setError("Failed to load issue")
    } finally {
      // Not in the stale arm: clearing `loading` for an abandoned request
      // ends the skeleton for an issue that has not arrived, and the error
      // branch then renders "Issue not found" over an issue that exists.
      if (mine === issueReq.current) setLoading(false)
    }
  }, [workspaceId, identifier, qs, onNotFound, authorizationKey, onUnauthorized])

  // The issue's own sub-resources. Grouped because they all key on the same
  // crew + identifier and all go stale together on any write.
  const fetchSubResources = React.useCallback(async () => {
    if (!base) return
    const mine = ++subReq.current
    const failed: string[] = []
    let hasOlder = false
    const get = (path: string, label: string) =>
      apiFetch(`${base}/${path}?${qs}${path === "comments" ? "&page_size=100" : ""}`)
        .then((r) => {
          if (r.ok) {
            if (path === "comments") hasOlder = r.headers?.get?.("X-Has-More") === "true"
            return r.json()
          }
          failed.push(label)
          return null
        })
        .catch(() => {
          failed.push(label)
          return null
        })
    const [cs, as, rs, rn, sub, cl] = await Promise.all([
      get("comments", "comments"),
      get("activity", "history"),
      get("relations", "links"),
      get("runs", "runs"),
      get("subtasks", "sub-issues"),
      // The pull requests attached to this issue. Same crew + identifier as
      // its siblings, and it goes stale on the same writes.
      get("code-links", "pull requests"),
    ])
    if (mine !== subReq.current) return
    // A failed resource keeps what it had rather than emptying: an error
    // must not erase the comments that were on screen a second ago.
    if (cs !== null) { setComments(Array.isArray(cs) ? cs : []); setCommentsHasMore(hasOlder) }
    if (as !== null) setActivities(Array.isArray(as) ? as : [])
    if (rs !== null) setRelations(Array.isArray(rs) ? rs : [])
    if (rn !== null) setRuns(Array.isArray(rn) ? rn : [])
    if (sub !== null) setSubIssues(Array.isArray(sub) ? sub : (sub?.subtasks ?? []))
    if (cl !== null) setCodeLinks(Array.isArray(cl) ? cl : [])
    setSubFailed(failed)
    setSubFetchedAt(failed.length ? null : Date.now())
  }, [base, qs])

  React.useEffect(() => {
    // A new identifier is a different issue: clear first, or the previous
    // one's comments render under this one's title while the fetch is out.
    // The sub-resource guard is bumped here rather than only inside its own
    // fetch, because the previous issue's five requests are already in the
    // air and nothing will start a new group until the new crew_id resolves.
    subReq.current++
    setIssue(null)
    setComments([])
    setCommentsHasMore(false)
    setActivities([])
    setRelations([])
    setRuns([])
    setSubIssues([])
    setCodeLinks([])
    setMilestones([])
    setLoading(true)
    setError(null)
    routineRunRequest.current++
    setRoutineRunForm(null)
    setRoutineRunError(null)
    setRoutineRunBusy(false)
    void fetchIssue()
    // fetchIssue already depends on workspaceId + identifier.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [workspaceId, identifier])

  React.useEffect(() => {
    if (authorizationKey) {
      subReq.current++
      setSubFetchedAt(null)
      void fetchIssue(); void fetchSubResources()
    }
    // Only a completed authorization snapshot changes this key.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [authorizationKey])

  React.useEffect(() => {
    void fetchSubResources()
  }, [fetchSubResources])

  React.useEffect(() => {
    if (!workspaceId) return
    let cancelled = false
    const get = (path: string) =>
      apiFetch(`/api/v1/${path}?${qs}`)
        .then((r) => (r.ok ? r.json() : []))
        .catch(() => [])
    Promise.all([get("agents"), get("labels"), get("projects")]).then(([a, l, p]) => {
      if (cancelled) return
      setRoster({
        // The roster is workspace-wide on purpose. It feeds the assignee
        // picker AND the @-mention directory, and the properties panel used
        // to narrow it to the issue's crew — which quietly made half the
        // workspace unassignable from that screen while the other screen
        // offered everybody.
        agents: Array.isArray(a) ? a : (a?.agents ?? []),
        labels: Array.isArray(l) ? l : [],
        projects: Array.isArray(p) ? p : [],
      })
    })
    return () => {
      cancelled = true
    }
  }, [workspaceId, qs])

  // Milestones belong to the project, so they reset with it — carrying the
  // previous project's list would offer a milestone this issue cannot hold.
  React.useEffect(() => {
    setMilestones([])
    if (!projectId || !workspaceId) return
    let cancelled = false
    apiFetch(`/api/v1/projects/${encodeURIComponent(projectId)}/milestones?${qs}`)
      .then((r) => (r.ok ? r.json() : []))
      .then((d) => !cancelled && setMilestones(Array.isArray(d) ? d : (d?.milestones ?? [])))
      .catch(() => {})
    return () => {
      cancelled = true
    }
  }, [projectId, workspaceId, qs])

  // Two event types, and they are not redundant.
  //
  //   issue.updated    every issue handler and the internal agent-facing
  //                    routes: a code link attached by `crewship issue link`,
  //                    a comment, a status move, a relation, a PATCH.
  //   mission.updated  the mission ENGINE. `POST /issues/{id}/start` hands
  //                    the row to `missionEngine.StartMission`, and from then
  //                    on it is `broadcastMissionStatus` — not any issue
  //                    handler — that says the agent finished, failed or
  //                    timed out.
  //
  // Only the second was subscribed, so an agent's write reached no open tab:
  // our own writes refetch directly, which is why clicking in the UI always
  // looked fine and only somebody else's change went missing.
  const realtimeTimer = React.useRef<ReturnType<typeof setTimeout> | null>(null)
  // The timer calls whatever the fetchers are when it fires. A re-render in
  // the 100 ms window (new callbacks, the crew resolving) must not cancel a
  // refresh already owed; only unmounting does.
  const refreshNow = React.useRef<() => void>(() => {})
  refreshNow.current = () => {
    void fetchIssue()
    void fetchSubResources()
  }
  const scheduleRefresh = React.useCallback(() => {
    if (realtimeTimer.current) return
    realtimeTimer.current = setTimeout(() => {
      realtimeTimer.current = null
      refreshNow.current()
    }, 100)
  }, [])
  React.useEffect(() => () => {
    if (realtimeTimer.current) clearTimeout(realtimeTimer.current)
    realtimeTimer.current = null
  }, [])

  const onIssueEvent = React.useCallback(
    (event: RealtimeEvent) => {
      // Off the PAYLOAD, not the envelope. Reading `event.id` finds
      // undefined every time, which silently disables the filter below and
      // makes a busy workspace refetch this issue for every other issue's
      // traffic.
      //
      // Every emitter keys the payload on the mission id, so this filter is
      // safe against all of them. The one thing it cannot see is a relation
      // added FROM another issue: the server broadcasts only the source's id
      // (internal/api/issue_handler_relations.go, issues_internal_relations.go),
      // so a tab open on the target still will not repaint. That is a payload
      // gap on the server, not a filter bug here, and it is left alone
      // deliberately rather than by widening the filter to match everything.
      const id = (event.payload as { id?: string } | undefined)?.id
      if (id && issue?.id && id !== issue.id) return
      scheduleRefresh()
    },
    [scheduleRefresh, issue?.id],
  )
  useRealtimeEvent("issue.updated", onIssueEvent)
  useRealtimeEvent("mission.updated", onIssueEvent)

  // B11 (§14.2/§17, #2368): `issue.session.state` and `run.outcome` —
  // unlike the two events above, these key their payload on `mission_id`,
  // not `id` (internal/api/issue_session_realtime.go), so they need their
  // own filter rather than reusing onIssueEvent's. Sub-resources only
  // (not fetchIssue): a session/outcome change does not by itself rewrite
  // any column on `missions` — the Runs card's STATUS pill and a future
  // session panel read off fetchSubResources' own state, and refetching
  // the issue on every run tick would be wasted work.
  const onSessionOrOutcomeEvent = React.useCallback(
    (event: RealtimeEvent) => {
      const missionId = (event.payload as { mission_id?: string } | undefined)?.mission_id
      if (missionId && issue?.id && missionId !== issue.id) return
      scheduleRefresh()
    },
    [scheduleRefresh, issue?.id],
  )
  useRealtimeEvent("issue.session.state", onSessionOrOutcomeEvent)
  useRealtimeEvent("run.outcome", onSessionOrOutcomeEvent)

  // F43's client half (§2.6/§14.2/§17, work package B11, #2368): the hub
  // drops frames silently under load, so registering a type (F32) is not
  // proof this tab saw every one. A gap in the issue.delivery.acked seq
  // stream for THIS issue resyncs via GET .../events?after_seq= and — like
  // the two handlers above — the response is applied as a sub-resources
  // refetch rather than a hand-rolled merge of the returned rows: this
  // component's activity feed already reads mission_activity fresh on
  // every fetchSubResources call, so a resync's job is just "make sure one
  // happens", not to reconstruct the missed rows itself.
  useIssueEventGapResync({
    crewId: crewId ?? null,
    onResync: React.useCallback(
      (missionId) => {
        if (issue?.id && missionId !== issue.id) return
        void fetchSubResources()
      },
      [fetchSubResources, issue?.id],
    ),
  })

  React.useEffect(() => {
    onLoaded?.(issue)
  }, [issue, onLoaded])
  React.useEffect(() => {
    onLinks?.({ subIssues, relations })
  }, [subIssues, relations, onLinks])

  /* ---------------------------------------------------------------- *
   *  Writes                                                           *
   * ---------------------------------------------------------------- */

  const refresh = React.useCallback(async () => {
    await fetchIssue()
    await fetchSubResources()
    onChanged?.()
  }, [fetchIssue, fetchSubResources, onChanged])

  React.useEffect(() => {
    if (!reloadKey) return
    void refresh()
    // Only a new key from the host reloads.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [reloadKey])

  const loadOlderComments = async () => {
    if (!base || olderBusy || !comments[0]) return
    const mine = subReq.current
    setOlderBusy(true)
    try {
      const res = await apiFetch(`${base}/comments?${qs}&page_size=100&before_id=${encodeURIComponent(comments[0].id)}`)
      if (!res.ok) throw new Error("Could not load older comments")
      const older = await res.json() as IssueComment[]
      if (mine !== subReq.current) return
      setComments((current) => [...older, ...current.filter((item) => !older.some((row) => row.id === item.id))])
      setCommentsHasMore(res.headers?.get?.("X-Has-More") === "true")
    } catch { if(mine === subReq.current) toast.error("Could not load older comments. Try again.") }
    finally { setOlderBusy(false) }
  }

  const [draft, setDraft] = React.useState<Record<string, unknown>>({})
  const draftRef = React.useRef(draft)
  draftRef.current = draft
  // The host can confirm a request twice: directly and through its saved
  // state. An uncertain request can also be confirmed later by its receipt.
  // A request recovered on mount cannot have carried any text typed here.
  const recovering = React.useRef(write?.blocked)
  const sentPatch = React.useRef<{ body: Record<string, unknown>; done: boolean } | null>(null)
  const sentComment = React.useRef<string | null>(null)
  const currentComment = React.useRef(commentDraft)
  currentComment.current = commentDraft
  const savedRevision = write?.savedRevision
  const confirmPatch = React.useCallback(() => {
    const sent = sentPatch.current
    if (sent?.done || (!sent && recovering.current)) return
    if (sent) sent.done = true
    const rest = sent ? remainingEdits(sent.body, draftRef.current) : {}
    draftBaseRevision.current = Object.keys(rest).length ? savedRevision?.() : undefined
    setDraft(rest)
  }, [savedRevision])

  const patch = React.useCallback(
    async (body: Record<string, unknown>): Promise<boolean> => {
      if (!base || rechecking) return false
      if (write) {
        if (!Object.keys(body).every((key) => can(issueFieldAction(key)))) return false
        sentPatch.current = { body, done: false }
        const saved = await write.patch(`${base}?${qs}`, body, draftBaseRevision.current ?? issue?.revision)
        if (saved) { confirmPatch(); await refresh() }
        return saved
      }
      setBusy(true)
      try {
        const res = await apiFetch(`${base}?${qs}`, {
          method: "PATCH",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify(body),
        })
        if (!res.ok) {
          const b = await res.json().catch(() => null)
          toast.error(b?.detail ?? "Failed to update issue")
          return false
        }
        await refresh()
        return true
      } catch {
        toast.error("Failed to update issue")
        return false
      } finally {
        setBusy(false)
      }
    },
    [base, qs, refresh, write, issue?.revision, can, rechecking, confirmPatch],
  )

  /* ---------------------------------------------------------------- *
   *  The draft: edits wait for the page's Save bar                     *
   * ---------------------------------------------------------------- */

  // Inside a page Save bar (the issues page, /issues/<id>) every property
  // edit is staged here and one Save sends them in one PATCH. A misclick on
  // a status used to fire the automations that react to it at once, and the
  // description saved itself mid-sentence. Without a bar (an embed with no
  // provider) edits still PATCH at once, as before.
  // Read current values for comparison without accepting them as a new base.
  // eslint-disable-next-line react-hooks/exhaustive-deps
  React.useEffect(() => { if (write?.conflict) void fetchIssue() }, [write?.conflict])
  // Only an explicit conflict reload may accept a fresh base revision.
  // eslint-disable-next-line react-hooks/exhaustive-deps
  React.useEffect(() => { if (write?.resetKey) void fetchIssue().then((loaded) => { if (loaded) { draftBaseRevision.current = undefined; write.onReloaded?.() } }) }, [write?.resetKey])
  React.useEffect(() => {
    if (write?.saved === "PATCH") confirmPatch()
    if (write?.saved === "POST") {
      const sent = sentComment.current
      if (sent !== null || !recovering.current) setCommentDraft(current => sent === null || current === sent ? "" : current)
    }
  }, [write?.saved, confirmPatch])

  const stage = React.useCallback(async (body: Record<string, unknown>): Promise<boolean> => {
    if (!issue) return false
    if (draftBaseRevision.current == null) draftBaseRevision.current = issue.revision
    // Even putting the original text back is a change while a PATCH is in flight.
    const pending = busy || (write && sentPatch.current && !sentPatch.current.done)
    setDraft((cur) => pending ? { ...cur, ...body } : withoutUnchanged({ ...cur, ...body }, issue))
    return true
  }, [issue, busy, write])

  // The PATCH the bar's Save sends: errors reject, so the bar reports them in
  // its corner toast and keeps the draft.
  const commit = React.useCallback(async (body: Record<string, unknown>) => {
    if (!base || !issue) throw new Error("This issue is still loading.")
    if (write) {
      if (!await patch(body)) throw new Error("The change has not been saved. Your draft is kept.")
      return
    }
    // The owner is not a PATCH field of its own: assignee_type "user" routes
    // to owner_user_id and leaves the delegate alone, but one PATCH carries
    // one assignee pair. So a staged owner goes as its own write, after the
    // rest (which may carry the delegate).
    const { owner_user_id: ownerId, owner_name: _ownerName, ...rest } = body
    void _ownerName
    const writes: Record<string, unknown>[] = []
    if (Object.keys(rest).length > 0) writes.push(rest)
    if (typeof ownerId === "string" && ownerId) writes.push({ assignee_type: "user", assignee_id: ownerId })
    setBusy(true)
    try {
      for (const w of writes) {
        const res = await writeResponse(apiFetch(`${base}?${qs}`, {
          method: "PATCH",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify(w),
        }))
        if (!res) throw savedUnseen()
        if (!res.ok) {
          const b = await res.json().catch(() => null)
          throw new Error(b?.detail ?? "The server refused the change.")
        }
        if ((await readAnswer<{ id: string }>(res))?.id !== issue.id) throw savedUnseen()
      }
      await refresh()
      setDraft((current) => remainingEdits(body, current))
    } finally {
      setBusy(false)
    }
  }, [base, issue, qs, refresh, write, patch])

  // A status that sets something off, or a new assignee, asks first.
  const [confirm, setConfirm] = React.useState<{ body: Record<string, unknown>; done: () => void } | null>(null)
  const save = React.useCallback(() => {
    const body = { ...draftRef.current }
    if (!asksFirst(body)) return commit(body)
    return new Promise<void>((resolve, reject) => {
      setConfirm({
        body,
        done: () => resolve(),
      })
      confirmRun.current = () => commit(body).then(resolve, reject)
    })
  }, [commit])
  const confirmRun = React.useRef<(() => Promise<void>) | null>(null)

  const canSaveDraft = Object.keys(draft).every((key) => can(issueFieldAction(key)))
  const draftCount = Object.keys(draft).filter((k) => k !== "assignee_type" && k !== "owner_name").length
  const inPage = usePageSave({
    label: `Issue ${identifier}`,
    count: write ? 0 : draftCount,
    saving: busy && draftCount > 0,
    save,
    discard: () => setDraft({}),
  })

  const commentKey = React.useRef(new RetryKey())
  const postComment = React.useCallback(
    async (body: string, options?: { guestVisible: boolean; expectedProjectId: string }): Promise<boolean> => {
      if (!base || rechecking) return false
      if (write) {
        if (!can("comment")) return false
        sentComment.current = commentDraft
        const saved = await write.comment(`${base}/comments?${qs}`, { body, ...(options?.guestVisible ? { guest_visible: true, expected_project_id: options.expectedProjectId } : {}) })
        if (saved) await refresh()
        // The composer clears its own field on true. A remounted composer
        // may already hold a new comment while the first one finishes.
        return saved && (!currentComment.current || currentComment.current === commentDraft)
      }
      try {
        const comment = { body, ...(options?.guestVisible ? { guest_visible: true, expected_project_id: options.expectedProjectId } : {}) }
        const res = await apiFetch(`${base}/comments?${qs}`, {
          method: "POST",
          headers: { "Content-Type": "application/json", "Idempotency-Key": commentKey.current.for(base, comment) },
          body: JSON.stringify(comment),
        })
        if (!res.ok) {
          const b = await res.json().catch(() => null)
          toast.error(b?.detail ?? "Failed to add comment")
          return false
        }
        commentKey.current.done()
      } catch {
        toast.error("Failed to add comment")
        return false
      }
      // Re-read rather than append: the server owns the id, the timestamp
      // and — once mentions are parsed there — what the body became. The
      // comment is saved by now, so a failure here is one of showing it.
      const mine = subReq.current
      const response = await apiFetch(`${base}/comments?${qs}&page_size=100`).catch(() => null)
      const fresh = response?.ok ? await response.json().catch(() => null) : null
      if (mine !== subReq.current) return true
      if (Array.isArray(fresh)) {
        setComments(fresh)
        setCommentsHasMore(response?.headers?.get?.("X-Has-More") === "true")
      }
      setSubFailed((failed) => [...failed.filter((label) => label !== "comments"), ...(Array.isArray(fresh) ? [] : ["comments"])])
      return true
    },
    [base, qs, write, can, refresh, rechecking, commentDraft],
  )

  const createLabel = React.useCallback(
    async (name: string) => {
      try {
        // color is required by POST /labels — a create without one 400s.
        const color =
          LABEL_PRESET_COLORS[Math.floor(Math.random() * LABEL_PRESET_COLORS.length)].value
        const res = await apiFetch(`/api/v1/labels?${qs}`, {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ name, color }),
        })
        if (!res.ok) {
          toast.error("Failed to create label")
          return
        }
        const created: IssueLabel = await res.json()
        setRoster((r) => ({ ...r, labels: [...r.labels, created] }))
        // Creating the label is the instant part; attaching it is an edit.
        const attached = (draftRef.current.labels as string[] | undefined) ?? (issue?.labels ?? []).map((l) => l.id)
        await (inPage ? stage : patch)({ labels: [...attached, created.id] })
      } catch {
        toast.error("Failed to create label")
      }
    },
    [qs, patch, stage, inPage, issue?.labels],
  )

  const addRelation = React.useCallback(
    async (target: string, type: RelationType): Promise<boolean> => {
      if (!base) return false
      try {
        const res = await apiFetch(`${base}/relations?${qs}`, {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ target_identifier: target, relation_type: type }),
        })
        if (!res.ok) {
          const b = await res.json().catch(() => null)
          toast.error(b?.detail ?? "Failed to add link")
          return false
        }
        await fetchSubResources()
        return true
      } catch {
        toast.error("Failed to add link")
        return false
      }
    },
    [base, qs, fetchSubResources],
  )

  // Add relation's issue picker: the workspace search, minus this issue.
  const searchIssues = React.useCallback(
    async (q: string) => {
      const res = await apiFetch(`/api/v1/issues?${qs}&limit=8&q=${encodeURIComponent(q)}`)
      if (!res.ok) return []
      const rows = (await res.json()) as Mission[]
      return rows
        .filter((r) => r.id !== issue?.id && r.identifier)
        .map((r) => ({ identifier: r.identifier as string, title: r.title, status: r.status }))
    },
    [qs, issue?.id],
  )

  const removeRelation = React.useCallback(
    async (relationId: string) => {
      try {
        const res = await apiFetch(`/api/v1/relations/${encodeURIComponent(relationId)}?${qs}`, {
          method: "DELETE",
        })
        if (!res.ok) {
          toast.error("Failed to remove link")
          return
        }
        await fetchSubResources()
      } catch {
        toast.error("Failed to remove link")
      }
    },
    [qs, fetchSubResources],
  )

  /* ---- git links ------------------------------------------------- *
   *
   * The four routes in internal/api/issue_code_links.go. They answer RFC 7807
   * with a `detail` written for the moment it is read — the 412 names the
   * credential to add and the account label to put on it, which is the whole
   * fix — so every branch below carries that sentence through rather than
   * substituting one of ours. `codeLinkProblemMessage` is the one place that
   * decides what to do when a response carries none.
   */

  const attachCodeLink = React.useCallback(
    async (url: string): Promise<CodeLinkAttachResult> => {
      if (!base) return { ok: false, message: "This issue has no crew to attach a link to." }
      try {
        const res = await apiFetch(`${base}/code-links?${qs}`, {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ url }),
        })
        if (!res.ok) {
          const b = await res.json().catch(() => null)
          return {
            ok: false,
            message: codeLinkProblemMessage(b, "Could not attach that pull request."),
          }
        }
        await fetchSubResources()
        return { ok: true }
      } catch {
        return { ok: false, message: "Could not reach the server." }
      }
    },
    [base, qs, fetchSubResources],
  )

  const removeCodeLink = React.useCallback(
    async (linkId: string) => {
      if (!base) return
      try {
        const res = await apiFetch(
          `${base}/code-links/${encodeURIComponent(linkId)}?${qs}`,
          { method: "DELETE" },
        )
        if (!res.ok) {
          const b = await res.json().catch(() => null)
          toast.error(codeLinkProblemMessage(b, "Could not remove that link."))
          return
        }
        await fetchSubResources()
      } catch {
        toast.error("Could not remove that link.")
      }
    },
    [base, qs, fetchSubResources],
  )

  const refreshCodeLink = React.useCallback(
    async (linkId: string) => {
      if (!base) return
      try {
        const res = await apiFetch(
          `${base}/code-links/${encodeURIComponent(linkId)}/refresh?${qs}`,
          { method: "POST" },
        )
        if (!res.ok) {
          const b = await res.json().catch(() => null)
          toast.error(codeLinkProblemMessage(b, "Could not refresh that link."))
        }
        // Re-read either way. A failed refresh keeps the state it had and
        // records the reason on the row (last_sync_error), and re-reading is
        // what puts that on the card — otherwise the only trace is a toast
        // that is gone in five seconds.
        await fetchSubResources()
      } catch {
        toast.error("Could not refresh that link.")
      }
    },
    [base, qs, fetchSubResources],
  )

  const runRoutine = React.useCallback(async () => {
    if (!issue?.routine_slug) return
    const request = ++routineRunRequest.current
    setRoutineRunBusy(true)
    try {
      const res = await apiFetch(`/api/v1/workspaces/${encodeURIComponent(workspaceId)}/pipelines/${encodeURIComponent(issue.routine_slug)}`)
      if (!res.ok) {
        toast.error("Could not load the routine's input form")
        return
      }
      const routine = await res.json() as { name: string; slug: string; definition: Record<string, unknown>; head_version?: number | null }
      if (request !== routineRunRequest.current) return
      setRoutineRunError(null)
      setRoutineRunForm({ issueIdentifier: identifier, slug: routine.slug, name: routine.name, definition: routine.definition,
        inputs: routineInputSpecs(routine.definition), headVersion: routine.head_version, routineId: issue.routine_id ?? null })
    } catch {
      toast.error("Could not load the routine's input form")
    } finally {
      if (request === routineRunRequest.current) setRoutineRunBusy(false)
    }
  }, [issue?.routine_slug, issue?.routine_id, workspaceId, identifier])

  const submitRoutineRun = React.useCallback(async (inputs: Record<string, unknown>) => {
    if (!base || !routineRunForm || routineRunForm.issueIdentifier !== identifier || routineRunForm.slug !== issue?.routine_slug) {
      setRoutineRunForm(null)
      return
    }
    const request = routineRunRequest.current
    setRoutineRunBusy(true)
    setRoutineRunError(null)
    try {
      const res = await apiFetch(`${base}/start?${qs}`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        // expected_routine_id pins the inputs to the routine the form was
        // collected for; a null (no binding seen at load) is treated by the
        // server as no pin.
        body: JSON.stringify({ routine_inputs: inputs, expected_routine_id: routineRunForm.routineId }),
      })
      if (request !== routineRunRequest.current) return
      if (!res.ok) {
        const response = await res.json().catch(() => null)
        if (request !== routineRunRequest.current) return
        setRoutineRunError(response?.detail ?? response?.error ?? "Failed to start routine")
        return
      }
      setRoutineRunForm(null)
      toast.success(`Routine ${routineRunForm.slug} started — progress and Lead review appear here`)
      await refresh()
    } catch {
      if (request !== routineRunRequest.current) return
      setRoutineRunError("Failed to start routine")
    } finally {
      if (request === routineRunRequest.current) setRoutineRunBusy(false)
    }
  }, [base, qs, routineRunForm, identifier, issue?.routine_slug, refresh])

  const runWorkflow = React.useCallback(
    async (action: IssueWorkflowAction, comment?: string): Promise<boolean> => {
      if (!base) return false
      // Reopen is a status change, not a verb the server exposes — it was
      // implemented as a PATCH in the inline detail and has no endpoint.
      // A failed issue reopens to Todo (one step back to work); a closed one
      // to Backlog.
      if (action === "reopen" || action === "reopen_todo") {
        await patch({ status: action === "reopen_todo" ? "TODO" : "BACKLOG" })
        return true
      }
      const review = action === "approve" || action === "request_changes"
      // Stop is cooperative (after the current step); stop_now also signals
      // the running processes (?hard=true).
      const url = review
        ? `${base}/review?${qs}`
        : action === "stop_now"
          ? `${base}/stop?hard=true&${qs}`
          : `${base}/${action}?${qs}`
      setBusy(true)
      try {
        const res = await apiFetch(url, {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: review
            ? JSON.stringify({
                action: action === "approve" ? "approve" : "request_changes",
                revision: issue?.work_revision,
                brief_revision: issue?.brief_revision,
                ...(comment ? { comment } : {}),
              })
            : undefined,
        })
        if (!res.ok) {
          const b = await res.json().catch(() => null)
          toast.error(b?.detail ?? `Failed to ${action === "stop_now" ? "stop" : action.replace("_", " ")} issue`)
          return false
        }
        toast.success(
          action === "start"
            ? "Issue started"
            : action === "stop"
              ? "Stop requested · the agent finishes its current step"
              : action === "stop_now"
                ? "Issue stopped"
                : action === "approve"
                  ? "Issue approved"
                  : "Changes requested",
        )
        await refresh()
        return true
      } catch {
        toast.error(`Failed to ${action === "stop_now" ? "stop" : action.replace("_", " ")} issue`)
        return false
      } finally {
        setBusy(false)
      }
    },
    // work_revision and brief_revision are read inside this callback and sent
    // as the review CAS values: leaving them out of the deps pins the first
    // pair the component ever saw, so a review posted after any other write
    // carries a stale revision.
    [base, qs, patch, refresh, issue?.work_revision, issue?.brief_revision],
  )

  /* ---------------------------------------------------------------- *
   *  Render                                                           *
   * ---------------------------------------------------------------- */

  const edit: IssueCardEdit | undefined = React.useMemo(() => {
    if ((!editable && !allowed?.length) || !issue) return undefined
    return {
      allowedActions: allowed,
      agents: roster.agents,
      labels: roster.labels,
      projects: roster.projects,
      routines: pipelines.map((p) => ({ id: p.id, name: p.name, slug: p.slug })),
      milestones,
      patch: write || inPage ? stage : patch,
      onTitleDraft: write ? (title) => { void stage({ title }) } : undefined,
      createLabel: can("edit_fields") ? createLabel : undefined,
      addRelation,
      searchIssues,
      people: !write && people.length > 0 ? people : undefined,
      removeRelation,
      runRoutine: executionActions && can("start_work") && issue.routine_slug ? runRoutine : undefined,
      busy: busy || routineRunBusy,
    }
  }, [
    editable,
    executionActions,
    allowed,
    can,
    issue,
    roster,
    pipelines,
    milestones,
    patch,
    stage,
    inPage,
    write,
    createLabel,
    addRelation,
    searchIssues,
    people,
    removeRelation,
    runRoutine,
    busy,
    routineRunBusy,
  ])

  const codeLinkEdit: CodeLinkEdit | undefined = React.useMemo(
    () =>
      can("link")
        ? { attach: attachCodeLink, remove: removeCodeLink, refresh: refreshCodeLink }
        : undefined,
    [can, attachCodeLink, removeCodeLink, refreshCodeLink],
  )

  if (loading || rechecking && !issue) return <DetailSkeleton />

  if (error || !issue) {
    const notFound = error === "Issue not found" || !error
    return (
      <div className="grid h-full place-items-center p-6 text-center">
        <div className="flex flex-col items-center gap-3">
          <p className="text-[13px] text-muted-foreground">
            {authorizationKey ? "Unavailable" : notFound ? `No issue is called ${identifier} in this workspace.` : (error ?? "Issue not found")}
          </p>
          <div className="flex items-center gap-2">
            {!notFound && (
              <Button size="sm" variant="outline" onClick={() => void fetchIssue()}>
                Try again
              </Button>
            )}
            <Link href="/issues" className="text-[12px] text-primary hover:underline">
              Back to issues
            </Link>
          </div>
        </div>
      </div>
    )
  }

  const shown = withDraft(issue, draft, roster)
  const project = roster.projects.find((p) => p.id === shown.project_id) ?? null

  return (
    <>
    {rechecking && <p role="status" className="px-4 pt-3 text-xs text-muted-foreground">Checking current access…</p>}
    {feedback && <div className="px-4 pt-3">{feedback}</div>}
    {(write?.conflict || write?.resetKey) && draftCount > 0 ? <div className="border-b p-3 text-xs" aria-label="Current server values"><p>Current server values (your draft is kept below)</p>{Object.keys(draft).map((field) => <p key={field}>{field}: {String(issue[field as keyof Mission] ?? "Unassigned")}</p>)}</div> : null}
    {write && draftCount > 0 && <div className="flex items-center gap-2 border-b p-3 text-xs"><span className="flex-1">{!write.blocked && !canSaveDraft ? "Draft kept. Current access does not allow saving these changes." : "Unsaved changes"}</span><Button size="sm" className="coarse:min-h-[44px]" disabled={write.blocked || rechecking || !canSaveDraft} onClick={() => void patch(draft)}>Save changes</Button><Button size="sm" variant="ghost" className="coarse:min-h-[44px]" disabled={write.blocked} onClick={() => { setDraft({}); draftBaseRevision.current = undefined }}>Discard</Button></div>}
    {authorizationKey && <p className="px-4 pt-3 text-xs text-muted-foreground">Detail fetched {detailFetchedAt ? new Date(detailFetchedAt).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" }) : "not verified"} · Related data {subFetchedAt ? `fetched ${new Date(subFetchedAt).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" })}` : "not verified"} · Automation data fetched separately</p>}
    {subFailed.length > 0 && (
      <div
        role="alert"
        className="mx-4 mt-3 flex flex-wrap items-center gap-2 rounded-lg border border-destructive/40 bg-destructive/10 px-3 py-2 text-[12px] text-destructive"
      >
        <span className="min-w-0 flex-1">
          Could not load {subFailed.join(", ")} for this issue. What is shown may be out of date.
        </span>
        <Button size="sm" variant="outline" className="h-7" onClick={() => void fetchSubResources()}>
          Try again
        </Button>
      </div>
    )}
    <fieldset disabled={write?.blocked} className="min-w-0">
    <IssueWorkBinding issue={issue} agents={roster.agents} onChanged={refresh} runWorkflow={runWorkflow}>
    {(work) => (
    <IssueCardDetail
      issue={shown}
      identityInPath={identityInPath}
      filesPanel={<IssueFilesCard key={issue.id} issue={issue} editable={can("attach_files")} />}
      session={<><IssueSessionCard issue={issue} state={sessionState(issue, { latestOutcome: runs[0]?.outcome })} work={work} can={workCan} meId={meId} /><IssueCheckpointCard issue={issue} workspaceId={workspaceId} className="mt-3" /></>}
      workPanel={
        <IssueWorkCard
          issue={issue}
          work={work}
          can={workCan}
          meId={meId}
          routine={<span className="text-body">{shown.routine_name ?? "None"}</span>}
        />
      }
      unavailable={subFailed}
      comments={comments}
      olderComments={commentsHasMore ? <Button size="sm" variant="outline" disabled={olderBusy} onClick={() => void loadOlderComments()}>{olderBusy ? "Loading…" : "Load older comments"}</Button> : undefined}
      activities={activities}
      relations={relations}
      runs={runs}
      subIssues={subIssues}
      codeLinks={codeLinks}
      codeLinkEdit={codeLinkEdit}
      automations={automations}
      routineRuns={routineRuns}
      project={project}
      agents={roster.agents}
      onSubmitComment={can("comment") ? postComment : undefined}
      commentDraft={commentDraft}
      onCommentDraft={setCommentDraft}
      viewerInitial={viewerInitial}
      edit={edit}
      runActivity={
        <RunActivityTimeline
          workspaceId={workspaceId}
          params={{ mission_id: issue.id, entry_type: RUN_WORK_ENTRY_TYPES.join(",") }}
          // Every other section of this page is a DetailCard; the timeline
          // defaults to a bare rail because the routine panel and the
          // activity bar want it that way, so this screen has to ask.
          card
          // An un-started issue has nothing to show and should stay clean;
          // once it is moving, keep the section up even before the first
          // entry lands so there is immediate "run starting…" feedback.
          hideWhenEmpty={issue.status === "BACKLOG" || issue.status === "TODO"}
          forceRunning={issue.status === "IN_PROGRESS"}
        />
      }
    />
    )}
    </IssueWorkBinding>
    </fieldset>
    {confirm && (
      <ConfirmDialog
        open
        onOpenChange={(open) => {
          if (open) return
          // Cancel keeps the draft; the bar stays.
          confirm.done()
          setConfirm(null)
        }}
        title={confirmTitle(confirm.body, issue)}
        description="This change is sent the moment you confirm."
        consequences={consequencesOf(confirm.body, automationsForIssue(automations, { missionId: issue.id, crewId: issue.crew_id }), subIssues, roster.agents, automationsFailed)}
        confirmLabel={confirm.body.status ? `Mark ${(statusLabel[String(confirm.body.status)] ?? String(confirm.body.status)).toLowerCase()}` : "Save"}
        onConfirm={async () => {
          const run = confirmRun.current
          setConfirm(null)
          await run?.()
        }}
      />
    )}
    {routineRunForm?.issueIdentifier === identifier && (
      <RoutineRunInputsDialog
        definition={routineRunForm.definition}
        initialInputs={issue.routine_inputs ?? undefined}
        inputs={routineRunForm.inputs}
        routineName={routineRunForm.name}
        headVersion={routineRunForm.headVersion}
        submitting={routineRunBusy}
        error={routineRunError}
        onCancel={() => setRoutineRunForm(null)}
        onRun={(inputs) => void submitRoutineRun(inputs)}
      />
    )}
    </>
  )
}

function DetailSkeleton() {
  return (
    <div className="flex flex-col gap-4 p-4">
      <Skeleton className="h-[132px] w-full rounded-xl" />
      <Skeleton className="h-[64px] w-full rounded-xl" />
      <div className="grid grid-cols-1 gap-4 xl:grid-cols-3 2xl:grid-cols-4">
        <Skeleton className="h-[320px] w-full rounded-xl xl:col-span-2 2xl:col-span-3" />
        <Skeleton className="h-[320px] w-full rounded-xl" />
      </div>
    </div>
  )
}

/* ------------------------------------------------------------------ *
 *  Draft helpers                                                      *
 * ------------------------------------------------------------------ */

/** The statuses whose change sets something off: completion and review. */
const ASKING_STATUSES = new Set(["DONE", "CANCELLED", "DUPLICATE", "REVIEW"])

function asksFirst(body: Record<string, unknown>): boolean {
  return (typeof body.status === "string" && ASKING_STATUSES.has(body.status)) || "assignee_id" in body
}

function labelIds(v: unknown): string {
  return [...((v as string[] | undefined) ?? [])].sort().join(",")
}

/** The draft minus every field that is back to what the issue holds. */
function withoutUnchanged(body: Record<string, unknown>, issue: Mission): Record<string, unknown> {
  const out = { ...body }
  const same = (k: string, now: unknown) => {
    if (k in out && (out[k] ?? "") === (now ?? "")) delete out[k]
  }
  same("title", issue.title)
  same("description", issue.description)
  same("status", issue.status)
  same("priority", issue.priority)
  same("due_date", issue.due_date?.split("T")[0])
  same("milestone_id", issue.milestone_id)
  same("project_id", issue.project_id)
  same("routine_id", issue.routine_id)
  if ("estimate" in out && (out.estimate ?? null) === (issue.estimate ?? null)) delete out.estimate
  if ("labels" in out && labelIds(out.labels) === labelIds((issue.labels ?? []).map((l) => l.id))) delete out.labels
  if ("assignee_id" in out && (out.assignee_id || null) === (issue.assignee_id || null)) {
    delete out.assignee_id
    delete out.assignee_type
  }
  if ("owner_user_id" in out && out.owner_user_id === (issue.owner?.id ?? null)) {
    delete out.owner_user_id
    delete out.owner_name
  }
  return out
}

/** The issue as the draft would leave it, for the card to draw. */
function withDraft(
  issue: Mission,
  draft: Record<string, unknown>,
  roster: { agents: { id: string; name: string }[]; labels: IssueLabel[] },
): Mission {
  if (Object.keys(draft).length === 0) return issue
  const next: Mission = { ...issue }
  const blankable = (v: unknown) => (v === "" ? null : v)
  for (const k of ["title", "description", "status", "priority"] as const) {
    if (k in draft) (next as unknown as Record<string, unknown>)[k] = draft[k]
  }
  for (const k of ["due_date", "milestone_id", "project_id", "routine_id"] as const) {
    if (k in draft) (next as unknown as Record<string, unknown>)[k] = blankable(draft[k])
  }
  if ("estimate" in draft) next.estimate = draft.estimate as number | null
  if ("assignee_id" in draft) {
    const id = (draft.assignee_id as string) || null
    next.assignee_id = id
    next.assignee_type = id ? (draft.assignee_type as "agent" | "user") : null
    next.assignee_name = id ? roster.agents.find((a) => a.id === id)?.name ?? issue.assignee_name ?? null : null
  }
  if (typeof draft.owner_user_id === "string" && draft.owner_user_id) {
    next.owner = { id: draft.owner_user_id, name: (draft.owner_name as string | undefined) ?? undefined }
  }
  if ("labels" in draft) {
    const byId = new Map([...roster.labels, ...(issue.labels ?? [])].map((l) => [l.id, l]))
    next.labels = ((draft.labels as string[]) ?? []).map((id) => byId.get(id)).filter((l): l is IssueLabel => !!l)
  }
  return next
}

function confirmTitle(body: Record<string, unknown>, issue: Mission): string {
  const who = issue.identifier ?? "this issue"
  if (typeof body.status === "string") return `Mark ${who} ${(statusLabel[body.status] ?? body.status).toLowerCase()}?`
  return `Reassign ${who}?`
}

/** What a confirmed status or assignee change sets off, in words. */
function consequencesOf(
  body: Record<string, unknown>,
  automations: { name: string; enabled: boolean; event_type: string }[],
  subIssues: Mission[],
  agents: { id: string; name: string }[],
  automationsUnread = false,
): Consequence[] {
  const out: Consequence[] = []
  if (automationsUnread && (typeof body.status === "string" || "assignee_id" in body)) {
    out.push({ tone: "warn", text: "Automations could not be loaded; this change may start some" })
  }
  if (typeof body.status === "string") {
    for (const a of automations.filter((x) => x.enabled && x.event_type === "mission.status_change")) {
      out.push({ tone: "warn", text: `Starts “${a.name}”, which reacts to a status change` })
    }
    const open = subIssues.filter((c) => !["DONE", "CANCELLED", "DUPLICATE", "COMPLETED"].includes(String(c.status)))
    if (["DONE", "CANCELLED", "DUPLICATE"].includes(body.status) && open.length > 0) {
      out.push({ tone: "lost", text: `${open.length} sub-issue${open.length === 1 ? " is" : "s are"} still open; the server refuses this until ${open.length === 1 ? "it is" : "they are"} closed` })
    }
  }
  if ("assignee_id" in body) {
    const name = agents.find((a) => a.id === body.assignee_id)?.name
    for (const a of automations.filter((x) => x.enabled && x.event_type === "mission.assigned")) {
      out.push({ tone: "warn", text: `Starts “${a.name}”, which reacts to an assignment` })
    }
    out.push({ tone: "kept", text: name ? `${name} is told the issue is theirs` : "The issue is left without an assignee" })
  }
  out.push({ tone: "kept", text: "People following this issue are notified" })
  return out
}

function issueFieldAction(key: string): IssueAction {
  return key === "status" ? "change_status" : key.startsWith("assignee_") || key.startsWith("owner_") ? "assign" : key.startsWith("routine_") ? "change_workflow" : "edit_fields"
}

/**
 * One set of work actions per issue, shared by the session block and the
 * Work & control card, plus the dialogs they open. Keyed by the issue so a
 * different issue never inherits an open dialog or a refusal.
 */
function IssueWorkBinding({
  issue,
  agents,
  onChanged,
  runWorkflow,
  children,
}: {
  issue: Mission
  agents: readonly MentionAgent[]
  onChanged: () => Promise<void>
  runWorkflow: (action: IssueWorkflowAction, comment?: string) => Promise<boolean>
  children: (work: IssueWork) => React.ReactNode
}) {
  const work = useIssueWork({ issue, onChanged, runWorkflow })
  return (
    <>
      {children(work)}
      <IssueWorkDialogs issue={issue} agents={agents} work={work} />
    </>
  )
}
