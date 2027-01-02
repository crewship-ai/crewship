import { StatusPill } from "@/components/ui/status-pill"
import { cleanup, render, screen } from "@testing-library/react"
import { afterEach, expect, it } from "vitest"
import { parseArtifactProject } from "@/components/features/chat/artifact-context/projects/client"
import { sharedStatus } from "../sharing/shared-label"

afterEach(cleanup)

const answer = { page_id: "p1", can_write: true, latest_version: 3, shared_version: 3, versions: [], comments: [], manifest: { version: 3, entrypoint: "index.html", files: [{ path: "index.html", media_type: "text/html", content: "<p>Hi</p>" }] } }

it.each([
  ["private", { private_audience: true }, "Was shared v3", "muted"],
  ["not private", { private_audience: false }, "Shared v3", "success"],
  ["an answer that does not say", {}, "Shared v3", "success"],
  ["an answer that makes no sense", { private_audience: "yes" }, "Shared v3", "success"],
])("names the version marked as shared by the snapshot's own answer: %s", (_name, more, text, tone) => {
  const snapshot = parseArtifactProject({ ...answer, ...more })!
  render(<StatusPill {...sharedStatus(snapshot.private_audience, snapshot.shared_version)} />)
  expect(screen.getByText(text).closest("[data-slot=status-pill]")).toHaveAttribute("data-tone", tone)
})
