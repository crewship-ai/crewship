import type { App, AppBlock, FormBlock } from "./check"

/*
 * What the data and the files of an App are called in the App itself, for a
 * person who chooses among them and has never seen its app.json.
 */

export interface FieldNames {
  /** As the App labels it, each wording once; empty when it never does. */
  labels: string[]
  /** What it is for, where the App gives it no label. */
  use: string
  /** Some block draws it. A field that only sorts rows is not drawn. */
  shown: boolean
}
export interface CollectionNames { titles: string[]; screens: string[]; fields: Map<string, FieldNames> }
export interface AppNames { collections: Map<string, CollectionNames>; /** By path; the App shows these files. */ files: Map<string, string> }

const CARD_USE: Record<string, string> = { title: "heading of a card", date: "date on a card", subtitle: "second line of a card", text: "text of a card", image: "picture on a card", image_alt: "description of a picture", status: "status on a card", state: "colour of the status", caption: "caption of a picture", alt: "description of a picture", note: "note of a task", due: "due date of a task" }
const once = (list: string[], text: string | undefined) => {
  const clean = text?.trim()
  if (clean && !list.some(known => known.toLowerCase() === clean.toLowerCase())) list.push(clean)
}

export function namesOf(app: App): AppNames {
  const collections = new Map<string, CollectionNames>(), files = new Map<string, string>()
  const file = (path: string, name: string | undefined) => { if (!files.get(path)) files.set(path, name?.trim() ?? "") }
  if (app.logo) file(app.logo.file, app.logo.alt || "Logo")

  const forms: { form: FormBlock; collection: string; screen: string; around: string }[] = []
  const adder = (known: CollectionNames) => (field: string | undefined, label: string, use = "", shown = true) => {
    if (!field) return
    const said = known.fields.get(field) ?? { labels: [], use: "", shown: false }
    known.fields.set(field, said)
    once(said.labels, label)
    said.use ||= use
    said.shown ||= shown
  }
  /** `own` is the title of the block; without one the section, tab or screen it is on names it. */
  const data = (name: string, own: string | undefined, screen: string, around: string) => {
    const known = collections.get(name) ?? { titles: [], screens: [], fields: new Map<string, FieldNames>() }
    collections.set(name, known)
    once(known.titles, own || around)
    once(known.screens, screen)
    return adder(known)
  }

  const walk = (blocks: readonly AppBlock[], screen: string, around: string) => {
    const rows = (source: { collection: string; sort?: string }, own: string | undefined) => {
      const add = data(source.collection, own, screen, around)
      add(source.sort?.replace(/^-/, ""), "", "", false)
      return add
    }
    for (const block of blocks) switch (block.type) {
      case "hero": if (block.image) file(block.image.file, block.image.caption || block.image.alt || block.title); break
      case "metric": {
        const add = data(block.source.collection, block.label, screen, around)
        add(block.fields.value, block.label)
        add(block.fields.delta, `${block.label}: change`)
        add(block.fields.target, `${block.label}: target`)
        break
      }
      case "chart": {
        const add = rows(block.source, block.title)
        add(block.label, "", "names in a chart")
        for (const { field, name } of block.series) add(field, name)
        break
      }
      case "table": {
        const add = rows(block.source, block.title)
        for (const { field, label } of block.columns) add(field, label)
        break
      }
      case "cards": case "tasks": {
        const add = rows(block.source, block.title)
        for (const [use, field] of Object.entries(block.fields)) add(field, "", block.type === "tasks" && use === "title" ? "name of a task" : CARD_USE[use])
        break
      }
      case "gallery": {
        for (const image of block.images ?? []) file(image.file, image.caption || image.alt || block.title)
        if (!block.source) break
        const add = rows(block.source, block.title)
        for (const [use, field] of Object.entries(block.fields ?? {})) add(field, "", use === "image" ? "picture in a gallery" : CARD_USE[use])
        break
      }
      case "file": case "drawing": file(block.file, block.title); break
      case "model": file(block.file, block.title); if (block.image) file(block.image.file, block.image.caption || block.image.alt || block.title); break
      case "form": if (block.collection) forms.push({ form: block, collection: block.collection, screen, around }); break
      case "section": walk(block.blocks, screen, block.title || around); break
      case "columns": for (const column of block.columns) walk(column.blocks, screen, around); break
      case "tabs": for (const tab of block.tabs) walk(tab.blocks, screen, tab.title || around); break
      case "text": case "heading": case "invalid": break
    }
  }
  for (const screen of app.screens) walk(screen.blocks, screen.title, screen.title)
  // Last, because a form names the fields also where other blocks show its rows. It shows them itself only with their authors.
  for (const { form, collection, screen, around } of forms) {
    const add = form.author ? data(collection, form.title, screen, around) : collections.has(collection) ? adder(collections.get(collection)!) : null
    for (const field of form.fields) add?.(field.name, field.label, "", form.author === true)
    if (form.author) add?.("sent_at", "", "when it was written")
  }
  return { collections, files }
}
