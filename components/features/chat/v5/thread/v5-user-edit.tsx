"use client"

import { useEffect, useRef, useState } from "react"
import { Pencil } from "lucide-react"
import { Button } from "@/components/ui/button"
import { cn } from "@/lib/utils"

/**
 * V9: the person's last message can be edited in place. The pencil shows on
 * hover or keyboard focus (always on a touch screen); the box replaces the
 * bubble with Save and Cancel. Save sends the new text through ChatPanel's
 * edit (the edit-last route); the thread shows the edit once the server
 * accepts it, and a refusal comes back as the server's message with the
 * history reloaded. Older messages get no pencil.
 */
export function V5EditButton({ onClick }: { onClick: () => void }) {
  return (
    <Button
      type="button"
      variant="ghost"
      size="icon-sm"
      aria-label="Edit message"
      title="Edit message"
      data-testid="v5-edit-message"
      onClick={onClick}
      className={cn(
        "text-muted-foreground coarse:size-[44px]",
        "opacity-0 group-hover/user:opacity-100 group-focus-within/user:opacity-100 focus-visible:opacity-100 coarse:opacity-100",
        "motion-safe:transition-opacity",
      )}
    >
      <Pencil className="size-3.5" aria-hidden="true" />
    </Button>
  )
}

export function V5EditBox({ initial, onSave, onCancel }: { initial: string; onSave: (text: string) => void; onCancel: () => void }) {
  const [text, setText] = useState(initial)
  const ref = useRef<HTMLTextAreaElement>(null)
  useEffect(() => {
    const box = ref.current
    if (!box) return
    box.focus()
    box.setSelectionRange(box.value.length, box.value.length)
  }, [])
  const changed = text.trim() !== "" && text.trim() !== initial.trim()
  const save = () => { if (changed) onSave(text.trim()) }
  return (
    <div data-testid="v5-edit-box" className="flex w-full max-w-[85%] flex-col gap-2 rounded-[var(--bubble-radius)] border border-border bg-background p-2 focus-within:ring-2 focus-within:ring-ring">
      <textarea
        ref={ref}
        aria-label="Edited message"
        value={text}
        rows={Math.min(8, Math.max(2, text.split("\n").length))}
        onChange={(e) => setText(e.target.value)}
        onKeyDown={(e) => {
          if (e.key === "Escape") { e.preventDefault(); onCancel() }
          else if (e.key === "Enter" && (e.metaKey || e.ctrlKey)) { e.preventDefault(); save() }
        }}
        className="w-full resize-none bg-transparent px-2 py-1.5 text-body text-foreground outline-none"
      />
      <div className="flex justify-end gap-2">
        <Button type="button" variant="ghost" size="sm" className="coarse:min-h-[44px]" onClick={onCancel}>Cancel</Button>
        <Button type="button" size="sm" className="coarse:min-h-[44px]" disabled={!changed} onClick={save}>Save</Button>
      </div>
    </div>
  )
}
