"use client"

import { Component, useState, type CSSProperties, type ReactNode } from "react"
import { Download, FileText } from "lucide-react"
import { Tabs } from "radix-ui"
import type { AppBlock, FileBlock, HeroBlock, TabsBlock, TextBlock } from "@/lib/pages/app-kit/check"
import { isVersionImage } from "@/lib/pages/version-files"
import { AttachedImage } from "./attached-image"
import { useAppKit, type AppData } from "./context"
import { Drawing } from "./drawing-block"
import { Model } from "./model-block"
import { useZoom } from "./picture-zoom"
import { ReplaceFile } from "./replace-file"
import { TaskList } from "./task-block"
import { FormView } from "./form-block"
import { useTabStrip } from "./tab-strip"
import { BlockTitle, Cards, Chart, Gallery, Metric, Table } from "./data-blocks"

/** Said in the place of a block that cannot be drawn; the blocks around it stay. */
const Broken = () => <p className="app-block app-broken" data-app-broken="">{useAppKit().words.broken}</p>

/** Live data reaches every block, so one that fails must not take the App with it. */
class BlockBoundary extends Component<{ children: ReactNode; block: AppBlock; data: AppData }, { failed: boolean }> {
  state = { failed: false }
  static getDerivedStateFromError() { return { failed: true } }
  // What failed may be gone with the next data or version.
  componentDidUpdate(before: { block: AppBlock; data: AppData }) {
    if (this.state.failed && (before.block !== this.props.block || before.data !== this.props.data)) this.setState({ failed: false })
  }
  render() { return this.state.failed ? <Broken /> : this.props.children }
}

function Hero({ block }: { block: HeroBlock }) {
  const { zoom, viewer } = useZoom(block.image ? [{ key: "image", path: block.image.file, alt: block.image.alt ?? "" }] : [])
  return <header className="app-hero" data-align={block.align} data-picture={block.image ? "" : undefined}>
    {block.image && <AttachedImage path={block.image.file} alt={block.image.alt ?? ""} onZoom={zoom("image")} />}
    <div className="app-hero-text"><h2 className="app-title">{block.title}</h2>{block.subtitle && <p>{block.subtitle}</p>}</div>
    {viewer}
  </header>
}

function Prose({ block }: { block: TextBlock }) {
  return <div className="app-prose">{block.content.map((part, index) => part.list
    ? <ul key={index}>{part.list.map((item, at) => <li key={at}>{item}</li>)}</ul>
    : <p key={index}>{part.paragraph}</p>)}</div>
}

function AttachedFile({ block }: { block: FileBlock }) {
  const { files, source, words, write } = useAppKit()
  const file = files.get(block.file)
  const opens = file && file.inline && file.media_type !== "image/gif" && (file.media_type === "application/pdf" || isVersionImage(file))
  const Icon = file && !opens ? Download : FileText
  return <><button type="button" className="app-card app-file" disabled={!file} onClick={() => { if (file) source.openFile(file, block.title) }}>
    <Icon aria-hidden className="size-6 shrink-0" />
    <span className="grid min-w-0 flex-1">
      <span className="app-file-name font-semibold">{block.title}</span>
      {block.description && <span className="app-note">{block.description}</span>}
      <span className="app-note">{file ? `${opens ? words.open : words.download} · ${write.size(file.size)}` : words.notAttached}</span>
    </span>
  </button><ReplaceFile path={block.file} title={block.title} /></>
}

function TabbedBlocks({ block }: { block: TabsBlock }) {
  const [open, setOpen] = useState(block.tabs[0].id)
  const strip = useTabStrip(open)
  return <Tabs.Root className="app-tabs" value={open} onValueChange={setOpen}>
    <Tabs.List ref={strip}>{block.tabs.map(tab => <Tabs.Trigger key={tab.id} value={tab.id}>{tab.title}</Tabs.Trigger>)}</Tabs.List>
    {block.tabs.map(tab => <Tabs.Content key={tab.id} value={tab.id}><Blocks blocks={tab.blocks} /></Tabs.Content>)}
  </Tabs.Root>
}

const HEADINGS = { 1: "h2", 2: "h3", 3: "h4" } as const

function Drawn({ block, id }: { block: Exclude<AppBlock, { type: "invalid" }>; id: string }) {
  switch (block.type) {
    case "hero": return <Hero block={block} />
    case "heading": { const Heading = HEADINGS[block.level]; return <Heading className="app-title" data-size={block.level}>{block.text}</Heading> }
    case "text": return <Prose block={block} />
    case "metric": return <Metric block={block} />
    case "chart": return <Chart block={block} id={id} />
    case "table": return <Table block={block} id={id} />
    case "cards": return <Cards block={block} id={id} />
    case "gallery": return <Gallery block={block} id={id} />
    case "file": return <AttachedFile block={block} />
    case "model": return <Model block={block} id={id} />
    case "drawing": return <Drawing block={block} id={id} />
    case "tasks": return <TaskList block={block} id={id} />
    case "form": return <FormView block={block} id={id} />
    case "section": return <section aria-labelledby={block.title ? `${id}_title` : undefined}><BlockTitle id={id} title={block.title} info={block.info} /><Blocks blocks={block.blocks} /></section>
    case "columns": return <div className="app-columns" data-metrics={block.columns.every(column => column.blocks.every(item => item.type === "metric")) ? "" : undefined} style={{ "--app-columns": block.columns.map(column => `minmax(0, ${column.width ?? 1}fr)`).join(" ") } as CSSProperties}>
      {block.columns.map((column, index) => <Blocks key={index} blocks={column.blocks} />)}
    </div>
    case "tabs": return <TabbedBlocks key={block.tabs.map(tab => tab.id).join()} block={block} />
  }
}

export function Blocks({ blocks }: { blocks: readonly AppBlock[] }) {
  const { source: { data }, adding } = useAppKit()
  return <div className="app-blocks">{blocks.map((block, index) => block.type === "invalid" ? <Broken key={index} />
    // Prefixed, so an author's ID never meets one of the interface around the App.
    : <div key={block.id} id={`app-${block.id}`} className="app-block" data-app-block={block.type}><BlockBoundary block={block} data={data}><Drawn block={block} id={`app-${block.id}`} /></BlockBoundary>{adding?.after === block.id && adding.view}</div>)}</div>
}
