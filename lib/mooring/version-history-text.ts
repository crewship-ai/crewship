import { NATIVE_HISTORY_OFF, type NativeVersionList } from "./native-versions"

/** Whether people can open earlier versions in this workspace; "unknown" while the server has not said. */
export type VersionHistoryState = "on" | "off" | "unknown"

/** Where a version that is no longer the current one can be found. The server keeps it in every case. */
export function keptVersionText(version: string, history: VersionHistoryState): string {
  if (history === "on") return `It stays in version ${version} in the version history.`
  if (history === "off") return `It stays saved on the server in version ${version}. Version history is turned off in this workspace, so that version can be opened only after it is turned on.`
  return `It stays saved on the server in version ${version}.`
}

/** Asks the server through the document's own version listing. No answer within three seconds is "unknown", never "off". */
export async function readHistoryState(load: (signal: AbortSignal) => Promise<NativeVersionList | typeof NATIVE_HISTORY_OFF | null>, signal: AbortSignal): Promise<VersionHistoryState> {
  const abort = new AbortController()
  const stop = () => abort.abort()
  signal.addEventListener("abort", stop, { once: true })
  let timer: ReturnType<typeof setTimeout> | undefined
  try {
    const late = new Promise<null>(resolve => { timer = setTimeout(() => { stop(); resolve(null) }, 3000) })
    const listed = await Promise.race([load(abort.signal), late])
    return listed === NATIVE_HISTORY_OFF ? "off" : listed ? "on" : "unknown"
  } catch {
    return "unknown"
  } finally {
    clearTimeout(timer)
    signal.removeEventListener("abort", stop)
  }
}
