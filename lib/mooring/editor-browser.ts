/**
 * The Sheet and Word editor runs only in a frame that carries no cookies of this site
 * (`editorFrameSupported()`). A browser without such frames cannot open these documents;
 * nothing is wrong with the document or the connection, so it gets its own sentence.
 */
export const EDITOR_BROWSER_REQUIREMENT = "Sheets and Word documents open in Chrome or Edge on a computer. Open this page there."

export class EditorBrowserUnsupportedError extends Error {
  constructor() { super("editor_browser_unsupported"); this.name = "EditorBrowserUnsupportedError" }
}
