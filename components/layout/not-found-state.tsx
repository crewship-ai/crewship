"use client"

import { useEffect, useReducer } from "react"
import { useRouter } from "next/navigation"
import { Search } from "lucide-react"

import { missingPage } from "@/components/layout/bare-not-found"
import { PageNotFound } from "@/components/layout/page-state"
import { SubBar } from "@/components/layout/sub-bar"
import { isKnownAppPath } from "@/lib/app-routes"
import { legacyAppAddress } from "@/lib/legacy-app-address"
import { useAppStore } from "@/lib/store"

/**
 * The missing path as words to search: "/routnes/weekly-scan" becomes
 * "routnes weekly scan", so the palette finds the routine that was meant.
 */
export function paletteQueryForPath(pathname: string): string {
  let path = pathname
  try {
    path = decodeURIComponent(pathname)
  } catch {
    // A malformed escape: search the raw text.
  }
  return path.split(/[/\-_\s]+/).filter(Boolean).join(" ")
}

/** The 404 inside the app: the shell stays, the content says what happened. */
export function NotFoundInShell() {
  const openCommandPalette = useAppStore((s) => s.openCommandPalette)
  const router = useRouter()
  // An old address that has a replacement moves there instead of a dead end (G04).
  // Read from the live URL: on the static export the router may report "/" here.
  // This state renders only once the session is known, never in the hydrating pass.
  const moved = typeof window === "undefined" ? null : legacyAppAddress(window.location.pathname, window.location.search)
  useEffect(() => { if (moved) router.replace(moved) }, [moved]) // eslint-disable-line react-hooks/exhaustive-deps
  if (moved) return null
  // Search opens the palette with the missing path typed in (CHR-03, G05).
  const openPalette = () =>
    openCommandPalette(typeof window === "undefined" ? "" : paletteQueryForPath(window.location.pathname))
  return (
    <>
      <SubBar icon={Search} title="Not found" ariaLabel="Not found" />
      <PageNotFound
        {...missingPage}
        secondary={{ label: "Search", icon: Search, onClick: openPalette }}
      />
    </>
  )
}

/**
 * Whether the address bar holds a path the app has no page for.
 *
 * On the static-export deployment the Go backend answers such a path with
 * the root index.html (SPA fallback), so it is the DASHBOARD page that
 * hydrates and Next's not-found.tsx never runs; the router may even report
 * "/" as the pathname. The real URL is therefore read from window.location.
 *
 * During a client navigation the router renders the new page before it
 * writes the URL, so the check re-runs after every pathname change, once
 * the address bar is current. In the static build there is no window and it
 * answers false; callers read it only once the session is known, which is
 * never the first (hydrating) render, so the markup still matches.
 */
export function useUnknownAppPath(pathname: string | null): boolean {
  const [, recheck] = useReducer((n: number) => n + 1, 0)
  useEffect(() => { recheck() }, [pathname])
  if (pathname && pathname !== "/" && !isKnownAppPath(pathname)) return true
  if (typeof window === "undefined") return false
  return !isKnownAppPath(window.location.pathname)
}
