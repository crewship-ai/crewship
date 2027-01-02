import { useCallback, useEffect, useRef, useState } from "react"
import type { ClientSession } from "./session"
import { closeLink, openLink, readApp } from "./api"
import { linkOpened, takeLink, type ClientLink } from "./link"

/**
 * Where the client stands. Unknown, expired and revoked links are one state,
 * because the server answers them alike.
 */
export type ClientState =
  | { at: "loading" }
  | { at: "start"; opening: boolean; code: boolean; problem?: "wrongCode" | "wait" | "https" | "offline" | "failed" }
  | { at: "open"; session: ClientSession; App: typeof import("./client-app").default; problem?: "notSignedOut" | "notSaved" }
  /** kept: what the client wrote and did not send, when the link ended under their hands. */
  | { at: "gone"; kept?: string[] }
  | { at: "reopen" }
  | { at: "signedOut" }
  | { at: "error"; problem: "wait" | "offline" | "failed" }

/** The App and all that draws it. Fetched once somebody opened a link. */
const parts = () => Promise.all([import("./session"), import("./client-app")]).catch(() => null)

const problemOf = (status: number) => status === 0 ? "offline" : status === 429 ? "wait" : "failed"

const first = (link: ClientLink): ClientState => !link.id ? { at: "gone" } : link.token ? { at: "start", opening: false, code: false } : { at: "loading" }

export function useClientLink(taken: ClientLink) {
  const [link, setLink] = useState(taken)
  const [state, setState] = useState<ClientState>(() => first(taken))
  // An answer that comes after a newer request, or after another link, changes nothing.
  const turn = useRef(0)

  const load = useCallback(async (from: ClientLink) => {
    if (!from.id) return
    const mine = ++turn.current
    setState({ at: "loading" })
    const [answer, loaded] = await Promise.all([readApp(from.id), parts()])
    if (mine !== turn.current) return
    if (answer.ok && loaded) {
      const [{ ClientSession }, { default: App }] = loaded
      // Everything of the App goes with this state; only the client's own words stay.
      const session = new ClientSession(from.id, answer.body, kept => { if (mine === turn.current) { turn.current++; setState({ at: "gone", kept }) } })
      return setState({ at: "open", session, App })
    }
    setState(answer.ok ? { at: "error", problem: "offline" }
      : answer.status === 404 ? { at: from.unopened ? "reopen" : "gone" }
      : { at: "error", problem: problemOf(answer.status) })
  }, [])

  useEffect(() => { if (taken.id && !taken.token) void load(taken) }, [taken, load])

  // A link to the page that is already open only changes what is behind #.
  useEffect(() => {
    const changed = () => {
      if (window.location.hash.length < 2) return
      turn.current++
      const next = takeLink()
      setLink(next)
      setState(first(next))
    }
    window.addEventListener("hashchange", changed)
    return () => window.removeEventListener("hashchange", changed)
  }, [])

  const open = async (code: string) => {
    if (!link.id || !link.token || state.at !== "start" || state.opening) return
    const mine = ++turn.current
    const asked = state.code
    setState({ at: "start", opening: true, code: asked })
    const answer = await openLink(link.id, link.token, code)
    if (mine !== turn.current) return
    if (answer.ok) {
      const opened = { id: link.id, token: null, unopened: false }
      linkOpened()
      setLink(opened)
      return load(opened)
    }
    if (answer.status === 404) return setState({ at: "gone" })
    const wrong = answer.code === "client_code_wrong"
    setState({ at: "start", opening: false, code: asked || wrong || answer.code === "client_code_required",
      problem: wrong ? "wrongCode" : answer.code === "client_code_required" ? undefined : answer.code === "https_required" ? "https" : problemOf(answer.status) })
  }

  const signOut = async () => {
    if (!link.id || state.at !== "open") return
    const { session } = state
    const mine = turn.current
    // The second time they leave without what could not be saved.
    if (!await session.save() && state.problem !== "notSaved") {
      if (mine === turn.current) setState({ ...state, problem: "notSaved" })
      return
    }
    const answer = await closeLink(link.id)
    if (mine !== turn.current) return
    if (!answer.ok) return setState({ ...state, problem: "notSignedOut" })
    turn.current++
    session.stop()
    setState({ at: "signedOut" })
  }

  return { id: link.id, state, open, signOut, retry: () => void load(link) }
}
