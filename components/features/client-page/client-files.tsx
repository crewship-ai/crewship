import { useRef, useState, type ReactNode } from "react"
import { useOnDemand } from "@/components/features/app-kit/on-demand"
import { WORDS, type AppLanguage } from "@/lib/pages/app-kit/language"
import { isVersionImage, type VersionFile } from "@/lib/pages/version-files"
import { keep, nameOf } from "./keep-file"
import "./client-files.css"

const loadWindow = () => import("./client-file-window").then(({ FileWindow }) => FileWindow)

type Read = (file: VersionFile, signal: AbortSignal) => Promise<ArrayBuffer>

/** Opens an attached file: a PDF or a picture on the screen, everything else as a download. `assets` is where the parts of PDF.js are. */
export function useClientFiles(read: Read, lang: AppLanguage, assets: string): { open: (file: VersionFile, title: string) => void; viewer: ReactNode } {
  const words = WORDS[lang].file
  const [opened, setOpened] = useState<{ file: VersionFile; title: string }>()
  const [failed, setFailed] = useState("")
  const { code: FileWindow, failed: noWindow, start } = useOnDemand(loadWindow)
  const busy = useRef(new Set<string>())
  const download = async (file: VersionFile, title: string) => {
    if (busy.current.has(file.path)) return
    busy.current.add(file.path)
    setFailed("")
    try { keep(await read(file, new AbortController().signal), nameOf(file.path)) } catch { setFailed(title) } finally { busy.current.delete(file.path) }
  }
  return {
    open: (file, title) => { if (file.inline && (file.media_type === "application/pdf" || isVersionImage(file))) { setOpened({ file, title }); start() } else void download(file, title) },
    viewer: <>
      {failed && <p role="alert" className="client-file-problem">{words.notDownloaded(failed)}</p>}
      {opened && noWindow && <p role="alert" className="client-file-problem">{words.notLoaded("", false)}</p>}
      {opened && FileWindow && <FileWindow {...opened} read={read} lang={lang} assets={assets} onClose={() => setOpened(undefined)} />}
    </>,
  }
}
