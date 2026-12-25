import { dashboardName, parseDashboardManifest } from "@/lib/pages/artifact-dashboard"
import { LANGUAGES, type AppLanguage } from "./language"

/**
 * app.json as it is drawn. The server checks it when it is saved
 * (internal/artifacts/appkit); a restored version is not saved again and is
 * drawn by whatever release is running, so it is checked once more here, by the
 * same rules in the same order. Both checks read the same examples
 * (internal/artifacts/appkit/testdata), so they cannot drift apart unnoticed.
 *
 * A problem inside a block costs that block only. A problem of the file, a
 * screen or its collections costs the App: nothing sensible is left to draw.
 */
export const APP_KIT_ENTRY = "app.json"
const SCHEMA_VERSION = 1
const MAX = { bytes: 128 * 1024, screens: 12, blocksPerScreen: 60, blocks: 200, depth: 3, rows: 200, points: 50, images: 100 }
export const MAX_SCREENS = MAX.screens

export interface AppTheme { style?: "clean" | "editorial" | "vivid" | "crewship"; accent?: string; radius?: "none" | "small" | "large"; mode?: "auto" | "light" | "dark"; density?: "compact" | "comfortable" }
export interface RowsSource { collection: string; sort?: string; limit?: number }
export interface AppImage { file: string; alt?: string; decorative?: boolean; caption?: string }
export type ColumnFormat = "text" | "number" | "percent" | "date" | "datetime"
export interface HeroBlock { id: string; type: "hero"; title: string; subtitle?: string; image?: AppImage; align?: "left" | "center" }
export interface HeadingBlock { id: string; type: "heading"; text: string; level: 1 | 2 | 3 }
export interface TextBlock { id: string; type: "text"; content: { paragraph?: string; list?: string[] }[] }
export interface MetricBlock { id: string; type: "metric"; label: string; info?: string; source: { collection: string; document: string }; fields: { value: string; delta?: string; target?: string }; unit?: string; format?: "number" | "percent"; good?: "up" | "down" }
export interface ChartBlock { id: string; type: "chart"; title: string; info?: string; kind: "bar" | "line"; source: RowsSource; label: string; series: { field: string; name: string }[]; unit?: string }
export interface TableBlock { id: string; type: "table"; title: string; info?: string; source: RowsSource; columns: { field: string; label: string; format?: ColumnFormat; align?: "left" | "center" | "right" }[] }
/** `photos`: each card also shows the photos the server keeps beside its row. */
export interface CardsBlock { id: string; type: "cards"; title?: string; info?: string; source: RowsSource; fields: { title: string; date?: string; subtitle?: string; text?: string; image?: string; image_alt?: string; status?: string; state?: string }; photos?: boolean }
export interface GalleryBlock { id: string; type: "gallery"; title?: string; layout?: "grid" | "strip"; images?: AppImage[]; source?: RowsSource; fields?: { image: string; alt: string; caption?: string } }
export interface FileBlock { id: string; type: "file"; file: string; title: string; description?: string }
/** A 3D model (GLB). `image` is shown until it is loaded and where it cannot be drawn; one added from a device has none. */
export interface ModelBlock { id: string; type: "model"; title: string; file: string; image?: AppImage; description?: string }
/** A DXF drawing. Readers see a PDF the server makes of it, and can always download the file. */
export interface DrawingBlock { id: string; type: "drawing"; title: string; file: string; description?: string }
/** Things to do from one collection. Whether each is done is a row of the same ID in another, `done`. */
export interface TasksBlock { id: string; type: "tasks"; title: string; info?: string; source: RowsSource; fields: { title: string; note?: string; due?: string }; done: string }
export type FormKind = "text" | "long_text" | "number" | "date" | "choice" | "yes_no"
export interface FormField { name: string; label: string; kind: FormKind; required?: boolean; options?: string[] }
/** Either `collection`, where every entry is a row, or `answers: true`, where each person has one set of answers. */
export interface FormBlock { id: string; type: "form"; title: string; collection?: string; answers?: boolean; fields: FormField[]; submit?: string; author?: boolean }
export interface SectionBlock { id: string; type: "section"; title?: string; info?: string; blocks: AppBlock[] }
export interface ColumnsBlock { id: string; type: "columns"; columns: { width?: 1 | 2 | 3; blocks: AppBlock[] }[] }
export interface TabsBlock { id: string; type: "tabs"; tabs: { id: string; title: string; blocks: AppBlock[] }[] }
/** A block that does not pass. The rest of the App is drawn around it. */
export interface InvalidBlock { type: "invalid" }
export type AppBlock = HeroBlock | HeadingBlock | TextBlock | MetricBlock | ChartBlock | TableBlock | CardsBlock | GalleryBlock | FileBlock | ModelBlock | DrawingBlock | TasksBlock | FormBlock | SectionBlock | ColumnsBlock | TabsBlock | InvalidBlock
export interface AppScreen { id: string; title: string; blocks: AppBlock[] }
export interface App { title: string; lang: AppLanguage; theme: AppTheme; logo?: AppImage; screens: AppScreen[] }

/** `problems` are places in app.json, first to last; `newer` is a later format, refused as a whole. */
export type AppCheck = { app: App; problems: string[] } | { app: null; newer: boolean; problems: string[] }

interface SourceFile { path: string; content: string; media_type: string }
type Dict = Record<string, unknown>
type Check = (at: string, value: unknown) => void
type Field = readonly [name: string, required: boolean, check: Check]
const need = (name: string, check: Check): Field => [name, true, check]
const may = (name: string, check: Check): Field => [name, false, check]

const isObject = (value: unknown): value is Dict => value !== null && typeof value === "object" && !Array.isArray(value)
const has = (object: Dict, name: string) => Object.hasOwn(object, name)
const join = (at: string, name: string) => at ? `${at}.${name}` : name
const bytes = (text: string) => new TextEncoder().encode(text).length
const CONTROL = /\p{Cc}/u
const UNPRINTABLE = /[\p{Cc}\u202a-\u202e\u2066-\u2069\u2028\u2029]/u
const ID = /^[a-z0-9][a-z0-9-]{0,63}$/
const COLOR = /^#[0-9A-Fa-f]{6}$/
// White space and characters that show nothing: invisible() in internal/artifacts/appkit/check.go.
const HIDDEN = String.raw`[\p{Z}\p{Cc}\p{Cf}\p{Default_Ignorable_Code_Point}]`
const HIDDEN_EDGE = new RegExp(`^${HIDDEN}|${HIDDEN}$`, "u")
const HIDDEN_ENDS = new RegExp(`^${HIDDEN}+|${HIDDEN}+$`, "gu")
const HIDDEN_ONLY = new RegExp(`^${HIDDEN}*$`, "u")
const PICTURE = /\.(?:png|jpe?g|gif|webp)$/i

/**
 * The path of an attached file and nothing that could be an address: attached()
 * in internal/artifacts/appkit/appkit.go has the same rule.
 */
export function attachedPath(value: unknown): value is string {
  return typeof value === "string" && value !== "" && bytes(value) <= 512 
    && !value.split("/")[0].includes(":") && !HIDDEN_EDGE.test(value)
    && value.split("/").every(part => part !== "" && part !== "." && part !== "..")
    && !/[\\?#\p{Cc}\u202a-\u202e\u2066-\u2069\u200e\u200f\u061c]/u.test(value)
}
export const picturePath = (value: unknown): value is string => attachedPath(value) && PICTURE.test(value)
export const drawingPath = (value: unknown): value is string => attachedPath(value) && /\.dxf$/i.test(value)
export const modelPath = (value: unknown): value is string => attachedPath(value) && /\.glb$/i.test(value)
const fieldName = (value: unknown): value is string => typeof value === "string" && value !== "" && bytes(value) <= 128 && !CONTROL.test(value)

/**
 * The value of strict JSON, or undefined. JSON.parse keeps the last of two
 * equal names and accepts half a character; the server refuses both.
 */
function strictJSON(source: string): unknown {
  let root: unknown
  try { root = JSON.parse(source) } catch { return undefined }
  let names = 0
  const open: unknown[] = [root]
  while (open.length) {
    const value = open.pop()
    if (typeof value === "string" && /\p{Cs}/u.test(value)) return undefined
    if (value === null || typeof value !== "object") continue
    if (!Array.isArray(value)) for (const name of Object.keys(value)) { names++; open.push(name) }
    for (const child of Object.values(value)) open.push(child)
  }
  let spelled = 0
  for (const match of source.matchAll(/"(?:\\.|[^"\\])*"\s*/g)) if (source[match.index + match[0].length] === ":") spelled++
  return spelled === names ? root : undefined
}

class Checker {
  problems: string[] = []
  /** Whose problem the next one is: the App's own, or that of the block being read. */
  private owner = { failed: false }
  private readonly app = this.owner
  private ids = new Set<string>()
  private blocks = 0
  private screenBlocks = 0
  constructor(private readonly collections: readonly string[], private readonly sources: ReadonlySet<string>) {}

  get refused() { return this.app.failed }
  fail(at: string) { this.owner.failed = true; this.problems.push(at) }
  private when(valid: (value: unknown) => boolean): Check { return (at, value) => { if (!valid(value)) this.fail(at) } }
  /** Runs read with problems of its own, and returns whether there were none. */
  private apart(read: () => void): boolean {
    const outer = this.owner, own = { failed: false }
    this.owner = own
    read()
    this.owner = outer
    return !own.failed
  }

  private object(at: string, value: unknown, fields: readonly Field[]): Dict | null {
    if (!isObject(value)) { this.fail(at); return null }
    for (const name of Object.keys(value)) if (!fields.some(field => field[0] === name)) this.fail(at)
    for (const [name, required, check] of fields) {
      if (has(value, name)) check(join(at, name), value[name])
      else if (required) this.fail(join(at, name))
    }
    return value
  }
  private list(low: number, high: number, each: Check): Check {
    return (at, value) => {
      if (!Array.isArray(value)) return this.fail(at)
      if (value.length < low || value.length > high) this.fail(at)
      value.slice(0, high).forEach((item, index) => each(`${at}[${index}]`, item))
    }
  }
  private fields(...all: Field[]): Check { return (at, value) => { this.object(at, value, all) } }
  private text(limit: number) { return this.when(value => typeof value === "string" && !HIDDEN_ONLY.test(value) && [...value].length <= limit && !UNPRINTABLE.test(value)) }
  private oneOf(...allowed: string[]) { return this.when(value => typeof value === "string" && allowed.includes(value)) }
  private whole(low: number, high: number) { return this.when(value => Number.isInteger(value) && (value as number) >= low && (value as number) <= high) }
  private flag = this.when(value => typeof value === "boolean")
  private field = this.when(fieldName)
  private file = this.when(value => attachedPath(value) && !this.sources.has(value))
  private collection = this.when(value => dashboardName(value) && this.collections.includes(value))
  private id: Check = (at, value) => {
    if (typeof value !== "string" || !ID.test(value) || this.ids.has(value)) return this.fail(at)
    this.ids.add(value)
  }

  /** Reads the App, or null when the file itself cannot be drawn. */
  read(root: unknown): App | null {
    let theme: AppTheme = {}, lang: AppLanguage = "en", logo: AppImage | undefined
    const screens: AppScreen[] = []
    const app = this.object("", root, [
      need("schema_version", this.when(value => value === SCHEMA_VERSION)),
      need("title", this.text(200)),
      may("lang", (at, value) => {
        // One this release does not have is read as English, like a theme it cannot draw.
        if (this.apart(() => this.oneOf(...LANGUAGES)(at, value))) lang = value as AppLanguage
      }),
      may("theme", (at, value) => {
        // A theme that does not pass costs the look, not the content.
        if (this.apart(() => this.theme(at, value))) theme = value as AppTheme
      }),
      may("logo", (at, value) => {
        // So does a logo.
        if (this.apart(() => this.image()(at, value))) logo = value as AppImage
      }),
      need("screens", this.list(1, MAX.screens, (at, value) => {
        this.screenBlocks = 0
        const blocks: AppBlock[] = []
        const screen = this.object(at, value, [need("id", this.id), need("title", this.text(80)), need("blocks", this.blockList(0, blocks))])
        if (screen) screens.push({ id: screen.id as string, title: screen.title as string, blocks })
      })),
    ])
    return app && !this.refused ? { title: app.title as string, lang, theme, ...(logo && { logo }), screens } : null
  }

  private theme(at: string, value: unknown) {
    this.object(at, value, [
      may("style", this.oneOf("clean", "editorial", "vivid", "crewship")),
      may("accent", this.when(color => typeof color === "string" && COLOR.test(color))),
      may("radius", this.oneOf("none", "small", "large")),
      may("mode", this.oneOf("auto", "light", "dark")),
      may("density", this.oneOf("compact", "comfortable")),
    ])
  }

  private blockList(depth: number, into: AppBlock[]) {
    return this.list(1, MAX.blocksPerScreen, (at, value) => { into.push(this.block(at, value, depth)) })
  }

  private block(at: string, value: unknown, depth: number): AppBlock {
    let block: AppBlock = { type: "invalid" }
    const valid = this.apart(() => {
      this.blocks++
      this.screenBlocks++
      // Every block over the limit is left out; the server names the first.
      if (this.screenBlocks > MAX.blocksPerScreen || this.blocks > MAX.blocks) this.fail(at)
      if (!isObject(value)) return this.fail(at)
      const read = this.readers[value.type as keyof typeof this.readers]
      if (typeof value.type !== "string" || !Object.hasOwn(this.readers, value.type)) return this.fail(join(at, "type"))
      if ("section columns tabs".split(" ").includes(value.type) && ++depth > MAX.depth) return this.fail(at)
      const { fields, children } = read(depth)
      this.object(at, value, [need("id", this.id), need("type", () => {}), ...fields])
      if (value.type === "form" && has(value, "collection") === (value.answers === true)) this.fail(at)
      // It opens from a button beside the title.
      if (has(value, "info") && !has(value, "title") && !has(value, "label")) this.fail(join(at, "title"))
      if (value.type === "gallery") {
        const own = has(value, "images"), source = has(value, "source")
        if (own === source || source !== has(value, "fields")) this.fail(at)
      }
      // An agent that rewrites the list must not undo what people ticked.
      if (value.type === "tasks" && isObject(value.source) && typeof value.done === "string" && value.done === value.source.collection) this.fail(join(at, "done"))
      block = { ...value, ...children } as unknown as AppBlock
    })
    return valid ? block : { type: "invalid" }
  }

  /** The properties of each block, and what its checked children are drawn from. */
  private readers: Record<Exclude<AppBlock["type"], "invalid">, (depth: number) => { fields: Field[]; children?: Dict }> = {
    hero: () => ({ fields: [need("title", this.text(120)), may("subtitle", this.text(300)), may("image", this.image()), may("align", this.oneOf("left", "center"))] }),
    heading: () => ({ fields: [need("text", this.text(200)), need("level", this.whole(1, 3))] }),
    text: () => ({ fields: [need("content", this.list(1, 50, (at, value) => {
      const part = this.object(at, value, [may("paragraph", this.text(4000)), may("list", this.list(1, 50, this.text(500)))])
      if (part && (part.paragraph == null) === (part.list == null)) this.fail(at)
    }))] }),
    metric: () => ({ fields: [
      need("label", this.text(80)), may("info", this.text(300)),
      need("source", this.fields(need("collection", this.collection), need("document", this.when(dashboardName)))),
      need("fields", this.dataFields(["value"], ["delta"], ["target"])),
      may("unit", this.text(16)), may("format", this.oneOf("number", "percent")), may("good", this.oneOf("up", "down")),
    ] }),
    chart: () => { const names = new Set<string>(); return { fields: [
      need("title", this.text(120)), may("info", this.text(300)), need("kind", this.oneOf("bar", "line")), need("source", this.rows(MAX.points)), need("label", this.field),
      need("series", this.list(1, 5, (at, value) => {
        const series = this.object(at, value, [need("field", this.field), need("name", this.text(60))])
        const name = typeof series?.name === "string" ? series.name.replace(HIDDEN_ENDS, "") : ""
        if (name && names.has(name)) this.fail(join(at, "name"))
        names.add(name)
      })), may("unit", this.text(16)),
    ] } },
    table: () => ({ fields: [
      need("title", this.text(120)), may("info", this.text(300)), need("source", this.rows(MAX.rows)),
      need("columns", this.list(1, 12, this.fields(need("field", this.field), need("label", this.text(60)),
        may("format", this.oneOf("text", "number", "percent", "date", "datetime")), may("align", this.oneOf("left", "center", "right"))))),
    ] }),
    cards: () => ({ fields: [
      may("title", this.text(120)), may("info", this.text(300)), need("source", this.rows(MAX.rows)),
      need("fields", this.dataFields(["title"], ["date"], ["subtitle"], ["text"], ["image", "image_alt"], ["image_alt", "image"], ["status"], ["state", "status"])), may("photos", this.flag),
    ] }),
    gallery: () => ({ fields: [
      may("title", this.text(120)), may("layout", this.oneOf("grid", "strip")), may("images", this.list(1, MAX.images, this.image(true))),
      may("source", this.rows(MAX.images)), may("fields", this.dataFields(["image", "alt"], ["alt"], ["caption"])),
    ] }),
    file: () => ({ fields: [need("file", this.file), need("title", this.text(120)), may("description", this.text(300))] }),
    model: () => ({ fields: [
      need("title", this.text(120)), need("file", this.when(file => modelPath(file) && !this.sources.has(file))), may("image", this.image()), may("description", this.text(300)),
    ] }),
    drawing: () => ({ fields: [
      need("title", this.text(120)), need("file", this.when(file => drawingPath(file) && !this.sources.has(file))), may("description", this.text(300)),
    ] }),
    tasks: () => ({ fields: [
      need("title", this.text(120)), may("info", this.text(300)), need("source", this.rows(MAX.rows)), need("fields", this.dataFields(["title"], ["note"], ["due"])), need("done", this.collection),
    ] }),
    form: () => { const names = new Set<string>(); return { fields: [
      need("title", this.text(120)), may("collection", this.collection), may("answers", this.flag),
      need("fields", this.list(1, 20, (at, value) => {
        const options = new Set<unknown>()
        const field = this.object(at, value, [
          need("name", (at, name) => {
            // The server fills in the time of sending and whether the name is shown.
            if (!fieldName(name) || name === "sent_at" || name === "show_author" || names.has(name)) this.fail(at)
            if (typeof name === "string") names.add(name)
          }),
          need("label", this.text(80)), need("kind", this.oneOf("text", "long_text", "number", "date", "choice", "yes_no")), may("required", this.flag),
          may("options", this.list(1, 50, (at, option) => {
            this.text(120)(at, option)
            if (options.has(option)) this.fail(at)
            options.add(option)
          })),
        ])
        if (field && (field.kind === "choice") !== has(field, "options")) this.fail(join(at, "options"))
      })), may("submit", this.text(40)), may("author", this.flag),
    ] } },
    section: depth => {
      const blocks: AppBlock[] = []
      return { fields: [may("title", this.text(120)), may("info", this.text(300)), need("blocks", this.blockList(depth, blocks))], children: { blocks } }
    },
    columns: depth => {
      const columns: Dict[] = []
      return { fields: [need("columns", this.list(2, 4, (at, value) => {
        const blocks: AppBlock[] = []
        columns.push({ ...this.object(at, value, [may("width", this.whole(1, 3)), need("blocks", this.blockList(depth, blocks))]), blocks })
      }))], children: { columns } }
    },
    tabs: depth => {
      const tabs: Dict[] = []
      return { fields: [need("tabs", this.list(2, 8, (at, value) => {
        const blocks: AppBlock[] = []
        tabs.push({ ...this.object(at, value, [need("id", this.id), need("title", this.text(60)), need("blocks", this.blockList(depth, blocks))]), blocks })
      }))], children: { tabs } }
    },
  }

  private image(caption = false): Check {
    return (at, value) => {
      const decorative = isObject(value) && value.decorative === true
      // An empty alt is how HTML marks a decorative picture.
      const silent = decorative && value.alt === ""
      const image = this.object(at, value, [need("file", this.when(file => picturePath(file) && !this.sources.has(file))), may("alt", silent ? () => {} : this.text(300)), may("decorative", this.flag), ...(caption ? [may("caption", this.text(300))] : [])])
      if (image && (has(image, "alt") && !silent) === decorative) this.fail(join(at, "alt"))
    }
  }
  private rows(limit: number): Check {
    return this.fields(need("collection", this.collection), may("sort", this.when(value => typeof value === "string" && fieldName(value.replace(/^-/, "")))), may("limit", this.whole(1, limit)))
  }
  /** One data field per property: its name and the property it cannot be without. The first is required. */
  private dataFields(...all: [name: string, needs?: string][]): Check {
    return (at, value) => {
      const object = this.object(at, value, all.map(([name], index): Field => [name, index === 0, this.field]))
      if (object) for (const [name, needs] of all) if (needs && object[name] != null && object[needs] == null) this.fail(join(at, needs))
    }
  }
}

/** Whether these files are an App made of blocks. It then never falls back to an HTML screen, valid or not. */
export const isAppKit = (manifest: { entrypoint: string }) => manifest.entrypoint === APP_KIT_ENTRY

/** A source file that runs or shows something by itself. An App made of blocks has exactly one description. */
const foreign = ({ path, media_type }: SourceFile) => path === "interactive.json" || path === "deck.json" || /\.(?:html?|xhtml)$/i.test(path) || /^\s*(?:text\/html|application\/xhtml\+xml)\s*(?:;|$)/i.test(media_type)

/** Paths of the pictures an App names itself. Those named by data are not here: they can change at any time. */
export function picturesOf(blocks: readonly AppBlock[]): string[] {
  return blocks.flatMap(block => {
    switch (block.type) {
      case "model":
      case "hero": return block.image ? [block.image.file] : []
      case "gallery": return (block.images ?? []).map(image => image.file)
      case "section": return picturesOf(block.blocks)
      case "columns": return block.columns.flatMap(column => picturesOf(column.blocks))
      case "tabs": return block.tabs.flatMap(tab => picturesOf(tab.blocks))
      default: return []
    }
  })
}

/** Checks the App of a version's source files. */
export function checkApp(files: readonly SourceFile[]): AppCheck {
  const refused = (at = "", newer = false): AppCheck => ({ app: null, newer, problems: [at] })
  const sources = files.filter(file => file.path === APP_KIT_ENTRY)
  if (sources.length !== 1 || sources[0].media_type !== "application/json" || files.some(foreign)) return refused()
  let collections: string[] = []
  const declared = files.find(file => file.path === "dashboard.json")
  if (declared) {
    const manifest = declared.media_type === "application/json" ? parseDashboardManifest([...files]) : null
    if (!manifest) return refused()
    collections = manifest.collections
  }
  if (bytes(sources[0].content) > MAX.bytes) return refused()
  const root = strictJSON(sources[0].content)
  if (root === undefined) return refused()
  if (isObject(root) && typeof root.schema_version === "number" && root.schema_version > SCHEMA_VERSION) return refused("schema_version", true)
  const checker = new Checker(collections, new Set(files.map(file => file.path)))
  const app = checker.read(root)
  return app ? { app, problems: checker.problems } : { app: null, newer: false, problems: checker.problems }
}
