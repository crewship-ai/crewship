"use client"

import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import type { ReactNode } from "react"
import { Globe, Link2, type LucideIcon } from "lucide-react"
import { SettingsCard, SettingsRow } from "@/components/features/settings/shared"
import { Button } from "@/components/ui/button"
import { Switch } from "@/components/ui/switch"
import { useWorkspace } from "@/hooks/use-workspace"
import { apiFetch } from "@/lib/api-fetch"
import { isAdminTier } from "@/lib/permissions/tiers"

/** Whether owners of Apps in this workspace may send links to people without an account. Off until an owner or admin turns it on. */
export const ClientLinksCard = ({ workspaceId }: { workspaceId: string }) => <FlagCard workspaceId={workspaceId} flag="artifact_client_links" icon={Link2}
  title="Client links" description="Apps for people without an account. Off by default." label="Let owners of Apps send links to clients">
  The owner of an App can let named people outside the workspace open that one App, answer its forms and write to the team. After you turn it off, these pages get nothing more from the server; one that is open can show what it has until it asks again. The links work again when you turn it back on.
</FlagCard>

/** Whether owners of Apps may let anyone with the link see what clients see. */
export const PublicLinksCard = ({ workspaceId }: { workspaceId: string }) => <FlagCard workspaceId={workspaceId} flag="artifact_public_links" icon={Globe}
  title="Public links" description="Apps anyone can see without a sign-in. Off by default." label="Let owners of Apps make them public">
  The owner of an App can let anyone with the link see what clients see, without forms and messages. Needs client links to be on as well. After you turn it off, these pages get nothing more from the server; one that is open can show what it has until it asks again. The links work again when you turn it back on.
</FlagCard>

function FlagCard({ workspaceId, flag, icon, title, description, label, children }: { workspaceId: string; flag: string; icon: LucideIcon; title: string; description: string; label: string; children: ReactNode }) {
  const { role } = useWorkspace()
  const queries = useQueryClient()
  const query = `?${new URLSearchParams({ workspace_id: workspaceId })}`
  const key = ["feature-flag", workspaceId, flag]
  // null: this server does not have it.
  const { data: on, isPending, isError, refetch } = useQuery({
    queryKey: key, retry: false, gcTime: 0,
    queryFn: async ({ signal }): Promise<boolean | null> => {
      const response = await apiFetch(`/api/v1/feature-flags${query}`, { signal })
      if (!response.ok) throw new Error("The setting was not read")
      const found = (await response.json() as { key: string; enabled: boolean; override_enabled?: boolean }[]).find(item => item.key === flag)
      return found ? found.override_enabled ?? found.enabled : null
    },
  })
  const turn = useMutation({
    mutationFn: async (enabled: boolean) => {
      const response = await apiFetch(`/api/v1/feature-flags/${flag}/override${query}`, { method: "PUT", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ enabled }) })
      if (!response.ok) throw new Error("The setting was not saved")
      return enabled
    },
    onSuccess: enabled => { queries.setQueryData(key, enabled) },
  })
  if (isPending || on === null) return null
  return <SettingsCard icon={icon} title={title} description={description}>
    <SettingsRow label={label} lock="Owners and admins" border={false}
      description={isError ? <span role="alert" className="text-destructive">This setting could not be loaded.</span> : <>
        {children}
        {turn.isError && <span role="alert" className="mt-1 block text-destructive">Nothing was changed. Try again.</span>}
      </>}>
      {isError ? <Button type="button" size="sm" variant="outline" onClick={() => void refetch()}>Retry</Button>
        : <Switch checked={on} disabled={!isAdminTier(role) || turn.isPending} onCheckedChange={next => turn.mutate(next)} aria-label={label} />}
    </SettingsRow>
  </SettingsCard>
}
