import { useEffect, useId, useRef, useState, type FormEvent, type ReactNode } from "react"
import { askForLink, readApp } from "./api"
import type { ClientLink } from "./link"
import { useClientLink, type ClientState } from "./use-client-link"
import { browserLanguage, CLIENT_WORDS, type ClientWords } from "./words"

export function ClientPage({ link }: { link: ClientLink }) {
  const { id, state, open, signOut, retry } = useClientLink(link)
  const [lang, setLang] = useState(browserLanguage)
  // Once the App was open, what is said after it stays in its language.
  const spoken = state.at === "open" ? state.session.read().check.app?.lang : undefined
  if (spoken && spoken !== lang) setLang(spoken)
  const words = CLIENT_WORDS[lang]
  useEffect(() => { document.documentElement.lang = lang }, [lang])

  switch (state.at) {
    case "loading": return <Screen><p role="status">{words.loading}</p></Screen>
    case "start": return <Start state={state} words={words} onOpen={code => void open(code)} />
    case "open": return <state.App session={state.session} problem={state.problem} onSignOut={() => void signOut()} />
    case "error": return <Screen title={words[state.problem]}><button type="button" className="client-button" onClick={retry}>{words.again}</button></Screen>
    case "signedOut": return <Screen title={words.signedOut}><p>{words.signedOutHow}</p></Screen>
    case "reopen": return <Screen title={words.reopen}><NewLink id={id} words={words} /></Screen>
    case "gone": return <Screen title={words.gone}>{state.kept?.length ? <Kept answers={state.kept} words={words} /> : null}<NewLink id={id} words={words} /></Screen>
  }
}

/** One short message in the middle. A new screen takes the focus, so it is read out. */
function Screen({ title, children }: { title?: string; children: ReactNode }) {
  const heading = useRef<HTMLHeadingElement>(null)
  useEffect(() => { heading.current?.focus() }, [title])
  return <main className="client-screen">
    {title && <h1 ref={heading} tabIndex={-1}>{title}</h1>}
    {children}
  </main>
}

function Start({ state, words, onOpen }: { state: Extract<ClientState, { at: "start" }>; words: ClientWords; onOpen: (code: string) => void }) {
  const [code, setCode] = useState("")
  const field = useId()
  const input = useRef<HTMLInputElement>(null)
  useEffect(() => { if (state.code && !state.opening) input.current?.focus() }, [state.code, state.opening])
  const submit = (event: FormEvent) => {
    event.preventDefault()
    if (!state.code || code) onOpen(code)
  }
  const says = state.problem ? words[state.problem] : ""
  return <Screen title={words.invited}>
    <p>{words.noAccount}</p>
    <form onSubmit={submit}>
      {state.code && <>
        <label htmlFor={field}>{words.enterCode}</label>
        {/* Told to the client another way, and not a password to keep. */}
        <input ref={input} id={field} type="text" autoComplete="off" autoCapitalize="none" autoCorrect="off" spellCheck={false}
          aria-invalid={state.problem === "wrongCode" || undefined} aria-describedby={`${field}_says`} value={code} onChange={event => setCode(event.target.value)} />
      </>}
      <p role="alert" id={`${field}_says`} className="client-problem">{says}</p>
      <button type="submit" className="client-button" aria-disabled={state.opening}>{state.opening ? words.opening : words.open}</button>
    </form>
  </Screen>
}

/** A new link by e-mail, or whom to ask where the server sends none. The answer is the same for every address, known or not. */
function NewLink({ id, words }: { id: string | null; words: ClientWords }) {
  const [email, setEmail] = useState("")
  const [state, setState] = useState<"" | "asking" | "asked" | "noMail" | "badEmail" | "wait" | "offline" | "failed">("")
  const field = useId()
  // Every link that does not work gets the same answer, also one that never was.
  const [byEmail, setByEmail] = useState<boolean>()
  useEffect(() => {
    let live = true
    void readApp(id ?? "-").then(answer => { if (live) setByEmail(answer.ok || answer.byEmail !== false) })
    return () => { live = false }
  }, [id])
  if (byEmail === undefined) return null
  if (!byEmail) return <p role="status">{words.noMail}</p>
  if (state === "asked" || state === "noMail") return <p role="status">{words[state]}</p>
  const submit = async (event: FormEvent) => {
    event.preventDefault()
    if (state === "asking") return
    if (!email.trim()) return setState("badEmail")
    setState("asking")
    const answer = await askForLink(id, email.trim())
    setState(answer.ok ? "asked" : answer.code === "email_not_configured" ? "noMail" : answer.code === "client_email_invalid" ? "badEmail"
      : answer.status === 0 ? "offline" : answer.status === 429 ? "wait" : "failed")
  }
  return <form noValidate onSubmit={event => void submit(event)}>
    <p>{words.needNew}</p>
    <label htmlFor={field}>{words.email}</label>
    <input id={field} type="email" inputMode="email" autoComplete="email" aria-invalid={state === "badEmail" || undefined} aria-describedby={`${field}_says`}
      value={email} onChange={event => setEmail(event.target.value)} />
    <p role="alert" id={`${field}_says`} className="client-problem">{state && state !== "asking" ? words[state] : ""}</p>
    <button type="submit" className="client-button" aria-disabled={state === "asking"}>{state === "asking" ? words.asking : words.newLink}</button>
  </form>
}

/** What the client typed is theirs, also when the link has ended. */
function Kept({ answers, words }: { answers: readonly string[]; words: ClientWords }) {
  return <section>
    <p>{words.kept}</p>
    <textarea readOnly aria-label={words.keptName} rows={8} value={answers.join("\n\n")} />
  </section>
}
