import * as React from "react"
import {act,cleanup,fireEvent,render,screen} from "@testing-library/react"
import {afterEach,beforeEach,expect,it,vi} from "vitest"
import {TooltipProvider} from "@/components/ui/tooltip"
import type {SheetCalculation} from "@/lib/mooring/sheet-calculation"
import {SheetCalculationMark,SheetCalculationNotice,useSheetCalculation,type SheetCalculationSource} from "../sheet-calculation-notice"

const at=(over:Partial<SheetCalculation>):SheetCalculation=>({state:"current",version:"1",canEdit:true,confirmed:false,canRetry:false,canConfirm:false,...over})
const pending=at({state:"pending",canEdit:false,message:"Calculating this Sheet. You can edit it when that is done."})
const incomplete=at({state:"incomplete",canEdit:false,canConfirm:true,message:"Crewship cannot calculate Sheet1!C5. Cells that use it may show wrong results."})
const failure=at({state:"failed",canEdit:false,canRetry:true,message:"Crewship could not calculate this Sheet. Its totals may be wrong."})
let source:{read:ReturnType<typeof vi.fn<SheetCalculationSource["read"]>>;decide:ReturnType<typeof vi.fn<SheetCalculationSource["decide"]>>}
const onReady=vi.fn(),onDownload=vi.fn()

function Host({refreshKey="1"}:{refreshKey?:string}){
 const ref=React.useRef<SheetCalculationSource|null>(source)
 const calculation=useSheetCalculation({source:ref,active:true,refreshKey,onReady})
 return <TooltipProvider><SheetCalculationMark state={calculation.state}/><SheetCalculationNotice state={calculation.state} busy={calculation.busy} failed={calculation.failed} onDecide={calculation.decide} onDownload={onDownload}/></TooltipProvider>
}
const wait=(ms=0)=>act(async()=>{await vi.advanceTimersByTimeAsync(ms)})
beforeEach(()=>{vi.useFakeTimers();vi.spyOn(Math,'random').mockReturnValue(0);onReady.mockReset();source={read:vi.fn<SheetCalculationSource["read"]>(),decide:vi.fn<SheetCalculationSource["decide"]>()}})
afterEach(()=>{cleanup();vi.useRealTimers();vi.restoreAllMocks()})

it("says nothing about a Sheet that can be edited, and asks once",async()=>{
 source.read.mockResolvedValue(at({}))
 render(<Host/>);await wait(20000)
 expect(screen.queryByRole("status")).toBeNull()
 expect(source.read).toHaveBeenCalledTimes(1);expect(onReady).not.toHaveBeenCalled()
})
it("follows a calculation to its end, through a lost answer",async()=>{
 source.read.mockResolvedValueOnce(pending).mockRejectedValueOnce(new Error("offline")).mockResolvedValue(at({version:"2"}))
 render(<Host/>);await wait()
 expect(screen.getByRole("status")).toHaveTextContent("Calculating this Sheet")
 expect(screen.queryByRole("button")).toBeNull()
 await wait(3000);expect(onReady).not.toHaveBeenCalled()
 await wait(3000);expect(onReady).toHaveBeenCalledExactlyOnceWith(false)
 expect(screen.queryByRole("status")).toBeNull()
})
it("names the cell and lets the person edit anyway; the mark stays",async()=>{
 const confirmed=at({state:"incomplete",confirmed:true,message:incomplete.message})
 source.read.mockResolvedValueOnce(incomplete).mockResolvedValue(confirmed);source.decide.mockResolvedValue(confirmed)
 render(<Host/>);await wait()
 expect(screen.getByRole("status")).toHaveTextContent("Sheet1!C5")
 expect(screen.queryByRole("button",{name:"Try again"})).toBeNull()
 fireEvent.click(screen.getByRole("button",{name:"Download"}));expect(onDownload).toHaveBeenCalledOnce()
 fireEvent.click(screen.getByRole("button",{name:"Edit anyway"}));await wait()
 expect(source.decide).toHaveBeenCalledWith("edit_anyway","1",expect.any(AbortSignal))
 expect(onReady).toHaveBeenCalledExactlyOnceWith(true)
 expect(screen.queryByRole("status")).toBeNull()
 expect(screen.getByRole("button",{name:"Totals may be wrong"})).toBeInTheDocument()
})
it("starts editing by itself once the file is prepared for it",async()=>{
 source.read.mockResolvedValueOnce(incomplete).mockResolvedValueOnce(pending).mockResolvedValue(at({state:"incomplete",version:"2",confirmed:true,message:incomplete.message}));source.decide.mockResolvedValue(pending)
 render(<Host/>);await wait()
 fireEvent.click(screen.getByRole("button",{name:"Edit anyway"}));await wait()
 expect(screen.getByRole("status")).toHaveTextContent("Calculating this Sheet");expect(onReady).not.toHaveBeenCalled()
 await wait(3000);expect(onReady).toHaveBeenCalledExactlyOnceWith(true)
})
it("does not start editing after the preparation failed",async()=>{
 source.read.mockResolvedValueOnce(incomplete).mockResolvedValueOnce(pending).mockResolvedValueOnce(failure).mockResolvedValueOnce(pending).mockResolvedValue(at({version:"2"}));source.decide.mockResolvedValue(pending)
 render(<Host/>);await wait()
 fireEvent.click(screen.getByRole("button",{name:"Edit anyway"}));await wait();await wait(3000)
 fireEvent.click(screen.getByRole("button",{name:"Try again"}));await wait();await wait(3000)
 expect(onReady).toHaveBeenCalledExactlyOnceWith(false)
})
it("calculates again after a failure",async()=>{
 source.read.mockResolvedValueOnce(failure).mockResolvedValueOnce(pending).mockResolvedValue(at({version:"2"}));source.decide.mockResolvedValue(pending)
 render(<Host/>);await wait()
 expect(screen.getAllByRole("button").map(button=>button.textContent)).toEqual(["Try again","Download"])
 fireEvent.click(screen.getByRole("button",{name:"Try again"}));await wait()
 expect(screen.getByRole("status")).toHaveTextContent("Calculating this Sheet")
 await wait(3000);expect(onReady).toHaveBeenCalledExactlyOnceWith(false)
})
it("calculates a signed workbook only when the person asks",async()=>{
 source.read.mockResolvedValueOnce({...failure,canRetry:false,canCalculate:true,message:"This workbook is digitally signed."}).mockResolvedValueOnce(pending).mockResolvedValue(at({version:"2"}));source.decide.mockResolvedValue(pending)
 render(<Host/>);await wait(20000)
 expect(source.read).toHaveBeenCalledTimes(1);expect(source.decide).not.toHaveBeenCalled()
 expect(screen.getAllByRole("button").map(button=>button.textContent)).toEqual(["Calculate","Download"])
 fireEvent.click(screen.getByRole("button",{name:"Calculate"}));await wait()
 expect(source.decide).toHaveBeenCalledWith("calculate_signed","1",expect.any(AbortSignal))
 await wait(3000);expect(onReady).toHaveBeenCalledExactlyOnceWith(false)
})
it("keeps the choice when the answer did not arrive",async()=>{
 source.read.mockResolvedValue(failure);source.decide.mockRejectedValue(new Error("offline"))
 render(<Host/>);await wait()
 fireEvent.click(screen.getByRole("button",{name:"Try again"}));await wait()
 expect(screen.getByRole("status")).toHaveTextContent("That did not work")
 expect(screen.getByRole("button",{name:"Try again"})).toBeEnabled()
})
it("offers a reader no choice",async()=>{
 source.read.mockResolvedValue({...failure,canRetry:false})
 render(<Host/>);await wait()
 expect(screen.getAllByRole("button").map(button=>button.textContent)).toEqual(["Download"])
})
it("keeps following a restored Sheet until the server has calculated it",async()=>{
 source.read.mockResolvedValueOnce(failure).mockResolvedValueOnce({...pending,version:"3"}).mockResolvedValueOnce({...pending,version:"3"}).mockResolvedValue(at({version:"4"}))
 const view=render(<Host/>);await wait()
 view.rerender(<Host refreshKey="restored"/>);await wait()
 expect(screen.getByRole("status")).toHaveTextContent("Calculating this Sheet")
 await wait(3000);expect(onReady).not.toHaveBeenCalled()
 await wait(3000);expect(onReady).toHaveBeenCalledExactlyOnceWith(false)
})
it("waits for the check of a file nobody checked, and leaves the one on screen open",async()=>{
 source.read.mockResolvedValueOnce(at({state:"unchecked",canEdit:false,message:"Checking the totals in this Sheet."})).mockResolvedValue(at({}))
 render(<Host/>);await wait()
 expect(screen.getByRole("status")).toHaveTextContent("Checking the totals")
 await wait(3000)
 expect(screen.queryByRole("status")).toBeNull();expect(onReady).not.toHaveBeenCalled()
 await wait(20000);expect(source.read).toHaveBeenCalledTimes(2)
})
it("asks again, less and less often, when nobody answers, and gives up in the end",async()=>{
 source.read.mockRejectedValue(new Error("busy"))
 render(<Host/>);await wait(5999);expect(source.read).toHaveBeenCalledTimes(2)
 await wait(1);expect(source.read).toHaveBeenCalledTimes(3)
 await wait(6000);expect(source.read).toHaveBeenCalledTimes(4)
 await wait(12_000);expect(source.read).toHaveBeenCalledTimes(5)
 await wait(24_000);expect(source.read).toHaveBeenCalledTimes(6)
 await wait(300_000);expect(source.read).toHaveBeenCalledTimes(6);expect(onReady).not.toHaveBeenCalled()
})
it("does not keep asking about a Sheet that is being edited",async()=>{
 source.read.mockResolvedValue(at({state:"unchecked"}))
 render(<Host/>);await wait(20000)
 expect(screen.queryByRole("status")).toBeNull();expect(source.read).toHaveBeenCalledTimes(1)
})
it("spreads the repeated questions, so many Sheets do not ask a returning server at once",async()=>{
 vi.spyOn(Math,'random').mockReturnValue(.8)
 source.read.mockRejectedValue(new Error('503'))
 render(<Host/>);await wait()
 await wait(3500);expect(source.read).toHaveBeenCalledTimes(1)
 await wait(200);expect(source.read).toHaveBeenCalledTimes(2)
})
