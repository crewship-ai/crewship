// @vitest-environment node
import { EventEmitter, once } from "node:events"
import { createServer } from "node:http"
import type { AddressInfo } from "node:net"
import { chromium, type Page } from "@playwright/test"
import { expect, it } from "vitest"
import { sampleResponses } from "../e2e/craft-packages/sample-responses"

it("keeps the original sample responses through immediate navigation and releases failed reads", async () => {
  const sample = "/craft-samples/apartment.dxf"
  const create = "/api/v1/pages?workspace_id=w"
  const init = "/api/v1/pages/%40p/craft/initialize?workspace_id=w"
  const requests: string[] = []
  const server = createServer((req, res) => {
    const path = req.url
    if (path === "/") {
      res.setHeader("Content-Type", "text/html")
      res.end(`<button onclick="start()">Create</button><script>
        async function start() {
          // A GET on the same path redirects. Only the creation POST is evidence.
          await fetch("${create}")
          const [bytes, page] = await Promise.all([
            fetch("${sample}").then(r => r.arrayBuffer()),
            fetch("${create}", { method: "POST" }).then(r => r.json()),
          ])
          const init = await fetch("${init}", { method: "POST" }).then(r => r.json())
          if (new Uint8Array(bytes)[1] === 255 && page.id === "p" && init.version === "1") location.replace("/done")
        }
      </script>`)
    } else if (path === "/redirect" || (path === create && req.method === "GET")) {
      res.writeHead(302, { Location: "/done" }).end()
    } else if (path === "/done") {
      res.setHeader("Content-Type", "text/html")
      res.end("done")
    } else if (path === sample || path === create || path === init) {
      requests.push(req.method + " " + path)
      if (path === sample) res.end(Buffer.from([0, 255, 42]))
      else res.writeHead(201, { "Content-Type": "application/json" }).end(path === create ? '{"id":"p"}' : '{"version":"1"}')
    } else res.writeHead(404).end()
  })
  const browser = await chromium.launch()
  try {
    server.listen(0, "127.0.0.1")
    await once(server, "listening")
    const origin = "http://127.0.0.1:" + (server.address() as AddressInfo).port
    const page = await browser.newPage({ baseURL: origin })
    await page.goto("/")
    let pending: AbortSignal | undefined
    const clickFailed = new Error("could not click")
    await expect(sampleResponses(page, new URL(sample, origin), "w", 5000, async signal => {
      pending = signal
      throw clickFailed
    })).rejects.toBe(clickFailed)
    expect(pending?.aborted).toBe(true)

    // Chromium cannot supply a redirect body. The caller must see that error,
    // but the browser must still be allowed to finish the original request.
    let redirected: Promise<string> | undefined
    await expect(sampleResponses(page, new URL("/redirect", origin), "w", 5000, async signal => {
      pending = signal
      redirected = page.evaluate(async () => (await fetch("/redirect")).text())
      await redirected
    })).rejects.toThrow(/Fetch\.getResponseBody/)
    expect(await redirected).toBe("done")
    expect(pending?.aborted).toBe(true)

    const [source, created, initialized] = await sampleResponses(page, new URL(sample, origin), "w", 5000, async signal => {
      await page.getByRole("button").click({ signal })
      // Force any attempt to read bodies after click completion to be too late.
      await page.waitForURL("/done", { signal })
    })
    expect(requests.sort()).toEqual(["GET " + sample, "POST " + create, "POST " + init].sort())
    expect([source.status, created.status, initialized.status]).toEqual([200, 201, 201])
    expect(source.body).toEqual(Buffer.from([0, 255, 42]))
    expect(created.json()).toEqual({ id: "p" })
    expect(initialized.json()).toEqual({ version: "1" })
    expect(initialized.url).toBe(origin + init)
  } finally {
    server.close()
    await browser.close()
  }
})

it("only tolerates an expired interception when resuming an unrelated GET", async () => {
  const sample = new URL("https://example.test/craft-samples/apartment.dxf")
  const create = sample.origin + "/api/v1/pages?workspace_id=w"
  const init = sample.origin + "/api/v1/pages/%40p/craft/initialize?workspace_id=w"
  const expired = new Error("cdpSession.send: Protocol error (Fetch.continueRequest): Invalid InterceptionId.")
  const clickFailed = new Error("click failed after interception")
  const capture = (method: string, url: string, error = expired, duplicate = false) => {
    const session = Object.assign(new EventEmitter(), {
      async send(command: string, { requestId }: { requestId?: string }) {
        if (command === "Fetch.continueRequest" && requestId === "gone") throw error
        return { body: "{}", base64Encoded: false }
      },
      async detach() {},
    })
    const page = {
      context: () => ({ newCDPSession: () => session }),
      waitForResponse: (_: unknown, { signal }: { signal: AbortSignal }) =>
        new Promise<never>((_, reject) => signal.addEventListener("abort", () => reject(signal.reason), { once: true })),
    } as unknown as Page
    return sampleResponses(page, sample, "w", 5000, async () => {
      const request = { method, url }
      if (duplicate) session.emit("Fetch.requestPaused", { request, requestId: "first" })
      session.emit("Fetch.requestPaused", { request, requestId: "gone" })
      // Drain the CDP promise chain. Passing the interception must still
      // surface the click error, never satisfy the three response waits.
      await new Promise<void>(resolve => setImmediate(resolve))
      throw clickFailed
    })
  }
  await expect(capture("GET", create)).rejects.toBe(clickFailed)
  for (const other of [new Error(expired.message + " Unexpected failure"), new Error("Session closed")]) {
    await expect(capture("GET", create, other)).rejects.toBe(other)
  }
  await expect(capture("POST", sample.href)).rejects.toBe(expired)
  for (const [kind, method, url] of [["sample", "GET", sample.href], ["created", "POST", create], ["initialized", "POST", init]]) {
    await expect(capture(method, url)).rejects.toBe(expired)
    await expect(capture(method, url, expired, true)).rejects.toThrow("Ambiguous duplicate Craft " + kind + " response")
  }
})
