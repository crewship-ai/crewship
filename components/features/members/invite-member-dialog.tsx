"use client"

import { uncertainWrite } from "@/lib/uncertain-write"
import { useEffect, useRef, useState, type FormEvent } from "react"
import { Check, Copy, TriangleAlert, UserPlus } from "lucide-react"

import { InitialResourceGrants, type InitialRight } from "./initial-resource-grants"
import { GuestSignupNote, HttpLinkNote, invitationNextStep } from "./invitation-notes"
import { requireApiPathSegment } from "@/lib/api-path-segment"
import { inviteMemberSchema } from "@/lib/validations"
import { useLateEdits } from "@/hooks/use-late-edits"
import { apiFetch } from "@/lib/api-fetch"
import { copyToClipboard } from "@/lib/clipboard"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import {
  CreateSurface,
  CreateSurfaceBody,
  CreateSurfaceFooter,
  CreateSurfaceHeader,
  useCreateSurfaceClose,
} from "@/components/layout/create-surface"
import { CAPABILITY_BUNDLES, Capability, type CapabilityBundle } from "@/lib/capabilities"
import { ACCESS_PROFILES, ASSIGNABLE_ROLES, ROLE_LABEL, ROLE_SUMMARY_BY_ROLE } from "@/components/features/settings/members/members-model"
import { RadioOption } from "@/components/features/settings/members/member-bits"
import { Segmented } from "@/components/ui/segmented"

/**
 * Add someone to the workspace.
 *
 * This used to POST an invitation and report "Invitation sent successfully."
 * Nothing was sent: CreateInvitation holds no mailer, and the token it
 * returned was never rendered anywhere. The invitee heard nothing, the admin
 * had nothing to pass on, and the dialog closed itself claiming success.
 *
 * An instance administrator gets the account and a setup link to deliver
 * themselves — Slack, SMS, in person. Anybody else sends an invitation: the
 * server answers without a link, and without saying whether the address has
 * an account, and the person joins only by accepting.
 *
 * The admin also says, up front, what the person may do: the role's default,
 * or one of the three presets (`{"set"}` PATCH on their capabilities right
 * after the account exists). A preset that could not be applied is said
 * plainly next to the link — the person is added either way.
 */

/** "" keeps whatever the server gives a new membership. */
type Access = "" | CapabilityBundle

interface InviteMemberDialogProps {
  workspaceId: string
  /** The caller's role here. Admin is offered to an OWNER only: provisioning
   *  refuses anyone else ("Only workspace owner can assign ADMIN role",
   *  workspaces_provision.go). Unknown offers no Admin. */
  callerRole?: string | null
  onInvited?: () => void
}

interface ProvisionResult {
  /** Set when the person was invited, not added: what happens next. */
  invitation?: string
  setup_url: string
  created_user: boolean
  email: string
  user_id?: string
  /** Set when a preset was asked for: whether it was applied. */
  access_applied?: boolean | "unknown"
}


/** Done asks first when the next person is already typed, like Escape and the X do. */
function DoneButton({ onDone }: { onDone: () => void }) {
  const guard = useCreateSurfaceClose()
  return <Button type="button" onClick={() => guard(onDone)}>Done</Button>
}

export function InviteMemberDialog({ workspaceId, callerRole, onInvited }: InviteMemberDialogProps) {
  const roleOptions = ASSIGNABLE_ROLES.filter((r) => r !== "ADMIN" || callerRole === "OWNER")
  const [open, setOpen] = useState(false)
  const [email, setEmail] = useState("")
  const [fullName, setFullName] = useState("")
  const [role, setRole] = useState("MEMBER")
  const [guest, setGuest] = useState(false)
  const [adminConfirmed, setAdminConfirmed] = useState(false)
  const [rights, setRights] = useState<InitialRight[]>([])
  const [access, setAccess] = useState<Access>("")
  const [status, setStatus] = useState<"idle" | "saving" | "error">("idle")
  const [error, setError] = useState<string | null>(null)
  const [result, setResult] = useState<ProvisionResult | null>(null)
  // Counts the copies, so copying again starts the time anew. 0: not copied, or no longer said.
  const [copies, setCopies] = useState(0)
  const copied = copies > 0
  useEffect(() => {
    if (!copies) return
    const timer = setTimeout(() => setCopies(0), 1500)
    return () => clearTimeout(timer)
  }, [copies])
  const [copyFailed, setCopyFailed] = useState(false)
  const linkRef = useRef<HTMLInputElement>(null)
  // The next person may be typed while this one is being added.
  const { sending, settled, edited } = useLateEdits({ email, fullName, role, guest, rights, access })
  const sent = useRef<{ email: string; fullName: string } | null>(null)
  // Survives reset(), so several additions in one sitting still cost the
  // parent exactly one refresh — on the way out.
  const refreshOnClose = useRef(false)
  const formRef = useRef<HTMLFormElement>(null)

  /** Close or restart, refreshing the roster on the way out. Every path
   *  that discards the link goes through here, so the parent is refreshed
   *  exactly once and never while the link is still readable. */
  function dismiss(next: "close" | "again") {
    // Refresh ONLY on the way out. onInvited flips the settings layout to
    // loading, which swaps MembersSection for a skeleton and unmounts this
    // dialog — fine once the admin is finished, fatal on "Add another",
    // where it would tear down the empty form they just asked for.
    if (next === "again" && edited) {
      // Keep the form as it stood; only the person just added leaves it.
      if (email === sent.current?.email) setEmail("")
      if (fullName === sent.current?.fullName) setFullName("")
      setResult(null)
      setCopies(0)
      setCopyFailed(false)
      settled()
      return
    }
    reset()
    if (next === "again") return
    if (refreshOnClose.current) {
      refreshOnClose.current = false
      onInvited?.()
    }
    setOpen(false)
  }

  function reset() {
    setEmail("")
    setFullName("")
    setRole("MEMBER")
    setGuest(false)
    setAdminConfirmed(false)
    setRights([])
    setAccess("")
    setStatus("idle")
    setError(null)
    setResult(null)
    setCopies(0)
    setCopyFailed(false)
    settled()
  }

  async function handleSubmit(e: FormEvent) {
    e.preventDefault()
    // Enter still reaches the form while one is being added.
    if (status === "saving") return
    setStatus("saving")
    setError(null)

    const parsed = inviteMemberSchema.safeParse({ email, role })
    if (!parsed.success) {
      setStatus("error")
      setError(parsed.error.issues[0]?.message ?? "Check the email and role")
      return
    }

    if (role === "ADMIN" && !adminConfirmed) {
      setStatus("error")
      setError("Confirm that this person is to administer the workspace.")
      return
    }

    sending()
    sent.current = { email, fullName }
    try {
      const res = await apiFetch(
        `/api/v1/workspaces/${requireApiPathSegment(workspaceId)}/${guest ? "invitations" : "members/provision"}?workspace_id=${encodeURIComponent(workspaceId)}`,
        {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          // full_name is omitted rather than sent blank: the server stores
          // NULL for an absent name so the UI can fall back to the email,
          // and "" would defeat that fallback.
          body: JSON.stringify({
            email: email.trim(),
            role,
            ...(role === "ADMIN" ? { confirm_admin: true } : {}),
            ...(guest ? {access_mode:"restricted",rights} : {}),
            ...(!guest && fullName.trim() ? { full_name: fullName.trim() } : {}),
          }),
        },
      )
      if (!res.ok) {
        const body = await res.json().catch(() => null)
        setStatus("error")
        settled()
        if (uncertainWrite(res)) {
          refreshOnClose.current = true
          const reason = res.status === 503 && typeof body?.error === "string" ? body.error + " " : ""
          setError(reason + "We couldn’t confirm the request. Close to refresh Members before trying again.")
          return
        }
        // Verbatim: the server distinguishes "already a member" from "no
        // public URL configured", and those need different action from the
        // reader. A generic "failed" throws that away.
        setError(typeof body?.error === "string" ? body.error : `Failed (HTTP ${res.status})`)
        return
      }
      const response = await res.json()
      const invited = guest || res.status === 202
      if (invited && typeof response.email !== "string") throw new Error("Invalid invitation response")
      const created: ProvisionResult = invited
        ? { invitation: invitationNextStep(response.delivery, response.contacts), created_user: false, email: response.email, setup_url: "" }
        : response as ProvisionResult
      if (!invited && access && created.user_id) {
        const ws = encodeURIComponent(workspaceId)
        const set = await apiFetch(`/api/v1/workspaces/${ws}/members/${encodeURIComponent(created.user_id)}/capabilities?workspace_id=${ws}`, {
          method: "PATCH",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ set: [...CAPABILITY_BUNDLES[access]] }),
        }).then((r) => r.ok || (uncertainWrite(r) ? "unknown" as const : false), () => "unknown" as const)
        created.access_applied = set
      } else if (!invited && access) {
        created.access_applied = false
      }
      setResult(created)
      setStatus("idle")
      refreshOnClose.current = true
      // Deliberately NOT refreshing the roster here. onInvited makes the
      // settings layout refetch, which flips it to loading=true and swaps
      // MembersSection for a skeleton — unmounting this dialog with the
      // link still in its state. The link flashed and vanished before it
      // could be copied, and it cannot be shown again. The roster can wait
      // until the admin is finished; see dismiss() below.
    } catch {
      setStatus("error")
      settled()
      refreshOnClose.current = true
      setError("We couldn’t confirm the request. Close to refresh Members before trying again.")
    }
  }

  async function copyLink() {
    if (!result) return
    const done = await copyToClipboard(result.setup_url)
    setCopyFailed(!done)
    if (!done) {
      // The link is shown only once: leave it selected, ready for the keyboard.
      linkRef.current?.focus()
      linkRef.current?.select()
      return
    }
    setCopies((n) => n + 1)
  }

  return (
    <>
      {/* v67 PAR-101: Add member is the Members page's one blue primary
          action, in the sub-bar. */}
      <Button size="sm" className="h-7 px-2.5 text-xs" aria-haspopup="dialog" onClick={() => setOpen(true)}>
        <UserPlus className="mr-1.5 h-3 w-3" />
        Add member
      </Button>
      <CreateSurface
        open={open}
        size="sm"
        restoreOpenerFocus
        dirty={edited}
        discardLabel="the next person"
        discardDescription="You typed somebody else while this person was being added. Closing throws it away. Add another keeps it."
        onOpenChange={(next) => {
          // Covers Escape and the X, not just the buttons — those discard the
          // link too, so the roster still needs refreshing.
          if (!next) dismiss("close")
          else setOpen(true)
        }}
        onSubmit={() => {
          if (!result && status !== "saving") formRef.current?.requestSubmit()
        }}
      >
        {/* Keyed off setup_url like everything else in this dialog. The
            heading is part of the claim: "Send them this link" above a
            dialog that deliberately issues no link says the opposite of
            the paragraph underneath it. */}
        <CreateSurfaceHeader
          icon={result ? Check : UserPlus}
          accent={result ? "green" : "blue"}
          title={!result ? "Add member" : result.invitation ? "Invitation created" : result.setup_url ? "Send them this link" : "Member added"}
          description={
            result
              ? result.invitation
                ? "They have no access until they accept it."
                : result.setup_url
                ? "This is the only time the link is shown — the token is stored hashed and cannot be displayed again."
                : "They already have an account, so nothing needs setting up."
              : guest ? "Creates a Guest invitation with your initial shares. Existing accounts change only after acceptance." : "Invites them to this workspace. An instance administrator gets a setup link to hand over instead."
          }
          onClose={() => dismiss("close")}
        />

        {result ? (
          /* Deliberately NOT auto-closing. The old dialog dismissed itself
             after 1.5s; doing that with a link on screen would destroy the
             only copy of something that cannot be shown again. */
          <CreateSurfaceBody className="space-y-4">
            <p className="text-body text-muted-foreground">
              {/* Keyed off setup_url, not created_user. They answer different
                  questions: an account that exists but was never set up gets
                  created_user=false AND a fresh link, so branching on the
                  former printed "no setup link is issued" directly above the
                  setup link. */}
              {result.invitation
                ? `${result.email}: ${result.invitation}`
                : result.created_user
                ? `Account created for ${result.email}. They set their own password through this link.`
                : result.setup_url
                  ? `${result.email} already had an account here but had never set it up, so this link is a fresh one. The previous link, if any, no longer works.`
                  : `${result.email} already had an account and has been added to this workspace. They sign in with the credential they already have — no setup link is issued, because one would let anybody holding it take the account over.`}
            </p>
            {result.invitation && access && !guest && <p className="text-label text-muted-foreground">Set their abilities in Members once they have joined.</p>}
            {result.access_applied === "unknown" && <p role="status">We couldn’t confirm the preset. Check their abilities in Members after closing.</p>}
            {result.access_applied === false && (
              <p role="status" className="flex items-start gap-2 rounded-lg border border-warn/40 bg-warn/[0.07] px-3 py-2 text-label">
                <TriangleAlert className="mt-0.5 h-3.5 w-3.5 shrink-0 text-warn" aria-hidden />
                They were added with the role&apos;s default abilities — the preset could not be applied. Set it from their panel in Members.
              </p>
            )}
            {result.setup_url ? (
            <div className="space-y-2">
              <Label htmlFor="setup-link">Setup link</Label>
              <div className="flex gap-2">
                <Input ref={linkRef} id="setup-link" readOnly value={result.setup_url} onFocus={(e) => e.currentTarget.select()} className="font-mono text-xs" />
                <Button type="button" variant="outline" onClick={copyLink} aria-label="Copy setup link">
                  {copied ? <Check className="h-4 w-4" /> : <Copy className="h-4 w-4" />}
                </Button>
              </div>
              {copyFailed && <p role="alert" className="text-label text-destructive">Couldn’t copy the link. Select it and copy it by hand.</p>}
              <HttpLinkNote link={result.setup_url} />
              <p className="text-label text-muted-foreground">
                If the link is lost or runs out, a server administrator can issue a new one in Admin, People &amp; workspaces.
              </p>
            </div>
            ) : null}
            <div className="flex justify-end gap-2">
              <Button type="button" variant="outline" onClick={() => dismiss("again")}>
                Add another
              </Button>
              <DoneButton onDone={() => dismiss("close")} />
            </div>
          </CreateSurfaceBody>
        ) : (
          <>
          <CreateSurfaceBody>
          <form ref={formRef} onSubmit={handleSubmit} className="space-y-4">
            {/* Enter in a field submits through this; the visible primary
                lives in the footer, outside the form. */}
            <button type="submit" className="sr-only" aria-hidden tabIndex={-1} />
            <div className="space-y-2">
              <Label htmlFor="invite-email">Email address</Label>
              <Input
                id="invite-email"
                type="email"
                placeholder="colleague@company.com"
                value={email}
                onChange={(e) => setEmail(e.target.value)}
                required
              />
            </div>
            {/* An invitation carries no name: a Guest types their own when they join. */}
            {!guest && <div className="space-y-2">
              <Label htmlFor="invite-name">
                Name <span className="text-muted-foreground font-normal">(optional)</span>
              </Label>
              <Input
                id="invite-name"
                placeholder="Ada Lovelace"
                value={fullName}
                onChange={(e) => setFullName(e.target.value)}
              />
              <p className="text-[11px] text-muted-foreground">
                They can change this later. Without it the roster shows their email.
              </p>
            </div>}
            <fieldset className="space-y-2">
              <legend className="mb-2 text-sm font-medium">Role <span className="font-normal text-muted-foreground">· what they manage</span></legend>
              <div role="radiogroup" aria-label="Role" className="space-y-1.5">
                {[...roleOptions].reverse().map((r) => (
                  <RadioOption key={r} checked={role === r} title={ROLE_LABEL[r]} description={ROLE_SUMMARY_BY_ROLE[r]}
                    disabled={guest && r === "ADMIN"} why={guest && r === "ADMIN" ? "Administrators cannot be guests" : undefined}
                    onSelect={() => setRole(r)} />
                ))}
              </div>
              {role === "ADMIN" && (
                <label className="flex items-start gap-2 text-sm">
                  <input type="checkbox" checked={adminConfirmed} onChange={(e) => setAdminConfirmed(e.target.checked)} />
                  <span>This person is to administer the workspace, including its people and settings</span>
                </label>
              )}
              {callerRole !== "OWNER" && <p className="text-label text-muted-foreground">Only an Owner can add an Admin.</p>}
            </fieldset>

            {!guest && <fieldset className="space-y-2">
              <legend className="mb-2 text-sm font-medium">Abilities <span className="font-normal text-muted-foreground">· what they may do themselves</span></legend>
              <Segmented ariaLabel="Abilities" value={access || "default"} onChange={(v) => setAccess(v === "default" ? "" : (v as CapabilityBundle))}
                options={[{ value: "default", label: "Role default" }, ...ACCESS_PROFILES.map((p) => ({ value: p.key, label: p.label }))]} />
              {access ? (
                <p className="text-label text-muted-foreground" data-slot="invite-access-preview">
                  {ACCESS_PROFILES.find((p) => p.key === access)?.summary}
                  {(CAPABILITY_BUNDLES[access] as readonly string[]).includes(Capability.CredentialReveal) && <span className="text-destructive"> Includes revealing secrets.</span>}
                </p>
              ) : (
                <p className="text-label text-muted-foreground">What a new {ROLE_LABEL[role]} gets on this server. Change single abilities later in their panel.</p>
              )}
            </fieldset>}

            <label className="flex items-start gap-2 text-sm">
              <input type="checkbox" aria-label="Guest access" checked={guest} onChange={event=>{setGuest(event.target.checked); if(event.target.checked && role==="ADMIN")setRole("MEMBER")}} />
              <span>Guest: reaches only what you share with them<span className="block text-xs text-muted-foreground">Restricts their entire account across all workspaces. Administrators cannot be guests.</span></span>
            </label>
            {guest && <GuestSignupNote />}
            {guest && <InitialResourceGrants workspaceId={workspaceId} rights={rights} onChange={setRights} />}

            {status === "error" && error && (
              <p className="text-body text-destructive">{error}</p>
            )}

          </form>
          </CreateSurfaceBody>
          {/* dismiss(), not setOpen(false): a controlled setOpen does
              NOT fire onOpenChange, so closing this way would skip the
              one refresh the parent is owed. */}
          <CreateSurfaceFooter
            onCancel={() => dismiss("close")}
            primaryLabel={status === "saving" ? "Adding…" : "Add member"}
            onPrimary={() => formRef.current?.requestSubmit()}
            busy={status === "saving"}
          />
          </>
        )}
      </CreateSurface>
    </>
  )
}
