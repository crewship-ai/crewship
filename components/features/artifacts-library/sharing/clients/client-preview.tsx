"use client"

import { useMemo, useState } from "react"
import { useQuery } from "@tanstack/react-query"
import { AppFrame } from "@/components/features/app-kit/app-frame"
import { FileRefused } from "@/components/features/app-kit/context"
import type { ClientAppInfo, ClientData } from "@/components/features/client-page/api"
import { useClientSource } from "@/components/features/client-page/client-source"
import { clientCollections, photoAddresses } from "@/components/features/client-page/collections"
import { CreateSurface, CreateSurfaceHeader } from "@/components/layout/create-surface"
import { apiFetch } from "@/lib/api-fetch"
import { AnswersForm, type AnswersPort } from "@/lib/pages/app-kit/answers"
import { checkApp, type App, type FormBlock } from "@/lib/pages/app-kit/check"
import { linksMessage, type AppPlace, type ClientChoice } from "@/lib/pages/client-links"
import { NotSeen } from "./not-seen"
import { previewQuery } from "./preview-query"

/** The App as the server would give it to a client with this choice. Nothing in it is saved. */
export default function ClientPreview({ at, version, choice, onClose }: { at: AppPlace; version: number; choice: ClientChoice; onClose: () => void }) {
  const { data, error } = useQuery(previewQuery(at, version, choice))
  const app = useMemo(() => data && checkApp(data.app.files).app, [data])
  return <CreateSurface open size="xl" phoneHeight="full" restoreOpenerFocus onOpenChange={open => { if (!open) onClose() }} className="h-[85dvh] sm:max-h-[85dvh]">
    <CreateSurfaceHeader title="Preview as client" description={`Version ${version} with what you selected. Nothing is approved or sent.`} onClose={onClose} />
    {data && <div className="max-h-[30%] shrink-0 overflow-y-auto px-4 pt-3 empty:hidden"><NotSeen left={data.not_seen} /></div>}
    <div className="min-h-0 flex-1">
      {error ? <p role="alert" className="p-4 text-sm">{linksMessage(error, "The preview could not be made.")}</p>
        : !data ? <p role="status" className="p-4 text-sm text-muted-foreground">Loading preview…</p>
        : app ? <PreviewApp app={app} info={data.app} rows={data.data} /> : <p role="alert" className="p-4 text-sm">This App can’t be shown.</p>}
    </div>
  </CreateSurface>
}

const NOTHING: AnswersPort = {
  load: async () => ({ ok: true, saved: { revision: 0, draft: null, sent: null } }),
  save: async () => ({ ok: false, reason: "closed" }), send: async () => ({ ok: false, reason: "closed" }), reload: async () => {},
}

function PreviewApp({ app, info, rows }: { app: App; info: ClientAppInfo; rows: ClientData }) {
  const [screen, setScreen] = useState("")
  const [forms] = useState(() => new Map<string, AnswersForm>())
  const collections = useMemo(() => clientCollections(rows), [rows])
  const photos = useMemo(() => photoAddresses(rows), [rows])
  const read = async (url: string | undefined, signal: AbortSignal) => {
    if (url === undefined) throw new FileRefused()
    const response = await apiFetch(url, { signal, cache: "no-store" })
    if (!response.ok) throw new Error("The file was not read")
    return response.arrayBuffer()
  }
  const form = (block: FormBlock) => {
    const known = forms.get(block.id) ?? new AnswersForm(block, app.lang, NOTHING, "preview")
    forms.set(block.id, known)
    return known
  }
  const source = useClientSource({ place: "client-preview", lang: app.lang, info, data: { state: "ready", collections }, photos, read, assets: "/pdfjs/", answers: { forms: info.forms, form } })
  return <AppFrame app={app} source={source} screen={screen} onScreen={setScreen} />
}
