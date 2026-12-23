import { describe, expect, it } from "vitest"
import { toPageView, type WirePage } from "@/hooks/use-pages"
import { ARTIFACT_KINDS, artifactKind, artifactKindOfPage, comingKinds, creatableKinds, NO_CAPABILITIES, type ArtifactCapabilities } from "../artifact-kinds"

const ALL: ArtifactCapabilities = { projects: true, dashboards: true, slides: true, documents: true, sheets: true, pages: true, craftFiles: { pdfcraft: true, cadcraft: true, figcraft: true, deckcraft: true } }

describe("artifact kind registry", () => {
  it("is one ordered list with the library's keys and families", () => {
    expect(ARTIFACT_KINDS.map(k => [k.key, k.family])).toEqual([
      ["project", "web"], ["dashboard", "web"], ["page", "web"],
      ["docs", "document"], ["word", "document"], ["sheet", "document"], ["slides", "document"], ["design", "document"], ["pdf", "document"], ["cad", "document"], ["fig", "document"], ["presentation", "document"],
    ])
    for (const k of ARTIFACT_KINDS) {
      expect(k.label && k.plural && k.description && k.viewer).toBeTruthy()
      expect(k.icon).toBeTruthy()
    }
    expect(artifactKind("sheet").uploadExtensions).toEqual([".xlsx", ".xlsm", ".csv"])
    expect(artifactKind("word").uploadExtensions).toEqual([".docx"])
    expect(artifactKind("project").uploadExtensions).toEqual([])
    expect(artifactKind("project").make).toBe("agent")
    expect(artifactKind("word").make).toBe("edit")
    expect(artifactKind("page").make).toBe("panels")
  })

  it("creates only kinds that work today, in registry order", () => {
    expect(creatableKinds(ALL).map(k => k.key)).toEqual(["project", "word", "sheet", "pdf", "cad", "fig", "presentation"])
    expect(creatableKinds(NO_CAPABILITIES)).toEqual([])
    expect(creatableKinds({ ...NO_CAPABILITIES, documents: true, pages: true }).map(k => k.key)).toEqual(["page", "word"])
  })

  it("neither offers nor announces the parked kinds, and still names an existing one", () => {
    const every = { ...ALL, docs: true, designs: true }
    for (const key of ["docs", "slides", "design"] as const) {
      expect(artifactKind(key).live(every)).toBe(false)
      expect(comingKinds(every).map(k => k.key)).not.toContain(key)
      expect(artifactKind(key).label).toBeTruthy()
    }
    expect(artifactKindOfPage(toPageView({ id: "canvas", slug: "canvas", name: "Canvas", artifact_kind: "design" } as WirePage))).toBe("design")
  })

  it("offers Presentation only while DeckCraft can create one, and never announces it as coming", () => {
    for (const caps of [{ ...ALL, craftFiles: { figcraft: true } }, { ...ALL, craftFiles: undefined }, { ...ALL, pages: false }]) expect(artifactKind("presentation").live(caps)).toBe(false)
    expect(comingKinds({ ...ALL, craftFiles: {} }).map(k => k.key)).not.toContain("presentation")
    expect(artifactKindOfPage(toPageView({ id: "d", slug: "d", name: "D", artifact_kind: "file", native_craft_application: "deckcraft" } as WirePage))).toBe("presentation")
    // Existing Slides stay Slides.
    expect(artifactKindOfPage(toPageView({ id: "s", slug: "s", name: "S", has_slides: true } as WirePage))).toBe("slides")
  })

  it("offers Word only for a Word editor, never for the Doc format that opens as Docs", () => {
    expect(artifactKind("word").live({ ...ALL, docs: true, words: false })).toBe(false)
    expect(artifactKind("word").live({ ...ALL, docs: true, words: true })).toBe(true)
    // An older capability source without the split keeps offering Word.
    expect(artifactKind("word").live(ALL)).toBe(true)
  })

  it("needs page creation for every direct kind and the server's project availability for agent kinds", () => {
    expect(artifactKind("word").live({ ...ALL, pages: false })).toBe(false)
    expect(artifactKind("sheet").live({ ...ALL, pages: false })).toBe(false)
    expect(artifactKind("project").live({ ...ALL, projects: false })).toBe(false)
    // One App: a dashboard is never offered beside it, and panels alone are the App where agents cannot make one.
    expect(artifactKind("dashboard").live(ALL)).toBe(false)
    expect(creatableKinds({ ...ALL, projects: false })[0]).toMatchObject({ key: "page", label: "App" })
    expect(creatableKinds(ALL)[0].templates).toContain("Support SLA")
    expect(creatableKinds({ ...ALL, dashboards: false })[0].templates).not.toContain("Support SLA")
  })

  it("needs page creation for agent-made kinds too, as the server's create check does (#4534)", () => {
    // A Viewer's availability read says projects are enabled; only the role or page.create may create.
    const viewer: ArtifactCapabilities = { ...ALL, designs: true, pages: false }
    expect(artifactKind("project").live(viewer)).toBe(false)
    expect(artifactKind("dashboard").live(viewer)).toBe(false)
    expect(artifactKind("slides").live(viewer)).toBe(false)
    expect(creatableKinds(viewer)).toEqual([])
    expect(creatableKinds({ ...ALL, designs: true }).map(k => k.key)).toEqual(["project", "word", "sheet", "pdf", "cad", "fig", "presentation"])
  })

  it("reads a Page's kind from what the server says it stores", () => {
    const page = (over: Partial<WirePage>) => toPageView({ id: "p", slug: "p", name: "P", ...over } as WirePage)
    expect(artifactKindOfPage(page({ artifact_kind: "dashboard" }))).toBe("dashboard")
    expect(artifactKindOfPage(page({ has_workbook: true }))).toBe("sheet")
    expect(artifactKindOfPage(page({ has_document: true }))).toBe("word")
    expect(artifactKindOfPage(page({ has_slides: true }))).toBe("slides")
    expect(artifactKindOfPage(page({ panel_count: 2 } as Partial<WirePage>))).toBe("page")
  })
})
