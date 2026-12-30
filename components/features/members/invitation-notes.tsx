"use client"

import { useEffect, useState } from "react"

import { apiFetch } from "@/lib/api-fetch"

/** A link for another person that starts with plain http. This computer's own
 *  addresses are left out: such a link is for trying the server out. */
export function plainHttpLink(link: string): boolean {
  try {
    const { protocol, hostname } = new URL(link)
    return protocol === "http:" && hostname !== "localhost" && hostname !== "[::1]" && !hostname.startsWith("127.")
  } catch {
    return false
  }
}

/** Under a link that starts with http: what that means and who changes it.
 *  The link itself stays as the server made it. */
export function HttpLinkNote({ link }: { link: string }) {
  if (!plainHttpLink(link)) return null
  return (
    <p data-slot="http-link-note" className="w-full text-label text-muted-foreground">
      This link starts with http, so what the person types there is not encrypted. If this server also has an https
      address, its administrator can set it as <code className="font-mono">CREWSHIP_PUBLIC_URL</code>. New links then use it.
    </p>
  )
}

/** Where an invitation goes next, in the words of the person who sent it. */
export function invitationNextStep(delivery: unknown, contacts: unknown): string {
  if (delivery === "email") return "The invitation is on its way to that address. Only the person who reads it there can accept."
  const names = Array.isArray(contacts) ? contacts.filter((c): c is string => typeof c === "string") : []
  return `This server sends no email. Ask ${names.length ? names.join(" or ") : "an instance administrator"} to check the person and approve the invitation in Admin, People & workspaces.`
}

/** Under the Guest choice: with sign-up closed the invitation alone does not
 *  bring in somebody who has no account. Silent until the server says so. */
export function GuestSignupNote() {
  const [closed, setClosed] = useState(false)
  useEffect(() => {
    const controller = new AbortController()
    void Promise.resolve(apiFetch("/api/v1/system/setup-status", { signal: controller.signal }))
      .then((r) => (r?.ok ? r.json() : null))
      .then((d: { allow_signup?: boolean } | null) => { if (!controller.signal.aborted) setClosed(d?.allow_signup === false) })
      .catch(() => {})
    return () => controller.abort()
  }, [])
  if (!closed) return null
  return (
    <p role="status" className="rounded-lg border border-warn/40 bg-warn/[0.07] px-3 py-2 text-label">
      Sign-up is closed on this server, so a person without an account can’t create one from the invitation. A server
      administrator has to create their account first.
    </p>
  )
}
