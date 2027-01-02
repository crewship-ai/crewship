"use client"

import { BareState } from "@/components/layout/app-frame"
import { PageNotFound } from "@/components/layout/page-state"

// Keep the public 404 independent of the dashboard menu and command palette.
export const missingPage = {
  title: "This page doesn’t exist",
  description: "The link may be old, or the page was moved.",
  primary: { label: "Go to Dashboard", href: "/" },
}

export function BareNotFound() {
  return (
    <BareState>
      <PageNotFound {...missingPage} />
    </BareState>
  )
}
