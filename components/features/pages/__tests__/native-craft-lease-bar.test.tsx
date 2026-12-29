import {render,screen,fireEvent,act} from "@testing-library/react"
import {describe,it,expect,vi} from "vitest"
import {NativeCraftLeaseBar,type NativeCraftLeaseView} from "../native-craft-lease-bar"
const view:NativeCraftLeaseView={holder:{actor_id:"user:private-id",display_name:"Pavel",kind:"human"},mine:false,generation:"9007199254740995",can_write:false,acquired_at:null,handoff_requested_by:[]}
describe("native Craft lease controls",()=>{
 const verified = {verified:true,retainedBuffer:false,calculationBlocked:false,disconnected:false,appOff:false}
 it.each([
  ["opening",{verified:false}],["local copy",{retainedBuffer:true}],["calculation pending",{calculationBlocked:true}],
  ["disconnected",{disconnected:true}],["application off",{appOff:true}],
 ] as const)("does not infer missing permission while %s",(_,state)=>{
  render(<NativeCraftLeaseBar variant="inline" inlineAccess={{...verified,...state}} view={{...view,can_edit:false}} mayEdit={false} onAction={vi.fn()}/>)
  expect(screen.queryByText(/Ask the owner/)).toBeNull()
 })
 it.each([true,undefined])("requires an explicit denial (can_edit=%s)",can_edit=>{
  render(<NativeCraftLeaseBar variant="inline" inlineAccess={verified} view={{...view,can_edit}} mayEdit={false} onAction={vi.fn()}/>)
  expect(screen.queryByText(/Ask the owner/)).toBeNull()
 })
 it.each([null,view.holder])("explains read-only access in the chat panel with holder %j",holder=>{
  render(<NativeCraftLeaseBar variant="inline" inlineAccess={verified} view={{...view,holder,can_edit:false}} mayEdit={false} onAction={vi.fn()}/>)
  expect(screen.getByText("View only. Ask the owner for edit access.")).toBeVisible()
  expect(screen.queryByRole("button")).toBeNull()
 })
 it("explains a request before the user asks an agent for editing",()=>{
  render(<NativeCraftLeaseBar variant="inline" view={{...view,holder:{actor_id:"agent:one",display_name:"Jamie",kind:"agent"}}} mayEdit onAction={vi.fn()}/>)
  expect(screen.getByText(/When it finishes, choose Edit if available/)).toBeVisible()
  expect(screen.getByRole("button",{name:"Ask to take over"})).toBeEnabled()
 })
 it("renders the same controls in the status popover, without the row chrome",()=>{
  const onAction=vi.fn()
  render(<NativeCraftLeaseBar variant="popover" view={{...view,acquired_at:"2026-11-08T10:20:00Z"}} mayEdit onAction={onAction}/>)
  const bar=screen.getByRole("toolbar",{name:"Document editing"})
  expect(bar.className).not.toMatch(/border-b/)
  expect(bar).toHaveTextContent(/Pavel is editing · view only · since/)
  fireEvent.click(screen.getByRole("button",{name:"Ask to take over"}))
  expect(onAction).toHaveBeenCalledWith("request-handoff",{})
 })
 it('updates an existing polite status node when a human handoff request is confirmed',()=>{
  const onAction=vi.fn()
  const {rerender,container}=render(<NativeCraftLeaseBar view={view} mayEdit onAction={onAction}/>)
  const region=container.querySelector('[data-slot="handoff-request-status"]')
  expect(region).not.toBeNull()
  expect(region).toHaveAttribute('aria-live','polite')
  expect(region).toHaveTextContent('')
  rerender(<NativeCraftLeaseBar view={view} mayEdit requested onAction={onAction}/>)
  expect(screen.getByRole('status')).toBe(region)
  expect(region).toHaveTextContent('Waiting for the handover.')
  fireEvent.click(screen.getByRole('button',{name:'Request sent'}))
  expect(onAction).not.toHaveBeenCalled()
 })
 it.each([false,true])('does not promise an agent handoff, and offers stop only when authorized (%s)',canStop=>{
  render(<NativeCraftLeaseBar view={{...view,holder:{actor_id:'agent:actual',display_name:'Jamie',kind:'agent'},can_stop_agent:canStop}} mayEdit requested onAction={vi.fn()} onStopAgent={vi.fn()}/>)
  expect(screen.getByRole('status')).toHaveTextContent('Request recorded. An agent does not hand over editing by itself.')
  expect(screen.getByRole('status')).not.toHaveTextContent('Waiting for the handover')
  expect(screen.queryByRole('button',{name:'Stop Jamie'})!==null).toBe(canStop)
 })

 it("shows another holder and requests handoff without granting a write",()=>{
  const onAction=vi.fn();render(<NativeCraftLeaseBar view={view} mayEdit onAction={onAction}/>)
  expect(screen.getByText(/Pavel is editing/)).toBeInTheDocument()
  expect(screen.queryByRole("button",{name:/^(Stop editing|Edit)$/})).not.toBeInTheDocument()
  fireEvent.click(screen.getByRole("button",{name:"Ask to take over"}))
  expect(onAction).toHaveBeenCalledWith("request-handoff",{})
  expect(screen.queryByText(/private-id/)).not.toBeInTheDocument()
 })
 it("passes the exact generation and public request ID for handoff and release",()=>{
  const onAction=vi.fn();render(<NativeCraftLeaseBar view={{...view,mine:true,can_write:true,handoff_requested_by:[{request_id:"public-request",display_name:"Alice",kind:"human"}]}} mayEdit onAction={onAction}/>)
  fireEvent.click(screen.getByRole("button",{name:"Hand over to Alice"}))
  expect(onAction).toHaveBeenCalledWith("handoff",{generation:"9007199254740995",request_id:"public-request"})
  fireEvent.click(screen.getByRole("button",{name:"Stop editing"}))
  expect(onAction).toHaveBeenLastCalledWith("release",{generation:"9007199254740995"})
 })
 it("keeps a read-only viewer from invoking editing actions",()=>{
  render(<NativeCraftLeaseBar view={{...view,holder:null,generation:null}} mayEdit={false} onAction={vi.fn()}/>)
  expect(screen.getByText("View only")).toBeInTheDocument()
  expect(screen.queryByRole("button")).not.toBeInTheDocument()
 })
 // Each editing control says in one sentence what it does, on hover and on keyboard focus.
 it("explains Edit in one sentence, on keyboard focus",()=>{
  render(<NativeCraftLeaseBar variant="inline" view={{...view,holder:null,generation:null}} mayEdit onAction={vi.fn()}/>)
  act(()=>screen.getByRole("button",{name:"Edit"}).focus())
  expect(screen.getByRole("tooltip")).toHaveTextContent("You start editing the workbook; the agent does not write to it meanwhile.")
 })
 it("explains Stop editing in one sentence, on keyboard focus",()=>{
  render(<NativeCraftLeaseBar variant="inline" view={{...view,mine:true,can_write:true}} mayEdit onAction={vi.fn()}/>)
  act(()=>screen.getByRole("button",{name:"Stop editing"}).focus())
  expect(screen.getByRole("tooltip")).toHaveTextContent("You stop editing and the agent may change the file again.")
 })
})
