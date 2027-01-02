import { useEffect, useState, useSyncExternalStore } from "react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { AppFrame } from "@/components/features/app-kit/app-frame"
import { FileRefused } from "@/components/features/app-kit/context"
import type { App } from "@/lib/pages/app-kit/check"
import { readClientFile } from "./api"
import { useClientSource } from "./client-source"
import { Messages } from "./messages"
import type { ClientSession, SessionView } from "./session"
import { browserLanguage, CLIENT_WORDS } from "./words"
import "./client-app.css"

/** The App of an open link under one line about the link. From here on everything is in the language of the App. */
export default function ClientApp({ session, problem, onSignOut }: { session: ClientSession; problem?: "notSignedOut" | "notSaved"; onSignOut: () => void }) {
  const view = useSyncExternalStore(session.subscribe, session.read)
  const [queries] = useState(() => new QueryClient())
  useEffect(() => session.start(), [session])
  const { info, check: { app }, lost, left } = view
  const lang = app?.lang ?? browserLanguage()
  const words = CLIENT_WORDS[lang]
  useEffect(() => { document.documentElement.lang = lang }, [lang])
  // The name of the App goes with the App when the link ends.
  useEffect(() => {
    const before = document.title
    document.title = info.name
    return () => { document.title = before }
  }, [info.name])
  useDarkMode()
  const until = info.expires_at ? new Date(info.expires_at).toLocaleDateString(lang, { day: "numeric", month: "long", year: "numeric" }) : ""
  return <QueryClientProvider client={queries}>
    <div className="client-frame">
      {!session.isPublic() && <header className="client-bar">
        <p>{words.until(info.viewer.name, until)}</p>
        <div className="client-bar-buttons"><Messages thread={session.thread} lang={lang} />
          <button type="button" className="client-quiet" onClick={onSignOut}>{words.signOut}</button></div>
      </header>}
      <p role="alert" className="client-note">{problem ? words[problem] : ""}</p>
      <p role="status" className="client-note">{lost ? words.lost : ""}</p>
      {left.length > 0 && <section className="client-note"><p>{words.left}</p><textarea readOnly rows={4} aria-label={words.keptName} value={left.join("\n\n")} /></section>}
      <main className="client-app">{app ? <OpenApp app={app} session={session} view={view} /> : <p className="client-note">{words.noApp}</p>}</main>
    </div>
  </QueryClientProvider>
}

function OpenApp({ app, session, view: { info, data, photos } }: { app: App; session: ClientSession; view: SessionView }) {
  const [screen, setScreen] = useState("")
  const read = async (url: string | undefined, signal: AbortSignal) => {
    const bytes = url === undefined ? 404 : await readClientFile(url, signal)
    if (typeof bytes !== "number") return bytes
    // Perhaps the link has ended; the next read of the data says so.
    if (bytes === 404) { void session.refresh(); throw new FileRefused() }
    throw new Error("The file was not read")
  }
  const source = useClientSource({ place: session.id, lang: app.lang, info, data, photos, read, assets: "/c/pdfjs/", answers: { forms: info.forms, form: session.form } })
  return <AppFrame app={app} source={source} screen={screen} onScreen={setScreen} />
}

/** The App's own colours follow the class the signed-in app puts on its root. */
function useDarkMode() {
  useEffect(() => {
    const dark = window.matchMedia("(prefers-color-scheme: dark)")
    const follow = () => { document.documentElement.classList.toggle("dark", dark.matches) }
    follow()
    dark.addEventListener("change", follow)
    return () => { dark.removeEventListener("change", follow); document.documentElement.classList.remove("dark") }
  }, [])
}
