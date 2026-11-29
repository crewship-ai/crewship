import { describe, it, expect, vi, beforeEach } from "vitest"
import { render, screen, cleanup, fireEvent } from "@testing-library/react"
import { WordMessageChip } from "../word-message-chip"

const usePage = vi.fn()
vi.mock("@/hooks/use-pages", () => ({ usePage: (...args: unknown[]) => usePage(...args) }))

const chip = (over: Partial<Parameters<typeof WordMessageChip>[0]> = {}) => {
  const props = { workspaceId: "ws1", pageId: "pg_1", allowed: false, blocked: null as string | null, sending: false, versionKnown: true, onAllowedChange: vi.fn(), onRemove: vi.fn(), ...over }
  render(<WordMessageChip {...props} />)
  return props
}

describe("WordMessageChip", () => {
  beforeEach(() => { cleanup(); usePage.mockReset(); usePage.mockReturnValue({ page: { id: "pg_1", name: "Meeting notes" }, notFound: false }) })

  it("names the document and says the agent only reads it while the choice is off", () => {
    chip()
    expect(screen.getByRole("group", { name: "Word document for this message" })).toHaveTextContent("Meeting notes")
    const choice = screen.getByRole("switch", { name: /Allow agent edits/ })
    expect(choice).not.toBeChecked()
    expect(choice).toHaveAccessibleDescription(/may read this document with the message\. It does not change it\./)
  })

  it("says the agent may add to it in this message only once allowed", () => {
    chip({ allowed: true })
    expect(screen.getByRole("switch", { name: /Allow agent edits/ })).toBeChecked()
    expect(screen.getByRole("group", { name: "Word document for this message" })).toHaveTextContent("add to it in this message only")
  })

  it("passes the person's choice on and removes the document from the message", () => {
    const props = chip()
    fireEvent.click(screen.getByRole("switch", { name: /Allow agent edits/ }))
    expect(props.onAllowedChange).toHaveBeenCalledWith(true)
    fireEvent.click(screen.getByRole("button", { name: "Remove Meeting notes from this message" }))
    expect(props.onRemove).toHaveBeenCalled()
  })

  it("offers no choice until a saved version is known, or while sending or blocked", () => {
    chip({ versionKnown: false })
    expect(screen.getByRole("switch", { name: /Allow agent edits/ })).toBeDisabled()
    cleanup(); chip({ sending: true })
    expect(screen.getByRole("switch", { name: /Allow agent edits/ })).toBeDisabled()
    cleanup(); chip({ blocked: "This message carries a Page." })
    expect(screen.getByRole("switch", { name: /Allow agent edits/ })).toBeDisabled()
    expect(screen.getByRole("group", { name: "Word document for this message" })).toHaveTextContent("This message carries a Page.")
  })

  it("shows why the choice was turned off", () => {
    chip({ notice: "The Word document changed. Turn Allow agent edits on again to send this message with it." })
    expect(screen.getByRole("group", { name: "Word document for this message" })).toHaveTextContent("The Word document changed.")
  })
})
