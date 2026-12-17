import { existsSync, readFileSync } from "node:fs"
import { describe, expect, it } from "vitest"

describe("local diagnostics distribution", () => {
  it.each(["Dockerfile", "Makefile", ".goreleaser.yml", ".github/workflows/release.yml",
    ".github/workflows/nightly.yml", "scripts/deploy-dev.sh", "next.config.ts", "package.json",
    "instrumentation-client.ts", "app/error.tsx", "app/global-error.tsx", "app/(dashboard)/error.tsx",
    "components/features/chat/turn-renderer.tsx", "app/(onboarding)/onboarding/page.tsx"])(
    "%s has no bundled reporting target or browser SDK", (path) => {
      expect(readFileSync(path, "utf8")).not.toMatch(/SENTRY_DSN|@sentry\/nextjs|crashreport\.DSN|system\/telemetry/)
    },
  )

  it.each(["client", "server", "edge"])("has no Next.js %s initializer", (runtime) => {
    expect(existsSync(`sentry.${runtime}.config.ts`)).toBe(false)
  })
})
