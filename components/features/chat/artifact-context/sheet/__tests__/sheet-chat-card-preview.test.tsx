import { act, cleanup, render, screen } from "@testing-library/react"
import { afterEach, expect, it, vi } from "vitest"

vi.mock("@/hooks/use-pages", () => ({ usePage: () => ({ page: { id: "pg_1", slug: "plan", name: "Plan", artifactKind: "sheet" }, loading: false, notFound: false }) }))
vi.mock("../../projects/artifact-viewer-context", () => ({ useArtifactViewer: () => ({ workspaceId: "ws1" }) }))
vi.mock("@/components/features/artifacts-library/content-preview", () => ({
  ContentPreview: ({ revision }: { revision?: string }) => <i data-testid="preview">{revision ?? "none"}</i>,
}))

import { publishAgentVersion } from "@/lib/mooring/native-agent-version"
import { SheetChatCard } from "../sheet-chat-card"

afterEach(cleanup)
const shown = () => screen.getByTestId("preview").textContent

it("refreshes the cells of an earlier card when the agent changes the Sheet again", () => {
  render(<SheetChatCard activity={{ state: "done", pageId: "pg_1", slug: "plan" }} turnStreaming={false} />)
  expect(shown()).toBe("none")
  act(() => publishAgentVersion({ pageId: "pg_1", version: "9" }))
  expect(shown()).toBe("9")
  // An old result read back from history, or another Sheet, changes nothing.
  act(() => { publishAgentVersion({ pageId: "pg_1", version: "8" }); publishAgentVersion({ pageId: "pg_2", version: "12" }) })
  expect(shown()).toBe("9")
  act(() => publishAgentVersion({ pageId: "pg_1", version: "10" }))
  expect(shown()).toBe("10")
})
