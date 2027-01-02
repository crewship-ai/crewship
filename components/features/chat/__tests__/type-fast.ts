import { act } from "@testing-library/react"

/**
 * Types as a browser does, each character added to what the box shows, with no gap in between: a held key,
 * dictation, a slow computer. Returns the page errors it caused.
 */
export async function typeFast(box: () => HTMLTextAreaElement, text: string): Promise<string[]> {
  const env = globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }
  const write = Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, "value")!.set!
  const errors: string[] = []
  const onError = (event: ErrorEvent) => { errors.push(event.message); event.preventDefault() }
  window.addEventListener("error", onError)
  // act() would settle every character on its own and hide a pile-up of renders.
  env.IS_REACT_ACT_ENVIRONMENT = false
  try {
    for (const character of text) {
      const el = box()
      write.call(el, el.value + character)
      el.setSelectionRange(el.value.length, el.value.length)
      el.dispatchEvent(new InputEvent("input", { bubbles: true, data: character, inputType: "insertText" }))
    }
    await new Promise((resolve) => setTimeout(resolve, 20))
  } finally {
    env.IS_REACT_ACT_ENVIRONMENT = true
    window.removeEventListener("error", onError)
  }
  await act(async () => {})
  return errors
}
