import { describe, expect, it } from "vitest"
import { observeUploadLimit, uploadLimitBytes } from "../upload-limit"
import { refusalMessage, uploadFailureLabel, validateAttachmentBatch } from "../chat-attachment-queue"
import { tooLargeFileError } from "../crew-files/errors"

describe("instance upload limit", () => {
  it("uses the current value for chat and Files and ignores invalid headers", () => {
    const observe = (value: string) => observeUploadLimit(new Response(null, { headers: { "X-Crewship-Upload-Limit-MiB": value } }))
    const mib = 1024 * 1024
    try {
      observe("5")
      for (const bad of ["0", "33", "2.5", "bad"]) observe(bad)
      expect(uploadLimitBytes()).toBe(5 * mib)
      const file = { name: "test.xlsx", size: 6 * mib } as File
      expect(validateAttachmentBatch(0, [file]).rejected).toHaveLength(1)
      expect(refusalMessage(file.name, "too_large")).toContain("5 MiB")
      expect(uploadFailureLabel("too_large")).toContain("5 MiB")
      expect(tooLargeFileError(file.name, file.size).message).toContain("5 MiB")
      observe("32")
      expect(validateAttachmentBatch(0, [file]).accepted).toEqual([file])
    } finally {
      observe("32")
    }
  })
})
