"use client"

// The issue's own level in the Issues panel (Harbor 4 round 79, issvar.js):
// an issue opened on its page turns the secondary panel into that issue's
// place in the tree. "‹ Issues" goes up; the header names the issue by its
// status mark, id and status; below it the path (project › parent › issue),
// its sub-issues, what blocks it, what it blocks, what it relates to, the
// other issues of its project and the previous / next issue of the list the
// reader came from. Every row goes to its own page. Icons are neutral; the
// status glyphs keep their shapes (rule 5).

import { ChevronDown, ChevronUp, CircleDot, FolderKanban } from "lucide-react"

import { cn } from "@/lib/utils"
import { PanelLevelHeader } from "@/components/layout/panel-level"
import { SidebarSection } from "@/components/layout/sidebar-kit"
import { StatusIcon, statusLabel } from "@/components/features/issues/status-icon"
import type { IssueRelation, Mission, Project } from "@/lib/types/mission"

const DONE = new Set(["DONE", "COMPLETED"])

export interface IssueLevelPanelProps {
  /** The issue on the page; null while it loads. */
  issue: Mission | null
  identifier: string
  project?: Project | null
  /** The parent issue, when this is a sub-issue and the parent is known. */
  parent?: Pick<Mission, "id" | "identifier" | "title" | "status"> | null
  subIssues: Mission[]
  relations: IssueRelation[]
  /** Other issues of the same project (this one excluded by the panel). */
  siblings: Mission[]
  prev?: Pick<Mission, "identifier" | "id" | "title"> | null
  next?: Pick<Mission, "identifier" | "id" | "title"> | null
  /** Where "‹ Issues" goes: the list the reader came from. */
  listHref: string
  /** Leaves the page (the host asks first while edits wait). */
  navigate: (href: string) => void
  /** The href of another issue's page (keeps where the reader came from). */
  issueHref: (identifier: string) => string
}

const key = (m: Pick<Mission, "identifier" | "id">) => m.identifier ?? m.id
const shortId = (id: string) => id.replace(/^[A-Z]+-/, "")

function Row({
  lead,
  title,
  meta,
  current,
  indent,
  onClick,
  label,
}: {
  lead: React.ReactNode
  title: React.ReactNode
  meta?: React.ReactNode
  current?: boolean
  indent?: boolean
  onClick?: () => void
  label?: string
}) {
  const className = cn(
    "mx-1.5 flex w-[calc(100%-0.75rem)] items-center gap-2 rounded-md py-1.5 pr-2 text-left text-label transition-colors coarse:min-h-[44px]",
    indent ? "pl-6" : "pl-2",
    current ? "bg-foreground/[0.06] font-medium" : "hover:bg-foreground/[0.04] disabled:cursor-default",
  )
  const body = (
    <>
      <span className="flex size-3.5 shrink-0 items-center justify-center text-muted-foreground">{lead}</span>
      <span className="min-w-0 flex-1 truncate text-foreground/85">{title}</span>
      {meta != null && meta !== "" && <span className="shrink-0 font-mono text-micro tabular-nums text-muted-foreground">{meta}</span>}
    </>
  )
  // The row you are on says so (aria-current); it is not a button that does nothing.
  if (current)
    return (
      <div aria-current="page" aria-label={label} data-slot="issue-level-row" className={className}>
        {body}
      </div>
    )
  return (
    <button type="button" onClick={onClick} disabled={!onClick} aria-label={label} data-slot="issue-level-row" className={className}>
      {body}
    </button>
  )
}

const RELATION_GROUPS: { type: IssueRelation["relation_type"]; label: string }[] = [
  { type: "blocked_by", label: "Blocked by" },
  { type: "blocks", label: "Blocks" },
  { type: "relates_to", label: "Related" },
  { type: "duplicate_of", label: "Duplicate of" },
]

export function IssueLevelPanel({
  issue,
  identifier,
  project,
  parent,
  subIssues,
  relations,
  siblings,
  prev,
  next,
  listHref,
  navigate,
  issueHref,
}: IssueLevelPanelProps) {
  const status = issue?.status ?? null
  const done = subIssues.filter((s) => DONE.has(String(s.status))).length
  const go = (id: string) => () => navigate(issueHref(id))
  const siblingsShown = siblings.slice(0, 6)
  return (
    <div className="flex h-full flex-col" data-slot="issue-level">
      <PanelLevelHeader
        parent="Issues"
        onBack={() => navigate(listHref)}
        leading={status ? <StatusIcon status={status} className="size-4" /> : <CircleDot className="size-4 shrink-0 text-muted-foreground" aria-hidden />}
        title={<span className="font-mono">{identifier}</span>}
        count={status ? statusLabel[status] ?? status : undefined}
      />
      <div className="min-h-0 flex-1 overflow-y-auto pb-2">
        <SidebarSection label="Path">
          <div role="group" aria-label="Path">
            {project ? (
              <Row
                lead={<FolderKanban className="size-3.5" aria-hidden />}
                title={project.name}
                onClick={() => navigate(`/issues?project=${encodeURIComponent(project.id)}`)}
              />
            ) : (
              <Row lead={<CircleDot className="size-3.5" aria-hidden />} title="All issues" onClick={() => navigate("/issues")} />
            )}
            {parent && (
              <Row
                indent
                lead={<StatusIcon status={parent.status} className="size-3.5" />}
                title={parent.title}
                meta={shortId(key(parent))}
                onClick={go(key(parent))}
              />
            )}
            <Row
              indent
              current
              lead={status ? <StatusIcon status={status} className="size-3.5" /> : null}
              title={issue?.title ?? identifier}
              meta={shortId(identifier)}
            />
          </div>
        </SidebarSection>

        {subIssues.length > 0 && (
          <SidebarSection label="Sub-issues" count={`${done}/${subIssues.length}`}>
            <div role="group" aria-label="Sub-issues">
              {subIssues.map((s) => (
                <Row key={s.id} indent lead={<StatusIcon status={s.status} className="size-3.5" />} title={s.title} meta={shortId(key(s))} onClick={go(key(s))} />
              ))}
            </div>
          </SidebarSection>
        )}

        {RELATION_GROUPS.map(({ type, label }) => {
          const rows = relations.filter((r) => r.relation_type === type)
          if (rows.length === 0) return null
          return (
            <SidebarSection key={type} label={label}>
              <div role="group" aria-label={label}>
                {rows.map((r) => {
                  const id = r.target_identifier ?? r.target_id
                  return (
                    <Row
                      key={r.id}
                      indent
                      lead={r.target_status ? <StatusIcon status={r.target_status} className="size-3.5" /> : <CircleDot className="size-3.5" aria-hidden />}
                      title={r.target_title ?? "Untitled"}
                      meta={shortId(id)}
                      onClick={go(id)}
                    />
                  )
                })}
              </div>
            </SidebarSection>
          )
        })}

        {project && siblingsShown.length > 0 && (
          <SidebarSection label={`Also in ${project.name}`} count={siblings.length}>
            <div role="group" aria-label={`Also in ${project.name}`}>
              {siblingsShown.map((s) => (
                <Row key={s.id} indent lead={<StatusIcon status={s.status} className="size-3.5" />} title={s.title} meta={shortId(key(s))} onClick={go(key(s))} />
              ))}
            </div>
          </SidebarSection>
        )}

        {(prev || next) && (
          <SidebarSection label="Move">
            <div role="group" aria-label="Move">
              {prev && (
                <Row lead={<ChevronUp className="size-3.5" aria-hidden />} title={prev.title} meta={shortId(key(prev))} label={`Previous issue: ${prev.title}`} onClick={go(key(prev))} />
              )}
              {next && (
                <Row lead={<ChevronDown className="size-3.5" aria-hidden />} title={next.title} meta={shortId(key(next))} label={`Next issue: ${next.title}`} onClick={go(key(next))} />
              )}
            </div>
          </SidebarSection>
        )}
      </div>
    </div>
  )
}
