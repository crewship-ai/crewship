"use client"

import * as React from "react"

import { Button } from "@/components/ui/button"
import { Spinner } from "@/components/ui/spinner"
import { ApiMutationError, useApiMutation } from "@/hooks/use-api-mutation"
import { pagesKeys } from "@/hooks/use-pages"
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

/** What a save says when rules still wait, or null when none does. */
export function rulesStillOnHold(saved: unknown): string | null {
  const rules = (saved as { rules_on_hold?: unknown } | null | undefined)?.rules_on_hold
  if (!Array.isArray(rules) || rules.length === 0) return null
  return rules.length === 1
    ? "Saving did not allow the rule that is on hold."
    : `Saving did not allow the ${rules.length} rules that are on hold.`
}

/** One rule: the panel, what it does, and whose rights it will use. */
export function PageRuleOnHoldItem({ rule, children }: { rule: PageRuleOnHoldWire; children?: React.ReactNode }) {
  return (
    <li data-slot="page-rule-on-hold" className="flex flex-wrap items-start justify-between gap-2 py-2">
      <div className="min-w-0 flex-1 basis-60 break-words">
        <p className="font-medium">{rule.panel_title || rule.panel}</p>
        <p>{rule.effect}</p>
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

export function PageRulesOnHold({
  workspaceId,
  slug,
  rules,
  className,
}: {
  workspaceId: string
  slug: string
  rules: readonly PageRuleOnHoldWire[] | null | undefined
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

  if (!rules || rules.length === 0) return null
  return (
    <section
      aria-label="Rules on hold"
      data-slot="page-rules-on-hold"
      className={cn("rounded-md border border-warn/30 bg-warn/[0.06] px-4 py-2.5 type-page-value", className)}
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
