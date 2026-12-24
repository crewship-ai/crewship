import { render } from "@testing-library/react"
import { beforeEach, expect, it, vi } from "vitest"
import type { LibraryItem } from "../../../library-items"

const seen = vi.hoisted(() => vi.fn())
vi.mock("../../../native-editor", () => ({ ArtifactNativeEditor: (p: { fileName?: string }) => { seen(p.fileName); return null } }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ status: "authenticated", data: { user: { id: "u1" } } }) }))

import { CraftBody } from "../craft-body"

const show = (craftApp: string) => render(<CraftBody workspaceId="w" craft={null} onStatus={vi.fn()} onAvailability={vi.fn()} placeLease={vi.fn()} fallback={null}
  item={{ slug: "review", name: "Q3 review", kind: "file", native: true, pageId: "p1", craftApp } as unknown as LibraryItem} />)
beforeEach(() => { seen.mockReset() })

it.each(["deckcraft", "pdfcraft", "cadcraft", "figcraft"])("gives the document's name to the editor of a %s file", app => {
  show(app)
  expect(seen).toHaveBeenLastCalledWith("Q3 review")
})

it.each(["gridcraft", "wordcraft"])("leaves the name of a %s document to its own editor", app => {
  show(app)
  expect(seen).toHaveBeenLastCalledWith(undefined)
})
