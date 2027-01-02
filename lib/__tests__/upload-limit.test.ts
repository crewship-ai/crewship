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
      for (const bad of ["0", "257", "2.5", "bad"]) observe(bad)
      expect(uploadLimitBytes()).toBe(5 * mib)
      const file = { name: "test.xlsx", size: 6 * mib } as File
      expect(validateAttachmentBatch(0, [file]).rejected).toHaveLength(1)
      expect(refusalMessage(file.name, "too_large")).toContain("5 MiB")
      expect(uploadFailureLabel("too_large")).toContain("5 MiB")
      expect(tooLargeFileError(file.name, file.size).message).toContain("5 MiB")
      observe("160")
      const big = { name: "Budget.XLSM", size: 120 * mib } as File
      expect(validateAttachmentBatch(0, [big, { ...big, name: "Other.pdf" } as File]).accepted).toEqual([big])
      expect(refusalMessage(big.name, "too_large")).toContain("160 MiB")
      expect(uploadLimitBytes()).toBe(80 * mib)
      observe("80")
      expect(validateAttachmentBatch(0, [file]).accepted).toEqual([file])
    } finally {
      observe("80")
    }
  })
})
