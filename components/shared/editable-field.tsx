"use client"

import { useEffect, useRef, useState } from "react"
import { Check, ChevronDown, Pencil } from "lucide-react"
import { uncertainWrite } from "@/lib/uncertain-write"
import { cn } from "@/lib/utils"

export interface EditableFieldProps {
  /** Current value as displayed when not editing. */
  value: string | null | undefined
  /** Called on commit (blur for text, change for select). Throw to surface an error. */
  onSave: (next: string) => void | Promise<void>
  /** Optional select options. When provided, renders a dropdown instead of a text input. */
  options?: ReadonlyArray<{ value: string; label: string }>
  /**
   * Accessible name for the underlying control (select / text input).
   * The visible row label lives in the parent (PropertyRow etc.), so the
   * control itself has no associated <label> — without this, axe flags
   * select-name / label violations.
   */
  ariaLabel: string
  /** Placeholder rendered when value is empty. */
  placeholder?: string
  /** Render value as monospace code (e.g. for slugs). */
  mono?: boolean
  /** Disable editing affordances entirely. */
  readOnly?: boolean
  /** Optional className for the outer container. */
  className?: string
  /** Optional formatter for the displayed value. */
  format?: (v: string) => React.ReactNode
}

/**
 * Click-to-edit field with optimistic update + inline checkmark feedback.
 *
 * Behavior:
 * - Click row → input/select activates.
 * - Text: blur or Enter commits, Escape reverts.
 * - Select: change commits immediately.
 * - Successful save shows a green check that fades after ~800ms.
 * - On error the reason is shown and a typed text stays in the field, to be
 *   saved again or dropped with Escape. A select falls back to the old value.
 * - What is typed while a save runs stays, and is saved after it, never beside it.
 *
 * Used by Profile / Runtime sections in agent-canvas + crew-canvas.
 */
export function EditableField({
  value,
  onSave,
  options,
  ariaLabel,
  placeholder = "empty — click to add",
  mono = false,
  readOnly = false,
  className,
  format,
}: EditableFieldProps) {
  const [editing, setEditing] = useState(false)
  const [draft, setDraft] = useState(value ?? "")
  const [savedFlash, setSavedFlash] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const inputRef = useRef<HTMLInputElement | null>(null)
  // What the server has, as far as this field knows, and what the text in the
  // field started from. They part when somebody else changes the value meanwhile.
  const stored = useRef(value ?? "")
  const base = useRef(value ?? "")
  // The value the person was told somebody else set: only Enter saves over it.
  const warned = useRef<string | null>(null)
  const enter = useRef(false)
  // Counts saves, so that the server's own spelling of one is no foreign change.
  const [saves, setSaves] = useState(0)
  const seenSaves = useRef(0)
  // The text in the field, whether it holds something not sent yet (or refused),
  // and whether the last save failed or may have gone through unseen.
  const text = useRef(draft)
  const typed = useRef(false)
  const failed = useRef<"no" | "refused" | "unsure">("no")
  const saving = useRef(false)
  // The field was left again while a save ran: that text goes out after it.
  const queued = useRef<{ next: string; onSave: EditableFieldProps["onSave"] } | null>(null)

  const write = (next: string) => {
    text.current = next
    setDraft(next)
  }

  /** Keeps the text and says that somebody else changed the value. */
  const hold = () => {
    failed.current = "no"
    if (options) close()
    else warned.current = stored.current
    setError(`This was changed to “${stored.current}” meanwhile. ${options ? "Choose again to replace it." : "Press Enter to save your text instead, or Escape to keep the change."}`)
  }

  /** The one way out: nothing is sent over a change the person was not told of. */
  const send = (next: string, onSave: EditableFieldProps["onSave"], onPurpose: boolean) => {
    if (stored.current !== base.current) {
      if (next === stored.current) {
        failed.current = "no"
        base.current = stored.current
        if (!typed.current) cancel()
        return
      }
      if (!onPurpose || warned.current !== stored.current) return hold()
    }
    // A text from the queue may leave behind a newer one in the field.
    typed.current = text.current !== next
    warned.current = null
    void save(next, onSave)
  }

  // The server's value moved while a text waits in the field, unconfirmed or held.
  const catchUp = () => {
    if (stored.current === base.current || (failed.current === "no" && warned.current === null)) return
    if (inputRef.current && stored.current !== text.current) return hold()
    // It is the text itself, or nothing waits: the server's value answers it.
    failed.current = "no"
    warned.current = null
    typed.current = false
    setError(null)
    if (inputRef.current !== document.activeElement) setEditing(false)
  }

  useEffect(() => {
    stored.current = value ?? ""
    if (seenSaves.current !== saves) base.current = stored.current
    if (saving.current) return
    catchUp()
    // An open field nobody typed into follows the server.
    if (!typed.current && warned.current === null) {
      base.current = stored.current
      write(stored.current)
    }
  // Only a new value from the server is news; the rest is read as it is then.
  // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [value])
  useEffect(() => { seenSaves.current = saves }, [saves])
  useEffect(() => {
    if (editing) return
    base.current = value ?? ""
    write(value ?? "")
  }, [value, editing])

  useEffect(() => {
    if (editing && inputRef.current) inputRef.current.focus()
  }, [editing])

  const close = () => {
    typed.current = false
    warned.current = null
    setEditing(false)
  }

  const save = async (next: string, onSave: EditableFieldProps["onSave"]) => {
    saving.current = true
    setError(null)
    let problem: unknown = null
    try {
      await onSave(next)
      stored.current = base.current = next
      failed.current = "no"
      setSaves((n) => n + 1)
      setSavedFlash(true)
      setTimeout(() => setSavedFlash(false), 800)
    } catch (err) {
      problem = err ?? new Error("Could not save")
      failed.current = uncertainWrite(err) ? "unsure" : "refused"
      setError(err instanceof Error ? err.message : String(err))
    }
    saving.current = false
    const later = queued.current
    queued.current = null
    if (later && (problem || later.next !== next)) return send(later.next, later.onSave, false)
    if (problem) {
      // A typed text stays to be saved again; a choice falls back and can be made again.
      if (inputRef.current) typed.current = true
      else close()
      catchUp()
      return
    }
    // Whoever is back in the field keeps it, with what was typed meanwhile.
    if (typed.current || (inputRef.current !== null && document.activeElement === inputRef.current)) return
    close()
  }

  const cancel = () => {
    queued.current = null
    // A save nobody confirmed stays said: the server may have it.
    if (failed.current !== "unsure") {
      failed.current = "no"
      setError(null)
    }
    close()
  }

  const commit = (next: string) => {
    if (saving.current) {
      if (typed.current) queued.current = { next, onSave }
      typed.current = false
      return
    }
    // After an unseen save the old text is worth sending too: it may be gone there.
    // Otherwise it is no change, also when somebody else has changed the value.
    if (warned.current === null && (!typed.current || (next === base.current && failed.current !== "unsure"))) return cancel()
    typed.current = false
    send(next, onSave, enter.current)
  }

  const notice = error && <span role="alert" className="min-w-0 basis-full text-label text-destructive">{error}</span>

  if (options) {
    // Select variant — commits immediately on change
    return (
      <div className={cn("flex flex-wrap items-center gap-2", className)}>
        {readOnly ? (
          <span className="text-sm text-foreground/90">
            {format ? format(value ?? "") : (value ?? <em className="text-muted-foreground italic">{placeholder}</em>)}
          </span>
        ) : (
          <div className="relative inline-flex items-center">
            <select
              value={editing ? draft : value ?? ""}
              onChange={(e) => {
                write(e.target.value)
                typed.current = true
                setEditing(true)
                commit(e.target.value)
              }}
              aria-label={ariaLabel}
              className="appearance-none bg-transparent border border-transparent hover:border-foreground/10 rounded px-2 pr-6 py-0.5 text-sm text-foreground/90 cursor-pointer focus:outline-none focus:border-foreground/15"
            >
              {options.map((opt) => (
                <option key={opt.value} value={opt.value} className="bg-muted">
                  {opt.label}
                </option>
              ))}
            </select>
            <ChevronDown className="absolute right-1 h-3 w-3 text-muted-foreground pointer-events-none" />
          </div>
        )}
        {savedFlash && <Check className="h-3 w-3 text-success" />}
        {notice}
      </div>
    )
  }

  // Text variant
  return (
    <div className={cn("flex flex-wrap items-center gap-2 group", className)}>
      {editing ? (
        <input
          ref={inputRef}
          value={draft}
          onChange={(e) => {
            write(e.target.value)
            typed.current = true
          }}
          aria-label={ariaLabel}
          onBlur={() => commit(text.current)}
          onKeyDown={(e) => {
            if (e.key === "Enter") {
              e.preventDefault()
              enter.current = true
              ;(e.target as HTMLInputElement).blur()
              enter.current = false
            } else if (e.key === "Escape") {
              cancel()
            }
          }}
          className={cn(
            "flex-1 bg-transparent border border-foreground/15 rounded px-2 py-0.5 text-sm text-foreground outline-none focus:border-primary",
            mono && "font-mono",
          )}
        />
      ) : (
        <button
          type="button"
          disabled={readOnly}
          onClick={() => setEditing(true)}
          className={cn(
            "flex-1 text-left text-sm rounded px-2 py-0.5 -mx-2 transition-colors",
            !readOnly && "hover:bg-foreground/5 cursor-text",
            readOnly && "cursor-default",
          )}
        >
          {value ? (
            mono ? (
              <code className="font-mono text-foreground/90">{value}</code>
            ) : (
              <span className="text-foreground/90">{format ? format(value) : value}</span>
            )
          ) : (
            <em className="text-muted-foreground italic">{placeholder}</em>
          )}
        </button>
      )}
      {!editing && !readOnly && (
        <Pencil className="h-3 w-3 text-muted-foreground opacity-0 group-hover:opacity-100 coarse:opacity-100 transition-opacity" />
      )}
      {savedFlash && <Check className="h-3 w-3 text-success" />}
      {notice}
    </div>
  )
}
