import type { ComponentProps } from "react"
import { defaultRemarkPlugins, type Streamdown } from "streamdown"

type Node = { type: string; value?: string; children?: Node[] }

/**
 * A single newline in an agent's reply is a line break, as Claude shows it:
 * "1\n2\n3" stays three lines and a poem keeps its lines. Markdown would join
 * them into one paragraph. Only prose text changes: code (fenced or inline)
 * is not a text node, and lists, tables and paragraphs keep their structure.
 */
export function remarkLineBreaks() {
  return (tree: Node) => { split(tree) }
}

function split(node: Node): void {
  if (!node.children) return
  const next: Node[] = []
  for (const child of node.children) {
    if (child.type === "text" && child.value?.includes("\n")) {
      child.value.split(/\r?\n/).forEach((line, i) => {
        if (i > 0) next.push({ type: "break" })
        if (line) next.push({ type: "text", value: line })
      })
    } else {
      split(child)
      next.push(child)
    }
  }
  node.children = next
}

/** Streamdown's own remark plugins plus the line breaks, for v5 replies only. */
export const V5_REMARK_PLUGINS: NonNullable<ComponentProps<typeof Streamdown>["remarkPlugins"]> = [...Object.values(defaultRemarkPlugins), remarkLineBreaks]
