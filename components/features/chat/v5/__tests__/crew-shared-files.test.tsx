import { beforeEach, describe, expect, it, vi } from "vitest"
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react"

const apiFetch = vi.fn()
vi.mock("@/lib/api-fetch", async importOriginal => ({ ...(await importOriginal<typeof import("@/lib/api-fetch")>()), apiFetch: (...args: unknown[]) => apiFetch(...args) }))

import { AttachmentAudienceNotice, attachmentShare, useAttachmentAudience } from "../../composer/attachment-audience"
import { CrewSharedFiles } from "../panel/tabs/crew-shared-files"

const json = (body: unknown, status = 200) => Promise.resolve(new Response(JSON.stringify(body), { status }))

describe("who sees an attached file", () => {
  beforeEach(() => useAttachmentAudience.setState({ keepInChat: {} }))

  it("says the crew sees files, the text stays private, and the switch keeps them in the chat", () => {
    render(<AttachmentAudienceNotice agentId="a1" crew={{ crewId: "c1", crewName: "Finance" }} />)
    expect(screen.getByTestId("attachment-audience")).toHaveTextContent("Files you attach here are shared with crew Finance. The message text stays private.")
    expect(attachmentShare("a1", { crewId: "c1", crewName: "Finance" })).toBe("crew")
    fireEvent.click(screen.getByRole("button", { name: "Keep in this chat" }))
    expect(screen.getByTestId("attachment-audience")).toHaveAttribute("data-audience", "chat")
    expect(screen.getByTestId("attachment-audience")).toHaveTextContent("Files you attach here stay in this chat and aren't shared with Finance. If the agent saves a copy, its crew may be able to open that copy.")
    expect(attachmentShare("a1", { crewId: "c1", crewName: "Finance" })).toBe("chat")
    // With little room: fewer words, the same truth.
    expect(screen.getByText("Files stay in this chat; agent copies may not")).toBeInTheDocument()
    // The choice is per agent.
    expect(attachmentShare("a2", { crewId: "c1", crewName: "Finance" })).toBe("crew")
  })

  it("shows nothing and keeps files in the chat when the agent has no crew", () => {
    const { container } = render(<AttachmentAudienceNotice agentId="a1" crew={null} />)
    expect(container).toBeEmptyDOMElement()
    expect(attachmentShare("a1", null)).toBe("chat")
  })
})

describe("files shared with the crew", () => {
  const files = [
    { id: "f1", filename: "Plan.xlsx", content_type: "x", size_bytes: 2048, created_at: "2026-12-08T10:00:00Z", uploaded_by: "Alice" },
    { id: "f2", filename: "Notes.txt", content_type: "text/plain", size_bytes: 10, created_at: "2026-12-08T09:00:00Z" },
    { id: "f3", filename: "Budget.xlsx", content_type: "x", size_bytes: 10, created_at: "2026-12-08T08:00:00Z", document: { page_id: "p3", slug: "shared-p3", application: "gridcraft", state: "ready" } },
  ]
  beforeEach(() => apiFetch.mockReset())

  it("lists them, opens a ready document directly and asks the server to make one otherwise", async () => {
    apiFetch.mockImplementation((raw: unknown, init?: RequestInit) => {
      const url = String(raw ?? "")
      if (url.startsWith("/api/v1/crews/c1/shared-files?")) return json({ files })
      if (url.startsWith("/api/v1/crews/c1/shared-files/f1/document") && init?.method === "POST") return json({ page_id: "p1", token: "t", version: "1" }, 201)
      return json({}, 404)
    })
    const navigate = vi.fn()
    render(<CrewSharedFiles workspaceId="ws" crewId="c1" crewName="Finance" navigate={navigate} />)
    expect(await screen.findByText("Shared with Finance")).toBeInTheDocument()
    expect(screen.getByText("Plan.xlsx")).toBeInTheDocument()
    // No application opens plain text: it downloads.
    expect(screen.queryByRole("button", { name: "Open Notes.txt" })).toBeNull()
    await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Open Budget.xlsx" })) })
    expect(navigate).toHaveBeenLastCalledWith("/artifacts/p3?workspace_id=ws")
    expect(apiFetch.mock.calls.some(([u]) => String(u).includes("/f3/document"))).toBe(false)
    await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Open Plan.xlsx" })) })
    await waitFor(() => expect(navigate).toHaveBeenLastCalledWith("/artifacts/p1?workspace_id=ws"))
  })

  it("opens a shared Word file as the crew's Word document, and says when Word couldn't read it", async () => {
    const word = [{ id: "f4", filename: "Brief.docx", content_type: "x", size_bytes: 10, created_at: "2026-12-08T07:00:00Z" },
      { id: "f5", filename: "Broken.docx", content_type: "x", size_bytes: 10, created_at: "2026-12-08T06:00:00Z" }]
    apiFetch.mockImplementation((raw: unknown, init?: RequestInit) => {
      const url = String(raw ?? "")
      if (url.startsWith("/api/v1/crews/c1/shared-files?")) return json({ files: word })
      if (url.startsWith("/api/v1/crews/c1/shared-files/f4/document") && init?.method === "POST") return json({ page_id: "p4", application_id: "wordcraft", version: "1" }, 201)
      if (url.startsWith("/api/v1/crews/c1/shared-files/f5/document") && init?.method === "POST") return json({ code: "conversion_failed", error: "x" }, 422)
      return json({}, 404)
    })
    const navigate = vi.fn()
    render(<CrewSharedFiles workspaceId="ws" crewId="c1" navigate={navigate} />)
    const open = await screen.findByRole("button", { name: "Open Brief.docx" })
    expect(open).toHaveAttribute("title", "Open in Word in Artifacts")
    await act(async () => { fireEvent.click(open) })
    await waitFor(() => expect(navigate).toHaveBeenLastCalledWith("/artifacts/p4?workspace_id=ws"))
    await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Open Broken.docx" })) })
    expect(await screen.findByRole("alert")).toHaveTextContent("Word couldn't read this file")
    expect(navigate).toHaveBeenCalledTimes(1)
  })

  it.each([["Report.pdf", "PDF"], ["Plan.DXF", "CAD"], ["Hero.figcraft", "FigCraft"], ["Pitch.pptx", "Presentation"]])("opens %s in %s", async (filename, app) => {
    apiFetch.mockImplementation((raw: unknown) => String(raw ?? "").startsWith("/api/v1/crews/c1/shared-files?") ? json({ files: [{ ...files[0], filename }] }) : json({ page_id: "p9" }, 201))
    const navigate = vi.fn()
    render(<CrewSharedFiles workspaceId="ws" crewId="c1" navigate={navigate} />)
    const open = await screen.findByRole("button", { name: `Open ${filename}` })
    expect(open).toHaveAttribute("title", `Open in ${app} in Artifacts`)
    await act(async () => { fireEvent.click(open) })
    await waitFor(() => expect(navigate).toHaveBeenLastCalledWith("/artifacts/p9?workspace_id=ws"))
  })

  it("explains when the person who shared it has not opened it yet", async () => {
    apiFetch.mockImplementation((raw: unknown) => {
      const url = String(raw ?? "")
      if (url.startsWith("/api/v1/crews/c1/shared-files?")) return json({ files: [files[0]] })
      return json({ code: "not_opened", error: "x" }, 409)
    })
    const navigate = vi.fn()
    render(<CrewSharedFiles workspaceId="ws" crewId="c1" navigate={navigate} />)
    const open = await screen.findByRole("button", { name: "Open Plan.xlsx" })
    await act(async () => { fireEvent.click(open) })
    expect(await screen.findByRole("alert")).toHaveTextContent("has not opened it yet")
    expect(navigate).not.toHaveBeenCalled()
  })

  it("says up front that a file not yet opened by its sharer only downloads", async () => {
    apiFetch.mockImplementation((raw: unknown) => {
      const url = String(raw ?? "")
      if (url.startsWith("/api/v1/crews/c1/shared-files?")) return json({ files: [{ ...files[0], can_open: false, uploaded_by: "Alice" }] })
      return json({}, 404)
    })
    render(<CrewSharedFiles workspaceId="ws" crewId="c1" navigate={vi.fn()} />)
    expect(await screen.findByTestId("crew-shared-not-opened")).toHaveTextContent("Download only")
    expect(screen.getByTestId("crew-shared-not-opened")).toHaveAttribute("title", expect.stringContaining("Alice has not opened it"))
    expect(screen.queryByRole("button", { name: "Open Plan.xlsx" })).toBeNull()
    expect(screen.getByRole("button", { name: "Download Plan.xlsx" })).toBeInTheDocument()
  })

  it("leaves out the files this chat already lists under Attachments", async () => {
    apiFetch.mockImplementation(() => json({ files }))
    const { rerender, container } = render(<CrewSharedFiles workspaceId="ws" crewId="c1" exclude={new Set(["f1"])} />)
    expect(await screen.findByText("Notes.txt")).toBeInTheDocument()
    expect(screen.queryByText("Plan.xlsx")).toBeNull()
    rerender(<CrewSharedFiles workspaceId="ws" crewId="c1" exclude={new Set(["f1", "f2", "f3"])} />)
    expect(container).toBeEmptyDOMElement()
  })

  it("renders nothing when nothing is shared or the crew is out of reach", async () => {
    apiFetch.mockImplementation(() => json({ error: "Only members" }, 403))
    const { container } = render(<CrewSharedFiles workspaceId="ws" crewId="c1" />)
    await waitFor(() => expect(apiFetch).toHaveBeenCalled())
    expect(container).toBeEmptyDOMElement()
  })
})
