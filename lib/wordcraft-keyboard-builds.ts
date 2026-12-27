/**
 * Word editors that take the keyboard when the page gives their frame the focus, by the patch they were built with.
 * In any build that is not listed the keys are lost until the person clicks in the text.
 */
export const WORDCRAFT_KEYBOARD_PATCHES: readonly string[] = ["cc7e78ad84bd64339132c2632c4be673fba68aa2c37793f9d8e06a2b052f9c81"]
/** `build` as the editor names it in ready: "<version>+<commit> patch <sha256>". */
export const takesKeyboard = (build: string | undefined) => build !== undefined && WORDCRAFT_KEYBOARD_PATCHES.includes(build.slice(build.lastIndexOf(" ") + 1))
