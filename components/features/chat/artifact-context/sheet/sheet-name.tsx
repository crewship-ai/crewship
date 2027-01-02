"use client"

import { useEffect } from "react"
import { usePage } from "@/hooks/use-pages"

/** Finds out what a Sheet is called that is about to open and has no file name. Draws nothing. */
export function SheetName({ workspaceId, pageId, onName }: { workspaceId: string; pageId: string; onName: (pageId: string, name: string) => void }) {
  const name = usePage(workspaceId, `@${pageId}`).page?.name
  useEffect(() => { if (name) onName(pageId, name) }, [pageId, name]) // eslint-disable-line react-hooks/exhaustive-deps -- once per name
  return null
}
