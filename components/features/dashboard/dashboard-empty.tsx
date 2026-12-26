"use client"

import * as React from "react"
import { LayoutDashboard } from "lucide-react"

import { PageEmpty } from "@/components/layout/page-state"
import { RecipeInstallSheet } from "@/components/features/recipes/recipe-install-sheet"
import { useAbilities } from "@/hooks/use-abilities"
import { apiFetch } from "@/lib/api-fetch"
import { isAdminTier, isManagerTier } from "@/lib/permissions/tiers"

interface RecipeRef {
  slug: string
}

/**
 * A workspace without crews: one empty state instead of a page of empty
 * cards. "See an example" opens the first crew recipe; with no recipes on
 * this server the button is not offered. New crew is offered only to a role
 * that may create one; anybody else reads who does. Installing the example
 * takes an owner or admin.
 */
export function DashboardEmpty({ workspaceId, onInstalled }: { workspaceId: string; onInstalled?: () => void }) {
  const [example, setExample] = React.useState<string | null>(null)
  const [open, setOpen] = React.useState(false)
  const { role } = useAbilities()
  const canCreateCrew = isManagerTier(role)

  React.useEffect(() => {
    let live = true
    apiFetch("/api/v1/recipes")
      .then((r) => (r.ok ? r.json() : []))
      .then((data: RecipeRef[]) => {
        if (live) setExample(Array.isArray(data) && data[0]?.slug ? data[0].slug : null)
      })
      .catch(() => {
        if (live) setExample(null)
      })
    return () => {
      live = false
    }
  }, [])

  return (
    <>
      <PageEmpty
        icon={LayoutDashboard}
        title="Your workspace is ready"
        description={canCreateCrew
          ? "Add a crew and a model account; the dashboard fills in as agents work."
          : "The dashboard fills in as agents work. A workspace owner, admin or manager adds the first crew."}
        primary={canCreateCrew ? { label: "New crew", href: "/crews?new=crew" } : undefined}
        secondary={example && isAdminTier(role) ? { label: "See an example", onClick: () => setOpen(true) } : undefined}
        cli={canCreateCrew ? "crewship crew create" : undefined}
      />
      {example && (
        <RecipeInstallSheet
          workspaceId={workspaceId}
          recipeSlug={open ? example : null}
          open={open}
          onOpenChange={setOpen}
          onInstalled={onInstalled}
        />
      )}
    </>
  )
}
