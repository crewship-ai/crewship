"use client"

// Settling work whose outcome nobody knows (#3012).
//
// An item in needs_reconciliation holds its agent's only slot: everything the
// agent is sent waits behind it. The Work queue offers the three ways out —
// mark it failed, mark it done, or mark it failed and run its input again —
// and this dialog asks for what the server requires before it records any of
// them: that you checked the runtime has stopped, and why you decided so.
//
// Retry is two calls — resolve, then replay — so it is offered only when the
// replay can work (the payload is still kept, the workflow is not private),
// and a replay refused after the resolve says the work is now failed rather
// than leaving the dialog open over a stale generation.

import * as React from "react"
import { toast } from "@/lib/toast"

import { Checkbox } from "@/components/ui/checkbox"
import {
  CreateSurface,
  CreateSurfaceBody,
  CreateSurfaceFooter,
  CreateSurfaceHeader,
} from "@/components/layout/create-surface"
import { Textarea } from "@/components/ui/textarea"
import { useWebhookDelivery } from "@/hooks/use-webhook-deliveries"
import { replayAvailability, useReplayWorkItem, useResolveWorkItem, type WorkItem } from "@/hooks/use-work-items"
import { agentName, workSubject } from "@/lib/work-ledger"

// None of the three ends the agent, or proves that it has ended.
const STOP_FIRST = "This does not end the agent: if it is unclear whether it started, first stop its crew's container and check that it has stopped."

export type ResolveMode = "failed" | "succeeded" | "retry"

const COPY: Record<ResolveMode, { title: string; action: string; body: string }> = {
  failed: {
    title: "Mark this work as failed",
    action: "Mark as failed",
    body: `Closes the work; nothing is re-run. ${STOP_FIRST}`,
  },
  succeeded: {
    title: "Mark this work as done",
    action: "Mark as done",
    body: `Records that it happened — use this when you checked its effect landed. ${STOP_FIRST}`,
  },
  retry: {
    title: "Mark as failed and run it again",
    action: "Retry",
    body: `Records it as failed, then runs the work again: new work with the same input, under your name. ${STOP_FIRST}`,
  },
}

export function ResolveWorkDialog({
  workspaceId,
  item,
  mode,
  onOpenChange,
}: {
  workspaceId: string
  item: WorkItem | null
  mode: ResolveMode
  onOpenChange: (open: boolean) => void
}) {
  const [reason, setReason] = React.useState("")
  const [stopped, setStopped] = React.useState(false)
  const [error, setError] = React.useState<string | null>(null)
  const resolve = useResolveWorkItem(workspaceId)
  const replay = useReplayWorkItem(workspaceId)
  const open = item != null

  React.useEffect(() => {
    if (open) {
      setReason("")
      setStopped(false)
      setError(null)
    }
  }, [open, item?.id, mode])

  // Asked as if the work had already failed: Retry fails it first.
  const delivery = useWebhookDelivery(
    workspaceId,
    mode === "retry" && item?.source === "webhook" && item.source_ref ? item.source_ref : null,
  )
  const replayable = item && mode === "retry" ? replayAvailability({ ...item, state: "failed" }, delivery) : null

  const copy = COPY[mode]
  const pending = resolve.isPending || replay.isPending
  const blocked = replayable != null && replayable.state !== "available"

  async function submit() {
    if (!item) return
    setError(null)
    try {
      await resolve.mutateAsync({
        workItemId: item.id,
        state: mode === "succeeded" ? "succeeded" : "failed",
        generation: item.generation,
        reason: reason.trim(),
      })
      if (mode === "retry") {
        try {
          await replay.mutateAsync({ workItemId: item.id, reason: reason.trim() })
        } catch (e) {
          toast.error(`Marked as failed, but it could not be sent again: ${e instanceof Error ? e.message : String(e)}`)
          onOpenChange(false)
          return
        }
        toast.success("Marked as failed and sent again")
      } else {
        toast.success(mode === "succeeded" ? "Marked as done" : "Marked as failed")
      }
      onOpenChange(false)
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e))
    }
  }

  const canSubmit = stopped && reason.trim() !== "" && !pending && !blocked

  return (
    <CreateSurface
      open={open}
      onOpenChange={onOpenChange}
      size="sm"
      onSubmit={() => { if (canSubmit) void submit() }}
    >
      <CreateSurfaceHeader
        concept="work"
        title={copy.title}
        description={
          item ? (
            <>
              <span className="font-mono">{workSubject(item)}</span> → {agentName(item.agent)}. {copy.body}
            </>
          ) : undefined
        }
        onClose={() => onOpenChange(false)}
      />
      <CreateSurfaceBody className="flex flex-col gap-3">
        <Textarea
          aria-label="What you checked"
          placeholder="What you checked — e.g. the export is not in the ERP"
          value={reason}
          onChange={(e) => setReason(e.target.value)}
          rows={3}
          autoFocus
        />
        <label className="flex items-start gap-2 text-xs text-muted-foreground">
          <Checkbox checked={stopped} onCheckedChange={(v) => setStopped(v === true)} className="mt-0.5" />
          I checked that nothing is still running for this work.
        </label>
        {blocked && (
          <p className="text-xs text-muted-foreground">
            {replayable.reason}
            {replayable.state === "unavailable" && " Mark it as failed instead."}
          </p>
        )}
        {error && <p className="text-xs text-destructive">{error}</p>}
      </CreateSurfaceBody>
      <CreateSurfaceFooter
        onCancel={() => onOpenChange(false)}
        primaryLabel={copy.action}
        onPrimary={() => void submit()}
        primaryDisabled={!canSubmit}
        busy={pending}
      />
    </CreateSurface>
  )
}
