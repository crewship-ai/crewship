import {render,screen,fireEvent,act} from "@testing-library/react"
import {describe,it,expect,vi} from "vitest"
import {CraftStatusBar} from "../craft-status-bar"

const openMenu=(name='More')=>{fireEvent.pointerDown(screen.getByRole('button',{name}),{button:0,ctrlKey:false})}

describe("Craft status bar",()=>{
 it("wraps editing guidance in a narrow toolbar",()=>{
  render(<CraftStatusBar tone="other" text="View only" note="When it finishes, choose Edit if available."/>)
  const note=screen.getByText(/When it finishes/)
  expect(note).toHaveClass("whitespace-normal")
  expect(note).not.toHaveClass("truncate")
 })
 it("renders the state text and colours only the dot for its tone",()=>{
  const {container,rerender}=render(<CraftStatusBar tone="off" text="View only"/>)
  const bar=screen.getByRole('toolbar',{name:'Document editing'})
  expect(bar).toHaveTextContent('View only')
  expect(bar).toHaveAttribute('data-tone','off')
  const dot=()=>container.querySelector('[data-slot="craft-status-dot"]')!
  expect(dot()).toHaveAttribute('aria-hidden')
  expect(dot().className).toMatch(/bg-muted-foreground/)
  for(const [tone,colour] of [['editing','bg-success'],['other','bg-warn'],['proposal','bg-info'],['error','bg-destructive']] as const){
   rerender(<CraftStatusBar tone={tone} text="x"/>)
   expect(dot().className).toContain(colour)
  }
  // No menu without items, no info without facts.
  expect(screen.queryByRole('button',{name:'More'})).toBeNull()
  expect(screen.queryByRole('button',{name:'About this state'})).toBeNull()
 })
 it("runs the primary action and keeps a disabled one inert",()=>{
  const edit=vi.fn(),stop=vi.fn()
  render(<CraftStatusBar tone="off" text="View only" actions={[{label:'Edit',variant:'primary',onClick:edit},{label:'Stop Jamie',variant:'ghost',disabled:true,onClick:stop}]}/>)
  fireEvent.click(screen.getByRole('button',{name:'Edit'}))
  expect(edit).toHaveBeenCalledOnce()
  expect(screen.getByRole('button',{name:'Stop Jamie'})).toBeDisabled()
 })
 it("lists the menu items under More, without stray separators, and runs the chosen one",async()=>{
  const download=vi.fn()
  render(<CraftStatusBar tone="editing" text="Editing" menu={[
   {key:'a',separator:true},
   {key:'download',label:'Download as .xlsx',detail:'Last saved version',onSelect:download},
   {key:'history',label:'Version history',href:'/artifacts/p'},
   {key:'b',separator:true},
   {key:'keeps',label:'What this editor keeps',onSelect:vi.fn()},
  ]}/>)
  openMenu()
  const items=await screen.findAllByRole('menuitem')
  expect(items.map(i=>i.textContent)).toEqual(['Download as .xlsxLast saved version','Version history','What this editor keeps'])
  expect(screen.getAllByRole('separator')).toHaveLength(1)
  expect(screen.getByRole('menuitem',{name:'Version history'})).toHaveAttribute('href','/artifacts/p')
  act(()=>fireEvent.click(screen.getByRole('menuitem',{name:/Download as \.xlsx/})))
  expect(download).toHaveBeenCalledOnce()
 })
 it("shows the facts behind the info button",async()=>{
  render(<CraftStatusBar tone="off" text="View only" info={<p>Values come from the saved file.</p>} infoLabel="Values saved in the file (not recalculated)"/>)
  expect(screen.queryByText('Values come from the saved file.')).toBeNull()
  fireEvent.click(screen.getByRole('button',{name:'Values saved in the file (not recalculated)'}))
  expect(await screen.findByText('Values come from the saved file.')).toBeInTheDocument()
 })
})
