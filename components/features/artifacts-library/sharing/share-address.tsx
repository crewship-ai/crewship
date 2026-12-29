"use client"

import { uncertainWrite } from "@/lib/uncertain-write"
import { useState } from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { copyToClipboard } from "@/lib/clipboard"
import { useSessionSafe } from "@/hooks/use-auth"
import { AddressError, readAddress, removeAddress, saveAddress } from "@/lib/pages/artifact-address"
import { fullLink } from "@/lib/public-address"

/**
 * The short address of an App. Shown only to those the server lets change it;
 * the address opens the shared version and gives nobody a right.
 */
export function ShareAddress({ workspaceId, slug }: { workspaceId: string; slug: string }) {
  const user = useSessionSafe()?.data?.user?.id
  const client = useQueryClient()
  const key = ["artifact-address-of", user, workspaceId, slug]
  const { data: address } = useQuery({ queryKey: key, queryFn: ({ signal }) => readAddress(workspaceId, slug, signal), retry: false, gcTime: 0 })
  const [typed, setTyped] = useState<string | null>(null)
  const [removing, setRemoving] = useState(false)
  const [copied, setCopied] = useState(false)
  const change = useMutation({
    mutationFn: ({ name, reassign }: { name: string | null; reassign?: boolean }) =>
      name === null ? removeAddress(workspaceId, slug) : saveAddress(workspaceId, slug, name, reassign === true),
    onError: error => { if (uncertainWrite(error)) return client.invalidateQueries({ queryKey: key }) },
    onSuccess: next => { client.setQueryData(key, next); setTyped(null); setRemoving(false) },
  })
  if (!address) return null

  const name = typed ?? address.name
  const failed = change.error instanceof AddressError ? change.error : null
  const type = (value: string) => { setTyped(value.toLowerCase()); setCopied(false); change.reset() }
  const save = (value: string, reassign?: boolean) => { setTyped(value); change.mutate({ name: value, reassign }) }

  return <section aria-label="Short address" className="mb-4 grid gap-2 rounded-card border p-3 text-sm">
    <form className="flex flex-wrap items-center gap-2" onSubmit={event => { event.preventDefault(); if (name && name !== address.name) save(name) }}>
      <label className="flex min-w-0 flex-[1_1_220px] items-center gap-1">
        <span className="text-muted-foreground"><span className="sr-only">Short address </span>/artifacts/</span>
        <Input value={name} onChange={event => type(event.target.value)} placeholder="sales-overview" maxLength={64} autoComplete="off" autoCapitalize="none" spellCheck={false} disabled={change.isPending} className="h-8 min-w-0 flex-1" />
      </label>
      {name !== address.name
        ? <Button type="submit" size="sm" disabled={!name || change.isPending}>{change.isPending ? "Saving…" : "Save address"}</Button>
        : (address.name || address.earlier.length > 0) && <>
          {address.name && <Button type="button" size="sm" variant="secondary" onClick={() => void copyToClipboard(fullLink(address.url)).then(setCopied)}>{copied ? "Copied" : "Copy link"}</Button>}
          <Button type="button" size="sm" variant="ghost" disabled={change.isPending} onClick={() => setRemoving(true)}>Remove</Button>
        </>}
    </form>
    {removing && <div className="flex flex-wrap items-center gap-2">
      <p className="min-w-0 flex-1 text-xs">{!address.name ? "Links with the earlier addresses" : address.earlier.length > 0 ? "Links with this address and the earlier ones" : "Links with this address"} will stop working. Nobody else can take the name.</p>
      <Button type="button" size="sm" variant="ghost" onClick={() => setRemoving(false)}>Keep it</Button>
      <Button type="button" size="sm" variant="destructive" disabled={change.isPending} onClick={() => change.mutate({ name: null })}>Remove address</Button>
    </div>}
    {change.error && <div role="alert" className="flex flex-wrap items-center gap-2 text-xs text-destructive">
      <p className="min-w-0 flex-1">{uncertainWrite(change.error) ? "We couldn’t confirm the address. Check the current address before trying again." : failed?.message}</p>
      {failed?.suggestion && <Button type="button" size="sm" variant="secondary" onClick={() => save(failed.suggestion)}>Use {failed.suggestion}</Button>}
      {failed?.code === "artifact_address_reassign" && <Button type="button" size="sm" variant="secondary" onClick={() => save(name, true)}>Use it here</Button>}
    </div>}
    <p className="text-micro text-muted-foreground">
      Opens the shared version on the whole screen, only for people who have access.
      {address.earlier.length > 0 && ` Earlier addresses still work: ${address.earlier.join(", ")}.`}
    </p>
  </section>
}
