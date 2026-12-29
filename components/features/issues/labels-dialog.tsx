"use client"

import { useEffect, useRef, useState } from "react"
import { Check, Pencil, Plus, Trash2, X } from "lucide-react"
import { Spinner } from "@/components/ui/spinner"
import {
  CreateSurface,
  CreateSurfaceBody,
  CreateSurfaceFooter,
  CreateSurfaceHeader,
} from "@/components/layout/create-surface"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { changedSince, rebase } from "@/hooks/use-late-edits"
import { cn } from "@/lib/utils"
import { isImeComposing } from "@/lib/ime"
import { LABEL_PRESET_COLORS } from "@/lib/colors"
import { apiFetch } from "@/lib/api-fetch"
import { toast } from "@/lib/toast"
import type { IssueLabel } from "@/lib/types/mission"

interface LabelsDialogProps {
  open: boolean
  onOpenChange: (open: boolean) => void
  labels: IssueLabel[]
  workspaceId: string
  onLabelsChanged: () => void
}

// Inline styles are used for color swatches and label dots because label colors
// are stored as hex values in the database. Arbitrary hex colors from user-defined
// labels cannot be reliably mapped to Tailwind utility classes.
const PRESET_COLORS = LABEL_PRESET_COLORS

export function LabelsDialog({
  open,
  onOpenChange,
  labels,
  workspaceId,
  onLabelsChanged,
}: LabelsDialogProps) {
  const [newName, setNewName] = useState("")
  const [newColor, setNewColor] = useState<string>(PRESET_COLORS[4].value)
  const [newGroup, setNewGroup] = useState("")
  const [creating, setCreating] = useState(false)

  const [editingId, setEditingId] = useState<string | null>(null)
  const [editName, setEditName] = useState("")
  const [editColor, setEditColor] = useState("")
  const [saving, setSaving] = useState(false)
  // The label as the server is known to hold it: only what differs is sent.
  const edit = { name: editName, color: editColor }
  const now = useRef({ id: editingId, edit })
  now.current = { id: editingId, edit }
  const base = useRef(edit)
  const listed = labels.find((l) => l.id === editingId)
  useEffect(() => {
    if (!listed) return
    const next = { name: listed.name, color: listed.color }
    const merged = rebase(base.current, now.current.edit, next)
    base.current = next
    setEditName(merged.name)
    setEditColor(merged.color)
  }, [listed?.id, listed?.name, listed?.color]) // eslint-disable-line react-hooks/exhaustive-deps

  const [deletingId, setDeletingId] = useState<string | null>(null)
  const [confirmDeleteId, setConfirmDeleteId] = useState<string | null>(null)

  async function handleCreate() {
    if (creating) return
    if (!newName.trim()) {
      toast.error("Label name is required")
      return
    }
    setCreating(true)
    try {
      const res = await apiFetch(
        `/api/v1/labels?workspace_id=${encodeURIComponent(workspaceId)}`,
        {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({
            name: newName.trim(),
            color: newColor,
            label_group: newGroup.trim() || undefined,
          }),
        },
      )
      if (!res.ok) {
        const body = await res.json().catch(() => null)
        toast.error(body?.detail ?? "Failed to create label")
        return
      }
      toast.success("Label created")
      // The next label may already be typed: clear only what this one carried.
      setNewName((now) => (now === newName ? "" : now))
      setNewGroup((now) => (now === newGroup ? "" : now))
      onLabelsChanged()
    } catch (err) {
      console.error("Failed to create label:", err)
      toast.error("Failed to create label")
    } finally {
      setCreating(false)
    }
  }

  async function handleUpdate(id: string) {
    if (saving) return
    if (!editName.trim()) {
      toast.error("Label name is required")
      return
    }
    const before = base.current
    const sent = { ...edit, name: editName.trim() }
    const body = Object.fromEntries(changedSince(before, sent).map((k) => [k, sent[k]]))
    if (Object.keys(body).length === 0) return setEditingId(null)
    setSaving(true)
    try {
      const res = await apiFetch(
        `/api/v1/labels/${encodeURIComponent(id)}?workspace_id=${encodeURIComponent(workspaceId)}`,
        {
          method: "PATCH",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify(body),
        },
      )
      if (!res.ok) {
        const body = await res.json().catch(() => null)
        toast.error(body?.detail ?? "Failed to update label")
        return
      }
      toast.success("Label updated")
      // Typed on, or already on another label: that edit stays open.
      if (now.current.id === id) {
        base.current = rebase(before, base.current, sent)
        const left = { ...now.current.edit, name: now.current.edit.name.trim() }
        if (changedSince(base.current, left).length === 0) setEditingId(null)
      }
      onLabelsChanged()
    } catch (err) {
      console.error("Failed to update label:", err)
      toast.error("Failed to update label")
    } finally {
      setSaving(false)
    }
  }

  async function handleDelete(id: string) {
    if (deletingId === id) return
    setDeletingId(id)
    try {
      const res = await apiFetch(
        `/api/v1/labels/${encodeURIComponent(id)}?workspace_id=${encodeURIComponent(workspaceId)}`,
        {
          method: "DELETE",
        },
      )
      if (!res.ok) {
        const body = await res.json().catch(() => null)
        toast.error(body?.detail ?? "Failed to delete label")
        return
      }
      toast.success("Label deleted")
      setConfirmDeleteId(null)
      onLabelsChanged()
    } catch (err) {
      console.error("Failed to delete label:", err)
      toast.error("Failed to delete label")
    } finally {
      setDeletingId(null)
    }
  }

  function startEdit(label: IssueLabel) {
    setEditingId(label.id)
    setEditName(label.name)
    setEditColor(label.color)
    base.current = { name: label.name, color: label.color }
  }

  return (
    <CreateSurface open={open} onOpenChange={onOpenChange} size="sm">
      <CreateSurfaceHeader concept="issues" title="Manage Labels" onClose={() => onOpenChange(false)} />
      <CreateSurfaceBody className="space-y-4">
        {/* Create form */}
        <div className="space-y-3 border-b border-border pb-4">
          <div className="flex items-center gap-2">
            <Input
              placeholder="Label name"
              value={newName}
              onChange={(e) => setNewName(e.target.value)}
              className="h-8 text-sm flex-1"
              onKeyDown={(e) => {
                // Enter confirms an IME candidate before it means "create".
                if (isImeComposing(e)) return
                if (e.key === "Enter") void handleCreate()
              }}
            />
            <Input
              placeholder="Group (optional)"
              value={newGroup}
              onChange={(e) => setNewGroup(e.target.value)}
              className="h-8 text-sm w-[120px]"
            />
          </div>
          <div className="flex items-center justify-between">
            <div className="flex items-center gap-1">
              {PRESET_COLORS.map((color) => (
                <button
                  key={color.value}
                  type="button"
                  className={cn(
                    "h-6 w-6 rounded-full border-2 transition-all",
                    newColor === color.value
                      ? "border-foreground scale-110"
                      : "border-transparent hover:border-muted-foreground/40",
                  )}
                  style={{ backgroundColor: color.value }}
                  onClick={() => setNewColor(color.value)}
                  title={color.name}
                  aria-label={`Select ${color.name} color`}
                />
              ))}
            </div>
            <Button
              size="sm"
              className="h-7 text-xs gap-1"
              onClick={handleCreate}
              disabled={creating || !newName.trim()}
            >
              {creating ? (
                <Spinner className="h-3 w-3" />
              ) : (
                <Plus className="h-3 w-3" />
              )}
              Add
            </Button>
          </div>
        </div>

        {/* Labels list */}
        <div className="max-h-[320px] overflow-y-auto space-y-1">
          {labels.length === 0 && (
            <p className="text-sm text-muted-foreground py-4 text-center">
              No labels yet. Create one above.
            </p>
          )}
          {labels.map((label) => (
            <div
              key={label.id}
              className="flex items-center gap-2 rounded-md px-2 py-1.5 hover:bg-accent/50 group"
            >
              {editingId === label.id ? (
                <>
                  <div className="flex items-center gap-1 flex-1">
                    <div className="flex items-center gap-1 shrink-0">
                      {PRESET_COLORS.map((color) => (
                        <button
                          key={color.value}
                          type="button"
                          className={cn(
                            "h-4 w-4 rounded-full border transition-all",
                            editColor === color.value
                              ? "border-foreground"
                              : "border-transparent",
                          )}
                          style={{ backgroundColor: color.value }}
                          onClick={() => setEditColor(color.value)}
                          title={color.name}
                          aria-label={`Select ${color.name} color`}
                        />
                      ))}
                    </div>
                    <Input
                      value={editName}
                      onChange={(e) => setEditName(e.target.value)}
                      className="h-7 text-xs flex-1 ml-1"
                      autoFocus
                      onKeyDown={(e) => {
                        // Enter confirms an IME candidate before it means
                        // "rename"; Escape cancels the candidate, not the
                        // edit.
                        if (isImeComposing(e)) return
                        if (e.key === "Enter") void handleUpdate(label.id)
                        if (e.key === "Escape") setEditingId(null)
                      }}
                    />
                  </div>
                  <Button
                    size="icon"
                    variant="ghost"
                    className="h-6 w-6 shrink-0"
                    onClick={() => handleUpdate(label.id)}
                    disabled={saving}
                    aria-label="Save changes"
                  >
                    {saving ? (
                      <Spinner className="h-3 w-3" />
                    ) : (
                      <Check className="h-3 w-3" />
                    )}
                  </Button>
                  <Button
                    size="icon"
                    variant="ghost"
                    className="h-6 w-6 shrink-0"
                    onClick={() => setEditingId(null)}
                    aria-label="Cancel editing"
                  >
                    <X className="h-3 w-3" />
                  </Button>
                </>
              ) : (
                <>
                  <span
                    className="h-3 w-3 rounded-full shrink-0"
                    style={{ backgroundColor: label.color }}
                  />
                  <span
                    className="text-sm flex-1 cursor-pointer hover:underline"
                    role="button"
                    tabIndex={0}
                    onClick={() => startEdit(label)}
                    onKeyDown={(e) => {
                      if (e.key === "Enter" || e.key === " ") {
                        e.preventDefault()
                        startEdit(label)
                      }
                    }}
                  >
                    {label.name}
                  </span>
                  {label.label_group && (
                    <span className="text-[10px] text-muted-foreground bg-muted px-1.5 py-0.5 rounded">
                      {label.label_group}
                    </span>
                  )}
                  <Button
                    size="icon"
                    variant="ghost"
                    className="h-6 w-6 shrink-0 opacity-0 group-hover:opacity-100 coarse:opacity-100 focus-visible:opacity-100"
                    onClick={() => startEdit(label)}
                    aria-label={`Edit ${label.name}`}
                  >
                    <Pencil className="h-3 w-3" />
                  </Button>
                  {confirmDeleteId === label.id ? (
                    <div className="flex items-center gap-1">
                      <Button
                        size="sm"
                        variant="destructive"
                        className="h-6 text-[10px] px-2"
                        onClick={() => handleDelete(label.id)}
                        disabled={deletingId === label.id}
                        aria-label={`Confirm delete ${label.name}`}
                      >
                        {deletingId === label.id ? (
                          <Spinner className="h-3 w-3" />
                        ) : (
                          "Delete"
                        )}
                      </Button>
                      <Button
                        size="icon"
                        variant="ghost"
                        className="h-6 w-6"
                        onClick={() => setConfirmDeleteId(null)}
                        aria-label="Cancel delete"
                      >
                        <X className="h-3 w-3" />
                      </Button>
                    </div>
                  ) : (
                    <Button
                      size="icon"
                      variant="ghost"
                      className="h-6 w-6 shrink-0 opacity-0 group-hover:opacity-100 coarse:opacity-100 focus-visible:opacity-100 text-muted-foreground hover:text-destructive"
                      onClick={() => setConfirmDeleteId(label.id)}
                      aria-label={`Delete ${label.name}`}
                    >
                      <Trash2 className="h-3 w-3" />
                    </Button>
                  )}
                </>
              )}
            </div>
          ))}
        </div>
      </CreateSurfaceBody>
      {/* Every change above saves as it is made, so the only way out is Done —
          there is no draft for a primary to commit. */}
      <CreateSurfaceFooter hint={null} onCancel={() => onOpenChange(false)} cancelLabel="Done" />
    </CreateSurface>
  )
}
