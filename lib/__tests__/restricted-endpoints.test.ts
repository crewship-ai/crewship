import { describe, expect, it } from "vitest"

import { RESTRICTED_FE_ENDPOINTS, isRestrictedAllowedRequest } from "@/lib/restricted-endpoints"
import { goRestrictedAllowlist, serverAllowsRestricted } from "./restricted-route-oracle"

describe("RESTRICTED_FE_ENDPOINTS", () => {
  it("is exactly the allowlist in internal/api/restricted_access.go", () => {
    expect([...RESTRICTED_FE_ENDPOINTS].sort()).toEqual(goRestrictedAllowlist())
  })

  it("ignores route literals outside the map and inside comments or nested values", () => {
    const source = [
      'const denied = "POST /api/v1/workspaces"',
      'var restrictedRoutes = map[string]restrictedRule{',
      '\t"GET /api/v1/workspaces": restrictedPass,',
      '\t// "DELETE /api/v1/commented": restrictedPass,',
      '\t"GET /api/v1/agents/{agentId}": {',
      '\t\tcheck: func(_ *AuthMiddleware, _ access.Store, _ *http.Request, _ string) error {',
      '\t\t\tlabels := map[string]string{',
      '\t\t\t\t"POST /api/v1/nested-value": "not a route",',
      '\t\t\t}',
      '\t\t\t_ = labels',
      '\t\t\treturn nil',
      '\t\t},',
      '\t},',
      '}',
      'func deny() { if r.Pattern == "POST /api/v1/workspaces" { reply403() } }',
    ].join("\n")
    expect(goRestrictedAllowlist(source)).toEqual(["GET /api/v1/agents/{agentId}", "GET /api/v1/workspaces"])
  })

  it("fails closed if the declared map cannot be found", () => {
    expect(() => goRestrictedAllowlist('const denied = "POST /api/v1/workspaces"')).toThrow("restrictedRoutes map not found")
  })

  it.each([
    ["GET", "/api/v1/pages/private-page/versions"],
    ["GET", "/api/v1/pages/private-page/export"],
    ["GET", "/api/v1/pages/private-page/document"],
    ["GET", "/api/v1/pages/private-page/document/checkpoints"],
    ["GET", "/api/v1/pages/private-page/document/checkpoints/pin"],
    ["GET", "/api/v1/pages/private-page/project"],
    ["GET", "/api/v1/pages/private-page/project/source"],
    ["GET", "/api/v1/pages/private-page/project/history"],
    ["GET", "/api/v1/pages/private-page/project/history/rev"],
    ["GET", "/api/v1/pages/private-page/project/history/rev/source"],
    ["GET", "/api/v1/pages/shared-artifact/artifact/files"],
    ["GET", "/api/v1/pages/shared-artifact/artifact/files/0a1b"],
    ["GET", "/api/v1/artifact-addresses/sales"],

    ["GET", "/api/v1/workspaces"],
    ["POST", "/api/v1/workspaces/ws-1/restricted-routine-library/routine-1/draft/validate"],
    ["POST", "/api/v1/workspaces/ws-1/restricted-routine-library/routine-1/draft/publish"],
    ["POST", "/api/v1/workspaces/ws-1/restricted-routine-library/routine-1/unpublish"],
    ["GET", "/api/v1/workspaces/ws-1/restricted-routines"],
    ["GET", "/api/v1/workspaces/ws-1/restricted-routine-runs/run-9?x=1"],
    ["GET", "/api/v1/chats/c-1/messages?workspace_id=ws-1"],
    ["POST", "/api/v1/chats/c-1/restricted-run?workspace_id=ws-1"],
    ["GET", "http://localhost:8082/api/v1/agents?workspace_id=ws-1"],
    ["GET", "/api/v1/crews?workspace_id=ws-1"],
    ["GET", "/api/v1/crews/crew-1"],
    ["GET", "/api/v1/crews/crew-1/access/me"],
    ["GET", "/api/auth/session"],
    ["POST", "/api/auth/token/refresh"],
  ])("allows %s %s", (method, url) => {
    expect(serverAllowsRestricted(method, url)).toBe(true)
  })

  it.each([
    ["GET", "/api/v1/ws-token"],
    ["GET", "/api/v1/journal/lookup?workspace_id=ws-1"],
    ["GET", "/api/v1/inbox/count?workspace_id=ws-1"],
    ["GET", "/api/v1/system/runtime"],
    ["GET", "/api/v1/system/version"],
    ["GET", "/api/v1/system/license"],
    ["GET", "/api/v1/workspaces/ws-1/pipelines/runs?status=all"],
    ["GET", "/api/v1/crewshipd?workspace_id=ws-1"],
    ["POST", "/api/v1/crews"],
    ["GET", "/api/v1/crews/crew-1/credentials"],
    ["GET", "/api/v1/crews/crew-1/members"],
    ["POST", "/api/v1/workspaces"],
    ["DELETE", "/api/v1/chats/c-1/messages"],
    ["POST", "/api/v1/pages/private-page/document/initialize"],
    ["POST", "/api/v1/pages/private-page/document/patch"],
    ["POST", "/internal/docs/v1/private-page/state"],
    ["GET", "/api/v1/pages/private-page/project/review"],
    ["POST", "/api/v1/pages/shared-artifact/artifact/files"],
  ])("refuses %s %s", (method, url) => {
    expect(serverAllowsRestricted(method, url)).toBe(false)
  })

  it("follows Go's most-specific-pattern rule: a literal route shadows an allowed wildcard", () => {
    // `GET /api/v1/agents/{agentId}` is allowed, but the server registers
    // `GET /api/v1/agents/crews-status`, which wins and is denied.
    expect(isRestrictedAllowedRequest("GET", "/api/v1/agents/crews-status")).toBe(true)
    expect(serverAllowsRestricted("GET", "/api/v1/agents/crews-status")).toBe(false)
    expect(serverAllowsRestricted("GET", "/api/v1/agents/agent-7")).toBe(true)
  })
})
