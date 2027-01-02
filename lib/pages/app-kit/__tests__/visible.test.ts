import { expect, it } from "vitest"
import type { AppBlock } from "../check"
import { withoutForms } from "../visible"

const text = (id: string): AppBlock => ({ id, type: "text", content: [{ paragraph: id }] })
const form = (id: string): AppBlock => ({ id, type: "form", title: id, collection: "rows", fields: [{ name: "a", label: "A", kind: "text" }] })

it("keeps a form with answers of its own for each person", () => {
  const questions = [{ id: "q", title: "Questions", blocks: [{ id: "s", type: "section", blocks: [
    { id: "wishes", type: "form", title: "Wishes", answers: true, fields: [{ name: "a", label: "A", kind: "text" }] } satisfies AppBlock,
  ] } satisfies AppBlock] }]
  expect(withoutForms(questions)).toEqual(questions)
})

it("leaves out forms and whatever held nothing else", () => {
  const seen = withoutForms([
    { id: "one", title: "One", blocks: [
      text("a"), form("f1"),
      { id: "s1", type: "section", title: "Team", blocks: [form("f2")] },
      { id: "s2", type: "section", blocks: [text("b"), form("f3")] },
      { id: "c1", type: "columns", columns: [{ width: 1, blocks: [form("f4")] }, { width: 2, blocks: [text("c")] }] },
      { id: "t1", type: "tabs", tabs: [{ id: "x", title: "X", blocks: [form("f5")] }, { id: "y", title: "Y", blocks: [text("d")] }] },
      { id: "t2", type: "tabs", tabs: [{ id: "z", title: "Z", blocks: [form("f6")] }, { id: "w", title: "W", blocks: [form("f7")] }] },
      { type: "invalid" },
    ] },
    { id: "two", title: "Two", blocks: [form("f8")] },
  ])
  expect(seen).toEqual([{ id: "one", title: "One", blocks: [
    text("a"),
    { id: "s2", type: "section", blocks: [text("b")] },
    { id: "c1", type: "columns", columns: [{ width: 2, blocks: [text("c")] }] },
    { id: "t1", type: "tabs", tabs: [{ id: "y", title: "Y", blocks: [text("d")] }] },
    { type: "invalid" },
  ] }])
})
