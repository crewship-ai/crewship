"use client"

import { useEffect, useRef, useState } from "react"
import { Webhook } from "lucide-react"
import {
  CreateSurface,
  CreateSurfaceBody,
  CreateSurfaceFooter,
  CreateSurfaceHeader,
} from "@/components/layout/create-surface"
import { ConfirmDialog } from "@/components/ui/confirm-dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Switch } from "@/components/ui/switch"
import { changedSince, useLateEdits } from "@/hooks/use-late-edits"
import type { PipelineWebhook, WebhookUpdateBody } from "@/hooks/use-pipeline-webhooks"

/**
 * RoutineWebhookEditorDialog — F21 / B9 (#2362): editing a webhook used to
 * mean delete + recreate, which mints a new token and breaks every sender
 * already configured with the old URL. This edits name, rate limit and the
 * inputs template in place; the token is never touched here, full stop.
 * Rotating the HMAC signing secret is the one explicit, opt-in exception —
 * gated behind a confirmation because it invalidates the OLD secret for
 * every sender still signing with it (the URL itself still survives).
 */
export interface RoutineWebhookEditorDialogProps {
  webhook: PipelineWebhook | null
  submitting?: boolean
  onCancel: () => void
  /** Resolves true once saved. The dialog then closes itself, unless something
   *  was changed while the save was running. */
  onSave: (body: WebhookUpdateBody) => Promise<boolean>
}

/** The form's fields as the server has them. */
const fieldsOf = (webhook: PipelineWebhook) => ({
  name: webhook.name,
  rateLimit: String(webhook.rate_limit_per_min || 60),
  inputsTemplateJson: JSON.stringify(webhook.inputs_template ?? {}, null, 2),
  enabled: webhook.enabled,
  rotateSecret: false,
})

export function RoutineWebhookEditorDialog({
  webhook,
  submitting,
  onCancel,
  onSave,
}: RoutineWebhookEditorDialogProps) {
  const [name, setName] = useState("")
  const [rateLimit, setRateLimit] = useState("60")
  const [inputsTemplateJson, setInputsTemplateJson] = useState("{}")
  const [enabled, setEnabled] = useState(true)
  const [rotateSecret, setRotateSecret] = useState(false)
  const [jsonError, setJsonError] = useState<string | null>(null)
  // The body waiting on the rotation confirmation; null while not asking.
  const [pendingRotation, setPendingRotation] = useState<WebhookUpdateBody | null>(null)

  const form = { name, rateLimit, inputsTemplateJson, enabled, rotateSecret }
  const { sending, settled, edited } = useLateEdits(form)
  // What the server has: the webhook as opened, then what was last saved.
  const [stored, setStored] = useState<typeof form | null>(null)
  const dirty = edited || (stored !== null && changedSince(stored, form).length > 0)
  // Saved, but with edits made while it was saving: those are not saved yet.
  const [late, setLate] = useState(false)
  // Counts openings, so a save that lands after a close leaves the next one alone.
  const opening = useRef(0)

  useEffect(() => {
    opening.current++
    if (!webhook) return
    const fields = fieldsOf(webhook)
    setName(fields.name)
    setRateLimit(fields.rateLimit)
    setInputsTemplateJson(fields.inputsTemplateJson)
    setEnabled(fields.enabled)
    setRotateSecret(fields.rotateSecret)
    setStored(fields)
    settled()
    setJsonError(null)
    setPendingRotation(null)
    setLate(false)
  }, [webhook, settled])

  if (!webhook) return null

  const save = async (body: WebhookUpdateBody) => {
    const { sent, changed } = sending()
    const opened = opening.current
    const saved = await onSave(body)
    if (!saved || opening.current !== opened) return
    // A secret is rotated once per request: the next Save must not do it again,
    // and switching it off after the fact leaves nothing to save.
    if (sent.rotateSecret) setRotateSecret(false)
    setStored({ ...sent, rotateSecret: false })
    settled()
    if (changed().some((field) => field !== "rotateSecret" || !sent.rotateSecret)) setLate(true)
    else onCancel()
  }

  const submit = () => {
    let inputsTemplate: Record<string, unknown>
    try {
      inputsTemplate = inputsTemplateJson.trim() ? JSON.parse(inputsTemplateJson) : {}
    } catch {
      setJsonError("Inputs template must be valid JSON")
      return
    }
    setJsonError(null)
    const body: WebhookUpdateBody = {
      name,
      rate_limit_per_min: Math.max(1, parseInt(rateLimit, 10) || 60),
      inputs_template: inputsTemplate,
      enabled,
    }
    if (rotateSecret) {
      // Ask first: rotating breaks every sender still signing with the
      // current secret. Declining saves nothing, as the old confirm() did.
      setPendingRotation({ ...body, rotate_secret: true })
      return
    }
    void save(body)
  }

  return (
    <>
    <CreateSurface
      open
      onOpenChange={(open) => !open && onCancel()}
      size="sm"
      dirty={dirty}
      discardLabel="the changes that are not saved yet"
      onSubmit={() => {
        if (!submitting) submit()
      }}
    >
        <CreateSurfaceHeader
          concept="routines"
          icon={Webhook}
          title="Edit webhook"
          description="The public URL never changes here — only delete + recreate rotates it."
          onClose={onCancel}
        />

        <CreateSurfaceBody className="space-y-4">
          <div>
            <Label htmlFor="wh-name">Name</Label>
            <Input id="wh-name" value={name} onChange={(e) => setName(e.target.value)} className="mt-1.5" />
          </div>
          <div>
            <Label htmlFor="wh-rate-limit">Rate limit (per minute)</Label>
            <Input
              id="wh-rate-limit"
              type="number"
              min={1}
              max={600}
              value={rateLimit}
              onChange={(e) => setRateLimit(e.target.value)}
              className="mt-1.5 w-32"
            />
          </div>
          <div>
            <Label htmlFor="wh-inputs-template">Inputs template (JSON)</Label>
            <textarea
              id="wh-inputs-template"
              value={inputsTemplateJson}
              onChange={(e) => setInputsTemplateJson(e.target.value)}
              className="mt-1.5 h-24 w-full resize-none rounded-md border border-foreground/[0.1] bg-background p-2.5 font-mono text-[12px] leading-relaxed"
            />
            {jsonError && <p className="mt-1 text-[11px] text-destructive">{jsonError}</p>}
            <p className="mt-1.5 text-[11px] text-muted-foreground">
              Merged with the request body to form routine inputs on every fire.
            </p>
          </div>
          <div className="flex items-center gap-2">
            <Switch id="wh-enabled" checked={enabled} onCheckedChange={setEnabled} />
            <Label htmlFor="wh-enabled" className="text-xs font-normal text-muted-foreground">Enabled</Label>
          </div>
          <div className="rounded-md border border-foreground/[0.08] p-3">
            <div className="flex items-center gap-2">
              <Switch id="wh-rotate" checked={rotateSecret} onCheckedChange={setRotateSecret} />
              <Label htmlFor="wh-rotate" className="text-xs font-normal">Rotate signing secret</Label>
            </div>
            <p className="mt-1.5 text-[11px] text-muted-foreground">
              Explicit and opt-in (F21). The URL/token is never rotated by this
              dialog — only the HMAC secret, and only when you check this.
            </p>
          </div>
        </CreateSurfaceBody>

        <CreateSurfaceFooter
          onCancel={onCancel}
          hint={late && dirty ? "Saved. What you changed meanwhile is not saved yet." : undefined}
          primaryLabel={submitting ? "Saving…" : "Save"}
          onPrimary={submit}
          busy={submitting}
        />
    </CreateSurface>
    <ConfirmDialog
      open={pendingRotation !== null}
      onOpenChange={(open) => !open && setPendingRotation(null)}
      title="Rotate the signing secret?"
      description="The URL stays the same, but every sender signing with the CURRENT secret will start failing HMAC verification until they update."
      consequences={[
        { tone: "kept", text: "The webhook URL and its token" },
        { tone: "lost", text: "The current signing secret — senders must switch to the new one" },
      ]}
      confirmLabel="Rotate and save"
      destructive
      onConfirm={() => {
        if (pendingRotation) void save(pendingRotation)
      }}
    />
    </>
  )
}
