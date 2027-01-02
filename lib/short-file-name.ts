/** Characters that would break the line or turn the rest of the sentence around: a name is only ever a name. */
const NOT_SHOWN = /[\p{Cc}\u200E\u200F\u202A-\u202E\u2066-\u2069]+/gu

/** A file's or document's name inside a sentence: long ones are cut in the middle, so the extension stays. Undefined without a name. */
export function shortFileName(name: string | null | undefined, max = 40): string | undefined {
  const text = name?.replace(NOT_SHOWN, " ").replace(/\s+/gu, " ").trim()
  if (!text) return undefined
  const letters = Array.from(text)
  if (letters.length <= max) return text
  const extension = Array.from(/\.[\p{L}\p{N}]{1,10}$/u.exec(text)?.[0] ?? "")
  return `${letters.slice(0, max - 1 - extension.length).join("").trimEnd()}…${extension.join("")}`
}
