import {render,screen,act} from "@testing-library/react"
import {describe,it,expect,vi,afterEach} from "vitest"
import {NativeCraftLeaseBar,type NativeCraftLeaseView} from "../native-craft-lease-bar"

// UX walkthrough RC-4, R06: after a reload the previous tab's editor session
// still holds the lease until its 15 s TTL lapses. The bar said
// "<me> is editing · Request edit" — asking oneself, with no hint that it
// frees by itself.
const now=Date.parse("2026-11-04T10:00:00Z")
const previousTab:NativeCraftLeaseView={holder:{actor_id:"user:me-123",display_name:"PRD QA owner",kind:"human"},mine:false,generation:"7",can_write:false,acquired_at:null,expires_at:new Date(now+12_400).toISOString(),handoff_requested_by:[]}

afterEach(()=>{vi.useRealTimers()})

describe("lease held by the same person in another session",()=>{
 it("says it is the person's other tab and when a closed one frees the lease",()=>{
  vi.useFakeTimers({now})
  render(<NativeCraftLeaseBar view={previousTab} self="me-123" mayEdit onAction={vi.fn()}/>)
  expect(screen.getByText("You are editing in another tab or window")).toBeInTheDocument()
  expect(screen.queryByText(/PRD QA owner is editing/)).not.toBeInTheDocument()
  expect(screen.getByRole("status")).toHaveTextContent("editing is released within 13 s")
  act(()=>{vi.advanceTimersByTime(5_000)})
  expect(screen.getByRole("status")).toHaveTextContent("editing is released within 8 s")
  act(()=>{vi.advanceTimersByTime(10_000)})
  expect(screen.getByRole("status")).toHaveTextContent("Waiting for the other tab to release editing")
  expect(screen.getByRole("button",{name:"Ask the other tab to hand over"})).toBeInTheDocument()
 })

 it("says view only until that session's lease lapses, and asks no one, when its connection closed",()=>{
  vi.useFakeTimers({now})
  const ended:NativeCraftLeaseView={...previousTab,holder:{...previousTab.holder!,live:false}}
  render(<NativeCraftLeaseBar view={ended} self="me-123" mayEdit onAction={vi.fn()}/>)
  expect(screen.getByText("View only · your earlier session ends in a moment")).toBeInTheDocument()
  expect(screen.queryByText("Reconnecting…")).not.toBeInTheDocument()
  expect(screen.queryByRole("button",{name:"Edit"})).not.toBeInTheDocument()
  expect(screen.queryByText("You are editing in another tab or window")).not.toBeInTheDocument()
  expect(screen.queryByRole("button",{name:"Ask the other tab to hand over"})).not.toBeInTheDocument()
 })

 it("keeps the other-tab wording while the server says that session is live",()=>{
  vi.useFakeTimers({now})
  render(<NativeCraftLeaseBar view={{...previousTab,holder:{...previousTab.holder!,live:true}}} self="me-123" mayEdit onAction={vi.fn()}/>)
  expect(screen.getByText("You are editing in another tab or window")).toBeInTheDocument()
  expect(screen.getByRole("button",{name:"Ask the other tab to hand over"})).toBeInTheDocument()
  // D5: a connected tab renews its lease, so no "released within N s" countdown that would stand still.
  expect(screen.queryByText(/released within/)).not.toBeInTheDocument()
  act(()=>{vi.advanceTimersByTime(5_000)})
  expect(screen.queryByText(/released within/)).not.toBeInTheDocument()
 })

 it("keeps the ordinary holder wording for another person",()=>{
  render(<NativeCraftLeaseBar view={{...previousTab,holder:{actor_id:"user:someone-else",display_name:"Alice",kind:"human"}}} self="me-123" mayEdit onAction={vi.fn()}/>)
  expect(screen.getByText(/Alice is editing/)).toBeInTheDocument()
  expect(screen.getByRole("button",{name:"Ask to take over"})).toBeInTheDocument()
  expect(screen.queryByRole("status")).not.toBeInTheDocument()
 })
})
