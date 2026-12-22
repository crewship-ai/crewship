"use client"

import * as React from "react"
import Link from "next/link"

import { Button } from "@/components/ui/button"
import { Spinner } from "@/components/ui/spinner"
import { ApiMutationError, useApiMutation } from "@/hooks/use-api-mutation"
import { pagesKeys, type WirePage } from "@/hooks/use-pages"
import type { PageRuleApprovalWire, PageRuleOnHoldWire } from "@/lib/pages/editor-contract"
import { cn } from "@/lib/utils"

/**
 * The page's rules that do nothing until a person allows them
 * (docs/specs/pages.md §7.1d).
 *
 * Allowing is a decision about one rule, so each rule has its own button and
 * the request names that rule by the hash the reader was shown. It carries
 * nothing else: no save of the page allows a rule, and allowing saves nothing.
 */

export function pageRuleKey(rule: PageRuleApprovalWire): string {
  return `${rule.panel}/${rule.rule}/${rule.hash}`
}

export function pageRuleApproval({ panel, rule, hash }: PageRuleApprovalWire): PageRuleApprovalWire {
  return { panel, rule, hash }
}

const UNAVAILABLE = "The rules on hold could not be loaded. Some rules may be waiting."

/** What a save says when rules still wait, or null when none does. */
export function rulesStillOnHold(saved: unknown): string | null {
  const answer = saved as { rules_on_hold?: unknown; rules_on_hold_unavailable?: unknown } | null | undefined
  if (answer?.rules_on_hold_unavailable === true) return UNAVAILABLE
  const rules = answer?.rules_on_hold
  if (!Array.isArray(rules) || rules.length === 0) return null
  return rules.length === 1
    ? "Saving did not allow the rule that is on hold."
    : `Saving did not allow the ${rules.length} rules that are on hold.`
}

/** One rule: the panel, what it does, why it waits, and whose rights it will use. */
export function PageRuleOnHoldItem({ rule, children }: { rule: PageRuleOnHoldWire; children?: React.ReactNode }) {
  return (
    <li data-slot="page-rule-on-hold" className="flex flex-wrap items-start justify-between gap-2 py-2">
      <div className="min-w-0 flex-1 basis-60 break-words">
        <p className="font-medium">{rule.panel_title || rule.panel}</p>
        <p>{rule.effect}</p>
        <p className="text-muted-foreground first-letter:uppercase">{rule.reason}.</p>
        <p className="text-muted-foreground">
          {rule.can_approve
            ? "If you allow it, it will act with your rights."
            : `You cannot allow this rule. It can be allowed by ${rule.who_can_approve}.`}
        </p>
      </div>
      {rule.can_approve && children}
    </li>
  )
}

const NOTICE = "rounded-md border border-warn/30 bg-warn/[0.06] px-4 py-2.5 type-page-value"

/**
 * On the page as readers see it: rules wait, and where to decide. The server
 * lists them only to someone who may edit the page.
 */
export function PageRulesWaiting({
  page,
  onOpen,
}: {
  page: Pick<WirePage, "slug" | "rules_on_hold" | "rules_on_hold_unavailable"> | null | undefined
  /** Opens the editor in place; without it the link loads the editor. */
  onOpen?: () => void
}) {
  const count = page?.rules_on_hold?.length ?? 0
  if (!page?.slug || (count === 0 && !page.rules_on_hold_unavailable)) return null
  const className = "font-medium text-primary-hover hover:underline"
  return (
    <p role="status" data-slot="page-rules-waiting" className={cn(NOTICE, "w-full shrink-0 rounded-none border-0 border-b print:hidden")}>
      {page.rules_on_hold_unavailable
        ? UNAVAILABLE
        : count === 1 ? "1 rule on this page is waiting to be allowed." : `${count} rules on this page are waiting to be allowed.`}{" "}
      {onOpen
        ? <button type="button" onClick={onOpen} className={className}>Review rules</button>
        : <Link href={`/pages/${encodeURIComponent(page.slug)}?mode=edit`} className={className}>Review rules</Link>}
    </p>
  )
}

export function PageRulesOnHold({
  workspaceId,
  slug,
  rules,
  unavailable = false,
  className,
}: {
  workspaceId: string
  slug: string
  rules: readonly PageRuleOnHoldWire[] | null | undefined
  /** The server could not list them. */
  unavailable?: boolean
  className?: string
}) {
  const [refusal, setRefusal] = React.useState<string | null>(null)
  const [sent, setSent] = React.useState<string | null>(null)
  const allow = useApiMutation<PageRuleOnHoldWire>({
    request: (rule) => ({
      input: `/api/v1/pages/${encodeURIComponent(slug)}?workspace_id=${encodeURIComponent(workspaceId)}`,
      init: {
        method: "PATCH",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ approve_rules: [pageRuleApproval(rule)] }),
      },
    }),
    invalidateKeys: [pagesKeys.all(workspaceId)],
    onAlreadyRunning: (outcome) => setRefusal(outcome.message),
    onError: (err) =>
      setRefusal(
        err instanceof ApiMutationError
          ? err.message
          : err instanceof Error
            ? `Could not reach the server: ${err.message}`
            : "Could not reach the server",
      ),
  })

  if (unavailable) return <p role="status" className={cn(NOTICE, className)}>{UNAVAILABLE}</p>
  if (!rules || rules.length === 0) return null
  return (
    <section
      aria-label="Rules on hold"
      data-slot="page-rules-on-hold"
      className={cn(NOTICE, className)}
    >
      <p className="font-medium text-warn">
        {rules.length === 1 ? "1 rule is on hold" : `${rules.length} rules are on hold`}
      </p>
      <p className="text-muted-foreground">
        {rules.length === 1 ? "It does" : "They do"} nothing until someone allows {rules.length === 1 ? "it" : "them"}.
        Saving the page does not.
      </p>
      <ul className="divide-y divide-hairline">
        {rules.map((rule) => (
          <PageRuleOnHoldItem key={pageRuleKey(rule)} rule={rule}>
            <Button
              type="button"
              variant="outline"
              size="sm"
              className="coarse:min-h-[44px]"
              aria-label={`Allow: ${rule.panel_title || rule.panel}. ${rule.effect}`}
              disabled={allow.isPending}
              onClick={() => {
                setRefusal(null)
                setSent(pageRuleKey(rule))
                allow.mutate(rule)
              }}
            >
              {allow.isPending && sent === pageRuleKey(rule) && <Spinner className="h-3.5 w-3.5" />}
              Allow
            </Button>
          </PageRuleOnHoldItem>
        ))}
      </ul>
      {refusal && (
        <p role="alert" className="text-destructive">
          {refusal}
        </p>
      )}
    </section>
  )
}
