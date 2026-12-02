"use client"

import { useCallback } from "react"

import { useWordDocumentCreation } from "@/components/features/pages/use-word-document-creation"
import { workbookBaseName } from "@/components/features/chat/artifact-context/sheet/workbook-file"
import { uploadWorkbook } from "@/components/features/chat/artifact-context/sheet/workbook-upload"
import type { WorkbookImporter } from "./first-send"

const freeSlug = (name: string) => {
  const base = name.toLowerCase().normalize("NFKD").replace(/[^a-z0-9]+/g, "-").replace(/^-|-$/g, "").slice(0, 48).replace(/-$/, "") || "sheet"
  return `${base}-${crypto.randomUUID().slice(0, 8)}`
}

/**
 * The workbook step of a first send (PRD N5a): the .xlsx becomes version 1 of
 * a Sheet tied to the new chat, the same way "Open as a Sheet" does it in a
 * chat. Returns null when Sheet is not available here; the workbook then
 * stays a plain attachment.
 *
 * One importer belongs to one draft: a retry after a failed upload resumes
 * the same empty Sheet instead of making a second one.
 */
export function useWorkbookImporter(workspaceId: string): WorkbookImporter | null {
  const creation = useWordDocumentCreation(workspaceId)
  const available = creation.availability.gridcraftNative === true && creation.allowed
  const { mutateAsync } = creation.create
  const importer = useCallback<WorkbookImporter>(async (chatId, file, signal) => {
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
