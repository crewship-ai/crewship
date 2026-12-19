import { afterEach, expect, it, vi } from "vitest"
import { observeUploadLimit } from "@/lib/upload-limit"
import { importWorkbookFile } from "./open-in-craft"

const mocks = vi.hoisted(() => ({ send: vi.fn(), create: vi.fn() }))
vi.mock("@/lib/workbooks/create", () => ({ workbookCreationEnabled: async () => true, createWorkbook: mocks.create }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: mocks.send }))

const limit = (mib: number) => observeUploadLimit(new Response(null, { headers: { "X-Crewship-Upload-Limit-MiB": String(mib) } }))
afterEach(() => { limit(80); vi.clearAllMocks() })

it("checks the current upload limit before creating a Sheet and sends the original File directly", async () => {
  const file = new File(["PK"], "Budget.xlsm")
  Object.defineProperty(file, "size", { value: 81 * 1024 * 1024 })
  limit(80)
  await expect(importWorkbookFile("workspace", file)).rejects.toThrow("80 MiB")
  expect(mocks.create).not.toHaveBeenCalled()
  limit(128)
  mocks.create.mockResolvedValue({ pageId: "page" })
  mocks.send.mockResolvedValue(new Response("{}", { status: 201 }))
  await expect(importWorkbookFile("workspace", file, "chat")).resolves.toBe("page")
  expect(mocks.send).toHaveBeenCalledOnce()
  const [, init] = mocks.send.mock.calls[0]
  expect(init.body).toBe(file)
  expect(init.headers).toMatchObject({ "Content-Type": "application/octet-stream", "X-Craft-Chat": "chat" })
})
