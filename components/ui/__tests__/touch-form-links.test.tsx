import { readFileSync } from "node:fs"
import { join } from "node:path"
import { render, screen } from "@testing-library/react"
import { expect, it } from "vitest"

import { AuthLink } from "@/components/branding/auth-card"
import { Button } from "../button"

const css = readFileSync(join(process.cwd(), "app/globals.css"), "utf8")

// On a phone the rule for text links made these inline-block: the label left the middle of its
// button and the arrow of "Back to sign in" got a line of its own.
it("gives only text links the touch padding, not links drawn as buttons", () => {
  const selector = css.match(/(\.touch-form a[^{]*?)\s*\{\s*display:\s*inline-block;/)?.[1]
  expect(selector).toBeTruthy()
  render(<div className="touch-form">
    <a href="/a">Text link</a>
    <AuthLink href="/b">Back to sign in</AuthLink>
    <Button asChild><a href="/c">Sign in</a></Button>
  </div>)
  expect(screen.getAllByRole("link").filter(link => link.matches(selector!)).map(link => link.textContent)).toEqual(["Text link"])
})
