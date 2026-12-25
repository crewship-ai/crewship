import { describe, expect, it } from "vitest"
import type { App, AppBlock } from "../check"
import { namesOf } from "../names"

const app = (...screens: [string, AppBlock[]][]): App => ({ title: "Dům", lang: "cs", theme: {}, screens: screens.map(([title, blocks], index) => ({ id: `s${index}`, title, blocks })) })
const table = (title: string, field: string, label: string, sort?: string): AppBlock => ({ id: title, type: "table", title, source: { collection: "diary", ...(sort && { sort }) }, columns: [{ field, label }] })
const form = (author: boolean): AppBlock => ({ id: "f", type: "form", title: "Deník stavby", collection: "diary", author, fields: [{ name: "note", label: "Co se dělalo", kind: "text" }] })

describe("names of data", () => {
  it("says a title and a label once however many blocks have it", () => {
    const { collections } = namesOf(app(["Přehled", [table("Deník stavby", "title", "Název"), table("deník stavby", "title", "název")]], ["Detail", [table("Poslední", "title", "Práce")]]))
    const diary = collections.get("diary")!
    expect([diary.titles, diary.screens, diary.fields.get("title")]).toEqual([["Deník stavby", "Poslední"], ["Přehled", "Detail"], { labels: ["Název", "Práce"], use: "", shown: true }])
  })

  it("names an untitled block by the tab or section around it and says what an unlabelled field is for", () => {
    const cards: AppBlock = { id: "c", type: "cards", source: { collection: "diary", sort: "-day" }, fields: { title: "title", image: "photo", image_alt: "alt" } }
    const { collections } = namesOf(app(["Přehled", [{ id: "t", type: "tabs", tabs: [{ id: "a", title: "Fotky", blocks: [{ id: "x", type: "section", blocks: [cards] }] }] }]]))
    const diary = collections.get("diary")!
    expect(diary.titles).toEqual(["Fotky"])
    expect(diary.fields.get("photo")).toEqual({ labels: [], use: "picture on a card", shown: true })
    expect(diary.fields.get("day")).toEqual({ labels: [], use: "", shown: false })
  })

  it("uses the labels of a form, which shows rows itself only with their authors", () => {
    const names = (author: boolean, ...more: AppBlock[]) => namesOf(app(["Zápis", [form(author)]], ["Přehled", more])).collections.get("diary")
    expect(names(false)).toBeUndefined()
    const cards: AppBlock = { id: "c", type: "cards", title: "Zápisy", source: { collection: "diary" }, fields: { title: "note" } }
    expect(names(false, cards)).toMatchObject({ titles: ["Zápisy"], screens: ["Přehled"] })
    expect(names(false, cards)!.fields.get("note")).toMatchObject({ labels: ["Co se dělalo"], shown: true })
    expect(names(true)!.titles).toEqual(["Deník stavby"])
    expect(names(true)!.fields.get("sent_at")).toMatchObject({ shown: true, use: "when it was written" })
  })
})

it("names files by what the App says about them", () => {
  const { files } = namesOf({ ...app(["A", [
    { id: "p", type: "file", file: "docs/a.pdf", title: "Smlouva" }, { id: "d", type: "drawing", file: "plan.dxf", title: "Půdorys" },
    { id: "g", type: "gallery", images: [{ file: "x.jpg", alt: "Zahrada od brány" }, { file: "y.jpg", decorative: true }] },
  ]]), logo: { file: "logo.png", decorative: true } })
  expect([...files]).toEqual([["logo.png", "Logo"], ["docs/a.pdf", "Smlouva"], ["plan.dxf", "Půdorys"], ["x.jpg", "Zahrada od brány"], ["y.jpg", ""]])
})
