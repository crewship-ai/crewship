import { AppWindow, DraftingCompass, FileText, FileType, Frame, LayoutDashboard, NotebookText, PanelsTopLeft, Presentation, Shapes, Sheet, type LucideIcon } from "lucide-react"
import type { PageView } from "@/hooks/use-pages"
import { ACCENT, type Accent, type AccentName } from "@/lib/concept-accents"

/**
 * The one registry of artifact kinds. The library, its New artifact dialog and
 * the chat "+" menu all read it, so a new kind is one entry here and no UI
 * change. Keys match the library's kinds and the server's `artifact_kind`.
 */
export type ArtifactKindKey = "project" | "dashboard" | "page" | "docs" | "word" | "sheet" | "slides" | "design" | "pdf" | "cad" | "fig"

/** Web kinds render as screens or panels; document kinds are files with an editor. */
export type ArtifactFamily = "web" | "document"

/**
 * How a new one comes to exist: an agent writes v1 (`agent`), a person opens
 * an empty Craft holding the lock (`edit`), or an empty Page waits for crews
 * to add panels (`panels`).
 */
export type ArtifactMake = "agent" | "edit" | "panels" | "canvas" | "upload"

/** What the current workspace and build can actually serve. Unknown is false. */
export interface ArtifactCapabilities {
  /** The server reports artifact projects available for this workspace. */
  projects: boolean
  /** Collaborative Design creation is switched on for this build. */
  designs?: boolean
  /** The live Dashboard build flag. */
  dashboards: boolean
  /** The Slides build flag: decks render in the viewer. */
  slides: boolean
  /** Some document creation format is confirmed (Doc, WordCraft or commands). */
  documents: boolean
  /** The collaborative Doc format is confirmed: a new one opens as Docs. */
  docs?: boolean
  /**
   * A Word editor format is confirmed (native WordCraft, the WordCraft SDK or
   * commands). Unset falls back to `documents`, for sources without the split.
   */
  words?: boolean
  /** GridCraft workbook creation is switched on for the workspace. */
  sheets: boolean
  /** The instance administrator's mode for Word and Sheet ("open", "draining", "closed"), when the server reports it. */
  craftModes?: Partial<Record<"wordcraft" | "gridcraft", "open" | "draining" | "closed">>
  /** File applications a new file can be created in (`craft_files`): PDF, CAD and FigCraft each need their own package. */
  craftFiles?: Partial<Record<"pdfcraft" | "cadcraft" | "figcraft", boolean>>
  /** The caller may create Pages at all (role or page.create). Every kind needs it, agent-made ones too. */
  pages: boolean
}

export const NO_CAPABILITIES: ArtifactCapabilities = { projects: false, designs: false, dashboards: false, slides: false, documents: false, sheets: false, pages: false }

export interface ArtifactKindEntry {
  key: ArtifactKindKey
  family: ArtifactFamily
  label: string
  /** The label on a New artifact thumbnail when the short one is ambiguous. */
  newLabel?: string
  plural: string
  description: string
  icon: LucideIcon
  /** The kind's colour from the tested concept palette: Word blue, Sheet green, Project purple, Dashboard teal, Slides orange, Page slate. */
  accent: AccentName
  /** What opens it, in the reader's words. */
  viewer: string
  make: ArtifactMake
  /** Placeholder for the Name field. */
  placeholder: string
  templates: string[]
  /** Accepted upload extensions; empty for kinds that are not files. */
  uploadExtensions: string[]
  /** An agent can write v1 from a chat prompt ("Describe it"). */
  drafted: boolean
  /** Starters for the chat "+" menu; the person edits them before sending. */
  starterPrompts: string[]
  /** The Craft application that opens a file kind (pdfcraft, cadcraft, figcraft); the Page is stored as a file. */
  craftApp?: string
  /** A small example file the person can start from instead of uploading one. */
  sample?: { path: string; name: string }
  /** Creatable now. False for a planned kind whatever the capabilities say. */
  live: (caps: ArtifactCapabilities) => boolean
}

export const ARTIFACT_KINDS: readonly ArtifactKindEntry[] = [
  {
    key: "project", drafted: true, family: "web", accent: "purple", label: "Project", plural: "Projects", icon: AppWindow,
    description: "Screens that link together", viewer: "Screens · Select · Compare", make: "agent",
    placeholder: "Pricing site", templates: ["Pricing site", "Sign-up flow", "Landing page", "Status page"], uploadExtensions: [],
    starterPrompts: ["A three-screen pricing site: plans, compare, FAQ", "A sign-up flow with a confirmation screen"],
    // Only an agent makes a project, through the explicit project-creation intent;
    // the server admits it only for a person who may create Pages (#4534).
    live: caps => caps.pages && caps.projects,
  },
  {
    key: "dashboard", drafted: true, family: "web", accent: "teal", label: "Dashboard", plural: "Dashboards", icon: LayoutDashboard,
    description: "Numbers and tables agents keep current", viewer: "Live data with sources", make: "agent",
    placeholder: "Sales pipeline", templates: ["Sales pipeline", "Support SLA", "Cash flow", "Release health"], uploadExtensions: [],
    starterPrompts: ["Sales pipeline by stage with owners", "Support SLA for this week"],
    live: caps => caps.pages && caps.projects && caps.dashboards,
  },
  {
    key: "page", drafted: false, family: "web", accent: "slate", label: "Page", newLabel: "Page with panels", plural: "Pages", icon: PanelsTopLeft,
    description: "Monitors and queues crews keep filled", viewer: "Panels (monitors, queues)", make: "panels",
    placeholder: "Overdue invoices", templates: ["Monitor", "Approval queue", "Team board"], uploadExtensions: [],
    starterPrompts: [],
    live: caps => caps.pages,
  },
  {
    key: "docs", drafted: false, family: "document", accent: "indigo", label: "Docs", plural: "Docs", icon: NotebookText,
    description: "Write together, live", viewer: "Page · comments · versions", make: "edit",
    placeholder: "Team notes", templates: [], uploadExtensions: [],
    starterPrompts: [],
    // Created blank by a person in the Doc format; the catalogue reads that format as Docs.
    live: caps => caps.pages && caps.docs === true,
  },
  {
    key: "word", drafted: true, family: "document", accent: "sky", label: "Word", newLabel: "Word document", plural: "Word", icon: FileText,
    description: "A document, one editor at a time", viewer: "Read-only preview · Edit in WordCraft", make: "edit",
    placeholder: "Partner brief", templates: ["Proposal", "Contract summary", "Meeting minutes", "Playbook"], uploadExtensions: [".docx"],
    starterPrompts: ["A partner brief from this chat", "Turn the weekly report into a two-page memo"],
    // Only a Word editor: the Doc format opens as Docs, so it is offered there instead.
    live: caps => caps.pages && (caps.words ?? caps.documents),
  },
  {
    key: "sheet", drafted: false, family: "document", accent: "green", label: "Sheet", plural: "Sheets", icon: Sheet,
    description: "Workbook with formulas in GridCraft", viewer: "Read-only preview · Edit in GridCraft", make: "edit",
    placeholder: "Price model", templates: ["Quote", "Budget", "Invoice batch", "Hiring plan"], uploadExtensions: [".xlsx", ".xlsm", ".csv"],
    starterPrompts: ["Price model with seats and MRR", "Hiring plan for 2027"],
    live: caps => caps.pages && caps.sheets,
  },
  {
    key: "slides", drafted: true, family: "document", accent: "orange", label: "Slides", newLabel: "Slide deck", plural: "Slides", icon: Presentation,
    description: "A deck you can present", viewer: "Slides · Present · PDF", make: "agent",
    placeholder: "Quarterly review", templates: ["Quarterly review", "Project update", "Pitch"], uploadExtensions: [],
    starterPrompts: ["A six-slide quarterly review: results, risks, next steps", "A short project update for the team"],
    // An agent makes a deck like a project; the viewer renders it once the Slides flag is on.
    live: caps => caps.pages && caps.projects && caps.slides,
  },
  {
    key: "design", drafted: false, family: "document", accent: "rose", label: "Design", plural: "Designs", icon: Frame,
    description: "A shared canvas with screens", viewer: "Canvas · presence · versions", make: "canvas",
    placeholder: "Checkout flow", templates: [], uploadExtensions: [],
    starterPrompts: ["Add a Cart screen and unify the colors on this Design"],
    live: caps => caps.pages && caps.designs === true,
  },
  // PDF, CAD and FigCraft are each their own kind, offered only where their package is installed and allowed.
  {
    key: "pdf", drafted: false, family: "document", accent: "red", label: "PDF", newLabel: "PDF document", plural: "PDFs", icon: FileType,
    description: "Fill, annotate and sign a PDF in PdfCraft", viewer: "PdfCraft", make: "upload", craftApp: "pdfcraft",
    placeholder: "Signed contract", templates: [], uploadExtensions: [".pdf"], starterPrompts: [],
    sample: { path: "/craft-samples/form.pdf", name: "form.pdf" },
    live: caps => caps.pages && caps.craftFiles?.pdfcraft === true,
  },
  {
    key: "cad", drafted: false, family: "document", accent: "amber", label: "CAD", newLabel: "CAD drawing", plural: "CAD drawings", icon: DraftingCompass,
    description: "Draw and edit a DXF drawing in CADCraft", viewer: "CADCraft", make: "upload", craftApp: "cadcraft",
    placeholder: "Site plan", templates: [], uploadExtensions: [".dxf"], starterPrompts: [],
    sample: { path: "/craft-samples/apartment.dxf", name: "apartment.dxf" },
    live: caps => caps.pages && caps.craftFiles?.cadcraft === true,
  },
  {
    key: "fig", drafted: false, family: "document", accent: "purple", label: "FigCraft", newLabel: "FigCraft design", plural: "FigCraft designs", icon: Shapes,
    description: "Vector design and layouts in FigCraft", viewer: "FigCraft", make: "upload", craftApp: "figcraft",
    placeholder: "Onboarding screens", templates: [], uploadExtensions: [".figcraft"], starterPrompts: [],
    sample: { path: "/craft-samples/glass-and-vectors.figcraft", name: "glass-and-vectors.figcraft" },
    live: caps => caps.pages && caps.craftFiles?.figcraft === true,
  },
]

const BY_KEY = new Map(ARTIFACT_KINDS.map(k => [k.key, k]))

export function artifactKind(key: ArtifactKindKey): ArtifactKindEntry {
  return BY_KEY.get(key)!
}

export const KIND_ICON: Record<ArtifactKindKey, LucideIcon> = Object.fromEntries(ARTIFACT_KINDS.map(k => [k.key, k.icon])) as Record<ArtifactKindKey, LucideIcon>

export const KIND_ACCENT: Record<ArtifactKindKey, Accent> = Object.fromEntries(ARTIFACT_KINDS.map(k => [k.key, ACCENT[k.accent]])) as Record<ArtifactKindKey, Accent>

export function creatableKinds(caps: ArtifactCapabilities): ArtifactKindEntry[] {
  return ARTIFACT_KINDS.filter(k => k.live(caps))
}

/** Listed in a "Coming" line rather than offered. */
export function comingKinds(caps: ArtifactCapabilities): ArtifactKindEntry[] {
  // A file application that is not installed is not "coming": the administrator installs it.
  return ARTIFACT_KINDS.filter(k => !k.live(caps) && !k.craftApp && (k.key !== "design" || caps.designs === true) && (k.key !== "docs" || caps.docs === true))
}

/** The kind of an existing Page: the version head first, then the storage it reports; a plain Page is a Page. */
export function artifactKindOfPage(page: PageView): ArtifactKindKey {
  if (page.artifactKind === "file") return page.nativeCraftApplication === "cadcraft" ? "cad" : page.nativeCraftApplication === "figcraft" ? "fig" : "pdf"
  if (page.artifactKind) return page.artifactKind
  if (page.hasWorkbook) return "sheet"
  if (page.hasSlides) return "slides"
  if (page.hasDocument) return "word"
  return "page"
}
