import { workbookBaseName } from "@/components/features/chat/artifact-context/sheet/workbook-file"
import { uploadWorkbook, workbookUploadLimitBytes, WORKBOOK_REFUSAL } from "@/components/features/chat/artifact-context/sheet/workbook-upload"
import { createWorkbook, workbookCreationEnabled } from "@/lib/workbooks/create"

const freeSlug = (name: string) => {
  const base = name.toLowerCase().normalize("NFKD").replace(/[^a-z0-9]+/g, "-").replace(/^-|-$/g, "").slice(0, 48).replace(/-$/, "") || "sheet"
  return `${base}-${crypto.randomUUID().slice(0, 8)}`
}

/**
 * "Open in GridCraft" from the file explorer: the crew file becomes version 1
 * of a new Sheet the person owns, the same import "Open as a Sheet" does in a
 * chat. The crew file stays where it is; the Sheet is a copy.
 */
export async function importWorkbookFile(workspaceId: string, file: File, chatId?: string): Promise<string> {
  if (!(await workbookCreationEnabled(workspaceId))) throw new Error("GridCraft is not turned on in this workspace.")
  if (file.size > workbookUploadLimitBytes()) throw new Error(WORKBOOK_REFUSAL.too_large)
  const name = workbookBaseName(file.name)
  const made = await createWorkbook(workspaceId, { name, slug: freeSlug(name) })
  const response = await uploadWorkbook({ workspaceId, pageId: made.pageId, file, signal: new AbortController().signal, chatId })
  if (!response.ok) throw new Error("The workbook couldn’t be imported. Download it and open it from Artifacts.")
  return made.pageId
}
