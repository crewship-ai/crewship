import { readFileSync } from "node:fs"

export type Kind = "word" | "sheet" | "pdf" | "cad" | "fig" | "deck" | "app"
export interface Sample { slug: string; name: string; kind: Kind }

const KINDS: Record<string, Kind> = { wordcraft: "word", gridcraft: "sheet", pdfcraft: "pdf", cadcraft: "cad", figcraft: "fig", deckcraft: "deck" }

/** The samples as the seed itself lists them, so a new one is walked without anybody adding it here. */
export function samples(source = readFileSync(new URL("../../cmd/crewship/seeddata/showcase.go", import.meta.url), "utf8")): Sample[] {
  const list = (name: string) => {
    const body = source.split(`var ${name} = `)[1]?.split("\n}\n")[0]
    if (!body) throw new Error(`${name} is no longer in showcase.go`)
    return body.split("\n").filter(line => line.startsWith("\t{")).map(line => {
      const words = [...line.matchAll(/"([^"]*)"/g)].map(match => match[1])
      if (words.length < 3) throw new Error(`unreadable sample: ${line}`)
      return words
    })
  }
  const documents = list("ShowcaseCrafts").map(([slug, name, application]) => {
    if (!KINDS[application]) throw new Error(`the walk does not know ${application}`)
    return { slug, name, kind: KINDS[application] }
  })
  return [...documents, ...list("ShowcaseApps").map(([slug, name]) => ({ slug, name, kind: "app" as const }))]
}
