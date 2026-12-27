/**
 * Word editors that answer `wordcraft:confirm-keyboard` once the document is unlocked and its text input has the focus.
 * Word names no build in its messages, so each is known by its editor bundle: the frame loads it by that digest, and the
 * handshake confirms it. `pin` is the package in tools/craft-components/catalog.txt that carries the bundle. No other
 * Word is asked: there the person is told to click in the text.
 */
export const WORDCRAFT_KEYBOARD_BUILDS: readonly { pin: string; bundle: string }[] = [
  { pin: "f832292d24ef785464b4f7d309e89bf3cb487e3da253e0dc2dcf8902702a8911", bundle: "85d06c5ab91bc303943025e48164d8b2256494ae6f7e3f889f6f63cb9639e400" },
]
/** `bundle` is the one of the editor in the frame, which may be older than what the server opens documents with now. */
export const takesKeyboard = (bundle: string | undefined) => WORDCRAFT_KEYBOARD_BUILDS.some(build => build.bundle === bundle)
