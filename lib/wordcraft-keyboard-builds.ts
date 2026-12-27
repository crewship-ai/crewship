/**
 * Word editors that answer `wordcraft:confirm-keyboard` once the next key is typed into the unlocked document. Word names
 * no build in its messages, so each is known by its editor bundle: the frame loads it by that digest, and the handshake
 * confirms it. `pin` is the package in tools/craft-components/catalog.txt that carries the bundle. No other Word is asked:
 * there the person is told to click in the text.
 */
export const WORDCRAFT_KEYBOARD_BUILDS: readonly { pin: string; bundle: string }[] = []
/** `bundle` is the one of the editor in the frame, which may be older than what the server opens documents with now. */
export const takesKeyboard = (bundle: string | undefined) => WORDCRAFT_KEYBOARD_BUILDS.some(build => build.bundle === bundle)
