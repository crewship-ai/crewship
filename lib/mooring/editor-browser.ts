import { needsSecureAddress, secureAddressMissing } from "../secure-address"

/**
 * The Sheet and Word editor runs only in a frame that carries no cookies of this site
 * (`editorFrameSupported()`). A browser without such frames cannot open these documents;
 * nothing is wrong with the document or the connection, so it gets its own sentence.
 */
export const EDITOR_BROWSER_REQUIREMENT = "Sheets and Word documents open in Chrome or Edge on a computer. Open this page there."

/** `says` is the sentence for the person. */
export class EditorBrowserUnsupportedError extends Error {
  constructor(readonly says = EDITOR_BROWSER_REQUIREMENT) { super("editor_browser_unsupported"); this.name = "EditorBrowserUnsupportedError" }
}

/** Throws when Sheets and Word documents cannot open here: over plain http, or without isolated frames. */
export function requireEditorBrowser(framesSupported: boolean): void {
  if (secureAddressMissing()) throw new EditorBrowserUnsupportedError(needsSecureAddress("Sheets and Word documents"))
  if (!framesSupported) throw new EditorBrowserUnsupportedError()
}
