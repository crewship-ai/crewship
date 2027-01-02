import { uploadLimitBytes } from "@/lib/upload-limit"
import { describe, expect, it } from "vitest"

import { fileRequestError, networkFileError, serverErrorText, tooLargeFileError } from "../errors"

const response = (body: string, status: number, type = "application/json") => new Response(body, { status, headers: { "Content-Type": type } })

describe("serverErrorText", () => {
  it("reads both error envelopes and plain text, and ignores HTML", () => {
    expect(serverErrorText(JSON.stringify({ error: "Invalid file path" }))).toBe("Invalid file path")
    expect(serverErrorText(JSON.stringify({ type: "about:blank", title: "Payload Too Large", detail: "Request body too large" }))).toBe("Request body too large")
    expect(serverErrorText("invalid path\n")).toBe("invalid path")
    expect(serverErrorText("<html><body>502 Bad Gateway</body></html>")).toBeNull()
    expect(serverErrorText("")).toBeNull()
  })
})

describe("fileRequestError — a reason and a next step for each refusal", () => {
  it("400 keeps the server's reason and says where to drop instead", async () => {
    const error = await fileRequestError(response(JSON.stringify({ error: "Invalid file path" }), 400))
    expect(error.status).toBe(400)
    expect(error.message).toBe("Invalid file path. Pick a folder in the agent’s home or in Crew shared and try again.")
  })

  it("403 says who can grant access, for writes and for reads", async () => {
    const write = await fileRequestError(response(JSON.stringify({ error: "Forbidden" }), 403))
    expect(write.message).toBe("Forbidden. Ask a crew manager or a workspace admin for write access.")
    const read = await fileRequestError(response(JSON.stringify({ error: "Only members of this crew can open its files", code: "crew_members_only" }), 403), "read")
    expect(read.message).toBe("Only members of this crew can open its files. Ask a crew manager to add you to the crew.")
  })

  it("413 names the limit", async () => {
    const error = await fileRequestError(response(JSON.stringify({ title: "Payload Too Large", detail: "Request body too large" }), 413))
    expect(error.message).toBe("The file is too large. One upload can be at most 80 MiB. Split the file or compress it.")
  })

  it("409 keeps the server's own reason without a generic next step", async () => {
    const owned = await fileRequestError(response(JSON.stringify({ error: "file is owned by the crew runtime; it can only be overwritten while the crew container is running" }), 409))
    expect(owned.message).toBe("File is owned by the crew runtime; it can only be overwritten while the crew container is running.")
    const bare = await fileRequestError(response("", 409))
    expect(bare.message).toBe("That name is already taken. Something with that name is in the way. Rename the file and try again.")
  })

  it("an answer without JSON still gives a usable sentence", async () => {
    const error = await fileRequestError(response("<html>Bad gateway</html>", 502, "text/html"))
    expect(error.message).toBe("The server answered HTTP 502. The server had a problem. Try again in a moment.")
  })

  it("no answer at all is a connection problem, not a status", () => {
    const error = networkFileError(new TypeError("Failed to fetch"))
    expect(error.status).toBe(0)
    expect(error.message).toBe("Couldn’t reach the server (Failed to fetch). Check your connection and try again.")
  })

  it("refuses an oversized file before sending it", () => {
    const error = tooLargeFileError("video.mp4", uploadLimitBytes() * 2)
    expect(error.status).toBe(413)
    expect(error.message).toBe("video.mp4 is 160 MiB. One upload can be at most 80 MiB. Split the file or compress it.")
  })
})
