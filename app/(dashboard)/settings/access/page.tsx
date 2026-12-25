"use client"

import { Suspense } from "react"

import { AccessOverviewPage } from "@/components/features/settings/access-overview/access-overview-page"

// The page reads ?member= through useSearchParams, which a static export only
// renders inside a Suspense boundary.
export default function SettingsAccessPage() {
  return (
    <Suspense>
      <AccessOverviewPage />
    </Suspense>
  )
}
