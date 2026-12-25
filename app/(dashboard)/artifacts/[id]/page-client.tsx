"use client"

import { useEffect } from "react"
import { useRouter, useSearchParams } from "next/navigation"
import { Skeleton } from "@/components/ui/skeleton"
import { useUrlSegment } from "@/lib/use-url-segment"
import { ArtifactAddressPage } from "@/components/features/artifact-address/address-page"
import { ArtifactsRoute } from "@/components/features/artifacts-library/artifacts-route"
import { LaterArtifactDetail } from "@/components/features/artifacts-library/later"
import { mayBeAddress } from "@/lib/pages/artifact-address"

// The static export serves artifacts/_.html for every ID and useParams() keeps
// returning that "_" placeholder, so the ID is read from the live URL.
const ID = /^\/artifacts\/([^/]+)\/?$/
/** `@<id>`, the form the CLI and `/pages/@<id>` use. `@` is never part of an ID or a slug. */
const AT_ID = /^@([A-Za-z0-9_-]{1,128})$/

// Opened by ID, the detail is fetched while the session and the catalog are still being read. A short address shows
// the shared version alone and does not need it.
const opened = typeof window === "undefined" ? undefined : ID.exec(window.location.pathname)?.[1]
if (opened && opened !== "_" && !mayBeAddress(opened)) LaterArtifactDetail.start().catch(() => {})

/** /artifacts/<id>: the library with that artifact open; /artifacts/<short address>: its shared version alone. The exported `_` shell alone is the library. */
export function ArtifactDetailRoute() {
  const id = useUrlSegment(ID)
  const params = useSearchParams()
  const router = useRouter()
  // Moves by address alone, before any read, so it answers the same for every ID.
  const atId = id === null ? null : AT_ID.exec(id)?.[1] ?? null
  useEffect(() => {
    if (atId) router.replace(`/artifacts/${encodeURIComponent(atId)}${params?.toString() ? `?${params.toString()}` : ""}`)
  }, [atId]) // eslint-disable-line react-hooks/exhaustive-deps
  if (id === null || atId) return <Skeleton className="m-6 h-12" />
  // One tree for both kinds of address: an older /artifacts/<slug> becomes /artifacts/<id> while its artifact is open.
  return <ArtifactAddressPage name={mayBeAddress(id) ? id : null} fallback={<ArtifactsRoute item={id !== "_" ? id : null} />} />
}
