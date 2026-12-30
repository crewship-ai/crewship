"use client"

import dynamic from "next/dynamic"

import { AppFrame } from "@/components/layout/app-frame"
import { BareNotFound } from "@/components/layout/bare-not-found"
import { useAuthAvailable, useSessionSafe } from "@/hooks/use-auth"

// Next puts this file's imports on every page, the login page included, so the
// app shell loads only for a signed-in person who needs it.
const NotFoundInShell = dynamic(() => import("@/components/layout/not-found-state").then((m) => m.NotFoundInShell))
const DashboardLayout = dynamic(() => import("@/app/(dashboard)/layout"), { loading: () => <AppFrame /> })

/**
 * Unknown route (Harbor 2 G05) under `next dev`/`next start`, and the
 * exported 404.html. On the static-export deployment the Go backend serves
 * the root index.html for an unknown path instead, and the dashboard layout
 * shows the same states itself (components/layout/not-found-state.tsx).
 *
 * Signed in, it renders inside the app shell — rail, top bar, Search — so the
 * person is not thrown out of the app by an old link. Signed out (or outside
 * the auth provider), it is the bare state on the ground with the lockup.
 */
export default function NotFound() {
  const authAvailable = useAuthAvailable()
  const { status } = useSessionSafe()
  if (authAvailable && status === "loading") return <AppFrame />
  if (authAvailable && status === "authenticated") {
    return (
      <DashboardLayout>
        <NotFoundInShell />
      </DashboardLayout>
    )
  }
  return <BareNotFound />
}
