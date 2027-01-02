import { describe, expect, it, vi } from "vitest"
import { fireEvent, render, screen } from "@testing-library/react"
import { normalizeLink, V5LinkForm, withLink, withoutLink } from "../composer/v5-link"

describe("Paste a link (C2)", () => {
  it("accepts http and https web addresses and adds https to a bare host", () => {
    expect(normalizeLink("https://example.com/a?b=1")).toBe("https://example.com/a?b=1")
    expect(normalizeLink("  http://intranet.acme.cz/x ")).toBe("http://intranet.acme.cz/x")
    expect(normalizeLink("example.com")).toBe("https://example.com/")
    expect(normalizeLink("http://localhost:3000/chat")).toBe("http://localhost:3000/chat")
  })

  it("refuses what is not a web link", () => {
    for (const bad of ["", "hello world", "javascript:alert(1)", "data:text/html,x", "ftp://example.com", "file:///etc/passwd", "https://user:pw@example.com", "https://intranet", "notalink", "https://.com"]) {
      expect(normalizeLink(bad), bad).toBeNull()
    }
  })

  it("puts the link on its own line and takes it back out", () => {
    expect(withLink("", "https://a.cz/")).toBe("https://a.cz/")
    expect(withLink("Read this  ", "https://a.cz/")).toBe("Read this\nhttps://a.cz/")
    expect(withoutLink("Read this\nhttps://a.cz/\nand that", "https://a.cz/")).toBe("Read this\nand that")
  })

  it("the form refuses a bad address with a reason and adds a good one", () => {
    const onAdd = vi.fn()
    render(<V5LinkForm onAdd={onAdd} onCancel={() => {}} />)
    const field = screen.getByLabelText("Paste a link", { selector: "input" })
    fireEvent.change(field, { target: { value: "javascript:alert(1)" } })
    fireEvent.click(screen.getByRole("button", { name: "Add link" }))
    expect(screen.getByRole("alert")).toHaveTextContent("Enter a web address")
    expect(onAdd).not.toHaveBeenCalled()
    fireEvent.change(field, { target: { value: "acme.cz/q3" } })
    fireEvent.keyDown(field, { key: "Enter" })
    expect(onAdd).toHaveBeenCalledWith("https://acme.cz/q3")
  })
})
