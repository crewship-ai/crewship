"use client"

import { useEffect, useMemo, useRef } from "react"
import type { App, AppScreen } from "@/lib/pages/app-kit/check"
import { WORDS } from "@/lib/pages/app-kit/language"
import { themeAttributes } from "@/lib/pages/app-kit/theme"
import { WRITERS } from "@/lib/pages/app-kit/values"
import { withoutForms } from "@/lib/pages/app-kit/visible"
import { AttachedImage } from "./attached-image"
import { Blocks } from "./blocks"
import { AppKitProvider, type AppKitAccess, type AppKitScope, type AppKitSharing, type AppSource } from "./context"
import { Proposals } from "./proposals"
import { useTabStrip } from "./tab-strip"
import { WaitingRows } from "./waiting-rows"
import "./app-kit.css"

export interface AppFrameProps {
  app: App
  source: AppSource
  /** ID of the open screen; the first one when it is not in this version. */
  screen: string
  onScreen: (id: string) => void
  /** What this person may do here; without it the App is read only. */
  access?: AppKitAccess
  /** This person made a new version from inside the App. */
  onChanged?: () => void
  sharing?: AppKitSharing
  /** What a person who may change the App can add to a screen. */
  adding?: (screen: AppScreen) => AppKitScope["adding"]
}

const READ_ONLY: AppKitAccess = { forms: "closed", remove: false }

/** An App described by app.json, drawn in the page itself: every word in it is text and nothing in it is an address. */
export function AppFrame({ app, source, screen, onScreen, access = READ_ONLY, onChanged, sharing, adding }: AppFrameProps) {
  const attached = useMemo(() => new Map(source.files.map(file => [file.path, file])), [source.files])
  const theme = useMemo(() => themeAttributes(app.theme), [app.theme])
  // A form nobody here may fill in is not shown at all, not even as a sentence.
  const answered = source.answers?.forms
  const screens = useMemo(() => access.forms === "closed" ? withoutForms(app.screens, answered && (form => answered.includes(form))) : app.screens, [app.screens, access.forms, answered])
  const open = screens.find(item => item.id === screen) ?? screens[0] ?? { ...app.screens[0], blocks: [] }
  const add = adding?.(open)
  const scope: AppKitScope = { source, files: attached, words: WORDS[app.lang], write: WRITERS[app.lang], lang: app.lang, access, onChanged, sharing, adding: add }
  const strip = useTabStrip(open.id)
  const scroller = useRef<HTMLDivElement>(null)
  useEffect(() => { if (scroller.current) scroller.current.scrollTop = 0 }, [open.id])

  return <AppKitProvider value={scope}>
    <div className="app-kit" lang={app.lang} {...theme}>
      {(app.logo || screens.length > 1) && <div className="app-bar">
        {app.logo && <AttachedImage logo path={app.logo.file} alt={app.logo.alt ?? ""} />}
        {screens.length > 1 && <nav ref={strip} className="app-nav" aria-label={app.title}>
          {screens.map(item => <button key={item.id} type="button" aria-current={item === open ? "page" : undefined} onClick={() => onScreen(item.id)}>{item.title}</button>)}
        </nav>}
      </div>}
      {/* Focusable, so a keyboard can scroll a screen with nothing else to focus. */}
      <div ref={scroller} className="app-kit-scroll" tabIndex={0} role="region" aria-label={open.title}>
        <article key={open.id} className="app-kit-screen"><Proposals /><WaitingRows screens={app.screens} />{open.blocks.length ? <Blocks blocks={open.blocks} /> : <p className="app-note">{WORDS[app.lang].form.closed}</p>}{add?.after === null && add.view}</article>
      </div>
      {source.viewer}
    </div>
  </AppKitProvider>
}
