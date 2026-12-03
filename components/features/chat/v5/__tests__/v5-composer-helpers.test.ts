import { afterEach, describe, expect, it, vi } from "vitest"
import { screenshotName, screenCaptureSupported } from "../composer/v5-capture"
import { formatElapsed } from "../composer/use-dictation"
import { refusalReason } from "../composer/v5-attachment-refusals"
import { composerModesEnabled } from "../composer/v5-modes"

afterEach(() => { vi.unstubAllEnvs() })

describe("composer helpers", () => {
  it("names a screenshot by its local time", () => {
    expect(screenshotName(new Date(2026, 11, 2, 9, 5, 7))).toBe("Screenshot 2026-12-02 at 09.05.07.png")
  })

  it("has no screen capture without the API", () => {
    expect(screenCaptureSupported()).toBe(false)
  })

  it("formats elapsed listening time", () => {
    expect(formatElapsed(0)).toBe("0:00")
    expect(formatElapsed(7_400)).toBe("0:07")
    expect(formatElapsed(92_000)).toBe("1:32")
  })

  it("gives each refusal a short reason", () => {
    expect(refusalReason("too_large")).toBe("Larger than 25 MB")
    expect(refusalReason("empty")).toBe("The file is empty")
    expect(refusalReason("too_many")).toBe("At most 10 files per message")
  })

  it("keeps modes off unless their own flag is on", () => {
    expect(composerModesEnabled()).toBe(false)
    vi.stubEnv("NEXT_PUBLIC_CHAT_V5_MODES", "true")
    expect(composerModesEnabled()).toBe(true)
  })
})
