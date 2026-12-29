import { needsSecureAddress, secureAddressMissing } from "../secure-address"

/**
 * The Sheet and Word editor runs only in a frame that carries no cookies of this site
 * (`editorFrameSupported()`). A browser without such frames cannot open these documents;
 * nothing is wrong with the document or the connection, so it gets its own sentence.
 */
export const EDITOR_BROWSER_REQUIREMENT = "Sheets and Word documents open in Chrome or Edge on a computer. Open this page there."

/** What to say where Sheets and Word documents cannot open. https comes first: without it no browser opens them. */
export const editorBrowserRequirement = () => secureAddressMissing() ? needsSecureAddress("Sheets and Word documents") : EDITOR_BROWSER_REQUIREMENT

/** The quiet line over the preview a chat file shows instead of its editor in such a browser. */
export const editorBrowserPreviewNotice = (label: string) => secureAddressMissing()
  ? `${label} needs a secure address (https) — showing a preview you can download`
  : `${label} opens in Chrome or Edge on a computer — showing a preview you can download`

/** `says` is the sentence for the person. */
export class EditorBrowserUnsupportedError extends Error {
  constructor(readonly says: string = editorBrowserRequirement()) { super("editor_browser_unsupported"); this.name = "EditorBrowserUnsupportedError" }
}

/** Throws when Sheets and Word documents cannot open here: over plain http, or without isolated frames. */
export function requireEditorBrowser(framesSupported: boolean): void {
  if (secureAddressMissing() || !framesSupported) throw new EditorBrowserUnsupportedError()
}
