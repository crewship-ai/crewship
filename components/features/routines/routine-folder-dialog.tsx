"use client"

import * as React from "react"

import { useLateEdits } from "@/hooks/use-late-edits"
import { UnconfirmedWrite } from "@/lib/uncertain-write"
import { Input } from "@/components/ui/input"
import {
  CREATE_SURFACE_INPUT,
  CreateSurface,
  CreateSurfaceBody,
  CreateSurfaceField,
  CreateSurfaceFooter,
  CreateSurfaceHeader,
  CreateSurfaceRefusal,
} from "@/components/layout/create-surface"

// New folder (ODCH-RT-01): a name. A folder only groups routines in the
// panel; a refusal (a name already taken) is shown in the dialog in the
// server's words and keeps what was typed. The same dialog renames a folder
// and makes a subfolder from the folder's menu (#3768): it then opens with
// the current name, or says which folder the new one goes in.
export function RoutineFolderDialog({
  open,
  onOpenChange,
  onCreate,
  title = "New folder",
  description = "A folder groups routines in the panel. A routine is in at most one folder.",
  context,
  initialName = "",
  primaryLabel = "Create folder",
}: {
  open: boolean
  onOpenChange: (open: boolean) => void
  /** Resolves to a refusal message, or once the folder is saved to its id (null
   *  when it has no new one). `madeId` is the folder an earlier save of this
   *  dialog made: rename that one instead of creating another. */
  onCreate: (name: string, madeId?: string) => Promise<string | { id: string } | null>
  title?: string
  description?: string
  /** The folder this is about, shown above the title. */
  context?: string
  /** What the field opens with: the folder's name when renaming. */
  initialName?: string
  primaryLabel?: string
}) {
  const [name, setName] = React.useState("")
  const [refusal, setRefusal] = React.useState<string | null>(null)
  const [busy, setBusy] = React.useState(false)
  const nameId = React.useId()
  const [madeId, setMadeId] = React.useState<string | null>(null)
  // What the server has: the name the dialog opened with, then what was saved.
  const [saved, setSaved] = React.useState("")
  const [late, setLate] = React.useState(false)
  const [unsure, setUnsure] = React.useState(false)
  // The new folder may exist, nobody knows: creating again is off.
  const [unseen, setUnseen] = React.useState<string | null>(null)
  const trimmed = name.trim()
  const { sending, settled, edited } = useLateEdits({ name: trimmed })
  // Counts openings, so a save that lands after a close leaves the next one alone.
  const opening = React.useRef(0)
  // Only an opening fills the field: a rename changes initialName while the
  // dialog may still hold a newer one.
  const initial = React.useRef(initialName)
  initial.current = initialName
  React.useEffect(() => {
    opening.current++
    if (open) {
      setName(initial.current)
      setSaved(initial.current.trim())
      setMadeId(null)
      setLate(false)
      setUnsure(false)
      setUnseen(null)
      setRefusal(null)
      settled()
    }
  }, [open, settled])
  // Renaming to the same name is nothing to save.
  const unchanged = !unsure && saved !== "" && trimmed === saved
  const submit = async () => {
    if (!trimmed || unchanged || busy || unseen) return
    const { changed } = sending()
    const opened = opening.current
    setBusy(true)
    setRefusal(null)
    try {
      const result = await (madeId ? onCreate(trimmed, madeId) : onCreate(trimmed))
      if (opening.current !== opened) return
      if (typeof result === "string") {
        // The answer may only have been lost, so the old name is worth sending too.
        setUnsure(true)
        setRefusal(result)
        return
      }
      settled()
      if (changed().length === 0) {
        onOpenChange(false)
        return
      }
      setSaved(trimmed)
      setUnsure(false)
      if (result) setMadeId(result.id)
      setLate(true)
    } catch (e) {
      if (!(e instanceof UnconfirmedWrite)) throw e
      if (opening.current === opened) setUnseen(e.message)
    } finally {
      setBusy(false)
    }
  }
  return (
    <CreateSurface open={open} onOpenChange={onOpenChange} size="sm" dirty={edited || trimmed !== saved} onSubmit={() => void submit()}>
      <CreateSurfaceHeader
        concept="routines"
        context={context}
        title={title}
        description={description}
        onClose={() => onOpenChange(false)}
      />
      <CreateSurfaceBody>
        <CreateSurfaceField label="Name" htmlFor={nameId} required>
          <Input
            id={nameId}
            className={CREATE_SURFACE_INPUT}
            value={name}
            maxLength={80}
            autoFocus
            onChange={(e) => {
              setName(e.target.value)
              if (refusal) setRefusal(null)
            }}
          />
        </CreateSurfaceField>
      </CreateSurfaceBody>
      <CreateSurfaceRefusal message={unseen ?? refusal} onDismiss={() => setRefusal(null)} />
      <CreateSurfaceFooter
        hint={late ? "Saved. What you changed meanwhile is not saved yet." : undefined}
        onCancel={() => onOpenChange(false)}
        primaryLabel={madeId ? "Save" : primaryLabel}
        onPrimary={() => void submit()}
        primaryDisabled={!trimmed || unchanged || busy || unseen !== null}
        busy={busy}
      />
    </CreateSurface>
  )
}
