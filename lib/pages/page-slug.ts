/** Letters that Unicode does not take apart into a plain letter and an accent. */
const LETTERS: Record<string, string> = { ß: "ss", ł: "l", ø: "o", đ: "d", ð: "d", þ: "th", æ: "ae", œ: "oe", ħ: "h", ŧ: "t", ı: "i" }

/**
 * The address a new Page gets from its name, in plain letters: "Ukázka zahrada"
 * is ukazka-zahrada. `fallback` is for a name nothing is left of.
 */
export function pageSlug(name: string, fallback: string, limit = 60): string {
  // Lower case only after taking apart: "™" becomes capitals.
  const plain = name.normalize("NFKD").toLowerCase().replace(/\p{M}/gu, "").replace(/[ßłøđðþæœħŧı]/g, letter => LETTERS[letter])
  return plain.replace(/[^a-z0-9]+/g, "-").replace(/^-/, "").slice(0, limit).replace(/-$/, "") || fallback
}
