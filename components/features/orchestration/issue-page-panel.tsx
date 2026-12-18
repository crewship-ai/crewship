"use client"

// The lists the issue page reads (its panel level, ↑/↓ and the Move menu):
// the first page of issues and the workspace's projects, saved views and crews.

import { useEffect, useState } from "react"

import { apiFetch } from "@/lib/api-fetch"
import { parseSavedViews, issueViews } from "@/lib/saved-views"
import { useIssuesList } from "@/hooks/use-issues-list"
import type { Mission, Project, SavedView } from "@/lib/types/mission"
import type { CrewSummary } from "@/lib/types/orchestration"

export interface IssuePageLists {
  issues: Mission[]
  projects: Project[]
  savedViews: SavedView[]
  crews: CrewSummary[]
}

/** What the panel and ↑/↓ read on the issue page: the first page of issues and the workspace lists. */
export function useIssuePageLists(workspaceId: string | null | undefined): IssuePageLists {
  const { issues } = useIssuesList(workspaceId)
  const [projects, setProjects] = useState<Project[]>([])
  const [savedViews, setSavedViews] = useState<SavedView[]>([])
  const [crews, setCrews] = useState<CrewSummary[]>([])
  useEffect(() => {
    if (!workspaceId) return
    let live = true
    const ws = encodeURIComponent(workspaceId)
    const get = (path: string) =>
      apiFetch(`/api/v1/${path}?workspace_id=${ws}`)
        .then((r) => (r.ok ? r.json() : null))
        .catch(() => null)
    void Promise.all([get("projects"), get("saved-views"), get("crews")]).then(([p, v, c]) => {
      if (!live) return
      if (Array.isArray(p)) setProjects(p)
      if (v) setSavedViews(issueViews(parseSavedViews(v)))
      if (Array.isArray(c)) setCrews(c)
    })
    return () => {
      live = false
    }
  }, [workspaceId])
  return { issues, projects, savedViews, crews }
}
