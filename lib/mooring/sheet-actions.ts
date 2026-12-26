import { randomUUIDv4 } from "../random-id";

export const lineActions = {
  insert_rows: "Insert rows",
  delete_rows: "Delete rows",
  insert_columns: "Insert columns",
  delete_columns: "Delete columns",
  sort: "Sort rows",
} as const

export type LineAction = keyof typeof lineActions
export type SortKey = { column: string; order: "asc" | "desc" }
export type SortAction = { action: "sort"; sheet: string; range: string; header: boolean; language: "cs" | "sk" | "en"; by: SortKey[] }
export type SheetAction = SortAction | { action: Exclude<LineAction, "sort">; sheet: string; range: string; count?: number } | { action: "undo"; undoOf: string }
export type SheetActionReceipt = { version: string; baseVersion: string; contentHash: string; operationId: string }
export function browserSortLanguage(locale: string): SortAction["language"] | "" {
  const language = locale.toLowerCase().split("-")[0]
  return language === "cs" || language === "sk" || language === "en" ? language : ""
}

export type SheetActions = { sortHints?: Record<string, { range: string; headings?: string[]; header: boolean }>; version: string; sheets: string[]; actions: Record<LineAction, { available: boolean; reason: string }> }

export function offeredActions(data: SheetActions): boolean {
  return Array.isArray(data?.sheets) && data.sheets.length > 0 && data.sheets.every(name=>typeof name==="string") &&
    Object.keys(lineActions).some(name=>data.actions?.[name as LineAction]?.available===true)
}

export function validActionReceipt(data: SheetActionReceipt, base: string): boolean {
  return data?.baseVersion===base && data.version===String(BigInt(base)+1n) &&
    /^sha256:[a-f0-9]{64}$/.test(data.contentHash) && /^lines:sha256:[a-f0-9]{64}$/.test(data.operationId)
}

export class ActionRefused extends Error {}

// A transport error may follow a commit. Only look up the same attempt.
// A missing receipt is inconclusive while the server may still be working.
export async function submitSheetAction(
  send: (request: Record<string,unknown>|string)=>Promise<Response>,
  action: SheetAction, baseVersion: string, enginePin: string,
): Promise<SheetActionReceipt> {
  const attemptId=randomUUIDv4()
  try {
    const response=await send({...action,attemptId,baseVersion,enginePin})
    if(response.status===409)throw new ActionRefused("The Sheet changed. Check the latest version and select the range again.")
    if(response.status>=400 && response.status<500 && response.status!==408){
      const body=await response.json().catch(()=>null)
      throw new ActionRefused(typeof body?.error==="string"?body.error:"The action was refused.")
    }
    if(response.ok){
      const receipt=await response.json()
      if(validActionReceipt(receipt,baseVersion))return receipt
    }
  } catch(error) {
    if(error instanceof ActionRefused)throw error
  }
  const lookup=await send(attemptId)
  if(lookup.ok){
    const receipt=await lookup.json()
    if(validActionReceipt(receipt,baseVersion))return receipt
  }
  throw Error("unconfirmed_sheet_action")
}
