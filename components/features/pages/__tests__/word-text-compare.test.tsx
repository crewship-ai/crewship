import { render, screen } from "@testing-library/react"
import { describe, expect, it } from "vitest"
import { WordTextCompare } from "../word-text-compare"
import type { WordTextDiff } from "@/lib/wordcraft-text-diff"

const diff = (over: Partial<WordTextDiff> = {}): WordTextDiff => ({ rows: [{ in: "same", count: 2 }], same: true, partial: false, cut: false, ...over })
const says = (props: Partial<Parameters<typeof WordTextCompare>[0]>) => render(<WordTextCompare version="4" equal={false} diff={null} {...props} />).container.textContent!

describe("comparing a kept Word copy", () => {
  it.each([
    ["nothing differs", { equal: true }, "Your copy and saved version 4 are the same."],
    ["it can't be compared", {}, "Your copy can’t be compared with saved version 4 here. Choose Keep a copy to download it."],
    ["only the text is the same", { diff: diff() }, "The text is the same. The files differ, possibly in formatting or other content."],
    ["a proposal can't be compared", { proposal: true }, "The proposal can’t be compared with saved version 4 here. The change is described above."],
  ])("says when %s", (_, props, text) => expect(says(props)).toBe(text))
  it.each([[{ partial: true }], [{ cut: true }]])("never says that all is the same when a part was left out (%j)", over => {
    const text = says({ diff: diff(over) })
    expect(text).toContain("The text that could be compared is the same. The rest was not compared."); expect(text).not.toContain("The text is the same.")
  })
  it("lists what differs as plain text, in order", () => {
    says({ diff: diff({ same: false, partial: true, cut: true, rows: [{ in: "saved", text: "<b>old</b>" }, { in: "same", count: 1 }, { in: "copy", text: "" }] }) })
    expect(screen.getAllByRole("listitem").map(item => item.textContent)).toEqual(["Only in the saved version<b>old</b>", "1 paragraph is the same", "Only in your copy(empty paragraph)"])
    expect(screen.getByText("There is more: not everything that differs is shown.")).toBeVisible(); expect(screen.getByText(/some other parts were not compared/)).toBeVisible()
  })
})
