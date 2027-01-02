import type { AppBlock, AppScreen } from "./check"

function visibleBlocks(blocks: readonly AppBlock[], answers: (form: string) => boolean): AppBlock[] {
  return blocks.flatMap((block): AppBlock[] => {
    switch (block.type) {
      // Answers are each person's own, so a form that keeps them is for readers too.
      case "form": return block.answers && answers(block.id) ? [block] : []
      case "section": {
        const inside = visibleBlocks(block.blocks, answers)
        return inside.length ? [{ ...block, blocks: inside }] : []
      }
      case "columns": {
        const columns = block.columns.map(column => ({ ...column, blocks: visibleBlocks(column.blocks, answers) })).filter(column => column.blocks.length)
        return columns.length ? [{ ...block, columns }] : []
      }
      case "tabs": {
        const tabs = block.tabs.map(tab => ({ ...tab, blocks: visibleBlocks(tab.blocks, answers) })).filter(tab => tab.blocks.length)
        return tabs.length ? [{ ...block, tabs }] : []
      }
      default: return [block]
    }
  })
}

/**
 * The screens for a person who may not send rows: without those forms, and without
 * a section, column, tab or screen that held nothing else. `answers` says which
 * of the forms with answers of each person are for this reader.
 */
export function withoutForms(screens: readonly AppScreen[], answers: (form: string) => boolean = () => true): AppScreen[] {
  return screens.map(screen => ({ ...screen, blocks: visibleBlocks(screen.blocks, answers) })).filter(screen => screen.blocks.length)
}
