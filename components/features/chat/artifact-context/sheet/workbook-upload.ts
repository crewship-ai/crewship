import { apiFetch } from "@/lib/api-fetch"
import { requireApiPathSegment } from "@/lib/api-path-segment"
import { STORAGE_HEADROOM_MESSAGE } from "@/lib/api-error"
import { XlsxImportError } from "@/lib/craft-xlsx-import"
import { initializeNativeWorkbook } from "@/lib/mooring/native-document-client"
import { workbookUploadLimitBytes } from "@/lib/upload-limit"

export { workbookUploadLimitBytes }

/** Why the server refused a workbook file before storing anything, in the words of a Sheet. */
export const WORKBOOK_REFUSAL: Record<string, string> = {
  storage_headroom: STORAGE_HEADROOM_MESSAGE,
  get too_large() { return `This workbook is larger than a Sheet can open (${workbookUploadLimitBytes() >> 20} MiB).` },
  unpacked_too_large: "This workbook unpacks to more than a Sheet takes (512 MiB).",
  too_many_parts: "This workbook has more parts than a Sheet takes.",
  not_workbook: "This file is not a readable .xlsx or .xlsm workbook.",
  encrypted: "This workbook is protected with a password, so a Sheet cannot open it.",
  unsupported: "A .xlsb, .xls or .ods workbook cannot be kept as it is in a Sheet.",
  quota: "Storage for Sheets here is full.",
  chat_not_found: "This chat is unavailable or you no longer have access to it.",
  chat_not_owner: "Only the person who started this chat can add a Sheet to it.",
  chat_check_failed: "The server could not confirm whether you can add a Sheet to this chat.",
}

// A readable chat can accept attachments even when the viewer cannot create
// a Sheet in it. Check on each explicit attempt, before allocating a Page.
// The server still enforces ownership when it publishes the workbook.
export async function confirmSheetChat(workspaceId: string, agentId: string, chatId: string, signal: AbortSignal): Promise<string> {
  const refused = (code: string) => new XlsxImportError(code, WORKBOOK_REFUSAL[code])
  if (!/^[A-Za-z0-9_-]{1,128}$/.test(chatId)) throw refused("chat_not_found")
  const query = new URLSearchParams({ workspace_id: workspaceId, chat_id: chatId })
  const response = await apiFetch(`/api/v1/agents/${requireApiPathSegment(agentId)}/chats?${query}`, {
    signal, cache: "no-store", redirect: "error",
  }).catch(() => null)
  if (response && [401, 403, 404].includes(response.status)) throw refused("chat_not_found")
  if (!response?.ok) throw refused("chat_check_failed")
  const rows: unknown = await response.json().catch(() => null)
  if (!Array.isArray(rows)) throw refused("chat_check_failed")
  if (rows.length === 0) throw refused("chat_not_found")
  const [row] = rows
  if (rows.length !== 1 || row?.id !== chatId || row.agent_id !== agentId || row.workspace_id !== workspaceId || typeof row.created_by_caller !== "boolean") {
    throw refused("chat_check_failed")
  }
  if (!row.created_by_caller) throw refused("chat_not_owner")
  return chatId
}

/**
 * The step that makes an empty Sheet from a workbook file: the .xlsx or .xlsm goes up as it is and
 * becomes version 1. A file the server refused before storing anything throws an XlsxImportError
 * marked `beforeWrite`, so the creation may try again; any other answer is the creation's to check.
 */
export async function uploadWorkbook(args: { workspaceId: string; pageId: string; file: File; signal: AbortSignal; /** The Sheet belongs to this chat from version 1 (X-Craft-Chat). */ chatId?: string }): Promise<Response> {
  if (args.file.size > workbookUploadLimitBytes()) throw Object.assign(new XlsxImportError("too_large", WORKBOOK_REFUSAL.too_large), { beforeWrite: true })
  const response = await initializeNativeWorkbook({ workspaceId: args.workspaceId, pageId: args.pageId, file: args.file, signal: args.signal, ...(args.chatId ? { chatId: args.chatId } : {}) })
  if (response.status === 413 || response.status === 415 || response.status === 404 || response.status === 507) {
    const code = await response.clone().json().then((v: unknown) => v && typeof v === "object" && typeof (v as { code?: unknown }).code === "string" ? (v as { code: string }).code : "", () => "")
    if ((response.status !== 507 || code === "storage_headroom") && /^[a-z][a-z_]{0,63}$/.test(code)) throw Object.assign(new XlsxImportError(code, WORKBOOK_REFUSAL[code] ?? "The server refused this workbook."), { beforeWrite: true })
  }
  return response
}
