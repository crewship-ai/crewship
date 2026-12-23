"use client"

import { useState, type FormEvent } from "react"
import { useMutation } from "@tanstack/react-query"
import { Plus, X } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { addPeople, linksMessage, type AppPlace, type IssuedLink } from "@/lib/pages/client-links"
import { IssuedLinks } from "./issued-links"
import { AccessCode, codeProblem, daysProblem, ExpiresIn } from "./link-terms"

const AT_ONCE = 20
const EMPTY = { email: "", name: "" }

export function AddClients({ at, ready, mail, onChanged }: { at: AppPlace; ready: boolean; mail: boolean; onChanged: () => void }) {
  const [rows, setRows] = useState([EMPTY])
  const [days, setDays] = useState("30")
  const [code, setCode] = useState("")
  const [problem, setProblem] = useState("")
  const [issued, setIssued] = useState<IssuedLink[]>()
  const add = useMutation({
    mutationFn: (people: { email: string; name: string }[]) => addPeople(at, people, { expires_in_days: Number(days), code, send_email: mail }),
    onSuccess: ({ links }) => { setIssued(links); setRows([EMPTY]); setCode(""); onChanged() },
  })
  if (issued) return <IssuedLinks links={issued} onClose={() => setIssued(undefined)} />
  if (!ready) return <p className="text-xs text-muted-foreground">You can send links once you have approved what clients see.</p>

  const change = (index: number, next: Partial<typeof EMPTY>) => { setProblem(""); add.reset(); setRows(rows.map((row, at) => at === index ? { ...row, ...next } : row)) }
  const submit = (event: FormEvent) => {
    event.preventDefault()
    if (add.isPending) return
    const people = rows.map(row => ({ email: row.email.trim(), name: row.name.trim() })).filter(row => row.email || row.name)
    const wrong = !people.length || people.some(person => !/^[^\s@]+@[^\s@]+$/.test(person.email)) ? "Enter an e-mail address for each client." : daysProblem(days) || codeProblem(code)
    setProblem(wrong)
    if (!wrong) add.mutate(people)
  }
  return <form noValidate aria-label="Add clients" className="grid gap-2" onSubmit={submit}>
    <h4 className="text-xs font-semibold text-muted-foreground">Add clients</h4>
    {rows.map((row, index) => <div key={index} className="flex flex-wrap items-center gap-2">
      <Input type="email" aria-label={`E-mail of client ${index + 1}`} placeholder="jana@example.com" autoComplete="off" value={row.email} onChange={event => change(index, { email: event.target.value })} className="h-8 min-w-0 flex-[2_1_10rem]" />
      <Input aria-label={`Name of client ${index + 1}`} placeholder="Name" autoComplete="off" maxLength={80} value={row.name} onChange={event => change(index, { name: event.target.value })} className="h-8 min-w-0 flex-[1_1_7rem]" />
      {rows.length > 1 && <Button type="button" size="icon" variant="ghost" aria-label={`Remove client ${index + 1}`} onClick={() => setRows(rows.filter((_, at) => at !== index))}><X aria-hidden className="size-4" /></Button>}
    </div>)}
    {rows.length < AT_ONCE && <Button type="button" size="sm" variant="ghost" className="justify-self-start coarse:min-h-[44px]" onClick={() => setRows([...rows, EMPTY])}><Plus aria-hidden className="size-4" />Another client</Button>}
    <ExpiresIn value={days} onChange={value => { setProblem(""); setDays(value) }} />
    <AccessCode label="Access code (optional)" value={code} onChange={value => { setProblem(""); setCode(value) }} />
    {!mail && <p className="text-xs text-muted-foreground">This server can’t send e-mail. You get the links here and send them yourself.</p>}
    {(problem || add.error) && <p role="alert" className="text-xs text-destructive">{problem || linksMessage(add.error, "No link was made.")}</p>}
    <Button type="submit" size="sm" className="justify-self-end coarse:min-h-[44px]" disabled={add.isPending}>{add.isPending ? "Sending…" : mail ? "Send links" : "Make links"}</Button>
  </form>
}
