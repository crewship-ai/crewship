"use client"

import { useState } from "react"
import { Button } from "@/components/ui/button"
import { copyToClipboard } from "@/lib/clipboard"
import { shownLink, type IssuedLink } from "@/lib/pages/client-links"

/** What happened with each new link. One that was not mailed is shown now and never again. */
export function IssuedLinks({ links, onClose }: { links: readonly IssuedLink[]; onClose: () => void }) {
  const [copied, setCopied] = useState("")
  return <div role="status" className="grid gap-2 rounded-md border p-2 text-xs">
    <ul className="grid gap-2">{links.map(({ client, email, url }) => {
      const link = url ? shownLink(url, window.location.origin) : null
      return <li key={client.id} className="grid gap-1">
        <p><span className="font-medium">{client.name}</span>: {email === "sent" ? "Sent" : email === "failed" ? "The e-mail could not be sent. Send this link yourself." : email === "not_configured" ? "This server can’t send e-mail. Send this link yourself." : "Send this link yourself."}</p>
        {link && <>
          <div className="flex min-w-0 items-center gap-2">
            <input readOnly aria-label={`Link for ${client.name}`} value={link.url} onFocus={event => event.target.select()} className="h-8 min-w-0 flex-1 rounded-md border bg-transparent px-2" />
            <Button type="button" size="sm" variant="secondary" className="coarse:min-h-[44px]" aria-label={`Copy the link for ${client.name}`} onClick={() => void copyToClipboard(link.url).then(done => setCopied(done ? client.id : ""))}>{copied === client.id ? "Copied" : "Copy"}</Button>
          </div>
          <p>Copy this link now. It won’t be shown again.</p>
          {link.warning && <p className="text-warn">{link.warning}</p>}
        </>}
      </li>
    })}</ul>
    <Button type="button" size="sm" variant="ghost" className="justify-self-end coarse:min-h-[44px]" onClick={onClose}>Done</Button>
  </div>
}
