"use client"

import { useState, useEffect, type FormEvent } from "react"
import { useSetupStatus } from "../use-setup-status"
import { useRouter } from "next/navigation"
import { Rocket } from "lucide-react"
import { Spinner } from "@/components/ui/spinner"
import { AUTH_BUTTON, AUTH_INPUT, AuthCard, AuthCardSkeleton, AuthPasswordInput, AuthScreen, AuthSteps } from "@/components/branding/auth-card"
import { CreateSurfaceField } from "@/components/layout/create-surface"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { useAuth } from "@/hooks/use-auth"
import { serverFetch } from "@/lib/server-base"
import { beginSignIn, signInField, SignInStorageError } from "@/lib/browser-sign-in"

// The server issues the setup code in its data directory on first start.
// Only submit it in the request body to the configured server.
type BootstrapField = "setup_token" | "full_name" | "password" | "confirm_password"

/** First run is one of four setup steps; the other three live in /onboarding. */
const SETUP_STEPS = ["Account", "Workspace", "Model", "Crew"] as const

export default function BootstrapPage() {
  const router = useRouter()
  const { refresh, acceptSignIn } = useAuth()
  const [fullName, setFullName] = useState("")
  const [email, setEmail] = useState("")
  const [password, setPassword] = useState("")
  const [setupCode, setSetupCode] = useState("")
  const [confirmPassword, setConfirmPassword] = useState("")
  const [error, setError] = useState<string | null>(null)
  // A wrong value sits under its field; `error` is what the server refused.
  const [fieldError, setFieldError] = useState<{ field: BootstrapField; message: string } | null>(null)
  const [loading, setLoading] = useState(false)
  const { status: setup, retry } = useSetupStatus()
  useEffect(() => {
    if (setup && setup !== "failed" && !setup.needs_bootstrap) router.replace("/login")
  }, [router, setup])

  // A wrong value goes under its field and focus goes with it; the field's
  // id is the field key.
  const refuse = (field: NonNullable<typeof fieldError>["field"], message: string) => {
    setFieldError({ field, message })
    document.getElementById(field)?.focus()
  }

  async function handleSubmit(e: FormEvent<HTMLFormElement>) {
    e.preventDefault()
    setError(null)
    setFieldError(null)
    if (fullName.trim().length < 2) {
      refuse("full_name", "Name must be at least 2 characters.")
      return
    }
    if (password.length < 8) {
      refuse("password", "Password must be at least 8 characters.")
      return
    }
    if (password !== confirmPassword) {
      refuse("confirm_password", "Those passwords don't match.")
      return
    }
    if (!/^[a-f0-9]{64}$/.test(setupCode.trim())) {
      refuse("setup_token", "Enter the 64-character setup code from the server.")
      return
    }
    setLoading(true)
    try {
      const attempt = await beginSignIn()
      const res = await serverFetch("/api/v1/bootstrap", {
        method: "POST",
        redirect: "error",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ full_name: fullName, email, password, setup_token: setupCode.trim(), sign_in: signInField(attempt) }),
      })
      if (!res.ok) {
        const data = await res.json().catch(() => ({}))
        setError(data.error ?? `Bootstrap failed (HTTP ${res.status}).`)
        return
      }
      const data = await res.json().catch(() => ({}))
      // The account exists either way; without a session the person signs in to it.
      if (data?.session_pending || !await acceptSignIn(attempt)) {
        router.replace("/login?registered=true")
        return
      }
      await refresh()
      router.replace("/onboarding")
    } catch (e) {
      if (e instanceof SignInStorageError) { setError(e.message); return }
      setError(
        e instanceof Error && e.message
          ? `Couldn't reach the server: ${e.message}. Check your connection and try again.`
          : "Couldn't reach the server. Check your connection and try again.",
      )
    } finally {
      setLoading(false)
    }
  }

  if (!setup || setup === "failed" || !setup.needs_bootstrap) {
    return (
      <AuthScreen panel="bootstrap">
        {setup === "failed" ? <div role="alert" className="space-y-3 p-4 text-sm">
          <p>We couldn’t check whether this server needs its first administrator. Check your connection and try again.</p>
          <Button type="button" onClick={retry}>Try again</Button>
        </div> : <AuthCardSkeleton />}
      </AuthScreen>
    )
  }

  const errorFor = (field: BootstrapField) => (fieldError?.field === field ? fieldError.message : null)
  const invalid = (field: BootstrapField) =>
    errorFor(field) ? { "aria-invalid": true, "aria-describedby": `${field}-error` } : {}
  const clearFor = (field: BootstrapField) => {
    if (fieldError?.field === field) setFieldError(null)
  }

  return (
    <AuthScreen panel="bootstrap">
      <AuthCard
        icon={Rocket}
        title="Create the administrator account"
        description="To create the first administrator, use the code in the bootstrap-token file in the server’s data directory. If it expires, restart the server to get a new code."
        // The account is step one; /onboarding asks for the other three.
        steps={<AuthSteps steps={SETUP_STEPS} current={0} />}
        onSubmit={handleSubmit}
        refusal={error}
        actions={
          <Button type="submit" disabled={loading} className={AUTH_BUTTON}>
            {loading && <Spinner className="size-3.5" />}
            {loading ? "Creating account…" : "Continue"}
          </Button>
        }
      >
        <CreateSurfaceField label="Setup code" htmlFor="setup_token" error={errorFor("setup_token")}>
          <Input
            id="setup_token"
            name="setup_token"
            type="password"
            autoComplete="one-time-code"
            autoCapitalize="none"
            spellCheck={false}
            value={setupCode}
            onChange={(e) => {
              setSetupCode(e.target.value)
              clearFor("setup_token")
            }}
            required
            className={AUTH_INPUT}
            {...invalid("setup_token")}
          />
        </CreateSurfaceField>
        <CreateSurfaceField label="Full name" htmlFor="full_name" error={errorFor("full_name")}>
          <Input
            id="full_name"
            autoComplete="name"
            value={fullName}
            onChange={(e) => {
              setFullName(e.target.value)
              clearFor("full_name")
            }}
            placeholder="Alex Johnson"
            required
            className={AUTH_INPUT}
            {...invalid("full_name")}
          />
        </CreateSurfaceField>
        <CreateSurfaceField label="Email" htmlFor="email">
          <Input
            id="email"
            type="email"
            autoComplete="email"
            value={email}
            onChange={(e) => setEmail(e.target.value)}
            placeholder="you@company.com"
            required
            className={AUTH_INPUT}
          />
        </CreateSurfaceField>
        <CreateSurfaceField label="Password" htmlFor="password" error={errorFor("password")}>
          <AuthPasswordInput
            id="password"
            value={password}
            onChange={(e) => {
              setPassword(e.target.value)
              clearFor("password")
            }}
            placeholder="At least 8 characters"
            required
            autoComplete="new-password"
            rule
            {...invalid("password")}
          />
        </CreateSurfaceField>
        {/* Confirmation, same as /signup. This is the one account on the
            instance that owns the workspace, it is created before any
            session exists, and a typo here is only discoverable at the
            next sign-in — by which point the only way back in is a
            password reset the fresh install may not be able to send. */}
        <CreateSurfaceField label="Confirm password" htmlFor="confirm_password" error={errorFor("confirm_password")}>
          <AuthPasswordInput
            id="confirm_password"
            value={confirmPassword}
            onChange={(e) => {
              setConfirmPassword(e.target.value)
              clearFor("confirm_password")
            }}
            placeholder="Repeat it"
            required
            autoComplete="new-password"
            {...invalid("confirm_password")}
          />
        </CreateSurfaceField>
      </AuthCard>
    </AuthScreen>
  )
}
