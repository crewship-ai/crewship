import {validNativeVersion} from "./native-draft"

/** Whether the formula results in a Sheet's current file can be used, as the server knows it. */
export interface SheetCalculation {
 state:"current"|"unchecked"|"pending"|"incomplete"|"failed"
 version:string
 /** What to tell the person; none when current. */
 message?:string
 /** The results do not stand in the way of editing; says nothing about the person's rights. */
 canEdit:boolean
 /** This person decided to edit it anyway, in this editor. */
 confirmed:boolean
 canRetry:boolean
 canConfirm:boolean
 /** The workbook is digitally signed: it is calculated only when this person asks, which ends the signature. */
 canCalculate?:boolean
 /** This person can restore an earlier version although this one cannot be edited. */
 canRestore?:boolean
}
export type SheetCalculationAction="retry"|"calculate_signed"|"edit_anyway"|"share_anyway"

/** The Sheet cannot be edited before its formulas are calculated; `message` says why. */
export class SheetNotCalculatedError extends Error {
 constructor(message:string){super(message);this.name="SheetNotCalculatedError"}
}

/** This version of the Sheet can be shared only after its owner says so; `message` says what is in doubt. */
export class SheetShareUnconfirmedError extends Error {
 constructor(message:string){super(message);this.name="SheetShareUnconfirmedError"}
}

export function parseSheetCalculation(raw:unknown):SheetCalculation{
 if(!raw||typeof raw!=="object"||Array.isArray(raw))throw new Error("invalid_sheet_calculation")
 const v=raw as Record<string,unknown>
 if(v.state!=="current"&&v.state!=="unchecked"&&v.state!=="pending"&&v.state!=="incomplete"&&v.state!=="failed"||!validNativeVersion(v.version)||v.version==="0"||typeof v.canEdit!=="boolean")throw new Error("invalid_sheet_calculation")
 return {state:v.state,version:v.version,canEdit:v.canEdit,confirmed:v.confirmed===true,canRetry:v.canRetry===true,canConfirm:v.canConfirm===true,...(v.canCalculate===true?{canCalculate:true}:{}),...(v.canRestore===true?{canRestore:true}:{}),...(typeof v.message==="string"&&v.message?{message:v.message}:{})}
}

/** The refusal of a 409 answer, or null when it is about something else. */
export async function sheetNotCalculatedFrom(response:Response):Promise<SheetNotCalculatedError|null>{
 if(response.status!==409)return null
 const raw:unknown=await response.clone().json().catch(()=>null)
 if(!raw||typeof raw!=="object")return null
 const {code,error}=raw as Record<string,unknown>
 return code==="calculating"||code==="not_calculated"?new SheetNotCalculatedError(typeof error==="string"?error:""):null
}

/** Why a Sheet's version was not shared because of its results, or null when it is about something else. */
export async function sheetShareRefusedFrom(response:Response):Promise<SheetNotCalculatedError|SheetShareUnconfirmedError|null>{
 if(response.status!==409)return null
 const raw:unknown=await response.clone().json().catch(()=>null)
 if(!raw||typeof raw!=="object")return null
 const {code,error}=raw as Record<string,unknown>
 if(typeof error!=="string"||!error)return null
 if(code==="share_unconfirmed")return new SheetShareUnconfirmedError(error)
 return code==="calculating"||code==="not_calculated"||code==="restore_first"?new SheetNotCalculatedError(error):null
}
