"use client"

import { useEffect, useId, useState } from "react"
import { useRouter } from "next/navigation"
import { AlertTriangle, Link2Off, LogIn, UserPlus, X } from "lucide-react"
import { AUTH_BUTTON, AuthBanner, AuthCard, AuthLink, AuthScreen } from "@/components/branding/auth-card"
import { PageEmpty } from "@/components/layout/page-state"
import { Button } from "@/components/ui/button"
import { Spinner } from "@/components/ui/spinner"
import { toast } from "@/lib/toast"
import { useSessionSafe } from "@/hooks/use-auth"
import { selectInvitedWorkspace } from "@/hooks/use-workspace"
import { serverFetch } from "@/lib/server-base"
import { captureInvitationProof, clearInvitationProof } from "@/lib/invitation-proof"

// Where Sign in sends the person, and where it brings them back. The proof
// itself stays in this tab's storage, never in a URL.
const SIGN_IN_HREF = `/login?redirect=${encodeURIComponent("/join")}`

// The server answers the same for an invitation that ran out, was withdrawn, was used by somebody
// else or belongs to another address, so the person gets every reason and the two things to try.
const UNAVAILABLE = "This invitation is unavailable. It may have expired, been withdrawn, or been sent to another address. Check that you’re signed in with the invited address, or ask for a new invitation."
// No answer, or one that is not the server's own: the invitation may be fine, or even accepted already.
// Accepting again is safe: the server answers a repeated request from the same person with success
// until the invitation expires, as long as they are still a member of the workspace.
const UNCONFIRMED = "We couldn’t confirm the invitation. Check your connection and try again."

/** An invitation an instance administrator approved for this account. */
interface Offered { id: string; workspace_name: string; role_meaning: string; guest: boolean }

export default function JoinPage() {
  const router = useRouter()
  const session = useSessionSafe()
  const [token, setToken] = useState<string | null>(null)
  const [guestConfirmation, setGuestConfirmation] = useState(false)
  const [guestAcknowledged, setGuestAcknowledged] = useState(false)
  const [failure, setFailure] = useState(UNAVAILABLE)
  const [status, setStatus] = useState<"idle" | "saving" | "signin" | "error" | "retry">("idle")
  const ackId = useId()
  // Without a link: what was approved for this account. null while unknown.
  const [offered, setOffered] = useState<Offered[] | null>(null)
  const [unread, setUnread] = useState(false)
  const [attempt, setAttempt] = useState(0)
  const [chosen, setChosen] = useState("")
  useEffect(() => {
    const proof = captureInvitationProof()
    setToken(proof)
    if (proof) return
    const controller = new AbortController()
    void serverFetch("/api/v1/auth/invitations", { signal: controller.signal })
      .then(async (response) => {
        if (response.status === 401) { setStatus("signin"); return }
        const list = response.ok ? await response.json() : null
        if (controller.signal.aborted) return
        if (!Array.isArray(list)) { setUnread(true); return }
        setOffered(list as Offered[])
        setChosen(list[0]?.id ?? "")
      })
      .catch(() => { if (!controller.signal.aborted) setUnread(true) })
    return () => controller.abort()
  }, [attempt])

  async function accept() {
    if (!(token || chosen) || status === "saving") return
    setStatus("saving")
    try {
      const response = await serverFetch("/api/v1/auth/invitation/accept", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ ...(token ? { token } : { invitation_id: chosen }), ...(guestConfirmation ? { confirm_account_restriction: true } : {}) }),
      })
      if (response.status === 401) {
        setStatus("signin")
        return
      }
      if (!response.ok) {
        const body = await response.json().catch(() => null)
        if (body?.code === "guest_confirmation_required") {
          setGuestConfirmation(true)
          setStatus("idle")
          return
        }
        setFailure(response.status === 404 ? UNAVAILABLE : typeof body?.error === "string" ? body.error : UNCONFIRMED)
        setStatus("error")
        return
      }
      const accepted = await response.json().catch(() => null)
      const userId = session.status === "authenticated" && session.data?.user.id
      const workspace = userId && typeof accepted?.workspace_id === "string" && accepted.workspace_id
        ? await selectInvitedWorkspace(userId, accepted.workspace_id)
        : null
      if (!workspace) {
        setStatus("retry")
        return
      }
      clearInvitationProof()
      toast.success(`Invitation accepted. You’re in ${workspace.name}.`)
      router.replace("/")
    } catch {
      setFailure(UNCONFIRMED)
      setStatus("error")
    }
  }

  // Not the same as having none: the invitation may well be there.
  if (unread) {
    return (
      <AuthScreen panel="join">
        <AuthCard
          icon={UserPlus}
          title="Accept the invitation"
          refusal="Your invitations could not be read. Check your connection and try again."
          actions={
            <Button type="button" onClick={() => { setUnread(false); setAttempt((n) => n + 1) }} className={AUTH_BUTTON}>Try again</Button>
          }
        />
      </AuthScreen>
    )
  }

  if (token === "" && offered?.length === 0) {
    return (
      <AuthScreen panel="join">
        <AuthCard icon={UserPlus} title="Accept the invitation">
          <PageEmpty
            icon={Link2Off}
            title="No invitation to accept"
            description="Open the link from your invitation email, or ask for a new invitation."
            className="p-0"
          />
        </AuthCard>
      </AuthScreen>
    )
  }

  if (status === "signin") {
    return (
      <AuthScreen panel="join">
        <AuthCard
          icon={UserPlus}
          title="Accept the invitation"
          description="Sign in with the invited address, then accept."
          banner={<AuthBanner tone="warn" icon={LogIn}>Sign in first. You&apos;ll come back here.</AuthBanner>}
          actions={
            <>
              <Button asChild variant="outline" className={AUTH_BUTTON}>
                <a href="/signup">Create an account</a>
              </Button>
              <Button asChild className={AUTH_BUTTON}>
                <a href={SIGN_IN_HREF}>Sign in</a>
              </Button>
            </>
          }
        />
      </AuthScreen>
    )
  }

  const saving = status === "saving"
  const primaryDisabled = !(token || chosen) || saving || (guestConfirmation && !guestAcknowledged)

  return (
    <AuthScreen panel="join">
      <AuthCard
        icon={UserPlus}
        title={guestConfirmation ? "Accepting makes this account a Guest" : "Accept the invitation"}
        description={
          guestConfirmation
            ? "Read what changes for the whole account before you accept."
            : "Sign in with the invited address, then accept."
        }
        refusal={status === "retry" ? "Invitation accepted. We couldn’t open the workspace. Try again." : status === "error" ? failure : null}
        links={
          token ? (
            <>
              <AuthLink href={SIGN_IN_HREF}>Sign in</AuthLink>
              <AuthLink href="/signup">Create an account</AuthLink>
            </>
          ) : undefined
        }
        actions={
          <Button type="button" disabled={primaryDisabled} onClick={accept} className={AUTH_BUTTON}>
            {saving && <Spinner className="size-3.5" />}
            {saving ? "Accepting…" : status === "retry" ? "Retry" : guestConfirmation ? "Accept Guest restrictions" : "Accept invitation"}
          </Button>
        }
      >
        {!token && offered && offered.length > 0 && !guestConfirmation && (
          <fieldset className="flex flex-col gap-2 text-body">
            <legend className="sr-only">Invitation</legend>
            {offered.map((o) => (
              <label key={o.id} className="flex items-start gap-2 coarse:min-h-[44px]">
                <input type="radio" name="invitation" checked={chosen === o.id} onChange={() => setChosen(o.id)} className="mt-1 accent-primary" />
                <span><b className="font-medium">{o.workspace_name}</b><span className="block text-label text-muted-foreground">{o.role_meaning}</span></span>
              </label>
            ))}
          </fieldset>
        )}
        {guestConfirmation && (
          <>
            {/* The consequences, in the kit's confirm shape: what is lost,
                what to watch. Same facts as the server's Guest rule. */}
            <div role="status" aria-live="polite">
              <p className="sr-only">This invitation makes you a Guest.</p>
              <ul className="flex flex-col gap-1.5 text-body text-foreground">
                <li className="flex items-start gap-2">
                  <X aria-hidden className="mt-0.5 size-3.5 shrink-0 text-destructive" />
                  <span>Accepting restricts your entire account across all workspaces to explicitly shared resources.</span>
                </li>
                <li className="flex items-start gap-2">
                  <AlertTriangle aria-hidden className="mt-0.5 size-3.5 shrink-0 text-warn" />
                  <span>Your other workspaces will also follow the Guest restriction.</span>
                </li>
                <li className="flex items-start gap-2">
                  <AlertTriangle aria-hidden className="mt-0.5 size-3.5 shrink-0 text-warn" />
                  <span>Accounts that own or administer any workspace cannot accept; use a separate account for Guest access.</span>
                </li>
              </ul>
            </div>
            <label htmlFor={ackId} className="flex items-center gap-2 text-body coarse:min-h-[44px]">
              {/* Native: touch-form grows every <button> to 44 px under a coarse
                  pointer, and the kit Checkbox is one. The label row carries
                  the touch target instead. */}
              <input
                id={ackId}
                type="checkbox"
                checked={guestAcknowledged}
                onChange={(e) => setGuestAcknowledged(e.target.checked)}
                className="size-4 shrink-0 accent-primary"
              />
              I understand this applies to the whole account
            </label>
          </>
        )}
      </AuthCard>
    </AuthScreen>
  )
}
