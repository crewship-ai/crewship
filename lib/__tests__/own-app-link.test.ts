import { describe, expect, it } from "vitest"
import { ownAppPath } from "@/lib/own-app-link"

const ORIGIN = "https://crewship.example:8443"

describe("a link that surely stays in this app", () => {
  it.each([
    "/artifacts/cabc123", "/artifacts/@cabc123", "/artifacts/cabc123?workspace_id=w-1", "/artifacts", "/artifacts?item=plan", "/issues/CRE-12", "/routines/",
  ])("opens %s", path => {
    expect(ownAppPath(path, ORIGIN)).toBe(path)
    expect(ownAppPath(ORIGIN + path, ORIGIN)).toBe(path)
  })

  it.each([
    ["nothing", undefined], ["empty", ""], ["another host", "//cizi.cz"], ["another host with our path", "//cizi.cz/artifacts/cabc123"],
    ["backslash", "/\\cizi.cz"], ["two backslashes", "\\\\cizi.cz/artifacts/a"], ["backslash later", "/artifacts\\..\\api"],
    ["encoded backslash", "/%5Ccizi.cz"], ["encoded slash", "/artifacts/%2F%2Fcizi.cz"], ["tab", "/\t/cizi.cz"], ["newline", "/artifacts/a\n"], ["leading space", " /artifacts/a"],
    ["script", "javascript:alert(1)"], ["script in capitals", "JaVaScRiPt:alert(1)"], ["data", "data:text/html,x"], ["mail", "mailto:a@b.cz"],
    ["another web", "https://cizi.cz/artifacts/cabc123"], ["our name as a prefix", "https://crewship.example:8443.cizi.cz/artifacts/a"],
    ["our name as a user", "https://crewship.example:8443@cizi.cz/artifacts/a"], ["another port", "https://crewship.example:9000/artifacts/a"], ["default port", "https://crewship.example/artifacts/a"],
    ["another scheme", "http://crewship.example:8443/artifacts/a"], ["two slashes after our address", "https://crewship.example:8443//cizi.cz"],
    ["sign in", "/login"], ["sign in with a redirect", "/login?redirect=//cizi.cz"], ["sign up", "/signup"], ["invitation", "/join"], ["password", "/reset-password"], ["first administrator", "/bootstrap"], ["shared token", "/p/abc"],
    ["sign out", "/api/auth/signout"], ["API", "/api/v1/pages/a"], ["API through dots", "/artifacts/../api/v1/pages"], ["API through encoded dots", "/artifacts/%2e%2e/api"], ["websocket", "/ws"], ["unknown page", "/logout"],
    ["a query that writes a message", "/chat/scout?prompt=send+it"], ["a query that opens the editor", "/artifacts/a?edit=1"], ["an encoded key", "/artifacts/a?%65dit=1"], ["relative", "artifacts/a"], ["fragment", "/artifacts/a#x"],
  ])("asks first: %s", (_, href) => {
    expect(ownAppPath(href, ORIGIN)).toBeNull()
  })
})
