"use client"

import { useState, type FormEvent } from "react"
import { useMutation } from "@tanstack/react-query"
import { Button } from "@/components/ui/button"
import { ConfirmDialog } from "@/components/ui/confirm-dialog"
import { StatusPill } from "@/components/ui/status-pill"
import { closeAnswers, eraseClient, clientLinkMessage, linksMessage, renewLink, revokeLink, type AppPlace, type ClientPerson, type IssuedLink } from "@/lib/pages/client-links"
import { ClientReplies } from "./client-replies"
import { IssuedLinks } from "./issued-links"
import { AccessCode, codeProblem, daysProblem, ExpiresIn } from "./link-terms"

export interface ClientRights { manage: boolean; takeBack: boolean; read: boolean }
const STATE = {
  active: { tone: "success", label: "Active" }, expired: { tone: "warn", label: "Expired" }, revoked: { tone: "muted", label: "Revoked" }, paused: { tone: "warn", label: "Paused" },
} as const
const when = new Intl.DateTimeFormat("en", { dateStyle: "medium" })
const day = (value: string) => when.format(new Date(value))

function about(client: ClientPerson): string {
  return [
    client.state === "active" && `until ${day(client.expires_at)}`,
    client.state === "paused" && "the App is archived, private or has a new owner",
    client.last_seen_at ? `last opened ${day(client.last_seen_at)}` : "never opened",
    client.devices > 0 && `${client.devices} ${client.devices === 1 ? "device" : "devices"} signed in`,
    client.has_code && "access code", client.answers_sent_at && `Answers sent ${day(client.answers_sent_at)}`, client.answers_closed && "answers closed",
  ].filter(Boolean).join(" · ")
}

export function ClientList({ at, clients, may, admin, mail, onChanged }: { at: AppPlace; clients: readonly ClientPerson[]; may: ClientRights; admin: boolean; mail: boolean; onChanged: () => void }) {
  return <div className="grid gap-1">
    <h4 className="text-xs font-semibold text-muted-foreground">Clients</h4>
    <ul aria-label="Clients" className="flex flex-col divide-y">{clients.map(client => <Client key={client.id} at={at} client={client} may={may} admin={admin} mail={mail} onChanged={onChanged} />)}</ul>
  </div>
}

function Client({ at, client, may, admin, mail, onChanged }: { at: AppPlace; client: ClientPerson; may: ClientRights; admin: boolean; mail: boolean; onChanged: () => void }) {
  const [part, setPart] = useState<"" | "replies" | "renew">("")
  const [asked, setAsked] = useState<"" | "revoke" | "erase">("")
  const [issued, setIssued] = useState<IssuedLink[]>()
  const change = useMutation({
    mutationFn: async (what: "revoke" | "erase" | "close" | "open") => { await (what === "revoke" ? revokeLink(at, client.id) : what === "erase" ? eraseClient(at, client.id) : closeAnswers(at, client.id, what === "close")) },
    onSettled: onChanged,
  })
  const { name } = client
  const button = (label: string, action: () => void, pressed?: boolean) =>
    <Button type="button" size="sm" variant="ghost" className="h-8 text-xs coarse:min-h-[44px]" aria-label={`${label}: ${name}`} aria-expanded={pressed} disabled={change.isPending} onClick={action}>{label}</Button>
  return <li className="grid gap-2 py-2">
    <div className="flex items-center gap-2">
      <div className="min-w-0 flex-1">
        <p className="truncate text-xs font-medium">{name}{client.email && client.email !== name && <span className="font-normal text-muted-foreground"> · {client.email}</span>}</p>
        <p className="text-micro text-muted-foreground">{about(client)}</p>
      </div>
      <StatusPill tone={STATE[client.state].tone} label={STATE[client.state].label} />
    </div>
    <div className="flex flex-wrap gap-1">
      {may.read && button("Answers and messages", () => setPart(part === "replies" ? "" : "replies"), part === "replies")}
      {may.manage && button("New link", () => { setIssued(undefined); setPart(part === "renew" ? "" : "renew") }, part === "renew")}
      {may.manage && button(client.answers_closed ? "Open answers" : "Close answers", () => change.mutate(client.answers_closed ? "open" : "close"))}
      {may.takeBack && client.state !== "revoked" && button("Revoke", () => setAsked("revoke"))}
      {may.takeBack && button("Delete client’s data", () => setAsked("erase"))}
    </div>
    {change.error && <p role="alert" className="text-xs text-destructive">{linksMessage(change.error, "Nothing was changed.")}</p>}
    {issued ? <IssuedLinks links={issued} onClose={() => setIssued(undefined)} />
      : part === "renew" && <Renew at={at} client={client} mail={mail} onCancel={() => setPart("")} onIssued={links => { setIssued(links); setPart(""); onChanged() }} />}
    {part === "replies" && <ClientReplies at={at} client={client} admin={admin} />}
    <ConfirmDialog open={asked === "revoke"} onOpenChange={open => { if (!open) setAsked("") }} destructive title={`Revoke the link of ${name}?`} confirmLabel="Revoke"
      consequences={[{ tone: "lost", text: "The link stops working at once, on every device." }, { tone: "kept", text: "Answers and messages stay. You can make a new link later." }]} onConfirm={() => change.mutateAsync("revoke").catch(() => {})} />
    <ConfirmDialog open={asked === "erase"} onOpenChange={open => { if (!open) setAsked("") }} destructive title={`Delete the data of ${name}?`} confirmLabel="Delete"
      consequences={[{ tone: "lost", text: "The link, all answers and all messages of this client are deleted for good." }, { tone: "warn", text: "Older backups can still hold them." }]} onConfirm={() => change.mutateAsync("erase").catch(() => {})} />
  </li>
}

/** A revoked link lost its code, so there the owner has to say which way it is. */
function Renew({ at, client, mail, onCancel, onIssued }: { at: AppPlace; client: ClientPerson; mail: boolean; onCancel: () => void; onIssued: (links: IssuedLink[]) => void }) {
  const [days, setDays] = useState("30")
  const [way, setWay] = useState<"" | "keep" | "new" | "none">(client.state === "revoked" ? "" : client.has_code ? "keep" : "none")
  const [code, setCode] = useState("")
  const [problem, setProblem] = useState("")
  const renew = useMutation({ mutationFn: () => renewLink(at, client.id, { expires_in_days: Number(days), send_email: mail, ...(way !== "keep" && { code: way === "new" ? code : "" }) }), onSuccess: ({ links }) => onIssued(links) })
  const ways = [...(client.state !== "revoked" && client.has_code ? [["keep", "Keep the access code"]] as const : []), ["new", client.has_code || client.state === "revoked" ? "New access code" : "Add an access code"], ["none", "No access code"]] as const
  const submit = (event: FormEvent) => {
    event.preventDefault()
    if (renew.isPending) return
    const wrong = daysProblem(days) || (!way ? "Choose whether the new link has an access code." : way === "new" ? codeProblem(code) || (code ? "" : "Enter the new access code.") : "")
    setProblem(wrong)
    if (!wrong) renew.mutate()
  }
  return <form noValidate aria-label={`New link for ${client.name}`} className="grid gap-2 rounded-md border p-2" onSubmit={submit}>
    <p className="text-xs">{client.state === "revoked" ? "The access code ended with the revoked link." : "The link before stops working, and every device is signed out."} Answers and messages stay.</p>
    <ExpiresIn value={days} onChange={value => { setProblem(""); setDays(value) }} />
    <div role="radiogroup" aria-label="Access code" className="flex flex-wrap gap-x-4">
      {ways.map(([value, label]) => <label key={value} className="flex items-center gap-1.5 text-xs coarse:min-h-[44px]"><input type="radio" name={`code-${client.id}`} className="accent-primary" checked={way === value} onChange={() => { setProblem(""); setWay(value) }} />{label}</label>)}
    </div>
    {way === "new" && <AccessCode label="New access code" value={code} onChange={value => { setProblem(""); setCode(value) }} />}
    {(problem || renew.error) && <p role="alert" className="text-xs text-destructive">{problem || clientLinkMessage(renew.error)}</p>}
    <div className="flex justify-end gap-2">
      <Button type="button" size="sm" variant="ghost" className="coarse:min-h-[44px]" onClick={onCancel}>Cancel</Button>
      <Button type="submit" size="sm" className="coarse:min-h-[44px]" disabled={renew.isPending}>{renew.isPending ? "Sending…" : mail ? "Send new link" : "Make new link"}</Button>
    </div>
  </form>
}
