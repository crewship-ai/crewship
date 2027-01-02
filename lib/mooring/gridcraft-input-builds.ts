/**
 * Sheet editors that count typed input and give out copies between saves, by the patch they were built with.
 * An editor closes its port on a message it does not know, so this has to be known before the first one is sent:
 * any build that is not listed is spoken to as before.
 */
export const GRIDCRAFT_INPUT_PATCHES: readonly string[] = ["606f785efb21fc49ea0d8f3f4f0091697ab69af9a5d537e5738485d1ed80525b"]
/** `build` as the editor names it in ready: "<version>+<commit> patch <sha256>". */
export const countsInput = (build: string | undefined) => build !== undefined && GRIDCRAFT_INPUT_PATCHES.includes(build.slice(build.lastIndexOf(" ") + 1))
