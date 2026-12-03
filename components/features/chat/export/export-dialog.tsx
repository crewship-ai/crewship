"use client"

import { useState } from "react"
import { useHotkeys } from "react-hotkeys-hook"
import { Download, FileText, Copy } from "lucide-react"
import { toast } from "@/lib/toast"

import { Button } from "@/components/ui/button"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog"
import type { ChatTurn } from "@/hooks/use-chat"
import { chatTurnStatusNote } from "@/lib/chat-turn-status"
import { stepPhrase } from "@/lib/chat-activity"
import { splitAttachmentBlock } from "@/lib/attachment-message"

interface ExportDialogProps {
  turns: ChatTurn[]
  agentName?: string
  /** The chat's own title (renamed or first message); the export's heading and file name. */
  title?: string | null
  /** Controlled open state. The dialog owned its own until the slash
   *  palette's /export needed a way in — the palette can't press ⌘E, so
   *  ChatPanel holds the state and both entry points write to it. Omit
   *  both props to keep the hotkey-only behaviour. */
  open?: boolean
  onOpenChange?: (open: boolean) => void
}

// Completed content/parts match CLI Markdown. Local Stop and canonical terminal
// notes additionally describe browser turn state unavailable in persisted CLI messages.
// A person's message is exported as they wrote it: the attachment block the agent
// reads (paths under attachments/) becomes the file names. Quoted lines (thinking,
// steps) stand apart from the text around them, so Markdown's lazy continuation
// never pulls the answer into the quote.
export function turnsToMarkdown(turns: ChatTurn[], agentName?: string, title?: string | null): string {
  const ts = new Date().toISOString()
  const heading = title?.trim() || (agentName ? `Conversation with ${agentName}` : "Conversation")
  const out: string[] = [`# ${heading}`, `Exported ${ts}`, ""]
  for (const turn of turns) {
    if (turn.role === "user") {
      out.push(`## You`)
      const { text, files } = splitAttachmentBlock(turn.parts.find((p) => p.type === "text")?.content ?? "")
      if (text) out.push(text)
      if (files.length > 0) {
        if (text) out.push("")
        out.push(`_Attached: ${files.map((file) => file.name).join(", ")}_`)
      }
      out.push("")
    } else if (turn.role === "assistant") {
      out.push(`## ${agentName ?? "Assistant"}`)
      let previous: "text" | "quote" | null = null
      const block = (kind: "text" | "quote", line: string) => {
        if (previous === "quote") out.push(kind === "quote" ? ">" : "")
        else if (previous === "text" && kind === "quote") out.push("")
        out.push(line)
        previous = kind
      }
      for (const p of turn.parts) {
        if (p.type === "text") block("text", p.content)
        else if (p.type === "thinking") block("quote", `> _Thinking:_ ${p.content}`)
        else if (p.type === "tool_call") block("quote", `> _Step:_ ${stepPhrase({ call: p }, "done")}`)
      }
      const note = chatTurnStatusNote(turn)
      if (note) block("text", note)
      out.push("")
    }
  }
  return out.join("\n")
}

/** A file name from the chat's title: letters, digits and dashes, never empty. */
export function exportFileName(title: string | null | undefined, agentName: string | undefined, now: number): string {
  const base = (title?.trim() || agentName || "conversation").normalize("NFKD").replace(/[\u0300-\u036f]/g, "")
    .replace(/[^A-Za-z0-9]+/g, "-").replace(/^-+|-+$/g, "").slice(0, 60) || "conversation"
  return `${base}-${now}.md`
}

export function ExportDialog({ turns, agentName, title, open: openProp, onOpenChange }: ExportDialogProps) {
  const [internalOpen, setInternalOpen] = useState(false)
  const open = openProp ?? internalOpen
  const setOpen = (next: boolean) => {
    if (openProp === undefined) setInternalOpen(next)
    onOpenChange?.(next)
  }

  useHotkeys(
    "mod+e",
    (e) => {
      e.preventDefault()
      setOpen(true)
    },
    { enableOnFormTags: true, enableOnContentEditable: true },
  )

  const handleDownload = () => {
    const md = turnsToMarkdown(turns, agentName, title)
    const blob = new Blob([md], { type: "text/markdown" })
    const url = URL.createObjectURL(blob)
    const a = document.createElement("a")
    a.href = url
    a.download = exportFileName(title, agentName, Date.now())
    document.body.appendChild(a)
    a.click()
    document.body.removeChild(a)
    URL.revokeObjectURL(url)
    setOpen(false)
    toast.success("Exported as Markdown")
  }

  const handleCopy = async () => {
    const md = turnsToMarkdown(turns, agentName, title)
    try {
      await navigator.clipboard.writeText(md)
      toast.success("Copied to clipboard")
      setOpen(false)
    } catch {
      toast.error("Failed to copy")
    }
  }

  return (
    <Dialog open={open} onOpenChange={setOpen}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>Export conversation</DialogTitle>
          <DialogDescription>
            Save or share this chat. {turns.length} turn{turns.length !== 1 ? "s" : ""} in transcript.
          </DialogDescription>
        </DialogHeader>
        <div className="grid gap-2">
          <Button variant="outline" onClick={handleDownload} className="justify-start gap-2">
            <Download className="h-4 w-4" />
            Download as Markdown
          </Button>
          <Button variant="outline" onClick={handleCopy} className="justify-start gap-2">
            <Copy className="h-4 w-4" />
            Copy to clipboard
          </Button>
          <Button variant="outline" disabled className="justify-start gap-2 opacity-60">
            <FileText className="h-4 w-4" />
            Download as PDF (coming soon)
          </Button>
        </div>
        <DialogFooter>
          <Button variant="ghost" onClick={() => setOpen(false)}>Cancel</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
