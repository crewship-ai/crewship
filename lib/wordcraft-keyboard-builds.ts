/**
 * Word editors that take the keyboard when the page gives their frame the focus. Word names no build in its messages, so
 * each is known by its editor bundle: the frame loads it by that digest, and the handshake confirms it. `pin` is the
 * package in tools/craft-components/catalog.txt that carries the bundle. In any other Word the keys are lost until the
 * person clicks in the text.
 */
export const WORDCRAFT_KEYBOARD_BUILDS: readonly { pin: string; bundle: string }[] = [
  { pin: "c8d351fea20afd2281ff3d1a58ee89b5289b751fafdf40569126c11be4f4238d", bundle: "0f01f3f83c25a48493b8d853e5bc731c8086188582c747d1d173f97b305f99ec" },
]
/** `bundle` is the one of the editor in the frame, which may be older than what the server opens documents with now. */
export const takesKeyboard = (bundle: string | undefined) => WORDCRAFT_KEYBOARD_BUILDS.some(build => build.bundle === bundle)
