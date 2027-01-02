import type { App, AppBlock, AppScreen } from "./check"

/** The last block of a screen a person looks for documents and pictures at: showsFiles in internal/artifacts/appkit/insert.go has the same ones. */
function lastFiles(blocks: readonly AppBlock[]): string | undefined {
  for (const block of [...blocks].reverse()) {
    const id = block.type === "file" || block.type === "drawing" || block.type === "model" || block.type === "gallery" ? block.id
      : block.type === "section" ? lastFiles(block.blocks)
      : block.type === "columns" ? lastFiles(block.columns.flatMap(column => column.blocks))
      : block.type === "tabs" ? lastFiles(block.tabs.flatMap(tab => tab.blocks)) : undefined
    if (id) return id
  }
}

/**
 * Where a new file goes on this screen: behind the block with the ID, or null
 * for the end of an App that shows no files yet. Undefined: not on this one.
 */
export function filePlace(app: App, screen: AppScreen): string | null | undefined {
  const own = lastFiles(screen.blocks)
  if (own) return own
  return screen.id === app.screens.at(-1)?.id && !app.screens.some(item => lastFiles(item.blocks)) ? null : undefined
}

/**
 * What is said about a file after it was saved. Sharing a version shows it to
 * readers only, so with clients there is still something to say; only the owner
 * can read what is approved, hence words that stay true afterwards.
 */
export const savedNote = (words: { done: string; clients: string; shared: string }, waits: boolean, saved: boolean, clients?: boolean): string =>
  waits ? `${words.done}${clients ? ` ${words.clients}` : ""}` : saved && clients ? words.shared : ""

/** What the App calls a file until the person says otherwise. */
export const titleOf = (name: string): string =>
  [...name.normalize("NFC").replace(/\.[a-z0-9]{1,8}$/i, "").replace(/[_\p{C}]+/gu, " ").replace(/\s+/g, " ").trim()].slice(0, 120).join("")

