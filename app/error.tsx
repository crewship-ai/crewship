"use client"

import { useEffect } from "react"

import { BareState } from "@/components/layout/app-frame"
import { PageError } from "@/components/layout/page-state"
import { CopyErrorDetails } from "@/components/layout/copy-error-details"

/**
 * The app itself crashed above the dashboard's own boundary (Harbor 2 G07).
 * No app frame — the frame may be what failed — just the error card on the
 * ground with the lockup, and Reload.
 */
export default function Error({
  error,
  reset,
}: {
  error: Error & { digest?: string }
  reset: () => void
}) {
  useEffect(() => {
    console.error("App error boundary caught:", error)
  }, [error])

  return (
    <BareState>
      <PageError
        title="Crewship hit an error"
        description="Reload to try again. If it keeps happening, copy the details for support."
        onRetry={reset}
        retryLabel="Reload"
        errorId={error.digest}
        actions={<CopyErrorDetails digest={error.digest} />}
      />
    </BareState>
  )
}
