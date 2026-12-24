"use client"

import { useRef, useState, type FormEvent } from "react"
import { useMutation, useQuery } from "@tanstack/react-query"
import { Button } from "@/components/ui/button"
import { Textarea } from "@/components/ui/textarea"
import { useSessionSafe } from "@/hooks/use-auth"
import { linksMessage, messageKey, readSent, readThread, writeToClient, type AppPlace, type ClientPerson } from "@/lib/pages/client-links"

const moment = new Intl.DateTimeFormat("en", { dateStyle: "medium", timeStyle: "short" })
const at = (value: string) => moment.format(new Date(value))
const written = (value: unknown) => typeof value === "boolean" ? value ? "Yes" : "No" : value === undefined || value === null ? "—" : String(value)

/** What one client sent, with the questions as they were then, and the messages with them. */
export function ClientReplies({ at: place, client, admin }: { at: AppPlace; client: ClientPerson; admin: boolean }) {
  const user = useSessionSafe()?.data?.user?.id ?? ""
  // An administrator's read is recorded, so it is made only when asked for.
  const [wanted, setWanted] = useState(!admin)
  const { data, error, isPending, refetch } = useQuery({
    queryKey: ["artifact-client-replies", user, place.workspaceId, place.slug, client.id], enabled: wanted, retry: false, gcTime: 0, refetchOnWindowFocus: false, refetchInterval: admin ? false : 30_000,
    queryFn: async ({ signal }) => { const [{ answers }, { messages }] = await Promise.all([readSent(place, client.id, signal), readThread(place, client.id, signal)]); return { answers, messages } },
  })
  if (!wanted) return <div className="flex flex-wrap items-center gap-2 rounded-md border p-2 text-xs"><p className="min-w-0 flex-1">You open this as an administrator. It is recorded.</p><Button type="button" size="sm" variant="secondary" onClick={() => setWanted(true)}>Show</Button></div>
  if (error && !data) return <p role="alert" className="text-xs text-destructive">{linksMessage(error, "This could not be loaded.")}</p>
  if (isPending) return <p role="status" className="text-xs text-muted-foreground">Loading…</p>
  return <div className="grid gap-3 rounded-md border p-2 text-xs">
    {data.answers.length === 0 && <p className="text-muted-foreground">No answers sent yet.</p>}
    {data.answers.map(({ form, sent }) => <section key={form} aria-label={`Answers: ${form}`} className="grid gap-1">
      <p className="text-muted-foreground">Answers sent {at(sent.sent_at)} · version {sent.version}</p>
      <dl className="grid gap-1.5">{sent.questions.map(question => <div key={question.name}>
        <dt className="text-muted-foreground">{question.label}</dt><dd className="whitespace-pre-wrap break-words">{written(sent.values[question.name])}</dd>
      </div>)}</dl>
    </section>)}
    <section aria-label={`Messages with ${client.name}`} className="grid gap-2 border-t pt-2">
      {data.messages.length === 0 ? <p className="text-muted-foreground">No messages yet.</p> : <ul className="grid max-h-60 gap-2 overflow-auto">{data.messages.map(message => <li key={message.id}>
        <p className="text-micro text-muted-foreground">{message.author_name} · {at(message.created_at)}</p><p className="whitespace-pre-wrap break-words">{message.body}</p>
      </li>)}</ul>}
      {!admin && <Reply place={place} client={client} onSent={() => void refetch()} />}
    </section>
  </div>
}

function Reply({ place, client, onSent }: { place: AppPlace; client: ClientPerson; onSent: () => void }) {
  const [text, setText] = useState("")
  // The same text sent again is the same message, should the first reply have been lost.
  const last = useRef({ key: "", body: "" })
  const send = useMutation({ mutationFn: (body: string) => {
    if (last.current.body !== body) last.current = { key: messageKey(), body }
    return writeToClient(place, client.id, body, last.current.key)
  }, onSuccess: () => { last.current = { key: "", body: "" }; setText(""); onSent() } })
  const body = text.trim(), long = [...body].length > 2000
  const submit = (event: FormEvent) => { event.preventDefault(); if (body && !long && !send.isPending) send.mutate(body) }
  return <form className="grid gap-2" onSubmit={submit}>
    <Textarea aria-label={`Message to ${client.name}`} placeholder="Write a message" rows={2} value={text} disabled={send.isPending} onChange={event => { send.reset(); setText(event.target.value) }} />
    <p className="text-micro text-muted-foreground">Your client sees your name and this message when they open the App. No e-mail is sent.</p>
    {(long || send.error) && <p role="alert" className="text-destructive">{long ? "A message can have at most 2,000 characters." : linksMessage(send.error, "Not sent.")}</p>}
    <Button type="submit" size="sm" className="justify-self-end coarse:min-h-[44px]" disabled={!body || long || send.isPending}>{send.isPending ? "Sending…" : "Send"}</Button>
  </form>
}
