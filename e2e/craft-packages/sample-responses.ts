import type { Page } from "@playwright/test"

// Chromium can discard a response body as soon as the editor navigates, even
// if response.json() started at the response event. Copy these three bodies
// before delivery, then let Chromium finish the original requests unchanged.
export async function sampleResponses(page: Page, sample: URL, workspace: string, timeout: number, click: (signal: AbortSignal) => Promise<void>) {
  const pages = sample.origin + "/api/v1/pages"
  const query = "\\?workspace_id=" + encodeURIComponent(workspace)
  const patterns = [sample.href, pages + query, pages + "/*/craft/initialize" + query]
  const match = (method: string, href: string) => {
    if (method === "GET" && href === sample.href) return "sample"
    const url = new URL(href)
    if (method !== "POST" || url.origin !== sample.origin || url.searchParams.get("workspace_id") !== workspace) return
    if (url.pathname === "/api/v1/pages") return "created"
    if (/^\/api\/v1\/pages\/[^/]+\/craft\/initialize$/.test(url.pathname)) return "initialized"
  }

  const session = await page.context().newCDPSession(page)
  const pending = new AbortController()
  const failed = Promise.withResolvers<never>()
  const bodies = new Map<string, Promise<Buffer>>()
  session.on("Fetch.requestPaused", ({ request, requestId }) => {
    const resume = () => session.send("Fetch.continueRequest", { requestId })
    const kind = match(request.method, request.url)
    if (!kind || bodies.has(request.url)) {
      void resume().catch(error => {
        // The list GET shares the creation POST's URL. Chromium can discard
        // its interception on cancellation before we resume it.
        if (!kind && request.method === "GET" && error instanceof Error &&
          error.message === "cdpSession.send: Protocol error (Fetch.continueRequest): Invalid InterceptionId.") return
        failed.reject(error)
      })
      if (kind) failed.reject(new Error("Ambiguous duplicate Craft " + kind + " response"))
      return
    }
    const body = session.send("Fetch.getResponseBody", { requestId })
      .then(({ body, base64Encoded }) => Buffer.from(body, base64Encoded ? "base64" : "utf8"))
      .finally(resume)
    void body.catch(failed.reject)
    bodies.set(request.url, body)
  })
  const wait = async (kind: "sample" | "created" | "initialized") => {
    const response = await page.waitForResponse(r => match(r.request().method(), r.url()) === kind, { timeout, signal: pending.signal })
    const body = await bodies.get(response.url())
    if (!body) throw new Error("Missing original Craft " + kind + " response body")
    // The initialization reply can contain a lease token. Never print a
    // fragment of a malformed response in a JSON parser diagnostic.
    const json = () => {
      try { return JSON.parse(body.toString("utf8")) }
      catch { throw new Error("Invalid JSON in Craft " + kind + " response") }
    }
    return { status: response.status(), url: response.url(), body, json }
  }
  try {
    await session.send("Fetch.enable", {
      patterns: patterns.map(urlPattern => ({ urlPattern, resourceType: "Fetch", requestStage: "Response" } as const)),
    })
    return await Promise.race([
      failed.promise,
      Promise.all([wait("sample"), wait("created"), wait("initialized"), Promise.resolve().then(() => click(pending.signal))]),
    ])
  } finally {
    pending.abort()
    await session.detach()
  }
}
