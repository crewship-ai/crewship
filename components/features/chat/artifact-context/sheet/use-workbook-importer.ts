"use client"

import { useCallback } from "react"

import { useWordDocumentCreation } from "@/components/features/pages/use-word-document-creation"
import { isWorkbookName, workbookBaseName } from "./workbook-file"
import { uploadWorkbook, workbookUploadLimitBytes, WORKBOOK_REFUSAL } from "./workbook-upload"

const freeSlug = (name: string) => {
  const base = name.toLowerCase().normalize("NFKD").replace(/[^a-z0-9]+/g, "-").replace(/^-|-$/g, "").slice(0, 48).replace(/-$/, "") || "sheet"
  return `${base}-${crypto.randomUUID().slice(0, 8)}`
}

/**
 * One creation intent per chat draft or selected crew file. Only a confirmed
 * refusal before a write can retry initialization on the same personal Page.
 */
export function useWorkbookImporter(workspaceId: string) {
  const creation = useWordDocumentCreation(workspaceId)
  const available = creation.allowed && creation.availability.gridcraftNative && creation.availability.gridcraftWorkbook
  const { mutateAsync } = creation.create
  const importer = useCallback(async (chatId: string | undefined, file: File, signal?: AbortSignal) => {
    signal?.throwIfAborted()
    if (!isWorkbookName(file.name) || !file.size) throw new Error(WORKBOOK_REFUSAL.not_workbook)
    if (file.size > workbookUploadLimitBytes()) throw new Error(WORKBOOK_REFUSAL.too_large)
    if (chatId !== undefined && !/^[A-Za-z0-9_-]{1,128}$/.test(chatId)) throw new Error(WORKBOOK_REFUSAL.chat_not_found)
    // Reject obvious non-workbooks before creating a Page. The server
    // verifies the complete package, including archive and storage limits.
    const signature = new Uint8Array(await file.slice(0, 2).arrayBuffer())
    if (signature[0] !== 0x50 || signature[1] !== 0x4b) throw new Error(WORKBOOK_REFUSAL.not_workbook)
    signal?.throwIfAborted()
    const name = workbookBaseName(file.name)
    const made = await mutateAsync({
      name,
      slug: freeSlug(name),
      format: "sheet",
      prepareImport: async (pageId) => async () => uploadWorkbook({ workspaceId, pageId, file, signal: signal ?? new AbortController().signal, chatId }),
    })
    if (!made.nativePageId) throw new Error("The Sheet was created but could not be opened. Open it from Artifacts.")
    return made.nativePageId
  }, [mutateAsync, workspaceId])
  return available ? importer : null
}
