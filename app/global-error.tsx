"use client"

import "./globals.css"


import { BareState } from "@/components/layout/app-frame"
import { PageError } from "@/components/layout/page-state"
import { CopyErrorDetails } from "@/components/layout/copy-error-details"
import { globalErrorScheme } from "@/lib/theme/global-error-scheme"

export default function GlobalError({
  error,
  reset,
}: {
  error: Error & { digest?: string }
  reset: () => void
}) {
  // Harbor 2 G07: the same error card as every other failure, from the app's
  // own tokens (globals.css is imported above, not inherited from the layout
  // that crashed), on the ground with the lockup.
  return (
    <html lang="en" className={globalErrorScheme() === "dark" ? "dark" : undefined}>
      <body className="font-sans antialiased">
        <BareState>
          <PageError
            title="Crewship couldn’t start this page"
            description="Reload to try again. If it keeps happening, copy the details for support."
            onRetry={reset}
            retryLabel="Reload"
            errorId={error.digest}
            actions={<CopyErrorDetails digest={error.digest} />}
          />
        </BareState>
      </body>
    </html>
  )
}
