"use client"

import {compareWordText,type WordTextDiff} from "@/lib/wordcraft-text-diff"
import {WordTextCompare} from "./word-text-compare"
import { randomUUIDv4 } from "@/lib/random-id"
import {refuseKey} from './document-handover'
import { AgentActivityLine } from "./agent-activity-line"
import { SheetLineActions } from "./sheet-line-actions"
import { ActionRefused, offeredActions, submitSheetAction, type SheetActions, type SheetAction, type SheetActionReceipt } from "@/lib/mooring/sheet-actions"
import { createNativeAgentPresence } from "@/lib/mooring/native-agent-presence"
import { readSheetPresence, readSheetRealtimeAuthority, SHEET_PRESENCE_OPERATION_LIMIT, SHEET_PRESENCE_WRITE_LINGER_MS, SHEET_REALTIME_CAPABILITIES, type SheetRealtimeCapability } from "@/lib/mooring/sheet-realtime"
import {agentVersionHref} from '@/lib/mooring/version-href'
import * as React from "react"
import {createPortal,flushSync} from "react-dom"
import {registerDocumentDraftWriter} from "@/lib/document-queue"
import {LocalDraftReadRevoked,PendingSheetDraftCapture} from "@/lib/local-draft-seal"
import {Bot,MoreHorizontal,RotateCcw} from "lucide-react"
import {Button} from "@/components/ui/button"
import {CreateSurface,CreateSurfaceBody,CreateSurfaceHeader} from "@/components/layout/create-surface"
import {DropdownMenu,DropdownMenuContent,DropdownMenuItem,DropdownMenuSeparator,DropdownMenuTrigger} from "@/components/ui/dropdown-menu"
import {TooltipProvider} from "@/components/ui/tooltip"
import {copyToClipboard} from "@/lib/clipboard"
import {toast} from "@/lib/toast"
import {HintTooltip} from "@/components/ui/hint-tooltip"
import {STORAGE_HEADROOM_MESSAGE} from "@/lib/api-error"
import {apiFetch} from "@/lib/api-fetch"
import {NativeCraftAgentStart} from "./native-craft-agent-start"
import {NativeCraftAgentTaskStatus} from "./native-craft-agent-task-status"
import {useLeaveGuard} from "@/lib/editor-lifecycle/use-leave-guard"
import {ACCESS_REMOVED,LEFT_STAYS_MS,OFFLINE_PAUSED,OFFLINE_PAUSED_KEPT,RECONNECTING,TYPING_PAUSED,type FocusEditor} from "./ask-editor-to-leave"
export { LEFT_STAYS_MS } from "./ask-editor-to-leave"
import {transferProof} from "@/lib/mooring/transfer-proof"
import {createNativeDocumentClient,LegacyWorkbookError,NativeMetadataTransportError,WordProfileUnavailableError,type NativeDocumentClient,type NativeDocumentSnapshot,type NativeExport,type NativeProposal,type SheetReadOnlyReason} from "@/lib/mooring/native-document-client"
import {createNativeEditorPort,type NativeEditorPort} from "@/lib/mooring/native-editor-port"
import {createGridcraftNativePort} from "@/lib/mooring/gridcraft-native-port"
import type {GridcraftOpened} from "@/lib/mooring/gridcraft-port"
import {openJournalWithRetry} from "@/lib/mooring/native-journal-open"
import {openNativeDraftJournal,peekNativeRecovery,validNativeVersion,type NativeDraft,type NativeDraftJournal,nativeDraftDigest,recoveryIndex,type NativeRecoveryEntry as NativeRecovery} from "@/lib/mooring/native-draft"
import {createSingleEditorSave,NativeSaveError,type NativeRefusedPart,type NativeSaveState} from "@/lib/mooring/single-editor-save"
import {confirmNativeRead,verifyNativeReadLoss} from "@/lib/mooring/native-read-loss"
import {EDITOR_CODE_ARRIVAL_MS} from "@/lib/mooring/editor-code"
import {NATIVE_ADMISSION_DEADLINE_MS,NATIVE_DETECTION_BOUND_MS,NATIVE_REAUTHORIZE_DEADLINE_MS,NATIVE_REAUTHORIZE_INTERVAL_MS} from "@/lib/mooring/native-revocation-bounds"
import {laterConfirmation,readLimitPassed,RENEW_RETRY_MS,watchReadLimit,type ReadLimit} from "@/lib/mooring/read-limit"
import {createEditorFrame,editorFrameSupported} from "./workbook-editor-host"
import {createAgentVersionPace} from "./agent-version-pace"
import {AGENT_CHANGE_NOTE_MS,craftAgentChangeNote,type CraftAgentChangeNote,type CraftAgentDocument} from "@/lib/craft-agent-change"
import {craftCellsPlace,nameOf} from "@/lib/craft-agent-place"
import {craftActivitySaved,useCraftAgentActivity,useCraftAgentLabel} from "@/lib/craft-agent-activity"
import {EditorBrowserUnsupportedError,requireEditorBrowser} from "@/lib/mooring/editor-browser"
import {downloadNativeExport} from "@/lib/mooring/native-export-download"
import {downloadWord,saveWordDownload,wordDownloadedText,wordDownloadRefusal,WordDownloadError,WORD_DOWNLOAD_PREPARING} from "@/lib/word-download"
import type {EarlyOpen} from "./native-early-open"
import {createAgentVersionQueue,KEEP_VIEW_MAX_BYTES,nextPaint,subscribeAgentVersions,type AgentVersionHost} from "@/lib/mooring/native-agent-version"
import {keepLocalOver,rebaseOverLocal,sameEngineBuild,type RebaseOutcome} from "@/lib/mooring/native-rebase"
import {GRIDCRAFT_REPLAY} from "@/lib/mooring/gridcraft-replay"
import {registerSheetUndo} from "@/lib/mooring/native-undo"
import {takeUnreleasedCreation} from "@/lib/mooring/creation-custody"
import {decideCraftAgentLeaseWanted,subscribeCraftAgentLeaseWanted,type CraftAgentAdoptOutcome,type CraftAgentEditorTarget,type CraftAgentVersionEvent,type CraftAgentLeaseWanted} from "@/lib/mooring/craft-agent-tools"
import {createGridCraftAgentTarget,GRID_AGENT_ADOPTED} from "@/lib/mooring/craft-agent-grid"
import {handoverRequest,createWordCraftAgentTarget,wordImportDropped,WORD_AGENT_RELOAD,WORD_AGENT_WAITING,type WordDroppedMarkup} from "@/lib/mooring/craft-agent-word"
import {SheetNotCalculatedError,SheetShareUnconfirmedError,type SheetCalculation} from "@/lib/mooring/sheet-calculation"
import {SheetCalculationMark,SheetCalculationNotice,SheetReadOnlyNotice,useSheetCalculation,type SheetCalculationSource} from "./sheet-calculation-notice"
import {HandoverBar,WordImportDroppedNotice} from "./native-craft-word-notices"
import {announcesInput,takesKeyboard} from "@/lib/wordcraft-keyboard-builds"
import {LEASE_LABELS,NativeCraftLeaseBar,TAKE_OVER_HINT,useNativeLeaseStatus,type LeaseEdit,type NativeCraftLeaseAction,type NativeCraftLeaseView,type PlaceLease} from "./native-craft-lease-bar"
import {CraftStatusBar,type CraftStatusMenuItem,type CraftStatusTone} from "./craft-status-bar"
import {DocumentOnScreen} from "@/components/features/chat/artifact-context/open-document"
import {frameDrawn} from "@/lib/mooring/drawn-timeout"
import {confirmRestoreOverNewer,confirmStopEditingUnsaved} from "@/components/features/chat/artifact-context/sheet/confirm-unsaved-sheet"
import {NativeCraftVersionHistory} from "./native-craft-version-history"
import {isCraftApp,isCraftFileApp} from "@/lib/mooring/craft-apps"
import {NativeAppOffError,appDrainHolderText,appOffText,nativeAppOff} from "@/lib/mooring/native-app-off"
import type {NATIVE_HISTORY_OFF,NativeVersionDocument,NativeVersionList} from "@/lib/mooring/native-versions"
import {keptVersionText,readHistoryState,type VersionHistoryState} from "@/lib/mooring/version-history-text"
import {SheetSavesNote} from "./sheet-saves-note"
import {addressesKept,addsSheet,carryRows,changedCells} from "./sheet-carry-cells"
import {refusedChangeText,SHEET_SAVES_CELLS,SHEET_UNDO_REFUSED} from "./sheet-save-limits"
import {datesTold,entryNoticeText,mergeEntries,newEntries,readEntries,withoutRanges,type SheetEntries} from "./sheet-entry-notice"
import {arrayFormulaText,readArrayFormulas,type SheetArrayFormulas} from "./sheet-array-formulas"
import {conflictCells,putBack,readConflictCells,readConflictValues,cellKey,SheetValuesUnproven,restorable as canPutBack,sameContent,UNKNOWN,type ConflictCell,type ConflictRow} from "./sheet-conflict-cells"
import {SheetRefusedSaveDialog} from "./sheet-refused-save-dialog"
import {SheetConflictCompare,SheetConflictNotice,type ConflictComparison} from "./sheet-conflict-compare"
import type {NativeExecuteCommand} from "@/lib/mooring/native-editor-port"
import {watchServerBack} from "@/lib/server-back"

/** How long an agent's new sheet or chart waits for a save of the person's to finish. */
const STRUCTURE_SETTLE_MS=10_000
/** The stream names a version first and says what it changed right after: how long to wait for that. */
const CARRY_ASK_MS=700
// The change a version made may be told a little after the version itself.
const CARRY_TOLD_MS=3_000
// How long putting values back waits for a save under way, and for this browser to keep the work.
const PUT_BACK_WAIT_MS=30_000
const SHEET_WAITS_FOR_CELL='A new sheet is ready. Finish this cell to see it.'
const VERSION_WAITS_FOR_CELL='A newer version is ready. Finish this cell to see it.'
const VERSION_KIND_MS=500
interface Lease extends NativeCraftLeaseView {expires_at: string|null; realtime?:boolean}
/** The lease is still held by an earlier editor of this same person, whose connection is gone. */
const endedOwnSession=(v:Lease,humanId:string)=>v.holder?.kind==='human'&&!v.mine&&(v.holder.actor_id===`user:${humanId}`||v.holder.actor_id===humanId)&&v.holder.live===false
/** How often coming back to the window asks again whether a Sheet that only shows can be edited now. */
const ACCESS_ASK_MS=10_000
/** Reasons that hold until somebody changes them, in the person's words. */
const VIEW_ONLY:Partial<Record<SheetReadOnlyReason|'unknown',string>>={
 no_access:'You can view this Sheet here but not edit it.',
 app_off:'An administrator turned off editing Sheets. You can still view this one.',
 preview_only:'This version of Crewship can show a Sheet beside a chat, but not edit it.',
}
const vacant:Lease={can_edit:false,holder:null,mine:false,generation:null,can_write:false,acquired_at:null,expires_at:null,handoff_requested_by:[]}
const object=(v:unknown):v is Record<string,unknown>=>Boolean(v)&&typeof v==='object'&&!Array.isArray(v)
const text=(v:unknown):v is string=>typeof v==='string'&&v.length>0&&v.length<=512&&!v.includes('\0')
/** A take-over that failed: the stage it reached and, when it never became
 * writable, whether its fresh lease was given back (#5104). */
/** Stop editing was declined at the question: editing goes on, nothing to report. */
class KeepEditing extends Error {constructor(){super('keep_editing')}}
/** The document has a version the person was not told about when they asked to restore their changes over it. */
class RestoreOverUnseen extends Error {constructor(readonly recovery:NativeRecovery,readonly version:string){super('restore_over_unseen')}}
/** The person chose another document while the one before was still to restore their changes: it does not start. */
class RestoreLeft extends Error {constructor(){super('restore_left')}}
class AcquireFailure extends Error {
 constructor(readonly stage:string,readonly released:boolean|undefined,readonly inner:unknown){super(inner instanceof Error?inner.message:'acquire_failed')}
}
/** What a person reads after a take-over that never became writable. */
function acquireFailure(stage:string,released:boolean):string{
 const what=stage==='journal'||stage==='recovery'?'The draft storage in this browser could not be opened, so editing did not start.':'Taking over editing did not finish.'
 return released?`${what} The document is free again; try Edit again.`:`${what} Editing could not be released with confirmation; use Stop editing, or reload the page.`
}
function leaseView(raw:unknown):Lease {
 if(!object(raw)||typeof raw.mine!=='boolean'||typeof raw.can_write!=='boolean'||!(raw.generation===null||validNativeVersion(raw.generation)&&raw.generation!=='0')||!(raw.acquired_at===null||text(raw.acquired_at))||!(raw.expires_at===null||text(raw.expires_at))||!Array.isArray(raw.handoff_requested_by)||raw.handoff_requested_by.length>128)throw Error('invalid_lease')
 const actor=(v:unknown)=>object(v)&&text(v.actor_id)&&text(v.display_name)&&(v.kind==='human'||v.kind==='agent')
 if(raw.holder!==null&&(!actor(raw.holder)||object(raw.holder)&&raw.holder.live!==undefined&&typeof raw.holder.live!=='boolean'||object(raw.holder)&&raw.holder.ended!==undefined&&typeof raw.holder.ended!=='boolean')||raw.handoff_requested_by.some(v=>!actor(v)||!object(v)||!text(v.request_id)))throw Error('invalid_lease')
 if(raw.can_edit!==undefined&&typeof raw.can_edit!=='boolean')throw Error('invalid_lease')
 if(raw.can_share!==undefined&&typeof raw.can_share!=='boolean')throw Error('invalid_lease')
 if(raw.can_stop_agent!==undefined&&typeof raw.can_stop_agent!=='boolean')throw Error('invalid_lease')
 if(raw.mine&&(!raw.holder||!raw.generation))throw Error('invalid_lease')
 // This person's own earlier session said it is over: nobody is editing, and there is no lapse to wait for.
 // The server still decides at acquire.
 if(!raw.mine&&object(raw.holder)&&raw.holder.live===false&&raw.holder.ended===true)return {...raw as unknown as Lease,holder:null,expires_at:null}
 return raw as unknown as Lease
}
/** How long a lapsed cached lease may wait for the server's confirmation before write is retired. */
const RECHECK_MS=5_000
const REFRESH_AFTER_TRANSFER='Editing ended, but the latest version could not be displayed.'
// A return read that never settles is given up, so the editor is not left blank for good.
const RETURN_READ_DEADLINE_MS=10_000
/** A return's check is usually over before anyone could read this. */
const ACCESS_NOTICE_MS=1_000
/** A key typed just before the focus left the editor may still be on its way to this page. */
const FRAME_LEFT_MS=2000
/** Whether the person has just typed or clicked, also inside the editor's frame: the browser tells every page around it.
 *  A browser that does not say counts as yes. */
const justUsed=()=>typeof navigator.userActivation?.isActive!=='boolean'||navigator.userActivation.isActive
/** How long the bar waits for an unlocked Word to say that typing reaches the document. The keyboard stays in the document
 *  after that as well: on a slow computer the answer may wait behind the keys that are already being typed into it. */
const KEYBOARD_ANSWER_MS=10_000
// A later answer still counts, for as long as this question is open and nobody went elsewhere.
const KEYBOARD_LATE_MS=60_000
/** Edit waits at most this long to hear whether the workbook holds array formulas. */
const ARRAY_SCAN_WAIT_MS=2_000
/** After "Go back and undo" the person is left alone this long; a save still refused later pauses editing again. */
const REFUSED_UNDO_MS=120_000
/** Kept in this browser once the person has seen what a Sheet saves. */
const SHEET_SAVES_SEEN='crewship:sheet-saves-cells:'
// Each of the three import steps (snapshot, open, snapshot) has 10s, plus 2s per
// whole MiB of the document, at most 120s. The frame cap is 20s for ready plus all
// three steps, never under the 50s it has always been.
const NATIVE_IMPORT_STEP_MS=10_000
function editorSentence(message:string):string{
 const plain=message.replace(/'[^']*'|"[^"]*"|`[^`]*`|\u2018[^\u2019]*\u2019|\u201c[^\u201d]*\u201d/g,'…').replace(/[^A-Za-z0-9 .,:;()/…-]/g,'').replace(/\s+/g,' ').trim()
 return plain.length>80?`${plain.slice(0,80)}…`:plain
}
export function nativeOpenBudget(byteLength:number,carrier:'native'|'file'='native'):{stepMs:number,totalMs:number}{
 const mib=Math.floor(Math.max(0,byteLength)/(1024*1024))
 // A workbook file is compressed: one MiB of .xlsx is several of cells to read. It opens in
 // one step (no snapshot before or after), 20s plus 8s per whole MiB, at most 180s.
 if(carrier==='file'){const stepMs=Math.min(180_000,20_000+8_000*mib);return {stepMs,totalMs:20_000+stepMs+10_000}}
 const stepMs=Math.min(120_000,NATIVE_IMPORT_STEP_MS+2_000*mib)
 return {stepMs,totalMs:Math.max(50_000,20_000+3*stepMs)}
}
/** What the opened workbook holds that the editor keeps as it is, or cannot keep. Codes carry no content. */
export function sheetWarningText(code:string,count:number):string{
 const many=count!==1
 switch(code){
  case 'vba_dropped':return 'Macros (VBA) could not be loaded. Saving here leaves them out.'
  case 'slicer_dropped':return 'Slicers could not be loaded. Saving here leaves them out.'
  case 'vba_preserved':return 'Macros (VBA) are kept exactly as they are. They never run here.'
  case 'unsupported_function_held':return `${count} ${many?'cells use':'cell uses'} Excel functions this editor does not calculate. ${many?'They keep':'It keeps'} the value Excel calculated.`
  case 'external_links':return 'Links to other workbooks are kept, but their values are not updated here.'
  case 'encrypted_part_dropped':return `${count} encrypted ${many?'parts':'part'} cannot be kept. Saving here leaves ${many?'them':'it'} out.`
  case 'pivot_readonly':return 'Pivot tables are shown as they are and are not refreshed here.'
  // A code this page does not know says nothing to a person, and nothing sure about what a save keeps.
  default:return 'Some parts of this workbook may be missing when you save it here.'
 }
}
const FIDELITY_PARTS:Record<string,[string,string]>={pivot_fields:['pivot table field','pivot table fields'],pivot_tables:['pivot table','pivot tables'],pivot_formats:['pivot table format','pivot table formats'],charts:['chart','charts'],conditional_formats:['conditional format','conditional formats'],data_validations:['data validation rule','data validation rules'],defined_names:['named range','named ranges'],comments:['comment','comments'],tables:['table','tables'],sheets:['sheet','sheets']}
/** What a save here would drop (fidelity_loss), in words: parts and counts only, never content. */
export function fidelityPartsText(parts:Array<{code:string;count:number}>):string{
 return parts.map(({code,count})=>code==='vba_project'?'the macros (VBA)':code==='vba_signature'?'the digital signature of the macros':FIDELITY_PARTS[code]?`${count} ${FIDELITY_PARTS[code][count===1?0:1]}`:`${count} × ${code}`).join(', ')
}
/** Why the server refused a save as fidelity_loss, in words, from the parts it named (D11). */
export function refusedSaveText(parts:NativeRefusedPart[]|undefined,copied=true):string{
 const kept=copied?'Your work is kept in this browser.':'Your work is only in this editor.'
 if(parts?.some(part=>part.check==='outside_edit_scope'))return 'Not saved: the server could not confirm that this save changes only the cells you edited. '+kept
 if(parts?.some(part=>part.code==='vba_project'||part.code==='vba_signature'||part.code==='xml_signatures'))return 'Not saved: this save would drop or break the macros or signatures of this workbook. '+kept
 return parts?.length?`Not saved: this save would change parts of this workbook the editor can't keep (${fidelityPartsText(parts)}). ${kept}`:"Not saved: this save would change parts of this workbook the editor can't keep. "+kept
}
/** A save whose outcome is unknown, and the server refused to take it again: why, and what the person can do. Only what the
 * server named; nothing here says that nothing was saved, or that a download holds everything. */
export function refusedRetryText({reason,parts}:{reason:string;parts?:NativeRefusedPart[]},word:boolean):string{
 const outside=parts?.some(part=>part.check==='outside_edit_scope')
 const why=reason==='quota'?' because version history is full':reason==='too_large'?' because the file is too large'
  :reason!=='fidelity_loss'?'':outside?' because it could not confirm that only the cells you edited would change'
  :` because some content would be lost${parts?.length?` (${fidelityPartsText(parts)})`:''}`
 const has=(...codes:string[])=>parts?.some(part=>codes.includes(part.code))
 const kept=[has('vba_project')?'macros':'',has('vba_signature','xml_signatures')?'signatures':''].filter(Boolean).join(' and ')||(parts?.length&&!outside?'these parts':'everything in it')
 const next=reason==='quota'?' Once space is available, choose Save again.'
  :reason==='too_large'?' Keep this editor open until you’ve checked your copy. Reopen the saved version and copy over smaller sections.'
  :reason!=='fidelity_loss'?'':word?' Copy the text you changed before closing. Reopen the saved version and add only what’s missing.'
  :` Copy the edited cells before closing. Reopen the original workbook and apply those changes in an editor that preserves ${kept}.`
 return `Save not confirmed. The server refused the retry${why}. An earlier save may still finish. Crewship keeps checking.${next}`
}
/** The stored Sheet is the workbook file itself (mooring protocol 2), not native JSON. */
/** A workbook file is saved whole; autosave waits this long after the last change. */
export const SAVED_VALUES='Values saved in the file (not recalculated)'
const SAVED_VALUES_NOTE='The values are the ones saved in the file. They update once the Sheet is recalculated.'
/** What the saved values mean, in one sentence. */
const SAVED_VALUES_HINT='Values come from the saved file and are recalculated after your first change.'
export const WORKBOOK_IDLE_MS=10_000
/** A Sheet opened from a chat has no edit lease; the server gives every such session this generation. */
const REALTIME_GENERATION='1'
export function workbookFile(snapshot:NativeDocumentSnapshot,fallbackName?:string):{format:'xlsx'|'xlsm',fileName:string}|null{
 const named=snapshot as NativeDocumentSnapshot&{format?:unknown;fileName?:unknown}
 if(snapshot.applicationId!=='gridcraft'||(named.format!=='xlsx'&&named.format!=='xlsm'))return null
 const format=named.format as 'xlsx'|'xlsm'
 const usable=(value:unknown):value is string=>typeof value==='string'&&value.length>0&&value.length<=255&&!/[\\/\0]/.test(value)
 const name=usable(named.fileName)?named.fileName:usable(fallbackName)?fallbackName:'Workbook'
 return {format,fileName:name.toLowerCase().endsWith(`.${format}`)?name:`${name.replace(/\.(xlsx|xlsm)$/i,'')}.${format}`}
}
function holds(view:Lease,generation?:string):boolean{return view.can_edit===true&&view.mine&&view.can_write&&view.generation!==null&&(!generation||view.generation===generation)}
function owns(view:Lease,generation?:string):boolean{return holds(view,generation)&&(view.realtime===true||typeof view.expires_at==='string'&&Date.parse(view.expires_at)>Date.now())}
/** The server selects the approved bundle. No query, credentials or alternative executable path is accepted. */
export function nativeCraftFrameURL(snapshot:NativeDocumentSnapshot,hostOrigin:string):string|null {
 try{
  if(!isCraftApp(snapshot.applicationId)||!/^([a-f0-9]{64})$/.test(snapshot.editorBundle))return null
  if(snapshot.editorURL.startsWith('//')||/[?#]/.test(snapshot.editorURL)||Array.from(snapshot.editorURL).some(c=>c.charCodeAt(0)<=32||c.charCodeAt(0)===127))return null
  const url=new URL(snapshot.editorURL,hostOrigin),host=new URL(hostOrigin)
  const loopback=new Set(['localhost','127.0.0.1','[::1]'])
  if(url.username||url.password||url.search||url.hash||url.protocol!=='https:'&&!((process.env.NODE_ENV!=='production'||url.origin===host.origin)&&url.protocol==='http:'&&host.protocol==='http:'&&loopback.has(url.hostname)&&loopback.has(host.hostname)))return null
  if(url.pathname!==(url.origin===host.origin?`/_editor/b/${snapshot.editorBundle}/index.html`:`/b/${snapshot.editorBundle}/index.html`))return null
  for(const [key,value]of Object.entries({host:'port',parent_origin:host.origin,save:'managed',readonly:'1'}))url.searchParams.set(key,value)
  return url.toString()
 }catch{return null}
}
/** The one origin the page's CSP lets frame; null when the policy names none we can safely show. */
export function allowedFrameOrigin(policy:string):string|null {
 for(const directive of policy.split(';')){
  const [name,...sources]=directive.trim().split(/\s+/)
  if(name!=='frame-src'&&name!=='child-src')continue
  for(const source of sources){
   if(!/^https?:\/\/[^*\s/]+$/i.test(source))continue
   try{const u=new URL(source);if(u.origin===source.toLowerCase().replace(/\/$/,'')||u.origin===source)return u.origin}catch{}
  }
 }
 return null
}
/** The editor lives on this page's own address and the page's CSP names no other one for it: the page was
 *  loaded before the editor was turned on, and a reload brings the permission. */
function reloadAllowsEditor(policy:string,src:string,here:string):boolean {
 try{if(new URL(src).origin!==here)return false}catch{return false}
 return !Array.from(policy.matchAll(/(https?:\/\/[^\s/;]+)\/_editor\/b\//gi)).some(m=>m[1].toLowerCase()!==here)
}
/** True when a CSP violation is the browser refusing exactly this editor frame. */
function blocksEditorFrame(e:SecurityPolicyViolationEvent,src:string):boolean {
 if(e.effectiveDirective!=='frame-src'&&e.effectiveDirective!=='child-src'&&e.violatedDirective!=='frame-src')return false
 try{const want=new URL(src),got=new URL(e.blockedURI);return got.origin===want.origin&&(got.pathname==='/'||got.pathname===want.pathname)}catch{return false}
}
interface Comparison {version:string;server:string;draft:string;serverHash:string;draftHash:string;equal:boolean;draftLabel?:string;files?:boolean;/** Word: what differs in its text, null when that can’t be told. */text?:WordTextDiff|null}
/** Whether the editor holds a change that the server did not confirm. What is only still to be cleared from this browser is none. */
const unsavedWork=(work:EditorWork)=>work.dirty&&(work.confirmed===undefined||work.edits>work.confirmed)
function noteWork(work:EditorWork|undefined,state:NativeSaveState){
 // How it ended: what the editor last knew about the changes stands.
 if(!work||state.phase==='read-only'||state.phase==='stopped'||state.phase==='revoked')return
 work.dirty=state.dirty
 // The answer was no confirmation after all.
 if(state.reason==='invalid_receipt'&&work.before){const {id,sent,confirmed}=work.before;work.sent=sent;work.confirmed=confirmed;work.before=undefined;if(id!==undefined)work.unanswered.add(id)}
}
/** The document client, which notes how far each save got: the changes it carried, and whether the server has them. */
export function notedTransport(client:NativeDocumentClient,work:EditorWork,carried:(revision:string)=>number):Pick<NativeDocumentClient,'save'>&Partial<Pick<NativeDocumentClient,'reconcile'>>{
 const {unanswered}=work,settled=(id?:string)=>{if(id!==undefined)unanswered.delete(id)}
 const confirmed=(id?:string)=>{const {sent,confirmed:earlier}=work;settled(id);work.before={id,sent,confirmed:earlier};if(sent!==undefined)work.confirmed=Math.max(earlier??0,sent);work.sent=undefined}
 return {
  save:async(...args)=>{
   const {attemptId:id,editorRevision}=args[0],repeated=id!==undefined&&unanswered.has(id)
   if(id!==undefined)unanswered.add(id)
   work.sent=carried(editorRevision)
   try{const answer=await client.save(...args);confirmed(id);return answer}catch(cause){
    // Refused on its first try: nothing of it is stored. A repeat says nothing about the try before it.
    if(!repeated&&cause instanceof NativeSaveError){work.sent=undefined;settled(id)}
    throw cause
   }
  },
  ...(client.reconcile?{reconcile:async(...args:Parameters<NativeDocumentClient['reconcile']>)=>{
   try{const answer=await client.reconcile(...args);confirmed(args[0].attemptId);return answer}catch(cause){
    if(cause instanceof NativeSaveError&&cause.reason==='absent'){work.sent=undefined;settled(args[0].attemptId)}
    throw cause
   }
  }}:{}),
 }
}
/** What the host knows about its save and lock, for a frame's status chip (Artifacts, #5132). */
/** Added to the save state while unsaved work has no copy in this browser. */
const NO_COPY=' · no copy in this browser'
export interface NativeCraftHostStatus {/** Not shown as editing yet, but what is typed may already be kept: by a Sheet that enters it once editing starts, or in a Word that was just unlocked. */takesKeys?:boolean;ready:boolean;/** The first opening is still under way: `noted` when the host itself says what it waits for. */opening?:boolean|'noted';phase?:string;savedVersion?:string;dirty:boolean;canEdit:boolean;editing:boolean;holder:{kind:'human'|'agent';name:string}|null;holderIsMe:boolean;openProposals:number;recoveredDrafts:number
 /** A save was refused because the Sheet changed on the server; the person's changes are kept. */
 conflict?:boolean
 /** The version the editor shows: the last acknowledged save, else the version it opened. */
 version?:string
 /** A realtime Sheet: kept copies of cells the agent also changed (A2), not yet resolved in Compare. Never "Saved" while there are. */
 agentConflicts?:number
 /** The network is gone: what became of the unsaved changes, in words ("Offline · not saved yet", "… kept in this browser"). */
 offlineText?:string
 /** Unsaved work this browser refuses to keep, and no save takes it to the server now; the host says so in the editor. */
 notKept?:boolean
 /** The same while a save is still to come. */
 noCopy?:boolean
 /** The editor itself says that the last save was not stored and offers to try it again. */
 offersRetry?:boolean
 /** The server holds everything typed; only the copy in this browser could not be removed. `dirty` stays for the leave guard. */
 unretired?:boolean
 /** Whether the person may still read and edit is being asked again: nothing of the content is told meanwhile. */
 accessAsked?:boolean
 /** The connection is back and the editing this tab held is being taken again. */
 resuming?:boolean
 /** A Sheet whose formulas have no usable results: being calculated, not calculated, or edited anyway. */
 calculation?:{state:'calculating'|'blocked'|'confirmed';message?:string}
 /** A realtime Sheet the person may edit is read, and its editing is still being started: not yet "Read only". */
 starting?:boolean
 /** It is proven that this person may no longer read the document; the editor says so in its place. */
 accessRemoved?:boolean
 /** Leaving locked the document: it takes no input until it opens again or the person has it back. */
 typingPaused?:boolean
 /** Writing ended and what the editor holds is being read out of it: not known yet whether something is unsaved. */
 retiring?:boolean}
/** What became of the person's edit access when a message asked to pass it on. */
export type NativeCraftHandBack={state:'returned'}|{state:'not_held'}|{state:'kept';reason:'unsaved'|'busy'|'unconfirmed'}
/** How long a save already on its way may still finish before the access is kept instead. */
const HAND_BACK_SAVE_MS=3000
/**
 * What leaving the editor came to. `left`: nothing was held. `released`: saved (or nothing to save) and the
 * server confirmed the lease went back. `release-unconfirmed`: saved, but the release was not confirmed after a
 * retry; a keepalive release went out and the lease lapses at its expiry otherwise. `busy`: an access change
 * did not finish in time. `unsaved`: the save was not confirmed and may still finish, or the editor refused to save the change
 * (`save-refused`: a formula result it can't store yet, parts the save would drop), or a change exists only in
 * this browser, or (a Craft file application: PDF, CAD, FigCraft) the app holds changes not saved in it yet.
 */
export type NativeLeaveOutcome={state:'left'}|{state:'released'}|{state:'release-unconfirmed'}|{state:'busy'}|{state:'unsaved';reason:'save-unconfirmed'|'save-refused'|'local-only'|'not-saved-in-app'}
/** Why the document takes no typing, apart from a save. Every reason has its sentence in lockSentence. */
interface InputLock{scope:string;reason:'offline';kept?:boolean;returning?:boolean;/** The browser says it is online, but the server answers nothing. */silent?:boolean}
function lockSentence(lock:InputLock):string{
 if(lock.returning)return RECONNECTING
 return lock.kept?OFFLINE_PAUSED_KEPT:OFFLINE_PAUSED
}
/** Between two steps of the way back nothing is under way for a moment: the lock is over only after this long. */
const LOCK_SETTLES_MS=300
/** While somebody types, the copy in this browser is behind for a moment again and again: the words that say so stay
 * for this long. Only those: "kept" is never said longer than it is true. */
const KEPT_HOLDS_MS=3_000
function useStays(on:boolean,ms:number):boolean{
 const [stays,setStays]=React.useState(on)
 React.useEffect(()=>{if(on){setStays(true);return}const timer=setTimeout(()=>setStays(false),ms);return()=>clearTimeout(timer)},[on,ms])
 return on||stays
}
/** D12: what a lost network means for the unsaved changes; "kept in this browser" only once the draft journal holds every edit. */
function offlineFor(offline:'kept'|'clean'|undefined,networkDown:boolean,editing:boolean,retired:boolean,dirty:boolean,copy:'all'|'older'|'none',uncertain:boolean,drafts:boolean):string|undefined{
 if(!offline&&!(networkDown&&(editing||retired)))return undefined
 return dirty&&copy==='none'?'Offline · not saved yet':dirty&&copy==='older'?'Offline · a copy is in this browser. Recent changes may be missing.':offline==='kept'||dirty||uncertain||drafts?'Offline · your changes are kept in this browser':'Offline · reconnecting when the network is back'
}
/**
 * The way to leave the editor. It calls `kept` once nothing in the editor can be lost any more (the server confirmed
 * the save, or there was nothing new): what is left then is only giving the edit access back.
 */
/** `staying` is aborted once leaving was given up on: the routine then changes nothing more and the person goes on editing. */
export type NativeLeave<T=NativeLeaveOutcome>=((kept?:()=>void,staying?:AbortSignal)=>Promise<T>)&{
 /** Puts the keyboard into the document, unless it can't be typed in or seen now. */
 focusEditor?:FocusEditor
 /** How the last save stands right now. The status the page got may be one drawing older than the answer to leaving. */
 savePhase?:()=>string|undefined
}
/** Whether the editor may close after this outcome: everything confirmed saved, released or left to lapse. */
export const nativeLeaveCloses=(outcome:NativeLeaveOutcome)=>outcome.state==='left'||outcome.state==='released'||outcome.state==='release-unconfirmed'
/** How long leaving waits for an acquire or another access change to finish: a whole save and one status poll. */
const LEAVE_SETTLE_MS=70_000
/** How long leaving waits for Word to say whether the last key changed the document. Then the work counts as unsaved. */
export const INPUT_SETTLE_MS=5_000
/** Keys held by the Sheet go in one after another once it is unlocked, without a word when the last one is in: the
 * longer the person had been typing, the more there are. */
/** What was typed and thrown away this shortly before leaving: the person can't have read about it yet. */
const KEYS_LOST_MS=3_000
const REPLAY_MIN_MS=400,REPLAY_MAX_MS=5_000,REPLAY_SHARE=0.35
/** A key typed just before leaving, or thrown away by a lock, is reported by the frame a moment later. */
const KEY_REPORT_MS=50
interface Props {/** Counts the notices that somebody's access may have changed. */accessChanged?:number;/** Counts the times the live connection to the server came back. */reconnected?:number;workspaceId:string;pageId:string;humanId:string;enabled?:boolean;realtimeChatId?:string
 /** The opening the surroundings already started for this document; the first start continues it. */
 earlyOpen?:EarlyOpen
 /** The surroundings show the opening, so this host does not say "Connecting…" under it. */
 openingShown?:boolean
 /** The file's own name (a chat attachment), when the stored document does not carry one: the editor shows it. */
 fileName?:string
 /** The chat's agent, as a realtime Sheet's conflict notice names it. */
 agentName?:string
 /** Where the version history renders; inline by default. The Artifacts frame moves it into its History drawer. */
 placeHistory?:(history:React.ReactNode)=>React.ReactNode
 /** Where the agent task form renders, once the server admits agents; inline by default. */
 placeAgentStart?:(form:React.ReactNode,kind?:'note')=>React.ReactNode
 onStatus?:(status:NativeCraftHostStatus)=>void
 /** Filled with the way to give the edit access back; it answers once the server confirmed it, or says why it was kept. */
 handBackRef?:React.MutableRefObject<(()=>Promise<NativeCraftHandBack>)|null>
 /** Captures the open editor before the chat removes it; true when it may close. */
 prepareLeaveRef?:React.MutableRefObject<NativeLeave<boolean>|null>
 /** The same leave routine, answering what it came to. */
 leaveRef?:React.MutableRefObject<NativeLeave|null>
 /** Where the lock controls render (who edits since when, take over, request, hand back); inline by default. The Artifacts frame puts them in its status chip, and Edit in its header. */
 placeLease?:PlaceLease
 /** Hides only the editor surface, never its notices, while the body shows a reflowed read-only view instead (Word on a phone). */
 editorHidden?:boolean
 /** The bar above the grid in the panel beside the chat: who edits, the saved-values badge and a menu (downloads, history, publish) render there, compact, instead of rows above the editor. Notices stay above the editor. */
 toolbar?:HTMLElement|null
 /** The version history link in that bar's menu. */
 historyHref?:string}
type Coordinator=ReturnType<typeof createSingleEditorSave>
// A recovered draft whose bytes the server already holds is a save whose reply
// was lost; nothing in it can be lost, so retire it instead of offering it.
const digest=async(bytes:Uint8Array)=>Array.from(new Uint8Array(await crypto.subtle.digest('SHA-256',bytes as BufferSource)),v=>v.toString(16).padStart(2,'0')).join('')
const recoveryHash=(entry:NativeRecovery)=>"workbookHash" in entry?entry.workbookHash:nativeDraftDigest(entry.draft.bytes)
async function retireCommitted(journal:NativeDraftJournal,rows:NativeRecovery[],server:Uint8Array):Promise<NativeRecovery[]>{
 if(rows.every(row=>row.overlap))return rows
 const serverHash=await nativeDraftDigest(server),kept:NativeRecovery[]=[]
 for(const row of rows){
  if(!row.overlap&&await recoveryHash(row)===serverHash){try{await journal.discardRecovered(row);continue}catch{/* Kept for comparison. */}}
  kept.push(row)
 }
 return kept
}
/** What a kept copy is known to hold: it lacks something, nobody knows, or it held everything typed when it was made. */
const copyHolds=(row:NativeRecovery):'lacks'|'unknown'|'proven'=>row.draft.incomplete||row.proven===false?'lacks':row.proven?'proven':'unknown'
/** When a copy was made, to the second: what was typed later is not in it. */
const copyTime=(at:number)=>new Date(at).toLocaleString(undefined,{hour:'2-digit',minute:'2-digit',second:'2-digit',...(Date.now()-at>20*3600_000?{day:'numeric',month:'short'}:{})})
const copyFrom=(row:NativeRecovery)=>row.savedAt?`from ${copyTime(row.savedAt)}`:'from your last session'
const copyName=(row:NativeRecovery)=>({lacks:`Incomplete copy ${copyFrom(row)}`,unknown:`Copy ${copyFrom(row)}`,proven:`Local draft ${copyFrom(row)}`})[copyHolds(row)]
/** Said of a copy before it is opened. Only of a confirmed one is it known that what may be missing came after its time;
 * even then a later change may never have been noted. */
const COPY_LACKS={
 lacks:'Some of your latest changes may be missing from this copy, also ones typed before that time.',
 unknown:'Some of your latest changes may be missing, also ones typed before that time.',
 proven:'Later typing may be missing.',
}
const copySaid=(row:NativeRecovery)=>`${COPY_LACKS[copyHolds(row)]} The last word or value may be only partly there.`
/** The rows whose bytes the server does not already hold (read without a journal: nothing is erased). */
async function notCommitted(rows:NativeRecovery[],server:Uint8Array):Promise<NativeRecovery[]>{
 if(rows.every(row=>row.overlap))return rows
 const serverHash=await nativeDraftDigest(server),kept:NativeRecovery[]=[]
 for(const row of rows)if(row.overlap||await recoveryHash(row)!==serverHash)kept.push(row)
 return kept
}
/** A kept draft that can go back into the editor: a whole document of the opened kind, never an incomplete copy
 * (it lacks parts) or an agent-overlap archive (its cells clash with the agent's). */
export function restorableDraft(recovery:NativeRecovery,opened:{applicationId:string;format?:string}):boolean{
 return !recovery.overlap&&!recovery.draft.lossy&&recovery.draft.applicationId===opened.applicationId&&(recovery.draft.format??undefined)===(opened.format??undefined)
}
/** The most characters of typed text kept for copying when the Sheet could not write them. */
const UNWRITTEN_KEPT=256*1024
/** Which kept draft a take-over opens in the editor (and saves) instead of the server version. */
interface RestoreRequest {source?:NativeRecovery["source"];sessionId:string;editorRevision:string;baseVersion:string;/** A realtime Sheet: the server merges it with whatever was saved since. */anyBase?:boolean;/** The person asked for it, so a version they were not told about is asked about first. */asked?:boolean;/** The newer version they agreed to save it on top of. */over?:string}
const sameDraft=(row:NativeRecovery,want:RestoreRequest)=>(!want.source||row.source?.id===want.source.id&&row.source.snapshot===want.source.snapshot)&&row.draft.sessionId===want.sessionId&&row.draft.editorRevision===want.editorRevision&&row.draft.baseVersion===want.baseVersion
/** What writing left in this browser when the network was lost. `fresh`: captured for that loss, after input had stopped. */
interface LostDraft {draft:NativeDraft;fresh:boolean}
/** What became of this editor's changes, as its saves last said; kept apart from the editor, which goes with the access. */
export interface EditorWork{/** Changes made in it so far. */edits:number;/** Saves sent whose outcome is not known. */unanswered:Set<string>;dirty:boolean;/** How many of them the save holds that went out and has no answer yet. */sent?:number;/** How many of them the server confirmed. */confirmed?:number;/** Both as they were before the last answer. */before?:{id?:string;sent?:number;confirmed?:number}}
type LostChanges='none'|'unsaved'|'unknown'
interface Runtime {work?:EditorWork;/** Its input was stopped while it may have held a change this page had not heard of, until it was read out. */mayHold?:boolean;/** What it held when its input was locked: whether a change was unsaved, and how many were made. */atLock?:{unsaved:boolean;edits:number};/** Leaving locked this Sheet: neither a click nor a key gets into it until it is opened again. */inputPaused?:boolean;/** Its input is locked for a save, and the page says so. */paused?:boolean;/** Typed while it was. */lostPaused?:boolean;/** The editor this frame loaded, also after the server moved on to a newer one. */editorBundle:string;/** The revision of the copy its last retirement asked for itself, after input had stopped. */frozenRevision?:string;/** What `heard` said when the question about its access left that nobody answered and that stopped its input. */unanswered?:number;/** When `capture` was asked for from the editor. */capturedAt?:number;/** Typed input is still going into the Sheet: unsaved work that no revision names yet. */inputWaiting?:boolean;/** The server's answer this editor shows; its metadata may be newer than the opening. */shown?:NativeDocumentSnapshot;/** Editing is being turned on in the frame: from here on a key may change the document. */unlocking?:boolean;/** A change arrived since editing was turned on. */heardChange?:boolean;/** Until when the keys the Sheet held before it was unlocked may still be going in. */replayUntil?:number;/** When the first key it still holds was typed. */heldSince?:number;/** When it last threw such keys away without the person having had time to read about it. */keysLostAt?:number;/** The Sheet threw held keys away because it was locked first. */heldLost?:boolean;lineVersion?:string;/** The bytes this editor was opened with, and their workbook file format (none for a native document). */loadedBytes?:Uint8Array;format?:string;capabilities?:readonly SheetRealtimeCapability[];/** The engine build the editor named in ready. */editorBuild?:string;/** The engine build the server named for this Sheet. */engineBuild?:string;/** The editor revision of the version last saved (or opened): the base a replay keeping the person's cells names. */savedRevision?:string;held?:boolean;/** Values are being typed in and are not proven yet: nothing is saved. */proving?:boolean;/** Rebases after a save refused as moved, in a row. */movedTries?:number;mountedVersion:string;bundle:string;revision?:string;transferSaved?:boolean;transferVersion?:string;enginePin:string;sessionId:string;port:NativeEditorPort;frame:HTMLIFrameElement;abort:AbortController;version:string;generation:string;ready:boolean;writable:boolean;nativeReadOnly:boolean;coordinator?:Coordinator;journal?:NativeDraftJournal;phase?:NativeSaveState;ackedVersion?:string;receiptAck?:Promise<boolean>;receiptVersion?:string;lastAck?:Promise<boolean>;lastAckVersion?:string;edit:number;blocked:boolean;capture?:NativeDraft;retiring?:Promise<boolean>;retirementFinished?:boolean;mountedState?:string}

/** The same version, but for another engine or editor than the one that shows it. */
function otherEditor(shown:NativeDocumentSnapshot|undefined,next:NativeDocumentSnapshot):boolean{
 return shown!==undefined&&(['applicationId','enginePin','engineBuild','editorBundle','editorURL','format','fileFormat'] as const).some(key=>shown[key]!==next[key])
}

/** One authenticated client/session owns both lease controls and the isolated full Craft editor. */
const READ_ONLY_REFUSED='Edit access was removed. Unsaved changes stay as a local draft. Reload the page to see the shared version.'
/** How soon a renewal that got no answer is asked for again. */
const METADATA_RETRY_MS=5000,METADATA_RETRY_MAX_MS=60000
// The server ended this admission, though the person may still open the document (a changed role, for example): the
// page asks for a new one soon, less often each time it is ended again, and always offers to try again.
const CLOSED_RETRY_MS=1000,CLOSED_CALM_MS=60_000
// Many pages can lose their admission at the same moment; they don't all come back at once.
const spread=(ms:number)=>ms*(1+Math.random())
// What the server's refusal of an opening reads as. Rights that changed while the document was opening end it this way,
// though a new opening may well be allowed.
const OPENING_REFUSED=new Set(['native_lease_unavailable','native_private_read_refused','write_revoked'])
export function NativeCraftEditorHost({workspaceId,pageId,humanId,enabled=false,placeHistory,placeAgentStart,onStatus,placeLease,editorHidden=false,handBackRef,prepareLeaveRef,leaveRef,toolbar,historyHref,realtimeChatId,agentName,fileName,earlyOpen,openingShown=false,accessChanged=0,reconnected=0}:Props){
 const fileNameRef=React.useRef(fileName);fileNameRef.current=fileName
 const compact=Boolean(toolbar)
 const realtimeSheet=Boolean(realtimeChatId)
 const [realtimeDetail,setRealtimeDetail]=React.useState<string>(),[realtimeRefused,setRealtimeRefused]=React.useState<SheetReadOnlyReason|'unknown'>()
 // Opening it again would not help: the person may only view it here.
 const viewsOnly=realtimeRefused?VIEW_ONLY[realtimeRefused]:undefined
 // The right to edit is decided at admission. After access may have changed, and when the person comes back to the window, the
 // server is asked whether it is there now; the Sheet on screen stays, and opens again only for somebody who may edit.
 // An admission takes one of the server's limited places until it expires, and closing does not give it back, so the
 // light question comes first. A right that this chat's Sheet cannot use (it belongs to somebody else) is not tried again until access changes.
 const [accessAsked,setAccessAsked]=React.useState(0)
 React.useEffect(()=>{
  if(!viewsOnly)return
  let last=Date.now()
  const back=()=>{if(document.visibilityState!=='visible'||Date.now()-last<ACCESS_ASK_MS)return;last=Date.now();setAccessAsked(n=>n+1)}
  window.addEventListener('focus',back);document.addEventListener('visibilitychange',back)
  return()=>{window.removeEventListener('focus',back);document.removeEventListener('visibilitychange',back)}
 },[viewsOnly])
 const accessAsks=accessAsked+accessChanged,accessSeen=React.useRef(accessAsks),accessUseless=React.useRef<number>(undefined)
 React.useEffect(()=>{
  if(!viewsOnly||!realtimeChatId){accessSeen.current=accessAsks;return}
  if(accessSeen.current===accessAsks)return
  accessSeen.current=accessAsks
  if(accessUseless.current===accessChanged)return
  const asking=new AbortController(),probe=createNativeDocumentClient({workspaceId,pageId,chatId:realtimeChatId})
  void(async()=>{
   const response=await apiFetch(`/api/v1/pages/${encodeURIComponent('@'+pageId)}/craft/availability?${new URLSearchParams({workspace_id:workspaceId})}`,{signal:asking.signal,cache:'no-store',redirect:'error'})
   const now:unknown=response?.ok?await response.json():null
   if(asking.signal.aborted||!object(now)||now.can_edit!==true)return
   const opened=await probe.open(asking.signal)
   if(opened.realtime?.canWrite){if(!asking.signal.aborted)setReopened(n=>n+1);return}
   accessUseless.current=accessChanged
   if(!asking.signal.aborted&&opened.realtime?.readOnlyReason)setRealtimeRefused(opened.realtime.readOnlyReason)
  })().catch(()=>{}).finally(()=>probe.close())
  return()=>{asking.abort();probe.close()}
 },[accessAsks,accessChanged,viewsOnly,realtimeChatId,workspaceId,pageId])
 const [lineOffer,setLineOffer]=React.useState<SheetActions>()
 const [lineUndo,setLineUndo]=React.useState<SheetActionReceipt>()
 const [lineNote,setLineNote]=React.useState<{text:string;refresh?:boolean}>()
 const runLine=React.useRef<(action:SheetAction,base:string)=>Promise<void>>(async()=>{})
 const [presenceNotice,setPresenceNotice]=React.useState<string>()
 // Opening the latest version again (after a conflict) is a fresh open of the same page: the unsaved draft stays in this browser and is offered beside it.
 const [reopened,setReopened]=React.useState(0)
 const [attemptState,setAttemptState]=React.useState('')
 const scopeKey=JSON.stringify([humanId,workspaceId,pageId,reopened])
 // "Connecting…" covers another person or page only. A reopen of the same page keeps the editor's
 // place in the page, or the new editor would have nowhere to mount.
 const identityKey=JSON.stringify([humanId,workspaceId,pageId])
 const [stateScope,setStateScope]=React.useState(identityKey)
 // Which opening the state below belongs to: it follows `reopened` one render later.
 const [opening,setOpening]=React.useState(reopened)
 const [readVerified,setReadVerified]=React.useState(false),[offerWithdrawn,setOfferWithdrawn]=React.useState(false)
 // The editor stopped answering while it held work: whether this browser has a copy of an earlier state of it.
 const [editorLost,setEditorLost]=React.useState<'copy'|'no-copy'>()
 const onScreen=React.useContext(DocumentOnScreen),keepCopy=React.useRef(()=>{}),focusEditor=React.useRef<FocusEditor>(()=>"locked")
 // Closed with its panel, the document may not be looked at again soon: what was typed gets its copy here at once.
 React.useEffect(()=>{if(!onScreen)keepCopy.current()},[onScreen])
 const [retainedBuffer,setRetainedBuffer]=React.useState(false),[authEnded,setAuthEnded]=React.useState(false),[accessCheck,setAccessCheck]=React.useState(false)
 const refreshAfterTransfer=React.useRef<()=>void>(()=>{})
 const retryRead=React.useRef<()=>void>(()=>{}),retryClosed=React.useRef<()=>void>(()=>{}),selfReopened=React.useRef({at:-Infinity,delay:0})
 const [closedOffer,setClosedOffer]=React.useState(false)
 const copyRecovery=React.useRef<(scope:string,recovery:NativeRecovery)=>void>(()=>{})
 const publishPreview=React.useRef<(confirmed?:string)=>void>(()=>{}),[publishedVersion,setPublishedVersion]=React.useState<string>()
 const stopAgent=React.useRef<()=>void>(()=>{})
 // The client of this editor, handed on when it opens again; and the version its owner is asked about before sharing.
 const lastClient=React.useRef<ReturnType<typeof createNativeDocumentClient>|null>(null),[shareAsk,setShareAsk]=React.useState<{version:string;message:string}>()
 const uncalculated=React.useRef<SheetCalculation|undefined>(undefined)
 const calculationSource=React.useRef<SheetCalculationSource|null>(null),[calculationAsked,setCalculationAsked]=React.useState(0),[calculationStatus,setCalculationStatus]=React.useState<NativeCraftHostStatus['calculation']>(),editAfterOpen=React.useRef(false),caughtUp=React.useRef<string>(undefined)
 // Whether only the formula results keep the person from editing now; undefined until the server said.
 const [resultsWait,setResultsWait]=React.useState<boolean>(),mayEditSoon=React.useRef(false),resultsAwaited=React.useRef(false),heldThrough=React.useRef<string>(undefined),swappedUnderKeys=React.useRef<string>(undefined)
 // The document whose editor took the keyboard with it when this page locked it, while nobody moved the focus since.
 const keyboardOwed=React.useRef<string>(undefined)
 // Out of sight, the editor must not go on taking keys: they would change a document nobody sees. What was typed
 // before stays in it and is saved as usual. The focus is not given back later either.
 const inSight=React.useRef(true),leaveRestore=React.useRef(()=>{})
 React.useEffect(()=>{
  inSight.current=onScreen&&!editorHidden
  if(inSight.current)return
  keyboardOwed.current=undefined;leaveRestore.current()
  const at=document.activeElement
  if(at instanceof HTMLElement&&mount.current?.contains(at))at.blur()
 },[onScreen,editorHidden])
 const history=React.useRef<{load:(signal:AbortSignal)=>Promise<NativeVersionList|typeof NATIVE_HISTORY_OFF|null>;loadVersion:(version:string,signal:AbortSignal)=>Promise<NativeVersionDocument>;restore:(version:string)=>void}>({load:async()=>null,loadVersion:async()=>{throw Error('native_editor_closed')},restore:()=>{}}),[historyKey,setHistoryKey]=React.useState(0),[openedVersion,setOpenedVersion]=React.useState<string>()
 const [sheetHistoryOpen,setSheetHistoryOpen]=React.useState(false)
 const readHistory=React.useCallback((signal:AbortSignal)=>readHistoryState(s=>history.current.load(s),signal),[])
 // A2: the kept copy being compared (its row in `recoveries`) and what Compare read of both versions.
 const [compareFailed,setCompareFailed]=React.useState(false)
 const [conflictOpen,setConflictOpen]=React.useState<{recovery:NativeRecovery;comparison?:ConflictComparison}>()
 const conflictLoad=React.useRef<AbortController>(undefined)
 const conflictTools=React.useRef<{load(recovery:NativeRecovery,signal:AbortSignal):Promise<ConflictComparison>;apply(recovery:NativeRecovery,mine:ConflictRow[]):Promise<void>}>({load:async()=>({error:'The Sheet is closed.'}),apply:async()=>{throw Error('The Sheet is closed.')}})
 const [proposals,setProposals]=React.useState<NativeProposal[]>([]),decide=React.useRef<(id:string,decision:'accept'|'reject')=>void>(()=>{}),compareProposal=React.useRef<(proposal:NativeProposal)=>void>(()=>{})
 const [quotaFull,setQuotaFull]=React.useState(false),downloadDraft=React.useRef<()=>void>(()=>{}),retrySave=React.useRef<()=>void>(()=>{})
 // D3: the network went away. `offline`: the editor stays on screen, read-only, while the connection is retried
 // ('kept': there are changes kept in this browser). `networkDown`: the browser says it is offline.
 const [offline,setOffline]=React.useState<'kept'|'clean'>(),[networkDown,setNetworkDown]=React.useState(false)
 // H: offline past the detection bound the content goes (docs/specs/pages.md, revocation stages); the panel then
 // says why instead of standing empty. It ends with the offline hold.
 const [offlineHidden,setOfflineHidden]=React.useState(false)
 React.useEffect(()=>{if(!offline)setOfflineHidden(false)},[offline])
 // D12: every edit so far is saved or written to this browser's draft journal; only then is it "kept in this browser".
 const [localKept,setLocalKept]=React.useState(true)
 // Why this browser does not keep the unsaved work. It stays said while the person types on.
 const [copyRefused,setCopyRefused]=React.useState<'full'|'failed'>()
 // A kept draft to open in the editor at the next take-over; restoreDraft asks for one.
 const restoreRequest=React.useRef<RestoreRequest>(undefined),restoreDraft=React.useRef<(recovery:NativeRecovery,latest?:string)=>void>(()=>{})
 const compare=React.useRef<(recovery:NativeRecovery,scope?:string)=>void>(()=>{}),reconcile=React.useRef<(refocus?:boolean)=>void>(()=>{}),[uncertain,setUncertain]=React.useState(false)
 // The server answers again: whether the save it left open landed is asked now, not at the next turn of the pauses.
 React.useEffect(()=>{if(reconnected)reconcile.current()},[reconnected])
 const [applicationId,setApplicationId]=React.useState<NativeDocumentSnapshot['applicationId']>()
 // What the person calls what is open here: these messages stand over a Word document too.
 const noun=applicationId==='gridcraft'?'Sheet':'document'
 const nounNow=React.useRef(noun)
 nounNow.current=noun
 // Download .xlsx: the server converts the last saved version under this admission's read; one at a time.
 const downloadXlsx=React.useRef<(version?:string)=>void>(()=>{})
 // Download .docx: the last saved version too, over a session of its own, with or without an editor here.
 const downloadDocx=React.useRef<(unsaved:boolean)=>void>(()=>{})
 const [exporting,setExporting]=React.useState(false),[exportNote,setExportNote]=React.useState<{alert:boolean;text:string}>(),[exportRefused,setExportRefused]=React.useState<{reason:'forbidden'}|{reason:'too_large';version:string}>()
 const [largeOpen,setLargeOpen]=React.useState<'workbook'|'document'>()
 // The opened workbook file: its format, whether its values are Excel's, and what it holds that
 // the editor keeps as it is or cannot keep. Asked once, before the first edit.
 const [openedFile,setOpenedFile]=React.useState<GridcraftOpened>(),[fidelityAsk,setFidelityAsk]=React.useState(false),[fidelityLoss,setFidelityLoss]=React.useState<NativeRefusedPart[]|null>(null),[fidelityKept,setFidelityKept]=React.useState(false)
 // The array formulas of the opened workbook, read beside the editor; `scan` while that is still going on.
 const [arrayFormulas,setArrayFormulas]=React.useState<SheetArrayFormulas|null>(null)
 /** What the person's last saves stored other than it was probably meant, until read, typed again or the Sheet is closed. */
 const [entries,setEntries]=React.useState<SheetEntries|null>(null),entryScan=React.useRef<Promise<void>>(Promise.resolve()),entryDates=React.useRef(datesTold()),entrySheet=React.useRef<string>(undefined)
 const fidelity=React.useRef<{warnings:number;accepted:boolean;scan?:Promise<void>}>({warnings:0,accepted:false})
 // The editor refused to save its current changes (fidelity_loss); Stop editing then asks before giving them up.
 const refusedSave=React.useRef(false),savePhase=React.useRef<()=>string|undefined>(()=>undefined)
 // The first refused save pauses editing until the person decides; `asked` until a save goes through again.
 const refusalHold=React.useRef({held:false,quietUntil:0}),[refusalAsk,setRefusalAsk]=React.useState(false),goBackToUndo=React.useRef<()=>void>(()=>{})
 const mount=React.useRef<HTMLDivElement>(null),control=React.useRef<(action:NativeCraftLeaseAction,body:{generation?:string;request_id?:string},settled?:(released:boolean)=>void)=>void>(()=>{}),handBack=React.useRef<()=>Promise<NativeCraftHandBack>>(async()=>({state:'not_held'}))
 const prepareLeave=React.useRef<(options?:{keepLocal?:boolean;kept?:()=>void;staying?:AbortSignal})=>Promise<NativeLeaveOutcome>>(async()=>({state:'left'}))
 const [readLost,setReadLost]=React.useState<{scope:string;changes:LostChanges}>(),accessLost=readLost?.scope===identityKey?readLost:undefined
 const [view,setView]=React.useState<Lease>(vacant),[busy,setBusy]=React.useState(false),[label,setLabel]=React.useState('Connecting…'),[savedVersion,setSavedVersion]=React.useState<string>(),[error,setError]=React.useState<string>(),[mismatch,setMismatch]=React.useState<{message:string;address:string}>(),[dirty,setDirty]=React.useState(false),[recoveries,setRecoveries]=React.useState<NativeRecovery[]>([]),[comparison,setComparison]=React.useState<Comparison>(),[ownsEditor,setOwnsEditor]=React.useState(false),[connectionRetired,setConnectionRetired]=React.useState(false),[quota,setQuota]=React.useState<NativeDocumentSnapshot['quota']>()
 // An administrator turned this application off or it is draining (#5381): the label, once the server said so.
 const [appOff,setAppOff]=React.useState<string>()
 // The frame has the focus again, but its editor gets no key until it is clicked: see `keysNeedClick`.
 const [clickToType,setClickToType]=React.useState<boolean|'unsure'>(false)
 // Word takes keys from the moment it is unlocked, before this page hears so: leaving has to ask it from then on.
 const [wordUnlocking,setWordUnlocking]=React.useState(false),[pausedForSave,setTypingPaused]=React.useState(false)
 // Why nothing typed gets into the document although no save locks it, from the lock until it can be written in again or
 // another state is settled. Beside the editor, because the frame that was locked is replaced on the way back.
 // `kept`: this browser confirmed its copy of what was changed before the lock. `returning`: the network is back.
 const [lockShown,setInputLock]=React.useState<InputLock>(),lockedInput=React.useRef<{scope:string;lost?:boolean}>(undefined)
 const inputLock=lockShown?.scope===identityKey?lockShown:undefined
 /** Editing was asked for and the editor that can be written in is not on screen yet. */
 const [openingToEdit,setOpeningToEdit]=React.useState(false)
 /** Typed text the Sheet could not write after a lock. It stays until the person copied or dismissed it, and never
  * outlives the account it was typed under or the right to read. */
 const [unwritten,setUnwritten]=React.useState<{scope:string;text:string;/** More came than is kept. */full?:true}>()
 const [takeNotice,setTakeNotice]=React.useState<'taking'|'taken'|'held'|'viewer'|'dropped'|'paused'|'reconnecting'>()
 // A press on an editor that is locked, or still under the question that is fading out, reaches only the page around it.
 const [keyboardWay]=React.useState<FocusEditor>(()=>Object.assign(()=>mount.current?focusEditor.current():'gone',{
  meant:(press:MouseEvent)=>{
   const at=press.target,box=mount.current?.getBoundingClientRect()
   return !!box&&press.clientX>=box.left&&press.clientX<box.right&&press.clientY>=box.top&&press.clientY<box.bottom&&at instanceof Element&&(mount.current!.contains(at)||at===document.body||at===document.documentElement||at.closest('[data-slot^="alert-dialog"]')!==null&&at.closest('[data-state="open"]')===null)
  },
  holds:(at:Element)=>at===mount.current||at.tagName==='IFRAME'&&mount.current?.contains(at)===true,
  missed:()=>setTakeNotice('paused'),
 }))
 const [saveTrace,setSaveTrace]=React.useState<{phase:string;reason?:string;parts?:NativeRefusedPart[];mergeBlocked?:boolean;retrying?:boolean;refused?:NativeSaveState['refused']}>()
 // D15: back after a lost network, this tab is taking its editing back by itself (resumeAfterOutage).
 const [resuming,setResuming]=React.useState(false)
 const [handoffRequest,setHandoffRequest]=React.useState<{generation:string;holder:string}>()
 // Word: what its import left out (importDropped), and the agent requests the person answered with Keep editing.
 const [importDropped,setImportDropped]=React.useState<WordDroppedMarkup[]>([]),[keptEditing,setKeptEditing]=React.useState<ReadonlySet<string>>(()=>new Set())
 // Word: an agent waits for the lease this editor holds (agent_waiting_for_lease) while the person has unsaved work.
 const [leaseWanted,setLeaseWanted]=React.useState<CraftAgentLeaseWanted>()
 React.useEffect(()=>{if(!leaseWanted)return;const t=setTimeout(()=>setLeaseWanted(undefined),Math.max(0,leaseWanted.until-Date.now()));return()=>clearTimeout(t)},[leaseWanted])
 const [legacySource,setLegacySource]=React.useState(false)
 // Nothing was ever connected: the browser cannot open the editor, and the message says which one can.
 const [browserUnsupported,setBrowserUnsupported]=React.useState<false|NativeDocumentSnapshot['applicationId']>(false)
 const downloadOriginalWorkbook=React.useRef<()=>void>(()=>{})
 const downloadWithoutEditor=React.useRef<()=>void>(()=>{})
 const keepMine=React.useRef<((version:string,hash:string)=>boolean)>(undefined)
 // A save refused as moved is answered by a replay; only after 3 in a row does the conflict show.
 const [movedGaveUp,setMovedGaveUp]=React.useState(false)
 const [agentChange,setAgentChange]=React.useState<CraftAgentChangeNote>()
 const [rebaseNote,setRebaseNote]=React.useState<RebaseOutcome>(),[agentNotice,setAgentNotice]=React.useState<string>(),[sheetWaits,setSheetWaits]=React.useState<string>(),[agentWorking,setAgentWorking]=React.useState(false),[agentSaved,setAgentSaved]=React.useState<string>(),[agentWork,setAgentWork]=React.useState<string>(),[hostBlocked,setHostBlocked]=React.useState(false),[hostRetiring,setHostRetiring]=React.useState(false)
 const agentStarted=React.useCallback((workId:string)=>{
  setAgentWork(workId)
  const url=new URL(window.location.href);url.searchParams.set('craft_task_id',workId);window.history.replaceState(window.history.state,'',url)
 },[])
 // A save on its way is not yet the server's: leaving warns until it lands.
 // A fidelity refusal keeps the change only in the open editor (no file reached the draft journal).
 useLeaveGuard(dirty||saveTrace?.phase==='saving'||fidelityLoss!==null)
 const shownVersion=React.useRef<string|undefined>(undefined)
 shownVersion.current=savedVersion??openedVersion
 React.useEffect(()=>{if(!handBackRef)return;const ask=()=>handBack.current();handBackRef.current=ask;return()=>{if(handBackRef.current===ask)handBackRef.current=null}},[handBackRef])
 React.useEffect(()=>{if(!prepareLeaveRef)return;const ask=Object.assign((kept?:()=>void,staying?:AbortSignal)=>prepareLeave.current({kept,staying}).then(nativeLeaveCloses),{focusEditor:keyboardWay,savePhase:()=>savePhase.current()});prepareLeaveRef.current=ask;return()=>{if(prepareLeaveRef.current===ask)prepareLeaveRef.current=null}},[prepareLeaveRef,keyboardWay])
 React.useEffect(()=>{if(!leaveRef)return;const ask=Object.assign((kept?:()=>void,staying?:AbortSignal)=>prepareLeave.current({kept,staying}),{focusEditor:keyboardWay,savePhase:()=>savePhase.current()});leaveRef.current=ask;return()=>{if(leaveRef.current===ask)leaveRef.current=null}},[leaveRef,keyboardWay])
 React.useEffect(()=>{if(ownsEditor)setResuming(false)},[ownsEditor])
 React.useEffect(()=>{if(takeNotice!=='taken'&&takeNotice!=='viewer'&&takeNotice!=='dropped'&&takeNotice!=='paused')return;const timer=setTimeout(()=>setTakeNotice(undefined),takeNotice==='taken'?4000:8000);return()=>clearTimeout(timer)},[takeNotice])
 // Who holds it is said from the current lock; once it is free there is nothing to say.
 React.useEffect(()=>{if(!view.holder||view.mine)setTakeNotice(notice=>notice==='held'?undefined:notice)},[view.holder,view.mine])
 // Without the access or the session nothing is being saved any more, and typing does not start again by itself.
 const typingPaused=pausedForSave&&!authEnded&&!connectionRetired
 const statusSink=React.useRef(onStatus);statusSink.current=onStatus
 const openProposals=proposals.filter(proposal=>proposal.state==='open').length
 const agentConflicts=realtimeSheet?recoveries.filter(row=>row.overlap).length:0
 // Only in the open editor until the server confirms it.
 const onlyHere=copyRefused!==undefined&&dirty
 // An older copy of these changes, confirmed while the connection is away: online, a save may have taken it away again.
 const [copied,setCopied]=React.useState(false)
 const away=Boolean(offline||networkDown)
 React.useEffect(()=>{if(!dirty||!away)setCopied(false);else if(localKept)setCopied(true)},[dirty,away,localKept])
 const copyBehind=useStays(copied&&!localKept,KEPT_HOLDS_MS)&&copied
 const keptCopy=localKept&&!copyBehind?'all':copied&&copyRefused===undefined?'older':'none'
 const offlineText=accessLost?undefined:inputLock&&(offline||networkDown||inputLock.silent)?lockSentence(inputLock):offlineFor(offline,networkDown,ownsEditor,connectionRetired,dirty,keptCopy,uncertain,readVerified&&!offerWithdrawn&&recoveries.length>0)
 // The sentence comes when no save goes out either; before each save it would only come and go.
 const notKept=onlyHere&&ownsEditor&&(copyRefused==='failed'||offlineText!==undefined||uncertain||saveTrace?.phase==='draft')?copyRefused:undefined
 const noCopyText=onlyHere&&ownsEditor&&!notKept?NO_COPY:''
 const conflictShown=saveTrace?.phase==='draft'&&(saveTrace.mergeBlocked||saveTrace.reason==='conflict'||saveTrace.reason==='merge_adoption'||saveTrace.reason==='head_range_conflict'||saveTrace.reason==='too_many_ranges'||saveTrace.reason==='moved'&&movedGaveUp&&rebaseNote?.kind!=='layout')&&!connectionRetired
 const resumingShown=resuming&&!ownsEditor&&!connectionRetired&&!offlineText
 const starting=realtimeSheet&&readVerified&&!connectionRetired&&!ownsEditor&&view.can_edit===true&&realtimeDetail===undefined&&error===undefined&&!offlineText&&!hostBlocked&&!typingPaused
 // A Sheet that is open and not written by this editor keeps what is typed, whatever the reason it can't be edited yet.
 // Only somebody who may just view it types into nothing.
 const editsLater=view.can_edit===true||resultsWait!==false&&!viewsOnly
 mayEditSoon.current=editsLater
 resultsAwaited.current=resultsWait===true
 // The lock is over once it can be typed in again, or once nothing is on its way that would make it so. What was typed
 // into it meanwhile is told of then, once.
 const lockOver=inputLock!==undefined&&(accessLost!==undefined||readVerified&&!connectionRetired&&!offlineText&&(ownsEditor||!resuming&&!starting&&!busy)),lockLeft=accessLost!==undefined||ownsEditor
 React.useEffect(()=>{
  if(!lockOver)return
  const timer=setTimeout(()=>{
   const lost=lockedInput.current?.lost;lockedInput.current=undefined;setInputLock(undefined)
   if(lost)setTakeNotice('paused')
  },lockLeft?0:LOCK_SETTLES_MS)
  return()=>clearTimeout(timer)
 },[lockOver,lockLeft])
 const takesKeys=readVerified&&!connectionRetired&&!ownsEditor&&!hostBlocked&&(applicationId==='gridcraft'?editsLater&&!typingPaused:wordUnlocking)
 const unretired=saveTrace?.phase==='draft'&&saveTrace.reason==='unretired'&&!fidelityLoss
 const offersRetry=saveTrace?.phase==='draft'&&(saveTrace.reason==='server_timeout'||saveTrace.reason==='busy')&&!connectionRetired
 React.useEffect(()=>{statusSink.current?.({ready:readVerified&&!connectionRetired,...(!readVerified&&!connectionRetired&&!browserUnsupported&&error===undefined?{opening:largeOpen?'noted' as const:true}:{}),...(accessLost?{accessRemoved:true}:{}),phase:accessLost?undefined:fidelityLoss?'draft':saveTrace?.phase,savedVersion,dirty:!accessLost&&(dirty||!!fidelityLoss),canEdit:view.can_edit===true,editing:ownsEditor,...(hostRetiring&&!accessLost?{retiring:true}:{}),holder:view.holder?{kind:view.holder.kind,name:view.holder.display_name}:null,holderIsMe:!realtimeSheet&&view.mine,openProposals,recoveredDrafts:recoveries.length,version:savedVersion??openedVersion,...(conflictShown?{conflict:true}:{}),...(agentConflicts>0?{agentConflicts}:{}),...(offlineText?{offlineText}:{}),...(notKept?{notKept:true}:{}),...(noCopyText?{noCopy:true}:{}),...(offersRetry?{offersRetry}:{}),...(unretired?{unretired}:{}),...(resumingShown?{resuming:true}:{}),...(starting?{starting}:{}),...(takesKeys?{takesKeys}:{}),...(typingPaused?{typingPaused}:{}),...(accessCheck||offerWithdrawn?{accessAsked:true}:{}),...(calculationStatus?{calculation:calculationStatus}:{})})},[accessLost,takesKeys,typingPaused,calculationStatus,readVerified,connectionRetired,fidelityLoss,saveTrace?.phase,savedVersion,openedVersion,dirty,view.can_edit,ownsEditor,hostRetiring,view.holder,view.mine,realtimeSheet,openProposals,recoveries.length,conflictShown,agentConflicts,offlineText,notKept,noCopyText,offersRetry,unretired,resumingShown,starting,accessCheck,offerWithdrawn,browserUnsupported,error,largeOpen])
 React.useEffect(()=>{
  if(!enabled||!humanId||!workspaceId||!pageId)return
  setOpenedFile(undefined);setFidelityAsk(false);setFidelityLoss(null);setFidelityKept(false);setArrayFormulas(null);if(entrySheet.current!==identityKey){entrySheet.current=identityKey;setEntries(null);entryDates.current=datesTold()}fidelity.current={warnings:0,accepted:false};refusedSave.current=false;refusalHold.current={held:false,quietUntil:0};setRefusalAsk(false)
  setReadLost(undefined);setOfferWithdrawn(false);setAccessCheck(false);setStateScope(identityKey);setOpening(reopened);setReadVerified(false);setRetainedBuffer(false);setEditorLost(undefined);setAuthEnded(false);setView(vacant);setRecoveries([]);setComparison(undefined);setProposals([]);setQuota(undefined);setApplicationId(undefined);setExporting(false);setExportNote(undefined);setExportRefused(undefined);setPublishedVersion(undefined);setHistoryKey(0);setSheetHistoryOpen(false);setOpenedVersion(undefined);setSavedVersion(undefined);setDirty(false);setOwnsEditor(false);setError(undefined);setAppOff(undefined);setMismatch(undefined);setSaveTrace(undefined);setLocalKept(true);setLabel('Connecting…')
  setRealtimeDetail(undefined);setRealtimeRefused(undefined);setPresenceNotice(undefined);setConflictOpen(undefined);setCompareFailed(false);setOffline(undefined);setResuming(false);setNetworkDown(typeof navigator!=='undefined'&&navigator.onLine===false);restoreRequest.current=undefined
  setOpeningToEdit(false);setWordUnlocking(false);setTypingPaused(false);setBusy(true);setConnectionRetired(false);setClosedOffer(false);setHandoffRequest(undefined);setAgentNotice(undefined);setAgentChange(undefined);setSheetWaits(undefined);setAgentWorking(false);setAgentSaved(undefined);setTakeNotice(undefined);setUnwritten(undefined);setClickToType(false);setLegacySource(false);setBrowserUnsupported(false)
  const lifetime=new AbortController()
  // Replaced only by a fresh read admission after the server retires write (#4348).
  const started=earlyOpen?.take({workspaceId,pageId,chatId:realtimeChatId},lifetime.signal)
  setLineOffer(undefined);setLineUndo(undefined);setLineNote(undefined)
  let client=started?.client??createNativeDocumentClient({workspaceId,pageId,...(realtimeChatId?{chatId:realtimeChatId}:{}),...(lastClient.current?{previous:lastClient.current}:{})})
  lastClient.current=client;setShareAsk(undefined)
  let realtimeGeneration:string|undefined,realtimeReadOnly:SheetReadOnlyReason|undefined
  const presence=createNativeAgentPresence(SHEET_PRESENCE_OPERATION_LIMIT,readSheetPresence,SHEET_PRESENCE_WRITE_LINGER_MS)
  let presenceTimer:ReturnType<typeof setTimeout>|undefined
  const paintedPresence=new WeakMap<Runtime,string>()
  const motion=typeof matchMedia==='function'?matchMedia('(prefers-reduced-motion: reduce)'):undefined
  let sessionApplication:NativeDocumentSnapshot['applicationId']|undefined
  // metadataOnly: the frame is gone after a refused private read, and the lease
  // admission stays open only so an explicit read loss can still purge the draft.
  let lastWork:EditorWork|undefined
  let closed=false,metadataOnly=false,connectionLost=false,draftOffered=false,keptRecoveries=false,offerStale=false,frameWithdrawn=false,checkGeneration=0,metadataDelay=METADATA_RETRY_MS,metadataRetry:ReturnType<typeof setTimeout>|undefined
  // Bumped whenever private access stops being confirmed: a server comparison or
  // proposal list started before that may no longer reach the page.
  let privateEpoch=0
  // Where an agent's version changed the document, said once that version is on the screen. It can quote the
  // document, so whatever withdraws or questions read takes it away too.
  let agentChanges:CraftAgentVersionEvent[]=[],agentChangeFrom:string|undefined,agentChangeTimer:ReturnType<typeof setTimeout>|undefined,replaced:CraftAgentDocument|undefined
  // The version the note is about: it leaves as soon as the editor shows another one.
  let agentChangeOf:string|undefined
  const agentChangesTold=new Set<string>()
  const dropAgentChange=()=>{clearTimeout(agentChangeTimer);agentChangeOf=undefined;setAgentChange(undefined)}
  function versionOnScreen():string|undefined{
   const r=current
   if(!r||!r.ready||!live(r))return undefined
   return [r.version,r.ackedVersion,r.coordinator?.currentBase()].reduce((a,b)=>b!==undefined&&(a===undefined||BigInt(b)>BigInt(a))?b:a)
  }
  function noteAgentChange(event:CraftAgentVersionEvent){
   // A reloaded chat repeats old results: only a version newer than the first one shown here is news.
   if(agentChangeFrom===undefined||event.app!==sessionApplication||BigInt(event.version)<=BigInt(agentChangeFrom)||agentChangesTold.has(event.version))return
   agentChangesTold.add(event.version)
   // A late result about a version the editor has already passed: its place may be gone, and what is said now stays.
   const shown=versionOnScreen()
   if(shown!==undefined&&BigInt(event.version)<BigInt(shown))return
   agentChanges.push(event)
   dropAgentChange();showAgentChanges()
  }
  function showAgentChanges(){
   const version=versionOnScreen()
   if(version===undefined)return
   agentChangeFrom??=version
   if(agentChangeOf!==undefined&&agentChangeOf!==version)dropAgentChange()
   if(agentChanges.length===0||!readable||offerStale||concealed)return
   const due=agentChanges.filter(e=>BigInt(e.version)<=BigInt(version)).sort((a,b)=>BigInt(a.version)<BigInt(b.version)?-1:1),newest=due.at(-1)
   if(!newest)return
   agentChanges=agentChanges.filter(e=>!due.includes(e))
   const note=craftAgentChangeNote(newest,{version,...(current!.version===version?{bytes:current!.loadedBytes}:{})},replaced,due.length-1)
   dropAgentChange()
   if(!note)return
   agentChangeOf=version;setAgentChange(note);agentChangeTimer=setTimeout(dropAgentChange,AGENT_CHANGE_NOTE_MS)
  }
  // The generation this editor already gave back, so leaving never sends that release again.
  let releasedGeneration:string|undefined
  // A take-over of the person's own earlier session whose connection closed: its refusal is no error, it is
  // retried once that lease lapses. lapseTimer reads the lease again at that expiry, so Edit comes back then.
  let selfReopen:ReturnType<typeof setTimeout>|undefined,quietAcquire=false,askingAgain=false,reconnectTimer:ReturnType<typeof setTimeout>|undefined,lapseTimer:ReturnType<typeof setTimeout>|undefined,resumeTimer:ReturnType<typeof setTimeout>|undefined
  let resumeNow:(()=>void)|undefined,reconnectNow:(()=>void)|undefined
  // D3: a lost network keeps the read-only editor on screen (offlineHold) while the connection is retried;
  // lostDraft is what writing left in this browser, put back and saved once the connection is back.
  // The content stays on screen no longer than the detection bound after read was last confirmed: offline,
  // this browser cannot learn of a revocation (docs/specs/craft-native.md), so the bar stays and the content goes.
  // A2: while Compare resolves a conflict the editor could not take, the same conflict archived again is collected here.
  let resolvingMerge:NativeRecovery[]|undefined
  let offlineHold=false,lostDraft:LostDraft|undefined,offlineHide:ReturnType<typeof setTimeout>|undefined,lastReadAt=Date.now()
  // D14: this tab was editing when the network went, at this version: it edits again when back, if nothing changed.
  let editingAtLoss:string|undefined
  // Only a browser that says it has no network is a lost network; anything else (a refused authority, an
  // invalid reply, a server that stopped answering) still ends the connection as before.
  const networkLoss=()=>typeof navigator!=='undefined'&&navigator.onLine===false
  function endOfflineHold(){offlineHold=false;editingAtLoss=undefined;clearTimeout(offlineHide);offlineHide=undefined;setOffline(undefined)}
  const dropPrivateViews=()=>{privateEpoch++;dropAgentChange();setComparison(undefined);setProposals([])}
  // Authority invariants: readable gates every content action; authSuspended is
  // terminal for this scope. networkRetired blocks old admission work, while
  // readOpening admits only the monitored successor under its bounded epoch.
  // Runtime.blocked owns an uncaptured, inert buffer: never mount over it.
  let readable=false,authSuspended=false,readOpening=false,readMismatch=false,readerRefreshNeeded=false,readOpeningAbort:AbortController|undefined
  let leaseObservation=0
  let admissionEpoch=0,initializing=true,admissionDeadline:ReturnType<typeof setTimeout>|undefined,admissionEnds=0
  let restoreNext:{recovery:NativeRecovery;latest?:string}|undefined
  let dead=false,networkRetired=false,nativeFailed=false,sessionId='',current:Runtime|undefined,transition=false,viewNow=vacant,readerRefresh:{client:typeof client,done:Promise<void>}|undefined
  let privacyJournal:NativeDraftJournal|undefined,privacyRetirement:Promise<void>|undefined,readLossCheck:Promise<boolean>|undefined
  let offerCheck:AbortController|undefined,renewNow:()=>void=()=>{},renewRetry:ReturnType<typeof setTimeout>|undefined,readLimit:ReadLimit|undefined
  function endRenewal(){clearTimeout(renewRetry);renewRetry=undefined;readLimit?.stop()}
  // The frame taken off screen by a return, until a read asked after that return.
  let concealed:Runtime|undefined,outgoing:Runtime|undefined,accessNotice:ReturnType<typeof setTimeout>|undefined
  let reauthorize:ReturnType<typeof setInterval>|undefined,leaseWatch:ReturnType<typeof setInterval>|undefined,proposalWatch:ReturnType<typeof setInterval>|undefined,keptDraftWatch:ReturnType<typeof setInterval>|undefined
  // Every server confirmation of read, however it arrives, supersedes earlier proofs.
  const readLossAbort=new AbortController()
  let askingRestore=false,carriedOn=false
  const draftScope={human:humanId,workspace:workspaceId,page:pageId},
   // Counted from when the confirming request was sent, never from when its answer arrived.
   readConfirmed=(at=client.confirmedAt?.()??Date.now())=>{lastReadAt=laterConfirmation(lastReadAt,at);confirmNativeRead(draftScope);setInputLock(lock=>lock?.silent?{...lock,silent:false}:lock)}
  // While a return waits for its read, an older answer grants nothing and cancels nothing.
  function readAccess(value:boolean){if(value){lastReadAt=laterConfirmation(lastReadAt,client.confirmedAt?.()??Date.now());if(!offerStale){frameWithdrawn=false;readConfirmed();reveal()}}else{setUnwritten(undefined);dropOutgoing();dropAgentChange();clearTimeout(accessNotice);setAccessCheck(false);if(realtimeSheet){presence.clear();paintPresence()}}readable=value;setReadVerified(value)}
  // Asked right before anything of the document leaves for a file or a comparison, also after a wait: an answer held
  // up since before the computer slept arrives ahead of the watcher's next look.
  function mayGiveOut():boolean{
   readLimit?.check()
   if(readable&&!offerStale&&readLimitPassed(lastReadAt))checkOnReturn()
   return !closed&&!dead&&readable&&!offerStale&&!authSuspended&&!privacyRetirement&&!readLimitPassed(lastReadAt)
  }
  // While the access is only being asked about, what was read is kept, unseen, for the yes.
  const mayKeep=()=>mayGiveOut()||readable&&offerStale
  // A file that took long to prepare is not lost to a return to the tab meanwhile: it waits for the answer.
  async function clearedToGive(own:typeof client):Promise<boolean>{
   const until=Date.now()+NATIVE_REAUTHORIZE_DEADLINE_MS
   while(!mayGiveOut()){
    if(closed||dead||client!==own||!readable||authSuspended||privacyRetirement||Date.now()>=until)return false
    await new Promise(resolve=>setTimeout(resolve,100))
   }
   return client===own
  }
  // The editor being replaced stays in view, read-only, until the next one is open, drawn and its access confirmed.
  // It is private content like the current one: whatever withdraws or questions read takes it away at once.
  // Somebody is being let out of this document. A view that opens meanwhile, as after Stop editing, is shown but stays
  // locked: it would take the keyboard for the moment it is still there, and what is typed into it is lost untold.
  let leavesAsked=0,mayGo=false,viewLeft:Runtime|undefined,unlockSoon:ReturnType<typeof setTimeout>|undefined
  function unlockView(){
   const r=viewLeft
   if(!r||leavesAsked)return
   viewLeft=undefined
   // Whatever has locked it since unlocks it itself.
   if(live(r)&&r.nativeReadOnly&&!r.writable&&!r.retiring&&!r.coordinator&&!acquiring&&readable&&!networkRetired&&!authSuspended&&!offlineHold)resumeViewing(r)
  }
  function dropOutgoing(){const old=outgoing;outgoing=undefined;if(old)detach(old)}
  function withdrawOffer(value:boolean){if(value){dropOutgoing();dropAgentChange()}offerStale=value;setOfferWithdrawn(value)}
  // Opacity, not visibility: a hidden frame stops rendering (#5060). Neither inert nor
  // blur: both drop the engine's focus inside its frame, no call brings that back, and
  // inert does not even stop the keys. Nor read-only: that ends a cell being typed, and
  // the keyboard with it until a click. So the engine keeps taking input, and what it
  // takes stays out of the journal until the read answers: a loss of Edit keeps a capture
  // from before the return, a confirmed read lets the typing carry on.
  function conceal(r:Runtime){
   dropAgentChange()
   concealed=r;r.frame.style.opacity='0';r.frame.style.pointerEvents='none';r.frame.tabIndex=-1;r.frame.setAttribute('aria-hidden','true')
   r.coordinator?.hold()
   clearTimeout(accessNotice);accessNotice=setTimeout(()=>{if(concealed===r)setAccessCheck(true)},ACCESS_NOTICE_MS)
  }
  // The same for an editor about to be captured: it still has to answer.
  function unseen(r:Runtime){r.frame.style.visibility='';r.frame.style.opacity='0'}
  function reveal(){const r=concealed;concealed=undefined;clearTimeout(accessNotice);setAccessCheck(false);if(!r?.ready)return;r.frame.style.opacity='';r.frame.removeAttribute('aria-hidden');if(!r.frame.hasAttribute('inert')){r.frame.style.pointerEvents='';r.frame.removeAttribute('tabindex')}if(!r.proving)r.coordinator?.release();giveKeyboardBack(r)}
  function offerRecoveries(rows:NativeRecovery[]){keptRecoveries=rows.length>0;setRecoveries(rows)}
  // Signing out and losing read access never wait for the person to look at the editor again.
  const drawn=(frame:HTMLIFrameElement)=>closed||dead||authSuspended||privacyRetirement!==undefined||frameDrawn(frame)
  const live=(r:Runtime)=>!dead&&!lifetime.signal.aborted&&current===r&&!r.abort.signal.aborted
  function paintPresence(){
   clearTimeout(presenceTimer)
   const now=Date.now()
   const {entries,nextExpiry}=presence.active(now),writes:typeof entries=[]
   const r=current
   const canPaint=Boolean(r?.ready&&live(r)&&r.capabilities?.includes('presence-v1'))
   let notice:string|undefined,wrote=false
   // The cells of a write are said in words as well as marked in the grid, and win over a read. Without cells nothing is said.
   for(const item of entries){
    if(canPaint&&item.kind==='write'&&item.actor.ranges.length)writes.push(item)
    const cells=item.kind&&craftCellsPlace(item.actor.ranges,item.truncated)
    if(!cells)continue
    const who=nameOf(item.actor.label)??'The agent'
    if(item.kind==='write'){notice=`${who} is changing ${cells}…`;wrote=true}
    else if(!wrote)notice??=`${who} is reading ${cells}…`
   }
   if(r&&canPaint){
    const reducedMotion=motion?.matches??false
    // Read events and their expiry must not restart an active write highlight.
    const key=JSON.stringify([reducedMotion,writes])
    if(paintedPresence.get(r)!==key){
     r.port.setPresence?.(writes.map(item=>({...item.actor,ttlMs:item.expires-now})),reducedMotion,writes.some(item=>item.truncated))
     paintedPresence.set(r,key)
    }
   }
   if(!dead)setPresenceNotice(notice)
   if(nextExpiry!==Infinity)presenceTimer=setTimeout(paintPresence,Math.max(1,nextExpiry-now))
  }
  let streamedAgentVersion:string|undefined
  function deliverStreamedAgentVersion(){
   if(!streamedAgentVersion||agentHost.state().mode==='none')return
   agentQueue.push({pageId,version:streamedAgentVersion})
   streamedAgentVersion=undefined
  }
  function receivePresence(event:string,value:Record<string,unknown>){
   if(event==='presence_disconnected')presence.clear()
   else {
    const snapshot=event==='sheet_agent_presence_snapshot'
    if(!presence.update(snapshot?value.operations:[value],snapshot,Date.now()))return
    if(snapshot){
     const version=value.committed_version
     if(validNativeVersion(version)&&version!=='0'&&(!streamedAgentVersion||BigInt(version)>BigInt(streamedAgentVersion))){
      streamedAgentVersion=version
      deliverStreamedAgentVersion()
     }
    }
   }
   paintPresence()
  }
  let quietCatchUp:Runtime|undefined
  // Set while a newer version waits for the cell the person is typing in: refused saves are not their problem yet.
  let waitsForCell=false
  const display=(r:Runtime)=>{
   if(!live(r))return
   if(quietCatchUp===r&&r.phase?.phase==='draft'){if(waitsForCell){setLabel('Unsaved draft');setDirty(true);setSaveTrace({phase:'dirty',reason:undefined,mergeBlocked:false})}return}
   // A refusal that stands is what the person reads, also while it is tried again. Whoever waits for a save asks r.phase.
   const shown=r.phase?.standing?{...r.phase,phase:'draft' as const,reason:r.phase.standing}:r.phase
   const phase=shown?.phase
   setUncertain(phase==='uncertain')
   setHostBlocked(r.blocked)
   setDirty(shown?.dirty??false)
   const saved=phase==='saved'&&r.ackedVersion!==undefined&&r.writable&&!r.blocked
   setSavedVersion(saved?r.ackedVersion:undefined)
   if(saved&&r.format&&r.ackedVersion!==r.lineVersion)void refreshLineOffer(r)
   setQuotaFull(phase==='draft'&&shown?.reason==='quota')
   // Phase and reason only (never content): a stalled save is diagnosable from the page (#4852).
   // "unretired": the server committed exactly the editor's content, only the
   // local recovery copy could not be removed yet. It stays dirty (leave guard,
   // no native ACK) but is not called unsaved (#4870).
   setSaveTrace(phase?{phase,reason:shown?.reason,mergeBlocked:r.coordinator?.mergeBlocked(),...(shown?.retrying?{retrying:true}:{}),...(shown?.parts?{parts:shown.parts}:{}),...(r.phase?.refused?{refused:r.phase.refused}:{})}:undefined)
   setLabel(saved?'Saved':phase==='uncertain'?'Result not confirmed':phase==='saving'?(shown?.reason==='preparing'?`Preparing ${sessionApplication==='gridcraft'?'GridCraft':'WordCraft'}… saving when it is ready`:'Saving…'):r.blocked?'The draft stays in this editor':shown?.dirty?(phase==='draft'&&shown.reason==='unretired'?'Saved on the server · the local copy stays in this browser for now':phase==='draft'&&shown.reason==='storage'?'Unsaved draft · browser storage did not respond':'Unsaved draft'):r.writable?'Ready to edit':'Read-only')
   // Anything that waited for the person's work to be saved is handled now.
   deliverStreamedAgentVersion()
   agentQueue.settled()
   showAgentChanges()
   if(sessionApplication==='wordcraft'&&wordAgent.pending()&&!r.phase?.dirty&&r.phase?.phase!=='saving')void wordAgent.flush(lifetime.signal).then(outcome=>craftOutcome('wordcraft',outcome),()=>craftOutcome('wordcraft','reload_required'))
  }
  // An agent's saved version of this Sheet reaches the open editor (live): replayed when the editor is clean and the version
  // follows its own, opened as before when it only reads, and never over anything the person has not saved.
  const agentHost:AgentVersionHost={
   preferOperations:realtimeSheet,
   state:()=>{
    const r=current
    if(dead||!r||!r.ready||r.retiring&&!r.retirementFinished)return{mode:'none',clean:false}
    if(!r.writable&&!r.blocked)return{mode:'reader',clean:false,confirmedVersion:r.version}
    // A chat Sheet nobody has changed since it opened shows the version it was opened on, just as after a save.
    const confirmed=r.coordinator?.confirmedVersion()
    if(realtimeSheet&&!confirmed&&r.coordinator&&!r.blocked&&r.phase?.phase==='idle'&&!r.phase.dirty)return{mode:'writable',clean:true,confirmedVersion:r.coordinator.currentBase()}
    return{mode:'writable',clean:Boolean(confirmed)&&!r.blocked&&r.phase?.phase==='saved'&&!r.phase.dirty,confirmedVersion:confirmed}
   },
   targets:()=>{
    const r=current
    if(!r||!r.writable||r.blocked||!r.coordinator)return undefined
    return {port:r.port,save:r.coordinator,isCurrent:()=>live(r)&&r.writable&&!r.blocked,beginReplay:r.coordinator.beginReplay,replayed(result,version,adopted){
     if(!live(r))return
     r.savedRevision=result.savedRevision??result.revision
     r.revision=result.revision
     if(adopted){r.ackedVersion=version;display(r)}
    }}
   },
   refreshReader:()=>refreshReader(),
   replayReader:async(commands,version,signal)=>{
    // A refresh that is already running decides what the editor shows; replay only onto what it ends with.
    if(readerRefresh)await readerRefresh.done.catch(()=>{})
    const r=current
    if(dead||signal.aborted||!r||!r.ready||r.writable||r.blocked||transition||r.retiring&&!r.retirementFinished||BigInt(version)!==BigInt(r.version)+1n)return false
    try{
     const result=await r.port.execute(commands,r.revision===undefined?{}:{baseRevision:r.revision},signal)
     // Replaced meanwhile (a take-over, a refresh): that editor was read fresh, so there is nothing left to do here.
     if(!live(r))return true
     // The editor must still only read after the replay.
     if(await r.port.setReadOnly(true,r.abort.signal)!==true)return false
     r.revision=result.revision;r.version=version;r.nativeReadOnly=true
     return true
    }catch{return false}
   },
   notice:text=>{if(!dead)setAgentNotice(text)},
   // Concurrent editing: the versions saved since this editor's base are replayed over its state, the person's cells kept.
   rebase:async(event,signal)=>{
    const r=current
    // Not a writable Sheet here: today's path (unsaved work waits, a reader opens the version).
    if(dead||!r||!r.writable||r.blocked||!r.coordinator||sessionApplication!=='gridcraft')return{kind:'reload',reason:'operations_404'}
    const coordinator=r.coordinator
    if(realtimeSheet){
     if(event&&await takeStructure(event.version,signal))return{kind:'current'}
     if(!live(r)||!r.writable)return{kind:'reload',reason:'realtime_merge_unconfirmed'}
     // A refused merge is not shown before it is known whether the person changed anything at all.
     quietCatchUp=r
     try{
      if(event&&await coordinator.catchUp(event.version))return{kind:'current'}
      if(event&&live(r)&&r.writable&&nothingCaptured(r)&&await reopenUntouched(r))return{kind:'current'}
     }finally{quietCatchUp=undefined;if(live(r))display(r)}
     return{kind:'reload',reason:'realtime_merge_unconfirmed'}
    }
    const release=coordinator.beginReplay()
    if(!release)return{kind:'reload',reason:'save_unsettled'}
    try{return await rebaseOverLocal({base:coordinator.currentBase(),enginePin:r.enginePin,replay:GRIDCRAFT_REPLAY,savedRevision:r.savedRevision,sameBuild:sameEngineBuild(r.editorBuild,r.engineBuild),label:'Agent: change',signal,
     operations:async(from,s)=>{let res:Response;try{res=await apiFetch(`/api/v1/pages/${encodeURIComponent('@'+pageId)}/craft/document/operations?${new URLSearchParams({workspace_id:workspaceId,from})}`,{signal:s,cache:'no-store',redirect:'error'})}catch(error){if(s.aborted)throw error;return{status:0,body:null}}return{status:res.status,body:await res.json().catch(()=>null)}},
     // The saved version a replay over unsaved work reports is the base of the next one.
     execute:(commands,options,s)=>r.port.execute(commands,options,s).then(result=>{if(result.savedRevision&&live(r))r.savedRevision=result.savedRevision;return result}),
     rebaseBase:(version,hash)=>live(r)&&coordinator.rebaseBase(version,hash)})}
    finally{release()}
   },
   retryMoved:()=>{const r=current;if(r&&live(r))r.coordinator?.retryMoved()},
   rebased:(_event,outcome)=>{
    if(realtimeSheet)return
    // Keep mine moves this editor's save base to the head, as it is, while the same editor is open.
    const r=current;keepMine.current=r&&r.coordinator?(version,hash)=>{agentChanges=[];agentChangeFrom=version;dropAgentChange();/* their change is not shown here */return live(r)&&r.coordinator!.rebaseBase(version,hash,{keepLocal:true})}:undefined
    if(!dead)setRebaseNote(outcome.kind==='current'||outcome.kind==='reload'||outcome.kind==='rebased'&&outcome.conflicts.length===0?undefined:outcome)},
   working:on=>{if(!dead){setAgentWorking(on);if(!on)showAgentChanges()}},
   baseRevision:()=>current?.savedRevision??current?.revision,
  }
  const agentQueue=createAgentVersionQueue(agentHost),pace=createAgentVersionPace()
  // A Craft agent tool's version (event.craft) goes to its app's CraftAgentEditorTarget; every other
  // version, and an app without a target here, keeps the path above. One subscription, dispatched per app:
  // GridCraft's target (lib/mooring/craft-agent-grid.ts) joins craftTargets the same way.
  // Word (lease hand-off): the agent writes only while it holds the lease, so a reading editor opens its
  // version, and one with unsaved work keeps it until the person's save (lib/mooring/craft-agent-word.ts).
  const wordAgent=createWordCraftAgentTarget({pageId,
   state:()=>{const r=current;return{shownVersion:agentHost.state().confirmedVersion??r?.version,dirty:Boolean(r?.phase?.dirty),saving:r?.phase?.phase==='saving'}},
   openVersion:async version=>{
    if(dead||!current||current.writable||current.blocked)return false
    // A refresh already on its way may have read the version before this one, and a take-over reads the newest itself.
    for(let attempt=0;attempt<3;attempt++){
     await refreshReader()
     while(!dead&&(transition||acquiring))await new Promise(resolve=>setTimeout(resolve,100))
     if(dead||!current)return false
     if(BigInt(current.version)>=BigInt(version))return true
     if(current.writable||current.blocked)return false
    }
    return false
   }})
  // GridCraft (adopt_bytes): an agent's structural version (a chart, a column width) is taken by the open
  // writable editor as its saved base with the person's unsaved cells on top (lib/mooring/craft-agent-grid.ts).
  // Anything it cannot take safely goes the Sheet path above (replay, or the person chooses), never a loss.
  let adoptedOverWork=false
  const gridAgent=createGridCraftAgentTarget({pageId,
   savedVersion:()=>{const r=current;return r&&live(r)&&r.writable&&!r.blocked&&r.coordinator?r.coordinator.currentBase():undefined},
   // The kept draft (r.capture) says nothing about a save: a copy is made with none under way.
   saving:()=>current?.coordinator?.saveUnsettled()??false,
   readVersion:async(version,hash,signal)=>{
    const document=await client.version(version,signal)
    if(hash!==undefined&&`sha256:${await digest(document.bytes)}`!==hash)throw Error('native_version_hash')
    return document.bytes
   },
   adoptVersion:async(version,bytes,signal)=>{
    const r=current
    const answered=await r?.coordinator?.copySettled()
    // A save may have begun meanwhile: its answer belongs to the version before.
    if(dead||!r||!live(r)||!r.writable||r.blocked||!r.port.adoptVersion||r.coordinator?.saveUnsettled())throw Error('native_adopt_version_unavailable')
    // An editor still busy with the dropped export answers after it; the usual deadline would close it. By size, as the export's own.
    const done=await r.port.adoptVersion(version,bytes,signal,answered===false?nativeOpenBudget(bytes.byteLength,'file').totalMs:undefined)
    adoptedOverWork=done.dirty
    if(!done.dirty&&live(r))r.revision=done.revision
    return done
   },
   // Cell versions keep the Sheet replay path (the dispatch below sends them there).
   catchUp:async()=>'reload_required',
   adopted:(version,savedRevision,hash)=>{
    const r=current
    if(!r||!live(r))return
    r.savedRevision=savedRevision
    // Nothing of the person's on top: the editor holds exactly that version, so there is nothing to save.
    if(hash&&(adoptedOverWork||!r.coordinator?.adoptVersion(version,hash)))r.coordinator?.rebaseBase(version,hash,{keepLocal:true})
    // A structural edit can arrive while the save phase is idle. Publish
    // the adopted base even when no local save changes the phase.
    r.ackedVersion=version;setOpenedVersion(version);setHistoryKey(n=>n+1);display(r)
   }})
  const craftTargets:Partial<Record<string,CraftAgentEditorTarget>>={wordcraft:wordAgent,gridcraft:gridAgent}
  const craftOutcome=(app:string,outcome:CraftAgentAdoptOutcome)=>{
   if(dead||outcome==='ignored')return
   if(app==='gridcraft'){if(outcome==='adopted')setAgentNotice(adoptedOverWork?GRID_AGENT_ADOPTED:undefined);return}
   setAgentNotice(outcome==='deferred'?WORD_AGENT_WAITING:outcome==='reload_required'?WORD_AGENT_RELOAD:undefined)
  }
  // Agent versions this page was told about, with what a Craft tool changed.
  const told=new Map<string,CraftAgentVersionEvent|undefined>()
  // A new sheet, a chart or a column width cannot be merged cell by cell: the server refuses such a save, and the
  // refusal would leave an editor nobody touched with an unsaved draft. The next version is taken in place when the
  // editor can; otherwise an editor without the person's own changes opens the newest one. false: no such change is
  // known, or the person's work is in the way and nothing was moved.
  async function takeStructure(version:string,signal:AbortSignal):Promise<boolean>{
   const settleBy=Date.now()+STRUCTURE_SETTLE_MS
   while(!dead&&!signal.aborted&&(transition||acquiring||current?.phase?.phase==='saving')&&Date.now()<settleBy)await new Promise(resolve=>setTimeout(resolve,100))
   for(const until=Date.now()+VERSION_KIND_MS;!dead&&!signal.aborted&&!told.has(version)&&Date.now()<until;)await new Promise(resolve=>setTimeout(resolve,50))
   const r=current
   if(dead||signal.aborted||!r||!live(r)||!r.writable||r.blocked||!r.coordinator)return false
   const base=r.coordinator.currentBase()
   if(BigInt(base)>=BigInt(version))return true
   // `reload`: a whole workbook changed in one call; nothing takes it in place, so the version opens anew.
   if(![...told].some(([v,craft])=>(craft?.mode==='adopt_bytes'||craft?.mode==='reload')&&BigInt(v)>BigInt(base)))return false
   const next=told.get(String(BigInt(base)+1n))
   if(next?.mode==='adopt_bytes'){
    const outcome=await gridAgent.take(next,signal)
    craftOutcome('gridcraft',outcome)
    if(live(r)&&r.coordinator&&BigInt(r.coordinator.currentBase())>=BigInt(version))return true
   }
   if(await reopenUntouched(r))return true
   const outcome=await carryCells(r,signal)
   return outcome==='untouched'?reopenUntouched(r):outcome
  }
  // Whether a cell is being typed in. The editor refuses a write to a sheet that does not exist in any case, and
  // before that it says that it is busy. undefined: it answered something else.
  async function cellOpen(r:Runtime):Promise<boolean|undefined>{
   if(r.savedRevision===undefined)return undefined
   try{await r.port.execute([{command:'cell.set',params:{cell:`'${randomUUIDv4().slice(0,30)}'!A1`,input:''}}],{baseRevision:r.savedRevision,keep:'human',label:'Agent'},r.abort.signal);return undefined}
   catch(error){const code=error instanceof Error?error.message:'';return code==='busy'?true:code==='not_replayable'?false:undefined}
  }
  // The open editor for putBack: it types cells in as the person's own change, and says what they hold afterwards.
  const valuesOf=(r:Runtime,cells:ConflictCell[])=>({
   execute:(batch:NativeExecuteCommand[])=>r.port.execute(batch,{asEdit:true},r.abort.signal),
   read:async()=>{
    const now=await r.port.snapshot(r.abort.signal)
    if(now.captureId&&live(r))r.port.saveFailed(now.captureId,'This capture is no longer needed.')
    return readConflictCells(now.bytes,cells)
   },
  })
  // What the editor holds is on the server or in this browser.
  const revisionOrder=(revision:string)=>{const at=revision.slice(revision.lastIndexOf(':')+1);return /^\d+$/.test(at)?BigInt(at):-1n}
  // `since`: the revision that has to be in it; a copy from before that one proves nothing.
  const workKept=(r:Runtime,since=r.revision)=>!r.phase?.dirty||!!r.capture&&!r.capture.incomplete&&since!==undefined&&(r.capture.editorRevision===since||revisionOrder(since)>=0n&&revisionOrder(r.capture.editorRevision)>=revisionOrder(since))
  // Types values into an editor whose input is stopped. Nothing is saved or kept from the first one until all of them
  // are proven, or what was there before is: an access check on its way neither ends this hold nor is ended by it.
  // Unproven, the hold stays and the editor closes, so the wrong value goes nowhere.
  async function putProven(r:Runtime,rows:ConflictRow[],copyKept:boolean):Promise<'done'|'changed'|'refused'>{
   await r.coordinator?.captureLocal()
   // A save or an agent's change under way may still move the editor when its answer comes.
   const quiet=()=>{
    if(!r.coordinator||r.phase?.phase==='saving'||r.phase?.phase==='uncertain'||!workKept(r))return false
    if(concealed===r)return true
    const free=r.coordinator.beginReplay();free?.()
    return free!==undefined
   }
   for(const until=Date.now()+PUT_BACK_WAIT_MS;live(r)&&!quiet()&&Date.now()<until;)await new Promise(resolve=>setTimeout(resolve,100))
   if(!live(r)||!r.writable||r.blocked||!r.coordinator||!quiet())return 'refused'
   r.proving=true;r.coordinator.hold()
   try{
    const put=await putBack(rows,valuesOf(r,rows))
    letSave(r)
    return put
   }catch(error){
    if(!(error instanceof SheetValuesUnproven)){letSave(r);throw error}
    if(live(r))stop(`The Sheet could not take your values, so it was closed and they were not saved.${copyKept?' Your copy is still kept.':''} Reload the page to open it again.`)
    throw error
   }
  }
  function letSave(r:Runtime){r.proving=false;if(concealed!==r)r.coordinator?.release()}
  // Edit was lost while something else had the editor.
  function retireLost(r:Runtime){r.mayHold||=mayLoseInput();r.writable=false;freezeInput(r);queueMicrotask(()=>{if(live(r))void retireWrite(r).catch(()=>stop('Writing was stopped; editor access was not confirmed.'))})}
  // The person's unsaved cells kept while the editor moves to a version it cannot take in place, until they are back.
  let carrying:{draft:NativeDraft;rows:NativeRecovery[]}|undefined
  // Opens the newest version and types the person's unsaved cells in again, when every one of them can be and nobody
  // else changed it. A cell being typed in is waited for; until then nothing moves. false: nothing was moved;
  // 'untouched': nor is there anything of the person's in the editor.
  async function carryCells(r:Runtime,signal:AbortSignal):Promise<boolean|'untouched'>{
   const own=client,focused=document.activeElement===r.frame
   const usable=()=>!dead&&!signal.aborted&&client===own&&live(r)&&r.writable&&!r.blocked&&!r.retiring&&!!r.coordinator&&readable&&!offerStale&&!refusedSave.current
   const pause=(ms:number)=>new Promise(resolve=>setTimeout(resolve,ms))
   const known=async(base:string,head:string)=>{for(const until=Date.now()+CARRY_TOLD_MS;!addressesKept(told,base,head)&&Date.now()<until&&!dead&&!signal.aborted;)await pause(100);return addressesKept(told,base,head)}
   let left=false,frozen=false,kept:NativeRecovery[]=[]
   quietCatchUp=r
   try{
    for(let waiting=false;;){
     if(!usable()||r.phase?.phase==='uncertain')return false
     if(!transition&&!acquiring&&r.phase?.phase!=='saving'){
      const open=await cellOpen(r)
      if(!usable()||open===undefined)return false
      if(!open&&!transition&&!acquiring){
       // Input stops first: a key pressed since the question opens a cell again.
       transition=true;frozen=true;freezeInput(r)
       if(await cellOpen(r)===false)break
       transition=false;frozen=false;if(live(r))resumeViewing(r)
      }else if(!waiting){waiting=waitsForCell=true;setAgentWorking(false);setSheetWaits([...told.values()].some(craft=>craft&&addsSheet(craft)&&BigInt(craft.version)>BigInt(r.version))?SHEET_WAITS_FOR_CELL:VERSION_WAITS_FOR_CELL)}
     }
     await pause(CARRY_ASK_MS)
    }
    if(!usable())return false
    await r.coordinator!.captureLocal()
    // The person left the cell as it was: there is nothing to carry.
    if(live(r)&&(r.capture?nothingCaptured(r):!r.phase?.dirty))return 'untouched'
    const draft=r.capture,cells=changedCells(draft?.touched)
    if(!usable()||!draft||draft.incomplete||!cells)return false
    const base=draft.baseVersion,head=await own.read(lifetime.signal),before=await own.version(base,lifetime.signal)
    if(!usable()||r.capture!==draft||!await known(base,head.version)||!carryRows(cells,{mine:draft.bytes,base:before.bytes,head:head.bytes}))return false
    // The kept copy is the last word of the editor, not one from before the person's last key.
    const held=await r.port.snapshot(r.abort.signal)
    if(held.captureId&&live(r))r.port.saveFailed(held.captureId,`The ${nounNow.current} moves to a newer version.`)
    if(!usable()||r.capture!==draft||held.editorRevision!==draft.editorRevision)return false
    if(await r.port.setReadOnly(true,r.abort.signal)!==true||!live(r))return false
    left=true;r.nativeReadOnly=true;r.writable=false;setOwnsEditor(false)
    const carry=carrying={draft,rows:[]}
    await r.coordinator?.close();r.coordinator=undefined;r.journal=undefined
    await reopenRealtimeAfterMutation();pace.opened()
    kept=carry.rows
    const next=current
    if(!next||!live(next)||!next.writable||!next.coordinator||!next.loadedBytes)throw Error('carry_unconfirmed')
    // The version that opened may be newer than the one looked at above.
    const rows=await known(base,next.version)?carryRows(cells,{mine:draft.bytes,base:before.bytes,head:next.loadedBytes}):undefined
    if(!rows||!live(next)||!next.writable)throw Error('carry_changed')
    freezeInput(next)
    const put=await putProven(next,rows,kept.length>0).finally(()=>{if(live(next)&&next.writable)resumeViewing(next)})
    if(put!=='done'||!live(next))throw Error('carry_incomplete')
    // The kept copy goes once this editor holds the same work itself, saved or as its own draft.
    const journal=next.journal,coordinator=next.coordinator,copies=kept,since=next.revision;kept=[]
    void (async()=>{
     let asked=true
     try{await coordinator.save()}catch{asked=false}
     for(const until=Date.now()+PUT_BACK_WAIT_MS;asked&&live(next)&&next.phase?.phase==='saving'&&!workKept(next,since)&&Date.now()<until;)await pause(100)
     if(!live(next))return
     if(asked&&workKept(next,since))for(const row of copies)void journal?.discardRecovered(row).catch(()=>{})
     else offerRecoveries(copies)
    })()
    return true
   }catch(error){
    if(error instanceof SheetValuesUnproven)return true
    if(left&&!dead&&client===own&&!current?.writable)void retireConnection('Connection lost. The write is not confirmed.',networkLoss()).catch(()=>stop('Editor access was not confirmed.'))
    return left
   }finally{
    carrying=undefined;waitsForCell=false;if(!dead)setSheetWaits(undefined)
    if(quietCatchUp===r)quietCatchUp=undefined
    // Not all of it came back: the person's copy is offered as any other draft kept in this browser.
    if(kept.length&&!dead&&client===own)offerRecoveries(kept)
    if(frozen){
     transition=false
     if(!dead){
      // Nothing moved: the save says what the person has to decide, as without this attempt.
      if(!left&&live(r)){resumeViewing(r);if(r.phase?.dirty)void r.coordinator?.save().catch(()=>{})}else setBusy(false)
      const now=current
      if(now&&now!==r&&live(now)&&now.writable&&now.phase?.phase==='read-only')retireLost(now)
      if(focused&&now?.ready&&!now.frame.hasAttribute('inert')&&(document.activeElement===mount.current||document.activeElement===document.body))now.frame.focus({preventScroll:true})
     }
    }
    if(live(r))display(r)
   }
  }
  // What the editor itself said it had changed when it was last captured: nothing.
  const nothingCaptured=(r:Runtime)=>!r.capture?.incomplete&&Array.isArray(r.capture?.touched)&&r.capture.touched.length===0
  // Opens the newest version in place of an editor that holds nothing of the person's. The editor itself is asked,
  // with its input stopped: a cell still being typed counts as a change, a look at another sheet does not.
  async function reopenUntouched(r:Runtime):Promise<boolean>{
   if(pace.recent())await pace.settled(lifetime.signal)
   if(dead||transition||acquiring||!live(r)||!r.writable||r.blocked||r.retiring||r.capture&&!nothingCaptured(r)||r.phase?.phase==='saving'||r.phase?.phase==='uncertain'||!readable||offerStale)return false
   // Stopping the input would take the keyboard from a person who is typing.
   if(await cellOpen(r)===true||transition||acquiring||!live(r)||!r.writable)return false
   const own=client,focused=document.activeElement===r.frame
   // Nothing was reported since the editor opened or last saved, and the capture below is still that same revision.
   const clean=!r.phase?.dirty&&!r.capture,revision=r.revision??r.savedRevision
   let left=false
   transition=true
   try{
    freezeInput(r)
    const held=await r.port.snapshot(r.abort.signal)
    if(held.captureId&&live(r))r.port.saveFailed(held.captureId,`The ${nounNow.current} moves to a newer version.`)
    if(!live(r)||!r.writable||r.blocked||r.capture&&!nothingCaptured(r))return false
    if(!(Array.isArray(held.touched)?held.touched.length===0:clean&&held.editorRevision===revision))return false
    if(await r.port.setReadOnly(true,r.abort.signal)!==true)throw Error('native_read_only_unconfirmed')
    if(!live(r))return false
    left=true;r.nativeReadOnly=true;r.writable=false;setOwnsEditor(false)
    // A copy kept for the refused merge holds none of the person's work: it is not offered as a draft.
    const copy=r.capture
    if(copy){await r.journal?.confirm({...copy});r.capture=undefined}
    await r.coordinator?.close();r.coordinator=undefined;r.journal=undefined
    await reopenRealtimeAfterMutation();pace.opened()
    return true
   }catch{
    if(left&&!dead&&client===own)void retireConnection('Connection lost. The write is not confirmed.',networkLoss()).catch(()=>stop('Editor access was not confirmed.'))
    return left
   }finally{
    transition=false
    if(!dead){
     if(!left&&live(r))resumeViewing(r);else setBusy(false)
     // The keyboard stays with the Sheet, unless the person moved it elsewhere meanwhile.
     const now=current
     if(focused&&now?.ready&&!now.frame.hasAttribute('inert')&&(document.activeElement===mount.current||document.activeElement===document.body))now.frame.focus({preventScroll:true})
    }
   }
  }
  let taking=0
  const unsubscribeAgent=subscribeAgentVersions(pageId,event=>{
   if(event.craft)noteAgentChange(event.craft)
   pace.saved();setAgentSaved(event.craft&&craftActivitySaved(event.craft))
   const craft=event.craft
   if(realtimeSheet){told.set(event.version,craft);if(told.size>64)told.delete(told.keys().next().value!)}
   const target=craft&&craft.app===sessionApplication?craftTargets[craft.app]:undefined
   // GridCraft adopts only a structural version in a writable editor; a cell version, or a reader, keeps the Sheet path.
   if(!target||!craft||craft.app==='gridcraft'&&(craft.mode!=='adopt_bytes'||!current?.writable)){agentQueue.push(event);return}
   taking++;agentHost.working?.(true)
   void target.take(craft,lifetime.signal).then(outcome=>{
    // A structural version the editor could not adopt: the Sheet path decides (it never drops the person's work).
    if(craft.app==='gridcraft'&&outcome==='reload_required'){agentQueue.push(event);return}
    craftOutcome(craft.app,outcome)
   },()=>craft.app==='gridcraft'?agentQueue.push(event):craftOutcome(craft.app,'reload_required')).finally(()=>{if(--taking===0)agentHost.working?.(false)})
  })
  // Word (KONTRAKT 7a): an agent waits for the lease this editor holds. Nothing unsaved: it is given back at
  // once (the same release as Stop editing). Unsaved work or a save in flight: the person is asked, and
  // Save and hand over saves first, then releases; Keep editing lets the agent's wait run out.
  const unsubscribeLeaseWanted=subscribeCraftAgentLeaseWanted(pageId,request=>{
   const r=current
   if(dead||sessionApplication!=='wordcraft'||!r||!r.writable||r.blocked||!owns(viewNow,r.generation))return
   const answer=decideCraftAgentLeaseWanted(request,{generation:r.generation,dirty:Boolean(r.phase?.dirty),saving:r.phase?.phase==='saving'})
   if(answer==='stale')return
   if(answer==='release'){control.current('release',{generation:r.generation});return}
   setLeaseWanted(request)
   // Only for the server's log: why the agent does not get the lease.
   void client.leaseAction('renew',{generation:r.generation,agent_answer:r.phase?.dirty?'unsaved':'saving'},lifetime.signal).catch(()=>{})
  })
  // Undo of an agent's change from the chat card runs here: the server needs this editor's session and lease.
  // A creation custody whose release did not go: released here, exactly that session and generation.
  const leftCustody=takeUnreleasedCreation(pageId)
  if(leftCustody)void apiFetch(`/api/v1/pages/${encodeURIComponent('@'+pageId)}/craft/lease/release?${new URLSearchParams({workspace_id:workspaceId})}`,{method:'POST',redirect:'error',skipRefresh:true,headers:{'Content-Type':'application/json','X-Craft-Session':leftCustody.token},body:JSON.stringify({generation:leftCustody.generation})}).catch(()=>{})
  const unregisterUndo=registerSheetUndo(pageId,async operationId=>{
   const r=current,view=viewNow
   // Only under the lease this editor holds and writes with: the server checks it again.
   if(dead||!r||!live(r)||!r.writable||r.blocked||!holds(view,r.generation)||!view.generation)return 'not_editing'
   return client.undo(operationId,view.generation,lifetime.signal)
  })
  stopAgent.current=()=>{void(async()=>{
   if(dead||networkRetired||transition||viewNow.can_edit!==true||viewNow.holder?.kind!=='agent'||viewNow.can_stop_agent!==true)return
   transition=true;setBusy(true);setError(undefined)
   try{
    const query=new URLSearchParams({workspace_id:workspaceId})
    const response=await apiFetch(`/api/v1/pages/${encodeURIComponent('@'+pageId)}/craft/tasks/cancel?${query}`,{method:'POST',cache:'no-store',redirect:'error',skipRefresh:true,signal:lifetime.signal,headers:{'Content-Type':'application/json'},body:'{}'})
    const result:unknown=await response.json()
    if(!response.ok||!object(result)||typeof result.stop_pending!=='boolean')throw Error('native_agent_stop_unconfirmed')
    if(dead||lifetime.signal.aborted)return
    setLabel(result.stop_pending?'Agent writing stopped · checking that the run ended':'Agent stopped')
    transition=false
    await observeLease(await currentLease(client,lifetime.signal));await followVersions()
   }catch{if(!dead&&!lifetime.signal.aborted)setError('Stopping the agent was not confirmed. The server is checking the editing state.')}
   finally{transition=false;if(!dead)setBusy(false)}
  })()}
  // Only the focus of the editor itself moves to the page: somebody in another field goes on typing there.
  function freezeInput(r:Runtime){const at=document.activeElement,ours=at===r.frame||(!at||at===document.body)&&!(leavingView&&personLeft);if(r.writable&&at===r.frame)keyboardOwed.current=identityKey;r.frame.setAttribute('inert','');r.frame.tabIndex=-1;r.frame.style.pointerEvents='none';r.frame.blur();if(ours)mount.current?.focus();setBusy(true)}
  function resumeViewing(r:Runtime){if(r.inputPaused){setBusy(false);return}if(live(r)&&!(refusalHold.current.held&&r.writable)&&(r.nativeReadOnly||!r.blocked)){r.frame.removeAttribute('inert');if(concealed!==r){r.frame.removeAttribute('tabindex');r.frame.style.pointerEvents=''}}setBusy(false);giveKeyboardBack(r)}
  /** A Sheet that agreed to leave would take keys it can neither enter nor tell of, while another document still holds
   *  the leaving. So it stays locked, and says so, from here until it opens again or is given back to look at. */
  function pauseInput(r:Runtime){r.inputPaused=true;sayPaused(r)}
  /** A save that locks the editor can take long: said from the first moment, and a key typed meanwhile is told of. */
  function sayPaused(r:Runtime){r.paused=true;setTypingPaused(true)}
  const atLockOf=(r:Runtime)=>({unsaved:r.work!==undefined&&unsavedWork(r.work),edits:r.work?.edits??0})
  /** Nothing typed gets in from here on, for this reason, until the page finds that the lock is over. */
  function lockInput(reason:InputLock['reason'],r:Runtime){
   r.atLock??=atLockOf(r)
   if(lockedInput.current?.scope!==identityKey)lockedInput.current={scope:identityKey}
   setInputLock(lock=>({scope:identityKey,reason,kept:lock?.scope===identityKey&&lock.kept}))
  }
  const inputLocked=()=>lockedInput.current?.scope===identityKey
  const lockNow=(change:Partial<InputLock>)=>setInputLock(lock=>lock?.scope===identityKey?{...lock,...change}:lock)
  /** Only a copy that this browser confirmed, and that holds everything typed until the lock. A copy is made of an
   *  unchanged document too, so there has to have been a change. */
  function lockKept(r:Runtime){if(r.atLock&&(r.atLock.unsaved||(r.work?.edits??0)>r.atLock.edits)&&r.capture&&r.frozenRevision!==undefined&&r.frozenRevision===r.capture.editorRevision)lockNow({kept:true})}
  let savingFor:Runtime|undefined
  function endSaving(){const r=savingFor;savingFor=undefined;if(r)endPause(r)}
  function endPause(r:Runtime){
   if(r.paused){r.paused=false;setTypingPaused(false);if(r.lostPaused){r.lostPaused=false;setTakeNotice('dropped')}}
   if(!r.inputPaused)return
   r.inputPaused=false
   if(r.heldLost){r.heldLost=false;setTakeNotice('dropped')}
   // Only one confirmed to be read-only: the others stay locked, and the bar says why.
   if(live(r)&&!r.blocked&&r.nativeReadOnly)resumeViewing(r)
  }
  // Only this page stops passing input on. The editor stays as it is, its undo steps too, and the lease with it.
  function holdRefused(r:Runtime){
   refusalHold.current={held:true,quietUntil:0}
   r.frame.setAttribute('inert','');r.frame.tabIndex=-1;r.frame.style.pointerEvents='none';r.frame.blur();setRefusalAsk(true)
  }
  function endRefusedHold(r:Runtime|undefined,quietUntil:number){
   const held=refusalHold.current.held
   refusalHold.current={held:false,quietUntil};setRefusalAsk(false)
   if(held&&r&&live(r)&&r.writable&&!transition)resumeViewing(r)
  }
  goBackToUndo.current=()=>{const r=current;endRefusedHold(r,Date.now()+REFUSED_UNDO_MS);if(r&&live(r)&&r.writable&&!transition)r.frame.focus()}
  function detach(r:Runtime){r.abort.abort();r.port.close();if(r===current)setClickToType(false);r.frame.remove()}
  // Once anything on the page takes the focus from the frame, the browser drops the focus inside it as well, and giving
  // the frame its focus back does not bring that back: every key is lost until the person clicks in the document. The
  // focus still stays in the frame, so that those keys start nothing on the page. A click into the frame moves the focus
  // without a focusin on it, so this hears only the focus that came from the page.
  const keysLost=new WeakSet<HTMLIFrameElement>()
  let frameLeftAt=-Infinity
  const frameLeft=(event:FocusEvent)=>{const frame=current?.frame;if(!frame||event.target!==frame)return;frameLeftAt=Date.now();keysLost.add(frame);setClickToType(false)}
  const keysNeedClick=(event:FocusEvent)=>{const r=current;if(r&&event.target===r.frame&&keysLost.has(r.frame)&&live(r)&&r.writable)setClickToType(true)}
  document.addEventListener('focusout',frameLeft);document.addEventListener('focusin',keysNeedClick)
  // An editor this page locked or replaced by itself (a lost network, a reopening) gets the focus back once it can be
  // written in again: only when it had it, and nobody went elsewhere meanwhile. An older
  // Word takes no keys from a focus the page gave it, so there the person is told to click. The place in the document is
  // not restored: the editors' protocol does not tell it.
  // Who asked for editing gets the keyboard in the text as well, where the editor takes it from the page.
  // Going elsewhere ends that, also when the focus falls back to the page, until the person is in the document again.
  let editAsked=false,keyboardOffered=false,personLeft=false
  // Since Restore was pressed: the person chose another document, or only pressed somewhere else on the page.
  let restoreLeft=false,pressedAway=false
  // What waits is given up with its retries, and the copy stays to be offered again. What runs ends as soon as it can.
  leaveRestore.current=()=>{
   restoreLeft=true;restoreNext=undefined;keyboardOffered=false;personLeft=true;keyboardWait?.abort()
   if(!restoreRequest.current?.asked||acquiring||transition)return
   restoreRequest.current=undefined;clearTimeout(reconnectTimer);reconnectTimer=undefined;reconnectNow=undefined
   setAttemptState('');setTakeNotice(undefined);setResuming(false)
  }
  function giveKeyboardBack(r:Runtime){
   if(keyboardOwed.current!==identityKey&&!keyboardOffered||!live(r)||!r.ready||!r.writable||concealed===r||r.frame.hasAttribute('inert'))return
   const had=keyboardOwed.current===identityKey
   keyboardOwed.current=undefined;keyboardOffered=false
   if(document.activeElement!==mount.current&&document.activeElement!==document.body)return
   // Who only pressed Edit is told to click right away, not after a key was lost.
   if(!had&&!takesKeyboard(r.editorBundle))unproven.add(r.frame)
   if(unproven.has(r.frame)){setClickToType(true);return}
   if(!takesKeyboard(r.editorBundle))keysLost.add(r.frame)
   else keysLost.delete(r.frame)
   r.frame.focus({preventScroll:true})
  }
  /** The focus of the frame is not enough: Word drops the keys that come before its own text input has it. So the bar goes
   *  on saying that the editor opens until Word, unlocked and focused, answers that the next key is typed. Without that
   *  answer the bar stops waiting and the keyboard stays in the document. Only a Word that refuses gives it back to the page,
   *  and the person is told to click. */
  const unproven=new WeakSet<HTMLIFrameElement>()
  // Only the person going into the editor, by a click or by Tab, ends that: the page never gives this one the focus.
  const entered=()=>{const frame=current?.frame;if(frame&&document.activeElement===frame&&unproven.delete(frame))setClickToType(false)}
  window.addEventListener('blur',entered)
  // A locked Word stays in sight and can be scrolled, but it does not tell of keys: the page keeps the keyboard.
  const enteredLocked=()=>{
   const r=current
   if(sessionApplication!=='wordcraft'||!inputLocked()||!r||r.writable||document.activeElement!==r.frame)return
   keyboardOwed.current=identityKey
   setTimeout(()=>{if(inputLocked()&&current===r&&!r.writable&&document.activeElement===r.frame)mount.current?.focus({preventScroll:true})},0)
  }
  window.addEventListener('blur',enteredLocked)
  let keyboardWait:AbortController|undefined
  const asksForKeyboard=(r:Runtime)=>takesKeyboard(r.editorBundle)&&concealed!==r&&document.activeElement===r.frame
  async function keyboardTaken(r:Runtime){
   const wait=keyboardWait=new AbortController(),over=()=>{if(keyboardWait===wait)keyboardWait=undefined}
   stretchAdmissionDeadline(KEYBOARD_ANSWER_MS+10000);setBusy(true)
   const answer=r.port.confirmKeyboard?.(wait.signal,KEYBOARD_LATE_MS)??Promise.resolve(false)
   let timer:ReturnType<typeof setTimeout>|undefined
   const taken=await Promise.race([answer,new Promise<'late'>(resolve=>{timer=setTimeout(()=>resolve('late'),KEYBOARD_ANSWER_MS)})])
   clearTimeout(timer)
   if(!dead)setBusy(false)
   const inDocument=()=>!dead&&live(r)&&r.writable&&document.activeElement===r.frame
   if(taken==='late'){
    // Silence says nothing about whether the person types: Word's messages may wait behind the keys. So the keyboard
    // stays where it is, and the note goes with the first change or with the answer.
    if(inDocument())setClickToType('unsure')
    void answer.then(yes=>{over();if(yes&&inDocument())setClickToType(shown=>shown==='unsure'?false:shown)})
    return
   }
   over()
   if(taken||wait.signal.aborted||!inDocument())return
   unproven.add(r.frame);r.frame.blur();mount.current?.focus({preventScroll:true});setClickToType(true)
  }
  const wentElsewhere=(event:Event)=>{const at=event.target;if(at instanceof Node&&!mount.current?.contains(at)){keyboardOwed.current=undefined;keyboardOffered=false;personLeft=true;keyboardWait?.abort();if(event.type==='pointerdown'&&!(at instanceof Element&&at.closest('[role=alertdialog]')))pressedAway=true}}
  document.addEventListener('focusin',wentElsewhere);document.addEventListener('pointerdown',wentElsewhere,true)
  // Word opens a second editor to write in. A click or a key in the document meanwhile is meant for that one: it is not
  // replayed there, but the person gets the keyboard back, or is told to click. The same for keys typed right after.
  let leavingView:Runtime|undefined
  const meantForDocument=(event:Event)=>{
   const at=event.target
   if(sessionApplication!=='wordcraft'||!(at instanceof Node))return
   if(event instanceof KeyboardEvent){
    const typing=event.key.length===1||event.key==='Enter'||event.key==='Backspace'||event.key==='Delete'
    if(!typing||event.ctrlKey||event.metaKey||event.defaultPrevented||at!==mount.current&&!(leavingView&&!personLeft&&at===document.body))return
   }else if(!leavingView||!mount.current?.contains(at))return
   const r=current
   if(!leavingView&&!(r?.ready&&r.writable&&live(r)&&!r.retiring))return
   personLeft=false;keyboardOwed.current=identityKey
   if(!leavingView&&r)giveKeyboardBack(r)
  }
  document.addEventListener('keydown',meantForDocument);document.addEventListener('pointerdown',meantForDocument)
  // Typed while Word opens to write in, a key is not kept, and it starts nothing on the page either: no scrolling by the
  // space bar, no shortcut, no second press of the button.
  const typedTooSoon=(event:KeyboardEvent)=>{
   const at=event.target,typing=event.key.length===1||event.key==='Enter'||event.key==='Backspace'||event.key==='Delete'
   if(!leavingView||personLeft||!typing||event.ctrlKey||event.metaKey||event.altKey||at!==mount.current&&at!==document.body)return
   meantForDocument(event);event.preventDefault();event.stopPropagation()
  }
  window.addEventListener('keydown',typedTooSoon,true)
  // Typed on into a document locked for a save: it reaches nothing else, and the page says so once it can be typed in.
  const typedWhilePaused=(event:KeyboardEvent)=>{
   const typing=event.key.length===1||event.key==='Enter'||event.key==='Backspace'||event.key==='Delete'
   if(!current?.paused&&!inputLocked()||!typing||event.ctrlKey||event.metaKey||event.altKey||event.target!==mount.current)return
   if(inputLocked())lockedInput.current!.lost=true
   else current!.lostPaused=true
   refuseKey(event)
  }
  window.addEventListener('keydown',typedWhilePaused,true)
  // An editor frozen by an outage or opening again takes no keys: they reach the page, where Escape would close the
  // document. One hidden while the access is checked still takes keys, but only if it had the focus (see conceal).
  const beingChecked=()=>!networkRetired&&(frameWithdrawn||current!==undefined&&concealed===current)
  const reopening=()=>beingChecked()||offlineHold||readOpening||transition||acquiring||resumeTimer!==undefined||reconnectTimer!==undefined||keyboardOwed.current===identityKey&&(initializing||!current?.ready)
  const keepOpen=(event:KeyboardEvent)=>{if(event.key==='Escape'&&(event.target===document.body||event.target===mount.current)&&!closed&&!dead&&reopening()){event.preventDefault();event.stopPropagation()}}
  window.addEventListener('keydown',keepOpen,true)
  if(keyboardOwed.current!==identityKey)keyboardOwed.current=undefined
  // Between the frame before this one and this one, what the person goes on typing reaches only the page.
  const typedBetween=(event:KeyboardEvent)=>{
   const typing=event.key.length===1||event.key==='Enter'||event.key==='Backspace'||event.key==='Delete'
   if(typing&&!event.ctrlKey&&!event.metaKey&&!event.defaultPrevented&&(event.target===document.body||event.target===mount.current))heldThrough.current=identityKey
  }
  if(swappedUnderKeys.current===identityKey)document.addEventListener('keydown',typedBetween)
  swappedUnderKeys.current=undefined
  function admissionExpired(epoch:number){if(epoch!==admissionEpoch)return;if(metadataOnly)retryMetadata();else stop('The document cannot be opened safely. The connection timed out; reload the page to try again.')}
  function armAdmissionDeadline(){
   const epoch=++admissionEpoch;initializing=true;readerRefreshNeeded=false;clearTimeout(admissionDeadline)
   admissionEnds=Date.now()+NATIVE_ADMISSION_DEADLINE_MS;admissionDeadline=setTimeout(()=>admissionExpired(epoch),NATIVE_ADMISSION_DEADLINE_MS)
   return epoch
  }
  // A large document's import may outlast the admission deadline; only ever later, never sooner.
  function stretchAdmissionDeadline(ms:number){
   if(!initializing||Date.now()+ms<=admissionEnds)return
   const epoch=admissionEpoch;clearTimeout(admissionDeadline);admissionEnds=Date.now()+ms;admissionDeadline=setTimeout(()=>admissionExpired(epoch),ms)
  }
  function finishAdmission(epoch:number){if(epoch===admissionEpoch){initializing=false;clearTimeout(admissionDeadline);queueMicrotask(catchUpReader)}}
  function endDraftHold(){metadataOnly=false;clearTimeout(metadataRetry)}
  function stop(message:string,explicitClose=false){
   if(dead)return
   if(current?.blocked&&!explicitClose){
    // No unconfirmed native buffer is discarded to recover connectivity.
    // Hide it on uncertain authority; one explicit read recheck may reveal
    // this same frozen frame, never import over it or resurrect its writer.
    admissionEpoch++;initializing=false;readOpening=false;readOpeningAbort?.abort();clearTimeout(admissionDeadline);endDraftHold()
    networkRetired=true;clearInterval(reauthorize);clearInterval(leaseWatch);clearInterval(proposalWatch)
    freezeInput(current);current.frame.style.visibility='hidden';readAccess(false);setRetainedBuffer(true)
    setConnectionRetired(true);setOwnsEditor(false);setUncertain(false);setDirty(true);setSavedVersion(undefined);setBusy(false)
    setLabel('Capturing the last changes was not confirmed')
    setError(readMismatch?'The editor does not match the document type. The original local copy stays locked.':'Access to the local copy was not confirmed. The original editor stays locked; the last changes are not confirmed.')
    client.close();return
   }
   if(nativeFailed&&!explicitClose)return
   readAccess(false)
   endOfflineHold()
   dead=true;endDraftHold();readOpening=false;readOpeningAbort?.abort();admissionEpoch++;clearTimeout(admissionDeadline);setConnectionRetired(true);setLargeOpen(undefined);lifetime.abort();clearInterval(reauthorize);clearInterval(leaseWatch);clearInterval(proposalWatch);setError(message);setClosedOffer(!authSuspended&&!privacyRetirement);setSavedVersion(undefined);setLabel(current?.capture?'Editor disconnected · the captured local copy is kept':'Editor disconnected');setOwnsEditor(false);setOpeningToEdit(false);setBusy(false)
   if(current){detach(current);void current.coordinator?.close();if(!current.coordinator)void current.journal?.close()}
   client.close()
  }
  function failNative(r:Runtime,message:string){
   if(!live(r)||nativeFailed)return
   // Bootstrap has no writable buffer or custody, and its read monitor is not ready yet.
   if(!r.coordinator){stop('The editor did not connect safely.');return}
   // A dead port cannot capture the pending native buffer. Keep that frame
   // frozen and keep the exact journal custody lock for a later privacy purge.
   nativeFailed=true;networkRetired=true;r.writable=false;r.blocked=true
   freezeInput(r);r.abort.abort();r.port.close()
   // The engine wrapper below rejects locally BEFORE any dead-port RPC.
   // This stops HTTP writes without closing/releasing the journal or claiming
   // that a fresh snapshot was captured. Read retirement remains available.
   void r.coordinator?.revokeWrite().catch(()=>{})
   if(r.capture){keptRecoveries=true;setRecoveries(rows=>rows.some(row=>row.draft.sessionId===r.capture!.sessionId&&row.draft.editorRevision===r.capture!.editorRevision)?rows:[...rows,{draft:r.capture!,actions:['compare','copy'],savedAt:r.capturedAt??Date.now()}])}
   setConnectionRetired(true);setOwnsEditor(false);setUncertain(false);setDirty(true);setSavedVersion(undefined);setBusy(false)
   setLabel('Capturing the last changes was not confirmed');setError(message);setEditorLost(r.capture?'copy':'no-copy')
  }
  // Said from what is known before the editor and its copies are gone.
  function lostChanges():LostChanges{
   const work=lastWork
   if(work?.sent!==undefined&&work.sent>=work.edits)return 'unknown'
   // Copies kept from earlier are not the latest changes, and one that could not be cleared holds what the server has.
   if(work&&unsavedWork(work)||current?.held||current?.inputWaiting)return 'unsaved'
   return current?.blocked?'unknown':'none'
  }
  /** `proven`: the server said that this person may not read the document. A sign-out or another person erases the same, and says nothing here. */
  function retirePrivacy(proven=false):Promise<void>{
   clearInterval(keptDraftWatch)
   if(proven&&!closed){const changes=lostChanges();setReadLost(now=>now?.scope===identityKey?now:{scope:identityKey,changes})}
   if(privacyRetirement)return privacyRetirement
   // Only unmounting ends this duty: drafts outlive a stopped connection.
   if(closed)return Promise.resolve()
   const stopped=dead
   // Publish the shared barrier before detach/state callbacks can reenter.
   let resolve!:()=>void,reject!:(cause:unknown)=>void
   privacyRetirement=new Promise<void>((done,fail)=>{resolve=done;reject=fail})
   const r=current;readAccess(false);dead=true;clearTimeout(metadataRetry);readOpening=false;readOpeningAbort?.abort();admissionEpoch++;clearTimeout(admissionDeadline);lifetime.abort();clearInterval(reauthorize);clearInterval(leaseWatch);clearInterval(proposalWatch)
   if(r){detach(r);r.capture=undefined;current=undefined}
   // Keep the precise custody handle even after write retirement closed it.
   // Its closed-journal fence rejects a scope purge (an old handle never
   // erases a fresh mount), but the row it persisted is still in storage, so
   // it erases exactly that own row (#4348). A pure viewer never acquired a
   // private journal to retire here.
   const journalPurge=(j:NativeDraftJournal)=>j.revokeRead().catch((cause:unknown)=>j.eraseOwnRow?j.eraseOwnRow():Promise.reject(cause))
   const purged=r?.coordinator&&!stopped?r.coordinator.revokeRead():privacyJournal?journalPurge(privacyJournal):Promise.resolve()
   if(stopped||metadataOnly)setError(undefined)
   dropPrivateViews()
   metadataOnly=false
   client.close();readAccess(false);setRetainedBuffer(false);setView(vacant);setQuota(undefined);setConnectionRetired(true);setUncertain(false);offerRecoveries([]);setDirty(false);setSavedVersion(undefined);setOwnsEditor(false);setClosedOffer(false);setLabel('Read access was removed')
   void purged.then(resolve,reject)
   return privacyRetirement
  }
  // A monitor failure or refused admission says nothing about the draft by itself.
  // This asks for the one proof that does; anything short of it keeps the draft.
  // Native admission refuses Comment, so nothing else speaks once it has: no
  // stream, no reauthorization. A kept draft still follows read of the Page.
  const keepsDraft=()=>Boolean(metadataOnly||draftOffered||keptRecoveries||current?.capture||current?.blocked||current?.phase?.dirty)
  function watchKeptDraft(){
   if(keptDraftWatch||!keepsDraft())return
   keptDraftWatch=setInterval(proveReadLoss,NATIVE_REAUTHORIZE_INTERVAL_MS)
  }
  function proveReadLoss(){
   if(readLossCheck||privacyRetirement||authSuspended)return
   // One question at a time, however long it takes: a late answer is still proof.
   const check=verifyNativeReadLoss(draftScope,()=>retirePrivacy(true),readLossAbort.signal).catch(()=>false)
   readLossCheck=check;void check.finally(()=>{if(readLossCheck===check)readLossCheck=undefined})
  }
  // Keeping a draft and offering it are separate decisions. An offer stands only on
  // an answer this mount got for this content, so a return withdraws it, then asks.
  function askContent(){
   const own=client,check=offerCheck=new AbortController(),generation=checkGeneration
   const stale=()=>generation!==checkGeneration||authSuspended
   // An unclear answer leaves it sealed and asks again, without waiting for a renewal.
   const again=()=>{if(offerStale)setTimeout(()=>{if(offerStale&&!offerCheck&&!dead&&!networkRetired&&!authSuspended)askContent()},RECHECK_MS)}
   let deadline:ReturnType<typeof setTimeout>|undefined
   const late=new Promise<never>((_,fail)=>{deadline=setTimeout(()=>{check.abort();fail(Error('native_read_deadline'))},RETURN_READ_DEADLINE_MS)})
   void Promise.race([own.read(AbortSignal.any([check.signal,lifetime.signal])),late]).then(()=>{
    if(stale()||offerCheck!==check)return
    offerCheck=undefined
    if(dead)return
    if(client!==own){again();return}
    const frozen=frameWithdrawn?current:undefined
    readConfirmed()
    if(!frozen){withdrawOffer(false);if(readable)reveal();return}
    if(!live(frozen)||metadataOnly||privacyRetirement)return
    withdrawOffer(false);frozen.frame.style.visibility='';frozen.frame.style.opacity='';readAccess(true)
   }).catch((cause:unknown)=>{
    if(stale()||offerCheck!==check)return
    offerCheck=undefined
    // A refusal during an admission is answered once that admission has finished.
    if(!dead&&client===own&&cause instanceof Error&&cause.message==='native_private_read_refused'&&(readable||!initializing)){frameWithdrawn=false;void reopenReadOnly().catch(()=>stop('Editor access was not confirmed.'));return}
    again()
   }).finally(()=>clearTimeout(deadline))
  }
  // Only a read started after the latest return, with no suspension since, counts.
  function invalidateCheck(){checkGeneration++;offerCheck?.abort();offerCheck=undefined}
  function checkOnReturn(){
   if(closed||authSuspended)return
   if(keepsDraft())proveReadLoss()
   if(dead)return
   const r=current
   invalidateCheck()
   // An admission in flight answers a question asked before the return.
   const opening=initializing||readOpening||Boolean(readerRefresh)||Boolean(r&&!r.ready)
   if(opening||(readable||frameWithdrawn)&&(r||keptRecoveries)){
    // A frozen frame holds what was never saved: it leaves now, and only the read
    // restores it. The buffer itself stays until read loss is proven.
    if(r?.blocked&&readable){frameWithdrawn=true;r.frame.style.visibility='hidden';readAccess(false)}
    // A live editor holds the same unsaved work, and the same read has to answer for it.
    else if(r?.ready&&readable)conceal(r)
    // The offer goes before the next paint too; the frame above already has.
    flushSync(()=>withdrawOffer(true))
    askContent()
   }
   if(!networkRetired)renewNow()
  }
  function admissionLease(raw:unknown):Lease{
   if(!realtimeSheet)return leaseView(raw)
   if(!object(raw))throw Error('invalid_lease')
   if(raw.realtime_sheet!==true){
    const legacy=leaseView(raw)
    return {...vacant,can_edit:legacy.can_edit}
   }
   const access=readSheetRealtimeAuthority(raw,realtimeGeneration)
   if(!access)throw Error('invalid_lease')
   const writable=access.generation!==undefined
   return {...vacant,realtime:true,can_edit:access.canEdit,can_write:writable,mine:writable,generation:access.generation??null}
  }
  async function currentLease(admission:typeof client,signal:AbortSignal){
   const observed=leaseObservation
   const proof=admissionLease(await admission.lease(signal))
   if(dead||authSuspended||signal.aborted||client!==admission)throw Error('native_admission_retired')
   let confirmed=proof
   if(observed!==leaseObservation){
    // Arrival order is not server order: neither a delayed HTTP grant nor a
    // queued stream grant may override the other's denial. Keep the latest
    // advisory view, but require both to confirm the same writable custody.
    const latest=viewNow,same=latest.generation===proof.generation&&latest.holder?.actor_id===proof.holder?.actor_id&&latest.holder?.kind===proof.holder?.kind
    confirmed={...latest,can_edit:latest.can_edit===true&&proof.can_edit===true,mine:same&&latest.mine&&proof.mine,can_write:same&&latest.mine&&proof.mine&&latest.can_write&&proof.can_write,expires_at:same?proof.expires_at:latest.expires_at}
   }
   viewNow=confirmed;setView(confirmed);watchLapse(confirmed);return confirmed
  }
  // What the page says about the document beside the editor.
  function describeSnapshot(snapshot:NativeDocumentSnapshot){
   setLegacySource(snapshot.legacySource===true);setQuota(snapshot.quota)
   setImportDropped(snapshot.applicationId==='wordcraft'?(own=>own.length?own:snapshot.importDropped??[])(wordImportDropped(snapshot.bytes)):[])
  }
  async function mountEditor(snapshot:NativeDocumentSnapshot,generation:string,actionReload=false):Promise<Runtime>{
   // A delayed read, including a refresh after a late lease event, cannot
   // replace the version just acknowledged by the outgoing editor.
   const owner=current,floorClient=client,floor=owner?.transferVersion
   if(floor){
    for(const delay of [100,200]){
     if(BigInt(snapshot.version)>=BigInt(floor))break
     await new Promise(resolve=>setTimeout(resolve,delay))
     if(dead||networkRetired||authSuspended||owner!==current||floorClient!==client)throw Error('retired')
     snapshot=await floorClient.read(lifetime.signal)
     if(dead||networkRetired||authSuspended||owner!==current||floorClient!==client)throw Error('retired')
    }
    if(BigInt(snapshot.version)<BigInt(floor))throw Error('stale_transfer_snapshot')
   }
   setLegacySource(snapshot.legacySource===true)
   if(dead)throw Error('retired')
   if(snapshot.applicationId!==sessionApplication)throw Error('native_application_changed')
   const src=nativeCraftFrameURL(snapshot,window.location.origin)
   if(!src)throw Error('unsafe_native_editor url')
   requireEditorBrowser(editorFrameSupported())
   const previous=current
   if(previous){if(previous.writable||previous.blocked||!previous.nativeReadOnly)throw Error('unsaved_editor_replacement');replaced=sessionApplication==='wordcraft'?{version:previous.version,bytes:previous.loadedBytes}:undefined;await previous.coordinator?.close();if(!previous.coordinator)await previous.journal?.close()
    // Two editors at once only for a document of ordinary size: each holds the whole of it.
    const fits=snapshot.bytes.byteLength<=KEEP_VIEW_MAX_BYTES&&(previous.loadedBytes?.byteLength??0)<=KEEP_VIEW_MAX_BYTES
    if(previous.ready&&live(previous)&&readable&&!offerStale&&concealed!==previous&&fits){dropOutgoing();outgoing=previous}
    else {
     if(actionReload&&!fits)setLineNote({text:'Saved. Opening the updated Sheet…'})
     detach(previous)
    }}
   if(dead||lifetime.signal.aborted){dropOutgoing();throw Error('retired')}
   const admission=client,admittedSession=sessionId
   const abort=new AbortController();let r:Runtime|undefined
   const liveMount=()=>Boolean(r&&live(r)&&!authSuspended&&client===admission&&sessionId===admittedSession)
   // Set once the startup deadlines below run.
   let codeArrival:(arriving:boolean)=>void=()=>{}
   const frame=createEditorFrame(document,src,()=>r?.port.loaded(),arriving=>codeArrival(arriving))
   if(!frame){dropOutgoing();throw Error('isolated_editor_unavailable')}
   // The sandbox gives the editor an opaque origin; delegate writes explicitly while
   // editororigin's response policy continues to deny clipboard reads.
   frame.setAttribute('allow','clipboard-write *')
   // Imported content stays unseen and noninteractive until live authority is checked.
   // Not visibility:hidden: full Chromium stops animation frames there and the engine
   // never answers bootstrap (#5060).
   frame.style.opacity='0';frame.setAttribute('inert','')
   mount.current?.append(frame)
   if(!frame.contentWindow){frame.remove();dropOutgoing();throw Error('isolated_editor_unavailable')}
   frame.title=snapshot.applicationId==='gridcraft'?'GridCraft editor':'WordCraft editor';setApplicationId(snapshot.applicationId);describeSnapshot(snapshot)
   let resolve!:(r:Runtime)=>void,reject!:(e:Error)=>void
   const ready=new Promise<Runtime>((done,fail)=>{resolve=done;reject=fail})
   // This deadline covers frame loading and the verified read-only ready reply.
   // Import keeps its own RPC deadlines. A separate 50s wall cap also bounds
   // final authority checking and any future/inoperative adapter stage.
   const file=workbookFile(snapshot,fileNameRef.current)
   const budget=nativeOpenBudget(snapshot.bytes.byteLength,file?'file':'native')
   if(file||budget.stepMs>NATIVE_IMPORT_STEP_MS)stretchAdmissionDeadline(budget.totalMs+10000)
   if(file?snapshot.bytes.byteLength>=2*1024*1024:budget.stepMs>NATIVE_IMPORT_STEP_MS)setLargeOpen(snapshot.applicationId==='gridcraft'?'workbook':'document')
   let timer:ReturnType<typeof setTimeout>|undefined,totalTimer:ReturnType<typeof setTimeout>|undefined
   const notConnected=()=>{reject(Error('native_bootstrap_timeout'));if(!actionReload&&liveMount())stop('The editor did not connect safely. The draft was not marked as saved. Reload the page to try again.')}
   const startClocks=()=>{clearTimeout(timer);clearTimeout(totalTimer);timer=setTimeout(notConnected,20000);totalTimer=setTimeout(tookTooLong,budget.totalMs)}
   const tookTooLong=()=>{reject(Error('native_startup_deadline'));if(!actionReload&&liveMount())stop('The document cannot be opened safely. Opening timed out; reload the page to try again.')}
   startClocks()
   // While the editor's code downloads, only its own bound runs; the clocks start again after it.
   codeArrival=arriving=>{
    if(abort.signal.aborted||!r||r.ready)return
    if(!arriving){startClocks();stretchAdmissionDeadline(budget.totalMs+10000);return}
    clearTimeout(timer);clearTimeout(totalTimer);timer=setTimeout(notConnected,EDITOR_CODE_ARRIVAL_MS);stretchAdmissionDeadline(EDITOR_CODE_ARRIVAL_MS+10000)
   }
   const canceled=()=>reject(Error('native_startup_canceled'))
   abort.signal.addEventListener('abort',canceled,{once:true})
   // A page opened on another origin than the configured editor origin has the frame
   // refused by CSP at once; say so instead of waiting for the bootstrap timeout.
   // Reporting only: the policy and the draft are untouched.
   const onViolation=(e:Event)=>{
    if(!blocksEditorFrame(e as SecurityPolicyViolationEvent,src)||dead)return
    const policy=(e as SecurityPolicyViolationEvent).originalPolicy||''
    clearTimeout(timer);reject(Error('native_editor_origin_mismatch'))
    if(reloadAllowsEditor(policy,src,window.location.origin)){stop('Reload this page to open the editor.');setClosedOffer(false);return}
    const allowed=allowedFrameOrigin(policy)
    const message=allowed?`The editor is only available at ${allowed}. Open the page there. The draft was not marked as saved.`:'The editor is only available at the configured editor address. Open the page there. The draft was not marked as saved.'
    if(allowed)setMismatch({message,address:allowed})
    stop(message);setClosedOffer(false)
   }
   document.addEventListener('securitypolicyviolation',onViolation)
   const finish=()=>{codeArrival=()=>{};setLargeOpen(undefined);clearTimeout(timer);clearTimeout(totalTimer);abort.signal.removeEventListener('abort',canceled);document.removeEventListener('securitypolicyviolation',onViolation)}
   ready.then(finish,finish)
   let port:NativeEditorPort
   try{port=(file?(o:Parameters<typeof createNativeEditorPort>[0])=>createGridcraftNativePort({...o,fileName:file.fileName,refreshManualCapture:realtimeSheet,saveTimeoutMs:budget.stepMs,onCalculated(){if(liveMount())setOpenedFile(f=>f?{...f,calculated:true}:f)},onOpened(opened){if(!liveMount())return;const known:typeof fidelity.current={warnings:opened.warnings.length,accepted:false};fidelity.current=known;setOpenedFile(opened)
     known.scan=readArrayFormulas(snapshot.bytes,abort.signal).then(found=>{known.scan=undefined;if(fidelity.current!==known||!found?.count||!liveMount())return;known.warnings++;setArrayFormulas(found)})},onSaveRefused(refusal){if(!liveMount())return;refusedSave.current=refusal!==null;setFidelityLoss(refusal?refusal.parts:null);setFidelityKept(false)
     if(!refusal)endRefusedHold(r,0)
     else if(!realtimeSheet&&!transition&&!refusalHold.current.held&&Date.now()>=refusalHold.current.quietUntil&&r&&live(r)&&r.writable)holdRefused(r)
     // The file as it would be written is kept in this browser as an incomplete copy, only to download.
     const at=r,journal=at?.journal
     if(!refusal?.bytes||!refusal.format||!refusal.editorRevision||!at||!journal||!live(at))return
     const draft:NativeDraft={applicationId:'gridcraft',enginePin:at.enginePin,sessionId:at.sessionId,generation:at.generation,baseVersion:at.ackedVersion??at.version,editorRevision:refusal.editorRevision,format:refusal.format,bytes:refusal.bytes,lossy:refusal.parts}
     void Promise.resolve().then(()=>journal.persist(draft)).then(()=>{if(live(at)&&liveMount())setFidelityKept(true)},()=>{/* not kept: the bar keeps saying so */})}}):createNativeEditorPort)({applicationId:snapshot.applicationId as "wordcraft"|"gridcraft",workbookFormat:snapshot.format,enginePin:snapshot.enginePin,bundle:snapshot.editorBundle,frame:frame.contentWindow,scope:{workspaceId,pageId,sessionId,baseVersion:snapshot.version,generation},requireAccessProtocol:true,drawn:()=>drawn(frame),
    ...({onEditAttempt(kind:'pointer'|'key'){if(r&&liveMount())editAttempt(r,kind)},onHeldInputDropped(reason:string){if(r&&liveMount()){if(reason==='refused'){r.heldLost=true;if(r.held)r.keysLostAt=Date.now()}r.held=false;if(reason!=='refused')setTakeNotice('dropped')}},onUnwritten(text:string){if(r&&readable&&liveMount())setUnwritten(before=>before?.scope!==identityKey?{scope:identityKey,text}:before.full||before.text.length+1+text.length>UNWRITTEN_KEPT?{...before,full:true}:{scope:identityKey,text:before.text+'\n'+text})},onInput(waiting:boolean){if(!r||!liveMount())return;r.inputWaiting=waiting;r.coordinator?.inputWaiting(waiting)}}),
    onExport(file){
     if(!r||!liveMount()||!r.ready||r.blocked||networkRetired||!mayGiveOut())return
     try{downloadNativeExport(file,Boolean(workbookFile(snapshot)))}catch{setError('The export could not be downloaded. The document stays open.')}
    },
    onChanged(revision){
     if(!r||!liveMount()||sessionApplication==='gridcraft'&&r.revision===revision)return
     if(!r.ready||!r.writable||r.blocked){r.revision=revision;return}
     // A delayed notification of a revision already captured also keeps its save acknowledgement.
     if(r.coordinator?.edited(revision)===false)return
     // A change is the first word that the editor takes keys again; a click alone never reaches the page.
     setClickToType(false)
     if(r.work){r.work.edits++;r.work.dirty=true}
     r.heardChange=true;r.revision=revision;r.edit++;r.ackedVersion=undefined;display(r)
    },
    onSaveRequest(request){
     if(!r||!liveMount())return
     if(!r.writable||r.blocked||!r.coordinator){
      if(workbookFile(snapshot)&&request.requestId)r.port.saveFailed(request.requestId,'Editing is unavailable.')
      return
     }
     const coordinator=r.coordinator
     r.ackedVersion=undefined
     void coordinator.save(request.requestId).catch(()=>{
      if(!r||!live(r))return
      if(request.requestId&&!coordinator.keepsTicket(request.requestId))r.port.saveFailed(request.requestId,'Saving was not confirmed.')
      display(r)
     })
    },
    onError(){clearTimeout(timer);reject(Error('native_lifecycle_failure'));if(r&&liveMount()&&(!actionReload||r.ready))failNative(r,'The connection to the editor ended. The last changes are not confirmed; the original editor stays locked.')},
    onReady(_version?:string,build?:string,capabilities?:readonly SheetRealtimeCapability[]){if(!r||!liveMount())return;r.editorBuild=build;r.capabilities=capabilities;clearTimeout(timer);void(async()=>{
     const mounted=await port.bootstrap(snapshot.bytes,abort.signal,budget.stepMs)
     if(!r||!liveMount())throw Error('native_startup_canceled')
     if(announcesInput(r.editorBundle))port.watchInput?.()
     r.savedRevision=mounted.editorRevision
     if(outgoing){await nextPaint();if(!liveMount())throw Error('native_startup_canceled')}
     // The original admission checks the current credential, Page authority and
     // session epoch again. Neither ready nor an imported snapshot grants access.
     await currentLease(admission,abort.signal)
     if(!r||!liveMount())throw Error('native_startup_canceled')
     r.mountedState=mounted?.nativeState;r.ready=true;if(sessionApplication==='gridcraft')askFromNowOn();setOpenedVersion(r.version);setHistoryKey(n=>n+1)
     frame.style.visibility=''
     if(leavesAsked)viewLeft=r;else frame.removeAttribute('inert')
     if(offerStale)conceal(r);else frame.style.opacity=''
     // The keyboard goes with the view: it was in the editor that leaves.
     if(outgoing){const focused=document.activeElement===outgoing.frame;dropOutgoing();if(focused&&!offerStale)frame.focus({preventScroll:true})}
     readAccess(true);setRetainedBuffer(false);display(r);paintPresence();resolve(r)
     if(offerStale&&!offerCheck)askContent()
    })().catch((cause:unknown)=>{
     // A code as it is; an editor's own sentence shortened and without what it quotes,
     // since a quote may be document content.
     const message=cause instanceof Error?cause.message:'',code=/^[a-z][a-z0-9_ ]{0,79}$/.test(message)?message:'editor_error'
     console.warn(code==='editor_error'&&message?`native_bootstrap_failed cause=editor_error text="${editorSentence(message)}"`:`native_bootstrap_failed cause=${code}`)
     reject(Error('native_bootstrap_failed'))
     const kind=snapshot.applicationId==='gridcraft'?'workbook':'document'
     if(actionReload||!liveMount())return
     stop(code==='native_request_timeout'?`This ${kind} took too long to open in the editor. Reload the page to try again; a very large one may not open in this browser.`:file&&(code==='native_document_too_large'||code==='too_large')?'The workbook exceeds the editor’s size limit. Your original file is unchanged.':code==='native_document_too_large'?`This ${kind} is larger than the 32 MiB ${kind==='workbook'?'a Sheet':'a document'} can hold once opened, so it cannot be opened in the editor.`:'The document cannot be opened safely.')
     if(code==='native_document_too_large'||code==='too_large')setClosedOffer(false)
     else if(OPENING_REFUSED.has(code)){proveReadLoss();reopenClosed()}
    })},
   })}catch(cause){finish();frame.remove();dropOutgoing();throw cause}
   r={shown:snapshot,loadedBytes:snapshot.bytes,format:snapshot.format,engineBuild:snapshot.engineBuild,enginePin:snapshot.enginePin,editorBundle:snapshot.editorBundle,sessionId:admittedSession,port,frame,abort,version:snapshot.version,mountedVersion:snapshot.version,bundle:JSON.stringify(snapshot.editorBundle??null),generation,ready:false,writable:false,nativeReadOnly:true,edit:0,blocked:false};current=r
   if(!actionReload)return ready
   try{return await ready}
   catch(error){
    // A failed import must not revive the old writer. Only retain a view
    // while the same admission can still read it.
    if(previous&&outgoing===previous&&liveMount()){
     try{
      await currentLease(admission,lifetime.signal)
      if(liveMount()&&outgoing===previous&&readable&&!offerStale){
       outgoing=undefined;current=previous;detach(r);resumeViewing(previous)
      }
     }catch{if(liveMount())stop(`Access to the ${snapshot.applicationId==='gridcraft'?'Sheet':'document'} could not be confirmed.`)}
    }
    throw error
   }
  }
  // A reader's index may outlive its short-lived journal. Reopen under fresh
  // admission for that action only. A writer already holds the exclusive lock.
  async function selectedDraft(entry:NativeRecovery,held=current?.journal):Promise<NativeDraft>{
   if(!("workbookHash" in entry))return entry.draft
   if(!mayGiveOut()||entry.draft.applicationId!==sessionApplication)throw Error('draft_unavailable')
   const epoch=privateEpoch,owner=client
   const journal=held??await openNativeDraftJournal({human:humanId,workspace:workspaceId,page:pageId,applicationId:entry.draft.applicationId},{signal:lifetime.signal})
   try{
    const draft=await journal.readRecovery?.(entry)
    if(!draft||owner!==client||epoch!==privateEpoch||!mayGiveOut())throw Error('draft_unavailable')
    return draft
   }finally{if(!held)await journal.close()}
  }
  copyRecovery.current=(scope,entry)=>{
   if(scope!==scopeKey||!mayGiveOut())return
   if(!("workbookHash" in entry)){copy(entry.draft);return}
   const epoch=privateEpoch,owner=client
   void selectedDraft(entry).then(draft=>{
    if(owner===client&&epoch===privateEpoch&&mayGiveOut())copy(draft)
   }).catch(()=>{if(!dead&&epoch===privateEpoch)setError(`The selected draft could not be downloaded. Try again when this ${nounNow.current} is available.`)})
  }
  compare.current=(entry,scope=scopeKey)=>{
   if(scope!==scopeKey)return
   if(!mayGiveOut())return
   const own=client,epoch=privateEpoch
   void(async()=>{
   const draft=await selectedDraft(entry)
   const snapshot=await own.read(lifetime.signal)
   const [serverHash,draftHash]=await Promise.all([digest(snapshot.bytes),digest(draft.bytes)])
   const decoder=new TextDecoder('utf-8',{fatal:true}),zip=(b:Uint8Array)=>b[0]===0x50&&b[1]===0x4b,files=zip(snapshot.bytes)||isCraftFileApp(snapshot.applicationId)
   // Files (a workbook, a PDF, a drawing) are compared by content, never shown as text.
   const shown=(b:Uint8Array)=>files?'':decoder.decode(b),word=!files&&snapshot.applicationId==='wordcraft'
   if(client===own&&!lifetime.signal.aborted&&epoch===privateEpoch&&mayKeep())setComparison({version:snapshot.version,...(word?{server:'',draft:'',text:serverHash===draftHash?null:compareWordText(snapshot.bytes,draft.bytes)}:{server:shown(snapshot.bytes),draft:shown(draft.bytes)}),serverHash,draftHash,equal:serverHash===draftHash,...(files?{files:true}:{})})
  })().catch(()=>{if(!dead&&epoch===privateEpoch)setError('The comparison could not be loaded. The draft was not overwritten.')})}
  // An agent proposal is a separate candidate; the open document is never
  // replaced until this holder accepts it as its own fenced save (#4480).
  const loadProposals=()=>{const epoch=privateEpoch;return client.proposals(lifetime.signal).then(list=>{if(!dead&&epoch===privateEpoch)setProposals(list.filter(p=>p.state==='open'||p.state==='stale'))}).catch(()=>{})}
  compareProposal.current=proposal=>{
   if(!mayGiveOut())return
   const epoch=privateEpoch
   void(async()=>{
   const [snapshot,candidate]=await Promise.all([client.read(lifetime.signal),client.proposalBytes(proposal.id,lifetime.signal)])
   const [serverHash,draftHash]=await Promise.all([digest(snapshot.bytes),digest(candidate)])
   const decoder=new TextDecoder('utf-8',{fatal:true}),zip=(b:Uint8Array)=>b[0]===0x50&&b[1]===0x4b,files=zip(snapshot.bytes)||isCraftFileApp(snapshot.applicationId)
   // Files (a workbook, a PDF, a drawing) are compared by content, never shown as text.
   const shown=(b:Uint8Array)=>files?'':decoder.decode(b),word=!files&&snapshot.applicationId==='wordcraft'
   if(!lifetime.signal.aborted&&epoch===privateEpoch&&mayKeep())setComparison({version:snapshot.version,...(word?{server:'',draft:'',text:serverHash===draftHash?null:compareWordText(snapshot.bytes,candidate)}:{server:shown(snapshot.bytes),draft:shown(candidate)}),serverHash,draftHash,equal:serverHash===draftHash,...(files?{files:true}:{}),draftLabel:`Proposal by ${proposal.authorName} on version ${proposal.baseVersion}`})
  })().catch(()=>{if(!dead&&epoch===privateEpoch)setError('The proposal could not be loaded for comparison.')})}
  decide.current=(id,decision)=>{
   if(dead||networkRetired||transition||acquiring||viewNow.can_edit!==true)return
   transition=true;setBusy(true);setError(undefined)
   const r=current
   void(async()=>{
    if(decision==='reject'){await client.decideProposal(id,'reject',undefined,lifetime.signal);return}
    if(!r||!r.writable||!owns(viewNow,r.generation))throw Error('lease_not_current')
    // Save this holder's own pending edits first; a proposal over an older
    // version then goes stale instead of overwriting them.
    if(!await flushBeforeTransfer(r))throw Error('final_save_unconfirmed')
    const result=await client.decideProposal(id,'accept',r.generation,lifetime.signal)
    if(result.state==='stale'){setError('The document changed after the proposal was prepared. The proposal was not applied; the document is unchanged.');if(live(r)&&r.writable)resumeViewing(r);return}
    if(!await retireWrite(r))return
    if(realtimeSheet)await reopenRealtimeAfterMutation();else{transition=false;await acquire()}
   })().catch(()=>{
    if(dead)return
    if(r&&r.writable&&owns(viewNow,r.generation)&&r.phase?.phase!=='read-only')resumeViewing(r)
    setError('The decision on the proposal was not confirmed. The document and the local draft are kept.')
   }).finally(()=>{transition=false;endSaving();if(!dead){setBusy(false);void loadProposals()}})
  }
  // With full history the unsaved draft stays in this browser; the person can
  // still take the current document out as a file. Nothing is deleted.
  downloadDraft.current=()=>{void(async()=>{
   const r=current,own=client,started=checkGeneration;if(!mayGiveOut())return;if(!r||!live(r)||!r.ready)throw Error('native_copy_unavailable')
   const snapshot=await r.port.snapshot(lifetime.signal)
   try{
    if(!mayGiveOut()||checkGeneration!==started||!live(r)||client!==own)return
    copy({bytes:snapshot.bytes,applicationId:sessionApplication!,format:snapshot.format} as NativeDraft)
   }finally{
    if(snapshot.format&&snapshot.captureId&&live(r))r.port.saveFailed(snapshot.captureId,'This download does not save the Sheet.')
   }
  })().catch(()=>{if(!dead)setError('The local copy could not be downloaded.')})}
  // A press, like Ctrl+S: asks the server again at the same base. Still full,
  // the alert stays and so does the draft; with space freed it saves (#5124).
  // The export is the server's: it converts the last saved version, never what the editor holds unsaved.
  let exportBusy=false
  downloadXlsx.current=(version?:string)=>{
   if(exportBusy||!mayGiveOut())return
   exportBusy=true;setExporting(true);setExportNote({alert:false,text:'Preparing the .xlsx… a large workbook can take a minute.'})
   const own=client
   void own.exportXlsx(lifetime.signal,version).then(async got=>{
    if(await clearedToGive(own))exported(got,version)
    else if(!dead&&client===own)setExportNote({alert:true,text:'Nothing was downloaded, because your access could not be checked. Try again.'})
   },(cause:unknown)=>{if(!dead&&client===own)exportFailed(cause)})
    .finally(()=>{exportBusy=false;if(!dead)setExporting(false)})
  }
  // The editor cannot open in this browser and its connection is closed; the file itself can still be had.
  downloadWithoutEditor.current=()=>{
   if(exportBusy)return
   exportBusy=true;setExporting(true);setExportNote({alert:false,text:'Preparing the .xlsx… a large workbook can take a minute.'})
   const own=createNativeDocumentClient({workspaceId,pageId})
   void (async()=>{const asked=Date.now();await own.open(readLossAbort.signal);const got=await own.exportXlsx(readLossAbort.signal);await stillConfirmed(own,asked);return got})()
    .then(got=>{if(!closed)exported(got)},(cause:unknown)=>{if(!closed)exportFailed(cause)})
    .finally(()=>{own.close();exportBusy=false;if(!closed)setExporting(false)})
  }
  // A download with its own admission: an answer older than the limit goes out only after a new yes.
  async function stillConfirmed(own:typeof client,opened:number){
   if(!readLimitPassed(own.confirmedAt?.()??opened))return
   const asked=Date.now();await own.reauthorize(readLossAbort.signal)
   if(readLimitPassed(own.confirmedAt?.()??asked))throw Error('native_access_unconfirmed')
  }
  // The Word file comes without the editor's connection. An open editor says whether it may go out; without one, a new
  // admission does once the request is older than the limit.
  async function wordAllowed(asked:number):Promise<boolean>{
   if(readable)return clearedToGive(client)
   if(!readLimitPassed(asked))return true
   const own=createNativeDocumentClient({workspaceId,pageId})
   try{await own.open(readLossAbort.signal);return true}catch{return false}finally{own.close()}
  }
  downloadDocx.current=unsaved=>{
   if(exportBusy)return
   const asked=Date.now();exportBusy=true;setExporting(true);setExportNote({alert:false,text:WORD_DOWNLOAD_PREPARING})
   void downloadWord({workspaceId,pageId,signal:readLossAbort.signal}).then(async file=>{
     const allowed=await wordAllowed(asked)
     if(closed)return
     if(!allowed){setExportNote({alert:true,text:'Nothing was downloaded, because your access could not be checked. Try again.'});return}
     saveWordDownload(file);setExportNote({alert:false,text:wordDownloadedText(file,unsaved)})},(cause:unknown)=>{
     if(closed)return
     if(cause instanceof WordDownloadError&&cause.reason==='forbidden')setExportRefused({reason:'forbidden'})
     if(cause instanceof WordDownloadError&&cause.reason==='too_large')setExportRefused({reason:'too_large',version:shownVersion.current??''})
     setExportNote({alert:true,text:wordDownloadRefusal(cause)})
    }).finally(()=>{exportBusy=false;if(!closed)setExporting(false)})
  }
  function exported({blob,filename,version:got,uncalculated:doubt}:NativeExport,version?:string){
    const url=URL.createObjectURL(blob),link=document.createElement('a');link.href=url;link.download=filename;link.click();setTimeout(()=>URL.revokeObjectURL(url),0)
    const ext=/\.xlsm$/i.test(filename)?'xlsm':'xlsx'
    setExportNote({alert:false,text:(version==='1'?`Downloaded the original file (version 1) as .${ext}.`:`Downloaded version ${got} as .${ext}.`)+(doubt?' Some totals in it may be missing or wrong.':'')})
  }
  function exportFailed(cause:unknown){
    const reason=(cause as {reason?:unknown}|undefined)?.reason
    if(reason==='forbidden'){setExportRefused({reason:'forbidden'});setExportNote({alert:true,text:'You can no longer read this Sheet, so it cannot be downloaded.'});return}
    if(reason==='too_large'){setExportRefused({reason:'too_large',version:shownVersion.current??''});setExportNote({alert:true,text:'This workbook is too large to download as .xlsx.'});return}
    setExportNote({alert:true,text:reason==='busy'?'The server is preparing other downloads. Try again in a moment.':reason==='not_found'||reason==='bad_version'?'This version is no longer available to download.':'The workbook could not be turned into an .xlsx file. The Sheet itself did not change.'})
  }
  let savingAgain:Runtime|undefined
  retrySave.current=()=>{const r=current;if(r&&live(r)&&r.ready&&r.writable&&!r.blocked&&r.coordinator){
   // The same save again, at most once for a press: its button stays, so a second press must not start another one.
   if(r.phase?.refused){if(savingAgain===r)return;savingAgain=r;r.frame.focus()}
   r.ackedVersion=undefined;void r.coordinator.save().catch(()=>{}).finally(()=>{if(savingAgain===r)savingAgain=undefined;if(r&&live(r))display(r)})}}
  // "unretired": the server has the save, only the copy in this browser could not be cleared yet.
  savePhase.current=()=>!current||!live(current)?undefined:current.phase?.phase==='draft'&&current.phase.reason==='unretired'?'uncertain':current.phase?.phase
  reconcile.current=(refocus)=>{const r=current;if(r&&live(r)&&r.writable&&r.phase?.phase==='uncertain'){void r.coordinator?.reconcile();if(refocus)r.frame.focus()}}
  // On reconnect, query whether the uncertain save landed. Leave retries to the user.
  // A connection being retried after a lost network is tried again at once (D3).
  const backOnline=()=>{
   lockNow({returning:true});setNetworkDown(false);current?.coordinator?.setOffline(false);if(!offlineHold)editingAtLoss=undefined;reconcile.current();current?.coordinator?.trySoon();checkOnReturn()
   if(offlineHold&&!dead&&!authSuspended&&!readOpening&&metadataRetry!==undefined){clearTimeout(metadataRetry);metadataRetry=undefined;metadataDelay=METADATA_RETRY_MS;networkRetired=false;void reopenReadOnly().catch(retryMetadata)}
  }
  // The server went and came back while the browser stayed online. What waits for its next retry goes now: the question
  // whether an unconfirmed save landed, or the new admission of a closed connection. Both are the retry itself, only
  // sooner, so the server decides about the access and the save as before and nothing is sent again.
  const saveUnknown=()=>{const r=current;return Boolean(r&&live(r)&&r.writable&&r.phase?.phase==='uncertain')}
  const admissionWaits=()=>metadataOnly&&networkRetired&&metadataRetry!==undefined&&!readOpening
  const usableHost=()=>!closed&&!dead&&!authSuspended
  const saveWaits=()=>{const r=current;return Boolean(r&&live(r)&&r.writable&&r.coordinator?.waitsForServer())}
  const unwatchSave=watchServerBack({waiting:()=>usableHost()&&(saveUnknown()||saveWaits()),ask:()=>{reconcile.current();if(saveWaits())current?.coordinator?.trySoon()}})
  const unwatchAdmission=watchServerBack({maxGapMs:METADATA_RETRY_MAX_MS,waiting:()=>usableHost()&&admissionWaits(),ask:()=>{
   clearTimeout(metadataRetry);metadataRetry=undefined;networkRetired=false;void reopenReadOnly().catch(retryMetadata)
  }})
  // D12: offline, nothing can be saved: what is unsaved is written to this browser at once.
  // D14: whether this tab was editing is noted now, before a lapsed lease can end the writing first.
  // G: a realtime Sheet goes read only at the browser's offline event, not only once the stream or the next
  // reauthorization notices (an open stream can stay silent for a minute): what is typed offline is never taken.
  const wentOffline=()=>{lockNow({returning:false});setNetworkDown(true);clearTimeout(resumeTimer);resumeTimer=undefined;setResuming(false);const r=current;editingAtLoss=r?.writable?r.receiptVersion??r.version:undefined;r?.coordinator?.setOffline(true)
   if(realtimeSheet&&r?.ready&&readable&&!dead&&!networkRetired&&!initializing&&!authSuspended)void retireConnection('Connection lost. The write is not confirmed.',true).catch(()=>stop('Editor access was not confirmed.'))}
  window.addEventListener('online',backOnline)
  window.addEventListener('offline',wentOffline)
  // A frozen tab's timers stopped with it, so its return cannot wait for one.
  keepCopy.current=()=>{void current?.coordinator?.captureNow()}
  focusEditor.current=()=>{
   const r=current
   // Nothing brings the edit access back by itself: waiting for it would only hold the keyboard.
   if(!dead&&(networkRetired||r?.ready&&live(r)&&!r.writable&&!r.retiring&&!acquiring&&!transition&&resumeTimer===undefined&&(!realtimeSheet||viewNow.can_edit!==true)))return 'gone'
   // A concealed editor takes keys nobody sees: it waits for the read, like everything typed into it.
   if(dead||!r||!live(r)||!r.writable||concealed===r||authSuspended||document.visibilityState!=='visible'||r.frame.hasAttribute('inert'))return 'locked'
   if(document.activeElement!==r.frame)r.frame.focus({preventScroll:true})
   return document.activeElement===r.frame?'document':'elsewhere'
  }
  const backVisible=()=>{if(document.visibilityState==='visible'){current?.coordinator?.trySoon();checkOnReturn()}else void current?.coordinator?.captureNow()}
  document.addEventListener('visibilitychange',backVisible)
  window.addEventListener('pageshow',checkOnReturn)
  // Only the editor frame's own window may speak. Its sandbox gives it the opaque
  // origin "null", never its URL's origin; the port requires exactly that and the hello.
  const windowMessage=(event:MessageEvent)=>{const r=current,w=r?.frame.contentWindow;if(!r||!w||event.source!==w)return;r.port.handleWindowMessage(event)}
  window.addEventListener('message',windowMessage)
  const unregisterPrivacy=registerDocumentDraftWriter(humanId,()=>retirePrivacy(),{suspend:suspendForAuth,hasDraft:()=>Boolean(metadataOnly||current?.phase?.dirty||current?.capture)})
  function wrapJournal(journal:NativeDraftJournal,r:Runtime):NativeDraftJournal{return {...journal,
   async persist(draft,final=Boolean(r.retiring),capturedAt=Date.now()){const copy=await journal.persist(draft,final,capturedAt);if(live(r)){r.capture={...draft,bytes:draft.format?draft.bytes:draft.bytes.slice()};r.capturedAt=capturedAt}return copy},
   confirm:async(draft)=>{await journal.confirm(draft);if(r.capture?.editorRevision===draft.editorRevision)r.capture=undefined},
  }}
  function retireWrite(r:Runtime,closeJournal=true):Promise<boolean>{
   if(r.retiring)return r.retiring
   const retiring=(async()=>{
   if(!live(r))return false
   r.mayHold||=mayLoseInput()
   if(r.writable){
    r.atLock??=atLockOf(r)
    // Its time ran out unheard, with or without the browser's word that the network is gone: that is an outage already.
    if(navigator.onLine===false||r.unanswered!==undefined){lockInput('offline',r);lockNow({silent:navigator.onLine!==false})}
   }
   freezeInput(r);r.writable=false;setOwnsEditor(false);setClickToType(false);r.ackedVersion=undefined
   const captured=r.coordinator?await r.coordinator.revokeWrite():true
   r.frozenRevision=r.coordinator?.frozenCopy()?.editorRevision
   if(captured){r.mayHold=false;lockKept(r)}
   if(!live(r))return false
   // A failed capture keeps the live iframe and local data. It cannot authorize custody transfer.
   if(!captured){
    r.blocked=true
    if(await r.port.setReadOnly(true,r.abort.signal)!==true)throw Error('native_read_only_unconfirmed')
    if(!live(r))return false
    r.nativeReadOnly=true;freezeInput(r);setRetainedBuffer(true);setBusy(false)
    r.retirementFinished=true;setError('The draft cannot be captured safely. The handover did not happen.');display(r);setBusy(false);return false
   }
   // The capture is confirmed. A teardown of this editor (its own abort, the page leaving) ends a pending access change
   // and closes the port, so the editor can write nothing more: that is as safe as read-only, and the retirement ends
   // here instead of failing every later suspension.
   let readOnly:boolean
   try{readOnly=await r.port.setReadOnly(true,r.abort.signal)===true}catch(cause){if(live(r))throw cause;return false}
   if(!readOnly)throw Error('native_read_only_unconfirmed')
   r.nativeReadOnly=true
   if(!live(r))return false
   if(r.capture){keptRecoveries=true;setRecoveries(rows=>[...rows,{draft:r.capture!,actions:['compare','copy'],savedAt:r.capturedAt??Date.now()}])}
   if(closeJournal){await r.coordinator?.close();if(!r.coordinator)await r.journal?.close();r.coordinator=undefined;r.journal=undefined}
   r.retirementFinished=true;resumeViewing(r);display(r);return true
   })()
   r.retiring=retiring;setHostRetiring(true)
   // A failed retirement stays closed; its callers end in a disconnected editor.
   void retiring.then(()=>{if(r.retirementFinished)setHostRetiring(false)},()=>{})
   return retiring
  }
  // keepLocal: the realtime Sheet's "Load the latest version": its unsaved work stays as a local draft instead of being saved.
  prepareLeave.current=async options=>{
   let outcome:NativeLeaveOutcome|undefined
   // Asked anew, it is decided anew, unless somebody else still waits: one who was let go meanwhile is about to go.
   if(!leavesAsked++)mayGo=false
   try{return outcome=await letOut(options)}
   finally{
    leavesAsked--
    // Whoever may leave is about to go, also when another one who asked meanwhile stays, whichever is answered first.
    // A page that stays all the same gets the view back, some time after the last answer.
    if(outcome&&nativeLeaveCloses(outcome))mayGo=true
    clearTimeout(unlockSoon)
    if(mayGo)unlockSoon=setTimeout(unlockView,LEFT_STAYS_MS);else unlockView()
   }
  }
  const letOut:typeof prepareLeave.current=async(leaveOptions={})=>{
   leaveRestore.current()
   const staying=()=>leaveOptions.staying?.aborted===true,stays:NativeLeaveOutcome={state:'unsaved',reason:'save-unconfirmed'}
   // The Sheet can't be edited yet, but it keeps what is typed until it can. Its word that a key was typed takes a
   // moment; when none was, there is nothing to wait for, even while editing is still starting.
   const typed=(r:Runtime)=>mayEditSoon.current&&(r.held===true||Date.now()-(r.keysLostAt??-Infinity)<KEYS_LOST_MS)
   const untouched=()=>{const r=current;return !dead&&!transition&&!!r&&live(r)&&sessionApplication==='gridcraft'&&!typed(r)&&!r.unlocking&&!r.writable&&!r.coordinator&&!r.retiring&&!r.blocked&&!r.capture}
   if(!leaveOptions.keepLocal&&untouched()){
    await new Promise(resolve=>setTimeout(resolve,KEY_REPORT_MS))
    if(untouched())return {state:'left'}
   }
   // Whoever leaves does not wait for Word to say that it has the keyboard.
   keyboardWait?.abort()
   // An acquire or another access change in progress finishes first; leaving decides on its outcome.
   const settleBy=Date.now()+LEAVE_SETTLE_MS,holding=current?.held?current:undefined
   while(!dead&&!staying()&&(acquiring||transition)&&Date.now()<settleBy){
    await new Promise(resolve=>setTimeout(resolve,100))
    // The Sheet gave up on the keys it held: waiting longer brings nothing back.
    if(holding&&holding===current&&!holding.held&&!holding.writable)return {state:'unsaved',reason:'local-only'}
   }
   const r=current
   if(dead||!r)return {state:'left'}
   if(staying())return stays
   if(acquiring||transition)return {state:'busy'}
   // A capture that failed, or a draft kept after writing ended: the change is only in this browser.
   if(r.blocked)return {state:'unsaved',reason:'local-only'}
   if(!r.writable&&!r.retiring&&typed(r)){r.keysLostAt=undefined;return {state:'unsaved',reason:'local-only'}}
   if(!r.coordinator&&!r.retiring)return r.capture?{state:'unsaved',reason:'local-only'}:{state:'left'}
   transition=true
   let flushed=false,savedRevision=r.revision,reopens=false,left=false
   // Whoever stays goes on typing at once, also while the save they did not wait for is still under way.
   const word=sessionApplication==='wordcraft'
   const unlock=()=>{if(live(r)&&r.writable&&!r.retiring&&owns(viewNow,r.generation)&&r.phase?.phase!=='read-only'){endPause(r);resumeViewing(r)}}
   leaveOptions.staying?.addEventListener('abort',unlock)
   try{
    // The keys typed before editing started are still going in: a save now would be one without them.
    const replayed=r.replayUntil!==undefined&&!leaveOptions.keepLocal
    if(replayed){
     while(live(r)&&!staying()&&Date.now()<r.replayUntil!)await new Promise(resolve=>setTimeout(resolve,20))
     if(staying())return stays
     r.replayUntil=undefined
    }
    // A key that reached Word but not its document yet: the save would be one without it. An arrow or a copy ends
    // here without a change. Without an answer nobody knows, so the document is not left as if nothing had happened.
    if(r.writable&&!leaveOptions.keepLocal&&r.port.inputPending){
     const given=new AbortController(),stay=()=>given.abort()
     leaveOptions.staying?.addEventListener('abort',stay)
     const outcome=await r.port.settleInput!(given.signal,INPUT_SETTLE_MS).finally(()=>leaveOptions.staying?.removeEventListener('abort',stay))
     if(staying())return stays
     if(outcome==='unclear')return dead?{state:'left'}:{state:'unsaved',reason:'local-only'}
    }
    // Leaving inside Crewship finishes the save first: the lease goes back only after the server confirmed it.
    // A save that fails keeps the lease, the editor and its local draft, and the save state says why.
    // A realtime Sheet has no lease to give back, but closing it or leaving its chat saves at once all the same
    // instead of waiting out the autosave (or leaving the change behind as a local draft).
    if(!(realtimeSheet&&leaveOptions.keepLocal)&&r.writable&&!r.retiring&&owns(viewNow,r.generation)){
     const saved=await flushBeforeTransfer(r).catch(()=>false)
     if(staying()){unlock();return stays}
     if(!saved){
      unlock()
      // The editor itself refused the change (its banner says why): nothing went to the server to confirm.
      if(refusedSave.current)return {state:'unsaved',reason:'save-refused'}
      // Refused by the server (a conflict, no space): that save never finishes, the change is only in this editor.
      const phase=savePhase.current()
      return {state:'unsaved',reason:phase==='saving'||phase==='uncertain'?'save-unconfirmed':'local-only'}
     }
     flushed=true;savedRevision=r.revision
    }
    // From here on the editor is locked for good: only for somebody who still leaves.
    if(staying())return stays
    if(sessionApplication==='gridcraft'&&!leaveOptions.keepLocal)pauseInput(r)
    if(!await retireWrite(r))return dead?{state:'left'}:{state:'unsaved',reason:'local-only'}
    if(!live(r))return dead?{state:'left'}:{state:'unsaved',reason:'local-only'}
    // Whoever stayed while it was being locked gets a realtime Sheet back by opening it: it has no button to start
    // editing. Only once the server has everything: a change that is just in this browser stays on screen.
    if(staying()&&realtimeSheet&&!dead&&!r.capture){reopens=true;setReopened(n=>n+1);return stays}
    // The Sheet says so right after it is locked when some of those keys had not gone in.
    if(replayed){await new Promise(resolve=>setTimeout(resolve,KEY_REPORT_MS));if(r.heldLost){
     // Editing a realtime Sheet starts by opening it: whoever stays gets it back that way.
     if(realtimeSheet&&!dead){reopens=true;setReopened(n=>n+1)}
     return {state:'unsaved',reason:'local-only'}
    }}
    // Writing had ended before this could save (the edit access was lost): what was typed last is only a local draft.
    // After a save only a change made since counts: a Sheet's file is never byte for byte the same twice.
    if(r.capture&&(!flushed||r.revision!==savedRevision)&&!leaveOptions.keepLocal)return {state:'unsaved',reason:'local-only'}
    left=true
    setTimeout(()=>{
     if(dead||!live(r)||authSuspended)return
     if(realtimeSheet&&!r.capture&&!r.blocked)setReopened(n=>n+1)
     else endPause(r)
    },LEFT_STAYS_MS)
    if(realtimeSheet)return {state:'left'}
    if(!holds(viewNow,r.generation))return {state:'left'}
    if(flushed)leaveOptions.kept?.()
    if(await releaseConfirmed(r.generation))return {state:'released'}
    // Saved, but the release was not confirmed: ask once more as the editor goes (keepalive), and otherwise
    // the lease lapses at its expiry. Opening the document again then takes it at the next generation.
    if(client.releaseOnExit?.(r.generation))releasedGeneration=r.generation
    return {state:'release-unconfirmed'}
   }catch{
    if(live(r))setError('The local draft could not be captured. The editor is still open.')
    return {state:'unsaved',reason:'local-only'}
   }finally{
    leaveOptions.staying?.removeEventListener('abort',unlock);transition=false
    // It could not leave: what is only in this browser has to be within reach again.
    if(!left&&!reopens&&(word||!authSuspended))endPause(r)
   }
  }
  async function suspendForAuth(){
   authSuspended=true;invalidateCheck();clearInterval(keptDraftWatch);readLossAbort.abort();setAuthEnded(true);setClosedOffer(false);readAccess(false);endDraftHold()
   const r=current
   if(r){freezeInput(r);unseen(r)}
   // A read-only editor kept on screen through a network loss goes now, as it would have gone at the loss.
   if(offlineHold&&r&&!r.blocked&&!r.writable&&!r.retiring){endOfflineHold();detach(r);current=undefined}
   // Another retirement may already be capturing the only native buffer.
   // Wait for its result: suspension cannot silently succeed ahead of it.
   if(r?.retiring&&!r.retirementFinished&&await r.retiring){if(!dead)stop('Your session ended');return}
   // Writing is retired here, before the connection, so that its capture's result is known. A capture that failed (now
   // or in an earlier retirement) leaves the buffer blocked: the end of a session never depends on the server, so a
   // confirmed local capture is enough; only when even that cannot be confirmed does it refuse.
   if(r&&live(r)&&!r.blocked&&r.writable&&!r.retiring)await retireWrite(r)
   if(r?.blocked&&r.journal&&r.ready&&!dead){
    if(!await keepLocally(r))throw Error('native_auth_draft_capture_unconfirmed')
    stop('Your session ended');return
   }
   await retireConnection('Your session ended')
   if(!dead&&current?.blocked)throw Error('native_auth_draft_capture_unconfirmed')
  }
  /** The frozen buffer, kept in the local journal as the final draft: no save or custody action is replayed. */
  async function keepLocally(r:Runtime):Promise<boolean>{
   // The frame renders while it is captured (#5060) and goes back to how it was if the capture fails: never revealed.
   const visibility=r.frame.style.visibility
   freezeInput(r);unseen(r)
   let draft:NativeDraft
   let persisting=false
   const capturedAt=Date.now()
   try{
    const snapshot=await r.port.snapshot(r.abort.signal)
    draft={applicationId:sessionApplication!,enginePin:r.enginePin,sessionId:r.sessionId,generation:r.generation,baseVersion:r.receiptVersion??r.version,editorRevision:snapshot.editorRevision,bytes:snapshot.bytes.slice(),...(snapshot.format?{format:snapshot.format}:{})}
    await r.port.validate(draft,r.abort.signal)
    persisting=true
    await r.journal!.persist(draft,true,capturedAt)
   }catch(cause){
    // Not even the local copy is confirmed: the suspension refuses with its own code, and the buffer stays in the tab.
    if(live(r)){
     r.frame.style.visibility=visibility
     if(persisting&&sessionApplication==='gridcraft'&&!(cause instanceof LocalDraftReadRevoked)){
      throw new PendingSheetDraftCapture('native_auth_draft_capture_unconfirmed',{cause})
     }
    }
    throw Error('native_auth_draft_capture_unconfirmed')
   }
   if(!live(r))return false
   r.capture=draft;r.capturedAt=capturedAt;r.blocked=false
   if(!r.nativeReadOnly&&await r.port.setReadOnly(true,r.abort.signal)!==true)throw Error('native_read_only_unconfirmed')
   r.nativeReadOnly=true
   await r.coordinator?.close();if(!r.coordinator)await r.journal!.close()
   return true
  }
  async function retireConnection(message:string,offline=false){
   const hadDraft=()=>Boolean((current?.capture||draftOffered)&&!current?.blocked)
   // A failed native port retired writing, not the independent read monitor.
   // Its terminal failure must still hide the retained buffer and copy UI.
   if(dead||networkRetired&&!readOpening&&!nativeFailed)return
   // D3: a lost network keeps the editor on screen, read-only, instead of closing it. Its content was
   // confirmed readable a moment ago; nothing new reaches it until a fresh read is confirmed again.
   const keep=offline&&!nativeFailed&&!authSuspended
   readAccess(false)
   // Somebody who only reads has nothing to be told about typing.
   if(keep&&current&&(current.writable||current.unanswered!==undefined||current.retiring&&!current.retirementFinished||inputLocked()||realtimeSheet&&viewNow.can_edit===true))lockInput('offline',current)
   if(current){freezeInput(current);if(!keep)unseen(current)}
   proveReadLoss()
   readOpening=false;readOpeningAbort?.abort()
   endRenewal()
   networkRetired=true;setConnectionRetired(true);setError(keep?undefined:message);clearInterval(reauthorize);clearInterval(leaseWatch)
   if(keep){offlineHold=true;if(current?.writable)editingAtLoss=current.receiptVersion??current.version;setOffline(current?.phase?.dirty||current?.capture?'kept':'clean')}
   const r=current
   // The bound counts from the last confirmed access also while the editor can't answer: its content goes unseen in
   // time, whatever the final capture below waits for. Unseen, not hidden: it still has to be read out.
   if(keep&&r){
    const hide=()=>{if(offlineHold&&current===r&&!dead){unseen(r);setOfflineHidden(true)}},left=lastReadAt+NATIVE_DETECTION_BOUND_MS-Date.now()
    clearTimeout(offlineHide);if(left>0)offlineHide=setTimeout(hide,left);else hide()
   }
   // Retire writing before closing the client so a save whose reply was lost
   // can still be reconciled while the network allows it.
   const retires=Boolean(r&&(r.writable||r.retiring&&!r.retirementFinished))
   const wasWritable=Boolean(r?.writable)
   if(r&&retires){
    if(!await retireWrite(r)){endOfflineHold();setError(message);stop(message);return}
   }
   if(current&&!keep)current.frame.style.visibility='hidden'
   // The lease may lapse before the loss is noticed. That lock is part of it only when nothing was heard from the
   // server since it was asked, also not while the copy was being made: a late answer may name another holder.
   const lockedByLoss=wasWritable||r?.unanswered!==undefined&&client.heard?.()===r.unanswered
   client.close()
   if(dead)return
   if(keep&&offlineHold&&current&&!current.blocked&&current.nativeReadOnly){
    // The editor stays, read-only and inert; its draft (if any) is in the journal. The connection is
    // retried, and at once when the browser is online again.
    // Put back without a question only what this very loss captured, after input had stopped. An older copy, from before
    // a hold or of an editor that was locked already, is offered.
    lostDraft=current.capture?{draft:{...current.capture},fresh:lockedByLoss&&current===r&&current.frozenRevision!==undefined&&current.frozenRevision===current.capture.editorRevision}:undefined
    // Nor does one from an earlier loss that never got back in.
    if(restoreRequest.current&&!restoreRequest.current.asked&&!restoreRequest.current.anyBase)restoreRequest.current=undefined
    // The capture is in the journal: everything typed is kept in this browser, one sentence until the network is back.
    setOffline(lostDraft?'kept':'clean');if(lostDraft)setLocalKept(true)
    lockKept(current)
    const shown=current
    clearTimeout(offlineHide);offlineHide=setTimeout(()=>{if(offlineHold&&current===shown&&!dead){unseen(shown);shown.frame.style.visibility='hidden';setOfflineHidden(true)}},Math.max(0,lastReadAt+NATIVE_DETECTION_BOUND_MS-Date.now()))
    metadataOnly=true;connectionLost=true;setOwnsEditor(false);setUncertain(false);setSavedVersion(undefined);setBusy(false);setLabel(inputLocked()?OFFLINE_PAUSED:lostDraft?'Offline · your changes are kept in this browser':'Offline')
    retryMetadata();return
   }
   if(keep){endOfflineHold();setError(message);if(current){unseen(current);current.frame.style.visibility='hidden'}}
   // A confirmed draft waits for read to be confirmed again, not for a reload.
   if(hadDraft()&&!authSuspended){
    const r=current;if(r){detach(r);void r.coordinator?.close();if(!r.coordinator)void r.journal?.close();current=undefined}
    metadataOnly=true;connectionLost=true;setOwnsEditor(false);setUncertain(false);setSavedVersion(undefined);setBusy(false);setLabel('Editor disconnected · the captured local copy is kept')
    if(!offline)metadataDelay=spread(CLOSED_RETRY_MS)
    setClosedOffer(true);retryMetadata();return
   }
   stop(message);reopenClosed()
  }
  // Nothing here is unsaved, so a new opening replaces the closed one. Whether read was lost is settled first: that
  // answer deletes drafts, and a new opening would drop the question.
  function reopenClosed(){
   // An editor kept with work nobody confirmed is not an ended one: it stays.
   if(!dead)return
   const {at,delay:last}=selfReopened.current,delay=Date.now()-at>CLOSED_CALM_MS?CLOSED_RETRY_MS:Math.min(last*2,METADATA_RETRY_MAX_MS)
   void (readLossCheck??Promise.resolve(false)).then(lost=>{
    if(lost||closed||authSuspended||privacyRetirement)return
    selfReopen=setTimeout(()=>{if(closed||authSuspended||privacyRetirement)return;selfReopened.current={at:Date.now(),delay};setReopened(n=>n+1)},spread(delay))
   })
  }
  retryClosed.current=()=>{
   if(closed||authSuspended||privacyRetirement)return
   if(dead){clearTimeout(selfReopen);setReopened(n=>n+1);return}
   // The draft waits for the next attempt: make it now. One already on its way is left alone.
   if(!metadataOnly||metadataRetry===undefined)return
   clearTimeout(metadataRetry);metadataRetry=undefined;networkRetired=false;void reopenReadOnly().catch(retryMetadata)
  }
  // #4348: the server retired this admission because Page write was removed
  // while read remains. Retire local writing exactly as on lease loss (capture
  // the draft, never send it), then ask the server for a FRESH read admission.
  // Nothing of the old token or lease generation is reused. A refused private
  // read keeps the admission for lease status; any other refusal ends in the
  // ordinary disconnected state with the draft kept.
  async function reopenReadOnly(retry=false){
   if(dead||authSuspended||readOpening||networkRetired&&!(retry&&current?.blocked))return
   realtimeGeneration=undefined;presence.clear();paintPresence()
   const message='Edit access was removed. The document is read-only.'
   networkRetired=true;clearInterval(reauthorize);clearInterval(leaseWatch);viewNow=vacant;setView(vacant);setHandoffRequest(undefined);setOwnsEditor(false);dropPrivateViews()
   if(!metadataOnly)setError(message)
   const r=current
   if(r){freezeInput(r);if(!offlineHold)unseen(r)}
   readAccess(false)
   if(r&&(r.writable||r.retiring&&!r.retirementFinished))await retireWrite(r)
   if(dead)return
   if(authSuspended){stop('Your session ended');return}
   // A failed capture keeps this exact frozen runtime/journal. Re-admit only
   // reading: no new native document, lease, coordinator or writer is created.
   const retained=Boolean(r?.blocked)
   if(r){freezeInput(r);if(!offlineHold||retained)r.frame.style.visibility='hidden'}
   // Before admission: its deadline ends this editor, not the duty to the draft.
   watchKeptDraft()
   client.close();client=createNativeDocumentClient({workspaceId,pageId,...(realtimeChatId?{chatId:realtimeChatId}:{}),previous:client});lastClient.current=client
   const startup=armAdmissionDeadline(),admission=client,operation=new AbortController()
   readOpening=true;readMismatch=false;readOpeningAbort=operation
   const abort=()=>operation.abort(lifetime.signal.reason)
   lifetime.signal.addEventListener('abort',abort,{once:true})
   const valid=()=>!dead&&!authSuspended&&client===admission&&admissionEpoch===startup&&!operation.signal.aborted
   let reread:NativeDocumentSnapshot|undefined
   try{
    const opened=await admission.open(operation.signal);if(!valid())return
    readConfirmed()
    if(opened.applicationId!==sessionApplication){readMismatch=true;throw Error('native_application_changed')}
    // A realtime Sheet back after a lost network may write again under the generation this admission names.
    realtimeGeneration=realtimeSheet&&opened.realtime?.canWrite?opened.realtime.generation:undefined;realtimeReadOnly=opened.realtime?.readOnlyReason
    sessionId=opened.sessionId;watch();if(!valid())return
    if(retained){
     // The frozen frame is private content too: only a confirmed read reveals it.
     // Only an explicit recheck reads; a reconnecting draft hold stays hidden.
     if(metadataOnly&&!retry){
      await currentLease(admission,operation.signal);if(!valid()||current!==r)return
      networkRetired=false;readOpening=false;finishAdmission(startup);setBusy(false);return
     }
     try{await admission.read(operation.signal)}
     catch(cause){
      if(!(cause instanceof Error)||cause.message!=='native_private_read_refused')throw cause
      if(!valid()||current!==r)return
      // The refused frame stays hidden and intact; lease events still reach it.
      metadataOnly=true;dropPrivateViews();setConnectionRetired(true);setRetainedBuffer(true);setError(READ_ONLY_REFUSED);setBusy(false)
      await currentLease(admission,operation.signal);if(!valid()||current!==r)return
      networkRetired=false;readOpening=false;finishAdmission(startup);return
     }
     if(!valid()||current!==r)return
     await currentLease(admission,operation.signal);if(!valid()||current!==r)return
     // Keep input inert even if native read-only could not be confirmed.
     if(offerStale){frameWithdrawn=true;if(!offerCheck)askContent()}
     else{r!.frame.style.opacity='';r!.frame.style.visibility='';readAccess(true)}
     setRetainedBuffer(true)
    }else{
     let snapshot:NativeDocumentSnapshot
     try{snapshot=await admission.read(operation.signal)}
     catch(cause){
      if(!(cause instanceof Error)||cause.message!=='native_private_read_refused')throw cause
      if(!valid())return
      // After a lost stream this refusal may be read loss whose purge never
      // arrives; only a write downgrade holds the draft, and holding offers nothing.
      if(connectionLost){endDraftHold();connectionLost=false;lostDraft=undefined;stop(READ_ONLY_REFUSED);proveReadLoss();return}
      await holdMetadata(admission,operation.signal);if(!valid())return
      metadataDelay=METADATA_RETRY_MS;networkRetired=false;readOpening=false;finishAdmission(startup);return
     }
     if(!valid())return
     await currentLease(admission,operation.signal);if(!valid())return
     await mountEditor(snapshot,viewNow.generation??'1');if(!valid())return
     reread=snapshot
    }
    metadataOnly=false;networkRetired=false;readOpening=false;setConnectionRetired(false);finishAdmission(startup);setBusy(false)
    const resumed=offlineHold&&!retained,draft=lostDraft,editing=editingAtLoss
    offlineHold=false;lostDraft=undefined;editingAtLoss=undefined;setOffline(undefined)
    // Back after a lost network: the editor picks up where it was (resumeAfterOutage), so nothing to read here.
    setError(retained?'Capturing the last changes was not confirmed. The original editor is locked; once read access is confirmed you can download the local copy.':resumed?undefined:connectionLost?'The connection is back. The document is read-only; your unsaved changes are in the draft.':message)
    if(connectionLost)draftOffered=true
    connectionLost=false;metadataDelay=METADATA_RETRY_MS
    if(resumed)setTimeout(()=>resumeAfterOutage(draft,editing,reread),0)
   }catch{if(client===admission&&admissionEpoch===startup&&!dead){proveReadLoss();if(metadataOnly)retryMetadata();else stop(READ_ONLY_REFUSED)}}
   finally{
    lifetime.signal.removeEventListener('abort',abort)
    if(readOpeningAbort===operation){readOpeningAbort=undefined;readOpening=false}
   }
  }
  // No frame or private request survives this; only lease status and the
  // explicit read-loss event still reach this person, and the draft stays theirs.
  async function holdMetadata(admission:typeof client,signal:AbortSignal){
   const r=current,captured=Boolean(r?.capture)
   metadataOnly=true;dropPrivateViews()
   if(r){await r.coordinator?.close();if(!r.coordinator)await r.journal?.close();detach(r);current=undefined}
   if(dead)return
   setConnectionRetired(true);setOwnsEditor(false);setSavedVersion(undefined);setQuota(undefined);setQuotaFull(false);setSaveTrace(undefined);setUncertain(false);setLabel(captured?'Editor disconnected · draft kept':'Editor disconnected');setError(READ_ONLY_REFUSED);setBusy(false)
   // The monitor stays, and the draft stays sealed: seeing a shared version gives
   // no right to unpublished content. Only a confirmed read offers it.
   await currentLease(admission,signal)
  }
  // A lost metadata admission must not end the watch while a draft is held.
  function retryMetadata(){
   if(dead||authSuspended)return
   lockNow({returning:false})
   // Retire the failed admission first, or its stalled read would hold the slot.
   admissionEpoch++;initializing=false;readOpening=false;readOpeningAbort?.abort();readOpeningAbort=undefined;clearTimeout(admissionDeadline)
   networkRetired=true;clearInterval(reauthorize);clearInterval(leaseWatch);client.close();clearTimeout(metadataRetry)
   metadataRetry=setTimeout(()=>{metadataRetry=undefined;networkRetired=false;void reopenReadOnly().catch(retryMetadata)},metadataDelay)
   metadataDelay=Math.min(metadataDelay*2,METADATA_RETRY_MAX_MS)
  }
  retryRead.current=()=>{void reopenReadOnly(true).catch(()=>stop('Access to the local copy was not confirmed.'))}
  refreshAfterTransfer.current=()=>{
   if(dead||transition||networkRetired||current?.writable)return
   void refreshReader().catch(()=>{if(!dead&&!current?.writable)setError(REFRESH_AFTER_TRANSFER)})
  }
  function catchUpReader(){
   if(!readerRefreshNeeded||dead||metadataOnly||networkRetired||initializing||transition||current?.writable||current?.blocked||current&&!current.ready)return
   readerRefreshNeeded=false
   void refreshReader().catch(()=>{if(!dead)stop('The current document cannot be confirmed.')})
  }
  async function refreshReader(){
   if(dead||metadataOnly||networkRetired||transition||current?.writable||current?.blocked||current&&(!current.nativeReadOnly||current.retiring&&!current.retirementFinished))return
   // Both success and failure belong to the reader runtime that started the
   // request. An acquire can replace it without replacing the client. Its late
   // failure must not detach that new writer or interrupt a pending capture.
   const own=client,reader=current
   const obsolete=()=>client!==own||current!==reader||transition||Boolean(current&&(current.writable||current.retiring&&!current.retirementFinished))
   if(readerRefresh?.client===own)return readerRefresh.done
   const refresh={client:own,done:(async()=>{
    // Read after the pause, so what opens is the newest version.
    if(reader&&pace.recent()){await pace.settled(lifetime.signal);if(dead||networkRetired||obsolete())return}
    // This runs every few seconds. An editor that shows an answer of this session only has it confirmed; the server
    // checks the access just the same. After a hand-over the document is read whole.
    const shown=reader?.ready&&!reader.transferVersion&&reader.shown?.version===reader.version?reader.shown:undefined
    let snapshot:NativeDocumentSnapshot|null
    try{snapshot=shown&&own.readChanged?await own.readChanged(shown,lifetime.signal):await own.read(lifetime.signal)}catch(error){if(obsolete())return;throw error}
    if(obsolete()||dead||networkRetired||current?.blocked||current&&!current.nativeReadOnly)return
    if(snapshot&&(snapshot.version!==current?.version||current.ready&&otherEditor(current.shown,snapshot))){
     setBusy(true)
     try{await mountEditor(snapshot,viewNow.generation??'1');pace.opened()}
     catch(error){if(client!==own)return;throw error}
     finally{if(!dead&&!networkRetired&&!transition)setBusy(false)}
    }else if(snapshot&&current?.ready){current.shown=snapshot;current.loadedBytes=snapshot.bytes;describeSnapshot(snapshot)}
    if(!dead&&client===own&&reader?.transferVersion&&current&&BigInt(current.version)>=BigInt(reader.transferVersion)){
     reader.transferVersion=undefined
     setError(message=>message===REFRESH_AFTER_TRANSFER?undefined:message)
    }
   })().finally(()=>{if(readerRefresh===refresh)readerRefresh=undefined;queueMicrotask(catchUpReader)})}
   readerRefresh=refresh
   return refresh.done
  }
  // The person's own earlier session lost its connection: its lease lapses at expires_at, and only then may
  // Edit take it. Read the lease again just after that, so Edit is offered without waiting for the next
  // streamed status. A click meanwhile (reconnect) takes it at the same moment by itself.
  function watchLapse(next:Lease){
   clearTimeout(lapseTimer);lapseTimer=undefined
   if(dead||realtimeSheet||!ownEndedSession(next))return
   const lapse=Date.parse(next.expires_at??'')
   const own=client
   lapseTimer=setTimeout(()=>{
    lapseTimer=undefined
    if(dead||client!==own||transition||acquiring||!ownEndedSession(viewNow))return
    void currentLease(own,lifetime.signal).catch(()=>{})
   },Math.min(16_000,Math.max(1_000,(Number.isFinite(lapse)?lapse-Date.now():0)+300)))
  }
  let unconfirmedTransfer:string|undefined
  async function observeLease(raw:unknown,streamed=false){
   // A failed engine still relies on this monitor for current read authority.
   const next=admissionLease(raw)
   if(nativeFailed)return
   if(streamed)leaseObservation++
   if(unconfirmedTransfer&&(!next.mine||next.generation!==unconfirmedTransfer)){
    unconfirmedTransfer=undefined
    setError(message=>message==='Couldn’t confirm changes.'?undefined:message)
   }
   viewNow=next;setView(next)
   watchLapse(next)
   // What waited for the earlier session's lease to lapse need not wait: nobody holds it any more.
   if(!next.holder){resumeNow?.();reconnectNow?.()}
   const r=current
   // A streamed renewal read late after a main-thread stall can carry a past
   // expiry while custody holds (#4863). Only a custody change retires at once;
   // an expiry-only lapse goes through leaseWatch's bounded server recheck.
   if(r?.writable&&!(streamed?holds:owns)(next,r.generation)){if(!await retireWrite(r))return}
   if(initializing||r&&!r.ready)readerRefreshNeeded=true
   else if(!transition&&!acquiring)await followVersions()
  }
  // While versions come one after another the next one opens in its own time; nothing else waits for it.
  async function followVersions(){
   if(!pace.recent()){await refreshReader();return}
   const own=client
   void refreshReader().catch(()=>{if(!dead&&client===own)void retireConnection('Connection lost. The write is not confirmed.',networkLoss()).catch(()=>stop('Editor access was not confirmed.'))})
  }
  // One take-over at a time (#5104): a later one must never meet the cleanup of
  // an earlier one, which could otherwise release the same-session generation.
  let acquiring=false
  // The reader that is already open becomes the editor only when it shows exactly
  // the bytes just read: the same version it was opened with, the same engine and
  // session. Anything else is read and opened fresh. The port stays locked.
  function keepMounted(snapshot:NativeDocumentSnapshot,generation:string):Runtime|undefined{
   const r=current
   if(sessionApplication!=='gridcraft'||snapshot.applicationId!=='gridcraft'||!r||!live(r)||!r.ready||r.writable||r.blocked||!r.nativeReadOnly||r.retiring||r.coordinator||r.journal||r.capture||r.sessionId!==sessionId||r.version!==snapshot.version||r.mountedVersion!==snapshot.version||r.enginePin!==snapshot.enginePin||r.bundle!==JSON.stringify(snapshot.editorBundle??null))return undefined
   const port=r.port as NativeEditorPort&{rebind?:(scope:{sessionId:string;generation:string;baseVersion:string})=>boolean}
   if(port.rebind?.({sessionId,generation,baseVersion:snapshot.version})!==true)return undefined
   r.generation=generation
   return r
  }
  let attempted=false,askingRight=false
  /** The lease is held by this person's own other editor session whose connection closed. The server does not
   * take it over before that lease lapses (it may be a short network drop); without its connection nothing renews
   * it, so it lapses at expires_at. */
  const ownEndedSession=(v:Lease)=>endedOwnSession(v,humanId)
  const dropHeld=(r:Runtime)=>{if(r.held)r.keysLostAt=Date.now();r.held=false;if(live(r)&&!r.writable)void r.port.setReadOnly(true,r.abort.signal).catch(()=>{})}
  // The person clicked or typed in the read-only Sheet. Taking over is the same
  // action as the button; the server decides, and nothing unlocks before it did.
  function editAttempt(r:Runtime,kind:'pointer'|'key'){
   // Editing starts by itself here; what is typed until then waits in the Sheet, and leaving has to know of it.
   if(kind==='key'&&r.retiring&&inputLocked())lockedInput.current!.lost=true
   if(realtimeSheet){if(kind==='key'&&live(r)&&r.ready&&!r.writable&&!r.retiring&&!r.held){r.held=true;r.heldSince=Date.now()}return}
   // Which condition held is kept on the mount: a reason only, never content.
   const why=sessionApplication!=='gridcraft'?'application':!live(r)?'not_live':!r.ready?'not_ready':r.writable?'writing':r.blocked?'blocked':undefined
   if(why){setAttemptState(`ignored:${why}`);return}
   if(kind==='key'&&!r.held){r.held=true;r.heldSince=Date.now()}
   if(acquiring){setAttemptState('ignored:acquiring');return}
   const closed=!readable?'not_readable':offerStale?'offer_stale':networkRetired?'retired':transition?'transition':initializing?'initializing':undefined
   if(closed){setAttemptState(`ignored:${closed}`);dropHeld(r);return}
   // The line above the Sheet says that it can be edited later. What was typed until then is told once it can.
   // The lease refuses everybody meanwhile, so whether this person may edit at all is asked separately.
   // `enabled:false` is also the answer of a server that could not check, so it says nothing about the person.
   if(viewNow.can_edit!==true&&resultsAwaited.current){
    setAttemptState('ignored:calculating');if(kind==='key')r.heldLost=true;dropHeld(r)
    if(!askingRight){askingRight=true;void availabilityNow().then(now=>{
     askingRight=false
     if(dead||current!==r||viewNow.can_edit===true||now?.enabled!==true||now.can_edit!==false)return
     r.heldLost=false;setAttemptState('ignored:viewer');setTakeNotice('viewer')
    })}
    return
   }
   if(viewNow.can_edit!==true){setAttemptState('ignored:viewer');setTakeNotice('viewer');dropHeld(r);return}
   // The person's own lease without this editor writing: the click takes over, as Take over editing does.
   if(viewNow.holder&&!viewNow.mine&&!ownEndedSession(viewNow)){setAttemptState('ignored:held');setTakeNotice('held');dropHeld(r);return}
   if(viewNow.holder&&!viewNow.mine){reconnect();return}
   setAttemptState('taking');setTakeNotice('taking');attempted=true
   control.current('acquire',{},taken=>{attempted=false;if(dead||taken)return;setTakeNotice(undefined);if(current)dropHeld(current)})
  }
  // The lease is still held by this person's own earlier editor whose connection closed (a closed panel, a
  // reload, a dropped network). The server hands it over at a new generation once it lapses, or at once if that
  // admission ended; until then this says editing starts when it ends, and asks once more at the lapse. An editor
  // of the same person that is connected again is never taken.
  // resumed: the editor taking its editing back by itself after a lost network; the bar says so (D15).
  function reconnect(retried=false,resumed=false){
   setAttemptState('taking');if(!resumed)setTakeNotice('reconnecting');attempted=true;quietAcquire=true
   control.current('acquire',{},taken=>{
    attempted=false;quietAcquire=false
    if(dead||taken)return
    // The person is asked first (RestoreOverUnseen): nothing takes over by itself meanwhile.
    if(askingAgain){setResuming(false);setTakeNotice(undefined);return}
    const lapse=Date.parse(viewNow.expires_at??'')
    const stillEnded=!viewNow.mine&&(!viewNow.holder||ownEndedSession(viewNow))
    if(retried||!stillEnded){setResuming(false);setTakeNotice(viewNow.holder&&!viewNow.mine?'held':undefined);if(current)dropHeld(current);return}
    clearTimeout(reconnectTimer)
    const again=()=>{
     reconnectTimer=undefined;reconnectNow=undefined
     const now=current
     if(dead||!now||!live(now)||viewNow.mine){if(!dead){setResuming(false);setTakeNotice(undefined)}return}
     if(viewNow.holder&&!ownEndedSession(viewNow)){setResuming(false);setTakeNotice('held');dropHeld(now);return}
     reconnect(true,resumed)
    }
    reconnectTimer=setTimeout(again,Math.min(16_000,Math.max(1_000,(Number.isFinite(lapse)?lapse-Date.now():0)+500)))
    reconnectNow=()=>{reconnectNow=undefined;if(reconnectTimer===undefined)return;clearTimeout(reconnectTimer);reconnectTimer=setTimeout(again,0)}
   })
  }
  // D3: back after a lost network. What writing left in this browser goes back into the editor and is saved,
  // when nothing changed meanwhile: the server is still on the version it was made on, and nobody else edits.
  // Otherwise it stays kept, and the bar offers it ("Restore", or who edits now).
  // A copy that may lack the latest changes, or was not made by this loss, is never put back without being asked for.
  function resumeAfterOutage(kept:LostDraft|undefined,editing?:string,snapshot?:NativeDocumentSnapshot){
   const draft=kept?.fresh&&!kept.draft.incomplete?kept.draft:undefined
   if(kept&&!draft&&!realtimeSheet)return
   const r=current
   // A realtime Sheet writes again at once. Its kept draft goes back into the editor and is saved when the
   // Sheet is still on the version it was made on; otherwise it is offered (Restore, merged by the server).
   if(realtimeSheet){
    if(dead||networkRetired||transition||acquiring||!snapshot||!r||!r.ready||r.writable||r.blocked||viewNow.can_edit!==true)return
    if(draft&&draft.applicationId===sessionApplication&&draft.baseVersion===r.version)restoreRequest.current={sessionId:draft.sessionId,editorRevision:draft.editorRevision,baseVersion:draft.baseVersion}
    void enableRealtime(snapshot,r).catch(()=>{if(!dead)setRealtimeDetail('Editing could not start. Reopen the Sheet to try again.')})
    return
   }
   // D14: nothing unsaved, but this tab was editing: it takes the editing back when the document is still
   // on that version and nobody else took it meanwhile. Otherwise the bar says it is view only.
   if(!draft&&editing!==undefined&&!realtimeSheet&&!dead&&!networkRetired&&!transition&&!acquiring&&r&&r.ready&&!r.writable&&!r.blocked&&viewNow.can_edit===true&&r.version===editing){
    if(viewNow.holder&&!viewNow.mine&&!ownEndedSession(viewNow))return
    resumeEditing()
    return
   }
   if(!draft||realtimeSheet||dead||networkRetired||transition||acquiring||!r||!r.ready||r.writable||r.blocked||viewNow.can_edit!==true||draft.applicationId!==sessionApplication||draft.baseVersion!==r.version)return
   if(viewNow.holder&&!viewNow.mine&&!ownEndedSession(viewNow))return
   restoreRequest.current={sessionId:draft.sessionId,editorRevision:draft.editorRevision,baseVersion:draft.baseVersion}
   resumeEditing()
  }
  // D15: the lease is still this tab's earlier session's until it lapses (its stream only closed with the
  // network), and the server refuses a take-over before then. Ask once it has lapsed instead of being refused
  // first, and say meanwhile that editing is being resumed rather than "View only".
  function resumeEditing(){
   clearTimeout(resumeTimer);resumeTimer=undefined
   setResuming(true)
   const take=()=>{
    if(viewNow.holder&&!viewNow.mine)reconnect(false,true)
    else control.current('acquire',{},taken=>{if(!dead&&!taken)setResuming(false)})
   }
   const lapse=Date.parse(viewNow.expires_at??'')
   if(!ownEndedSession(viewNow)||!Number.isFinite(lapse)||lapse<=Date.now()){take();return}
   const own=client
   const lapsed=()=>{
    resumeTimer=undefined;resumeNow=undefined
    const r=current
    if(dead||client!==own)return
    // Someone else took it meanwhile, or this editor is no longer the one to resume: the bar says who edits.
    if(!r||!live(r)||r.writable||transition||acquiring||viewNow.holder&&!viewNow.mine&&!ownEndedSession(viewNow)){restoreRequest.current=undefined;setResuming(false);return}
    take()
   }
   resumeTimer=setTimeout(lapsed,Math.min(16_000,lapse-Date.now()+500))
   resumeNow=()=>{resumeNow=undefined;if(resumeTimer===undefined)return;clearTimeout(resumeTimer);resumeTimer=setTimeout(lapsed,0)}
  }
  // A reader that opened (a reload, a fresh page) says right away that this browser keeps unsaved changes of
  // this document, without Edit first. Read only: the journal is opened, read and closed; nothing is erased.
  function peekDrafts(r:Runtime){
   const application=sessionApplication,bytes=r.loadedBytes,own=client
   if(realtimeSheet||dead||!application||!bytes||viewNow.can_edit!==true)return
   void peekNativeRecovery({human:humanId,workspace:workspaceId,page:pageId,applicationId:application},{signal:lifetime.signal}).then(rows=>notCommitted(rows,bytes)).then(rows=>{
    if(!rows.length||dead||client!==own||current!==r||r.writable||r.journal||acquiring||keptRecoveries||!readable)return
    offerRecoveries(rows)
   }).catch(()=>{/* Nothing to say: Edit still offers what the journal holds. */})
  }
  // latest: a newer version than the one on screen, which the last try found.
  restoreDraft.current=(recovery,latest)=>{void(async()=>{
   const r=current
   // The page itself comes back with a version the person was not asked about, or with a press that had to wait.
   if(!carriedOn){restoreLeft=false;pressedAway=false}
   // A realtime Sheet: what this editor holds is saved first, then the Sheet opens again on the kept draft and
   // saves it through the server's merge (a cell the agent changed meanwhile shows as a conflict to Compare).
   if(realtimeSheet){
    if(dead||networkRetired||transition||acquiring||!readable||offerStale||!r||!r.ready||r.blocked||viewNow.can_edit!==true||!sessionApplication||!restorableDraft(recovery,{applicationId:sessionApplication,format:r.format}))return
    transition=true;setBusy(true);setError(undefined)
    try{
     if(r.writable){
      if(!await flushBeforeTransfer(r))throw Error('restore_save_unconfirmed')
      if(!await retireWrite(r))return
     }
     restoreRequest.current={source:recovery.source,sessionId:recovery.draft.sessionId,editorRevision:recovery.draft.editorRevision,baseVersion:recovery.draft.baseVersion,anyBase:true}
     await reopenRealtimeAfterMutation()
    }catch{
     restoreRequest.current=undefined
     if(dead)return
     if(live(r)&&r.writable&&r.phase?.phase!=='read-only')resumeViewing(r)
     setError('Restoring your changes was not confirmed. They stay in this browser.')
    }finally{transition=false;endSaving();if(!dead)setBusy(false)}
    return
   }
   // Right after editing stopped the document opens again to view. A press on Restore just then counts once it is open.
   if(!realtimeSheet&&!dead&&transition&&!acquiring&&r&&r.nativeReadOnly&&!r.writable){restoreNext={recovery,latest};return}
   if(realtimeSheet||dead||networkRetired||transition||acquiring||!readable||offerStale||!r||!r.ready||r.writable||r.blocked||viewNow.can_edit!==true||!sessionApplication||!restorableDraft(recovery,{applicationId:sessionApplication,format:r.format}))return
   if(viewNow.holder&&!viewNow.mine&&!ownEndedSession(viewNow)){setTakeNotice('held');return}
   const over=latest??r.version,newer=recovery.draft.baseVersion!==over
   if(newer){
    if(askingRestore)return
    askingRestore=true
    let own=false
    const readVersions=async(signal:AbortSignal)=>{
     const listed=await client.versions(signal),author=listed&&typeof listed==='object'?listed.versions.find(saved=>saved.version===over)?.author:undefined
     own=author?.kind==='human'&&(author.actorId===`user:${humanId}`||author.actorId===humanId)
     return listed
    }
    try{if(!await confirmRestoreOverNewer(recovery.draft.baseVersion,over,await readHistoryState(readVersions,readLossAbort.signal),own))return}
    finally{askingRestore=false}
   }
   // The reader may have moved to a newer version while the question was open. The answer still counts:
   // the take-over reads the document again and asks about a version the person was not told about.
   const now=current
   if(restoreLeft||dead||networkRetired||transition||acquiring||!readable||offerStale||!now||!now.ready||now.writable||now.blocked||viewNow.can_edit!==true||!sessionApplication||!restorableDraft(recovery,{applicationId:sessionApplication,format:now.format}))return
   if(viewNow.holder&&!viewNow.mine&&!ownEndedSession(viewNow)){setTakeNotice('held');return}
   restoreRequest.current={source:recovery.source,sessionId:recovery.draft.sessionId,editorRevision:recovery.draft.editorRevision,baseVersion:recovery.draft.baseVersion,asked:true,...(newer?{over}:{})}
   if(viewNow.holder&&!viewNow.mine)reconnect();else control.current('acquire',{})
  })()}
  async function acquire(realtimeOpen?:{snapshot:NativeDocumentSnapshot;runtime:Runtime},reacquired?:Lease){
   if(realtimeSheet&&!realtimeOpen)throw Error('realtime_admission_required')
   if(acquiring)throw new AcquireFailure('busy',undefined,Error('acquire_in_progress'))
   // Startup limits must never detach a writer's uncaptured buffer.
   if(current&&(current.writable||current.blocked||!current.nativeReadOnly))throw Error('unsaved_editor_replacement')
   acquiring=true
   if(!realtimeOpen)setOpeningToEdit(true)
   // The view stays on screen while the editor opens, but nothing typed there would be kept: no caret, no keys.
   const leaving=!realtimeOpen&&sessionApplication==='wordcraft'&&current&&live(current)&&current.ready?current:undefined
   if(leaving){if(document.activeElement===leaving.frame)keyboardOwed.current=identityKey;const away=Boolean(restoreRequest.current?.asked)&&(pressedAway||restoreLeft);keyboardOffered=editAsked&&!away;personLeft=away;leavingView=leaving;if(editAsked&&!away&&document.activeElement instanceof HTMLButtonElement)mount.current?.focus({preventScroll:true});freezeInput(leaving)}
   // What this take-over reached; the one message on screen covers them all.
   let acquireStage='lease'
   const startup=armAdmissionDeadline()
   let taken:string|undefined,mounted:Runtime|undefined,opened:NativeDraftJournal|undefined
   // A realtime Sheet restores a kept draft too (Restore, or back after a lost network).
   const restore=restoreRequest.current
   try{
   const response=realtimeOpen?viewNow:reacquired??leaseView(await client.leaseAction('acquire',{},lifetime.signal))
   // Known before the proof: an open document renews its lease, so one nobody edits with would never lapse.
   if(!realtimeOpen&&owns(response))taken=response.generation!
   const proof=await currentLease(client,lifetime.signal)
   if(!owns(response)||!owns(proof,response.generation!))throw Error('lease_not_current')
   // Never import an old local draft. A new generation begins from a fresh server whole read.
   acquireStage='read'
   const snapshot=realtimeOpen?.snapshot??await client.read(lifetime.signal)
   // A kept draft asked for (Restore, or the editor resuming after a lost network): the journal is read
   // first, so the editor opens on that draft instead of the server version and saves it (D3).
   let restoreRow:NativeRecovery|undefined,early:NativeRecovery[]|undefined
   if(restore){
    acquireStage='journal'
    const owner=client
    opened=await openJournalWithRetry(signal=>openNativeDraftJournal({human:humanId,workspace:workspaceId,page:pageId,applicationId:snapshot.applicationId},{signal}),{alive:()=>!dead&&client===owner,signal:lifetime.signal})
    acquireStage='recovery'
    early=await retireCommitted(opened,await recoveryIndex(opened),snapshot.bytes)
    const found=early.find(row=>sameDraft(row,restore)&&restorableDraft(row,snapshot))
    if(found&&(restore.anyBase||found.draft.baseVersion===snapshot.version||restore.over===snapshot.version))restoreRow=found
    else if(found&&restore.asked)throw new RestoreOverUnseen(found,snapshot.version)
   }
   // Before the second editor opens there is nothing to undo.
   if(restore?.asked&&restoreLeft)throw new RestoreLeft()
   acquireStage='mount'
   const kept=restoreRow?undefined:realtimeOpen?.runtime??keepMounted(snapshot,proof.generation!),heldInput=current?.held===true
   // A realtime Sheet opens a kept draft on the version it was made on: its save then goes through the server's
   // merge, so what the agent saved meanwhile stays and a cell both changed shows as a conflict to Compare.
   const restoredOn=restoreRow&&realtimeOpen?restoreRow.draft.baseVersion:snapshot.version
   const r=kept??await mountEditor(restoreRow?{...snapshot,bytes:(await selectedDraft(restoreRow,opened)).bytes,version:restoredOn}:snapshot,proof.generation!);mounted=r
   acquireStage='journal'
   // A slow browser store gets a bounded number of attempts; a late answer
   // of an abandoned attempt is closed and never unlocks this editor (#5104).
   const journal=opened??await openJournalWithRetry(signal=>openNativeDraftJournal({human:humanId,workspace:workspaceId,page:pageId,applicationId:snapshot.applicationId},{signal}),{alive:()=>live(r),signal:lifetime.signal});opened=journal
   if(!live(r)){await journal.close();return}
   acquireStage='recovery'
   r.journal=journal;privacyJournal=journal;const recovery=early??await retireCommitted(journal,await recoveryIndex(journal),snapshot.bytes);if(!live(r)){await journal.close();return}if(carrying){const {draft}=carrying;carrying.rows=recovery.filter(row=>!row.overlap&&sameDraft(row,draft))}offerRecoveries(recovery.filter(row=>row!==restoreRow&&!carrying?.rows.includes(row)))
   acquireStage='final-proof'
   const finalProof=await currentLease(client,lifetime.signal)
   if(!live(r)){await journal.close();return}
   if(!owns(finalProof,r.generation)){await journal.close();r.journal=undefined;throw Error('lease_not_current')}
   acquireStage='writable'
   // A workbook file saves as its format, 10 s after the last change: each save is the whole file.
   const workbook=workbookFile(snapshot)
   // A restored draft is not the server version: never seeded as its rendition, so it is saved.
   // D11: a Sheet opened on a kept draft saves that draft's changes: the editor itself starts with none.
   const carried=restoreRow&&workbook?{carried:{touched:restoreRow.draft.touched??'unknown' as const,base:restoreRow.draft.touchedBase??restoreRow.draft.baseVersion}}:{}
   setCopyRefused(undefined)
   const work:EditorWork={edits:0,unanswered:new Set(),dirty:false},exported=new Map<string,number>();r.work=lastWork=work
   let lastExported=0
   const transport={...client,...notedTransport(client,work,revision=>exported.get(revision)??lastExported)}
   const coordinator=createSingleEditorSave({drawn:()=>drawn(r.frame),workspaceId,pageId,applicationId:snapshot.applicationId,...(workbook?{format:workbook.format,idleMs:WORKBOOK_IDLE_MS}:{}),...carried,onKept(kept){if(live(r))setLocalKept(kept)},onCopyRefused(why){if(live(r))setCopyRefused(why)},enginePin:snapshot.enginePin,baseVersion:restoredOn,loaded:{bytes:snapshot.bytes,...(r.mountedState&&!restoreRow?{mountedState:r.mountedState}:{})},generation:r.generation,sessionId,journal:wrapJournal(journal,r),engine:{copies:()=>!nativeFailed&&r.port.copies===true&&r.port.copy!==undefined,copy:signal=>r.port.copy!(signal),snapshot:async(signal,id)=>{if(nativeFailed)throw Error('native_engine_retired');const edits=work.edits,taken=await r.port.snapshot(signal,id);exported.delete(taken.editorRevision);exported.set(taken.editorRevision,lastExported=edits);if(exported.size>32)exported.delete(exported.keys().next().value!);return taken},validate:(draft,signal)=>nativeFailed?Promise.reject(Error('native_engine_retired')):r.port.validate(draft,signal)},transport,
    ...(realtimeSheet&&realtimeOpen?{async adoptMerged(save,captureId){
     if(!live(r)||!r.writable||!r.port.adoptMerged)throw Error('native_merge_unavailable')
     // Adoption imports the canonical XLSX just as opening a workbook does.
     const adoptionBudget=nativeOpenBudget(save.bytes.byteLength,'file').stepMs
     const adopted=await r.port.adoptMerged(save,captureId,r.abort.signal,adoptionBudget).catch((error:unknown)=>{
      if(live(r)&&error instanceof Error&&(error.message==='head_range_conflict'||error.message==='stale_base'||error.message==='too_large'))r.port.saveFailed(captureId,`The updated ${nounNow.current} could not be opened.`)
      throw error
     })
     if(!live(r)||!r.writable)throw Error('native_merge_retired')
     setCompareFailed(false)
     r.savedRevision=adopted.savedRevision;r.revision=adopted.revision;r.version=save.receipt.version
     r.ackedVersion=save.receipt.version;setOpenedVersion(save.receipt.version)
     const adoptedClean=Promise.resolve(!adopted.dirty)
     r.receiptAck=adoptedClean;r.receiptVersion=save.receipt.version
     r.lastAck=adoptedClean;r.lastAckVersion=save.receipt.version
     return {nativeState:adopted.dirty?adopted.savedRevision:adopted.revision,dirty:adopted.dirty}
    },
    onConflict(recovery){
     if(!live(r))return
     keptRecoveries=true
     if(resolvingMerge){resolvingMerge.push(recovery);return}
     setRecoveries(rows=>[...rows,recovery])
    }}:{}),
    ...(workbook?{onDiscardCapture(captureId:string){if(live(r))r.port.saveFailed(captureId,'This capture is no longer needed.')}}:{}),
    onTransportSettled(){agentQueue.settled()},
    // Read from the capture the server just stored, after the save and apart from it; Stop editing does not end it.
    ...(workbook?{onStored({bytes,touched}:NativeDraft,replaced:Parameters<typeof withoutRanges>[1]){
     // The changed cells are not known: what was said may no longer hold.
     if(!Array.isArray(touched)){entryScan.current=entryScan.current.then(()=>setEntries(null));return}
     if(!touched.length)return
     entryScan.current=entryScan.current.then(async()=>{const read=withoutRanges(await readEntries(bytes,touched),replaced);if(entrySheet.current!==identityKey)return;const found=newEntries(read,entryDates.current);setEntries(before=>mergeEntries(before,touched,found))}).catch(()=>{})
    }}:{}),
    onRetiredTicket(requestId){if(live(r))r.port.saveFailed(requestId,'The server did not save this change.')},
    onState(state){noteWork(r.work,state);r.phase=state;display(r);
     // Refused because the Sheet moved on: replay what was saved meanwhile and save on top, at most 3 times in a row (then the conflict shows).
     if(state.phase==='draft'&&state.reason==='moved'&&r.writable&&(r.movedTries??0)<3){r.movedTries=(r.movedTries??0)+1;agentQueue.moved()}
     else if(state.phase==='draft'&&state.reason==='moved'){if(!dead)setMovedGaveUp(true)}
     else if(state.phase==='saved'){r.movedTries=0;if(!dead)setMovedGaveUp(false)}
     if(state.phase==='read-only'&&r.writable&&!transition)retireLost(r)},
    onReceipt(receipt,captureId){
     const edit=r.edit
     const acknowledgement=(async()=>{
      if(!live(r)||!r.writable)return false
      try{
       const acknowledged=await (captureId===undefined?r.port.ack(receipt):r.port.ack(receipt,captureId))
       if(!live(r)||!r.writable)return false
       if(!acknowledged){failNative(r,'The editor confirmation failed. The last changes are not confirmed; the original editor stays locked.');return false}
       r.savedRevision=receipt.editorRevision
       if(r.edit===edit)r.ackedVersion=receipt.version
       display(r);return r.edit===edit
      }catch{if(live(r))failNative(r,'The editor confirmation failed. The last changes are not confirmed; the original editor stays locked.');return false}
     })()
     r.receiptAck=acknowledgement;r.receiptVersion=receipt.version;r.lastAck=acknowledgement;r.lastAckVersion=receipt.version
     return acknowledgement
    },
   });r.coordinator=coordinator
   if(r.inputWaiting)coordinator.inputWaiting(true)
   if(typeof navigator!=='undefined'&&navigator.onLine===false)coordinator.setOffline(true)
   if(concealed===r)coordinator.hold()
   // A kept frame stays focused and holds the keys itself until it is unlocked.
   if(!kept)freezeInput(r)
   // A runtime already retiring (a custody transfer began) never becomes writable.
   if(r.retiring)throw Error('runtime_retiring')
   // The deadline of the whole take-over must not end an editor that still has its own time to turn writable.
   stretchAdmissionDeadline((r.port.writeAccessMs??0)+10000)
   askFromNowOn();r.unlocking=true;r.heldLost=false;r.heardChange=false
   if(sessionApplication==='wordcraft')flushSync(()=>setWordUnlocking(true))
   if(await r.port.setReadOnly(false,r.abort.signal)!==false)throw Error('native_write_unconfirmed')
   if(!live(r))return
   r.nativeReadOnly=false
   if(!owns(viewNow,r.generation)){
    const captured=await coordinator.revokeWrite()
    if(await r.port.setReadOnly(true,r.abort.signal)!==true)throw Error('native_read_only_unconfirmed')
    r.nativeReadOnly=true;r.blocked=!captured;setHostBlocked(r.blocked);resumeViewing(r);throw Error('lease_not_current')
   }
   if(r.retiring||!live(r)){const captured=await coordinator.revokeWrite();if(await r.port.setReadOnly(true,r.abort.signal)!==true)throw Error('native_read_only_unconfirmed');r.nativeReadOnly=true;r.blocked=!captured;setHostBlocked(r.blocked);throw Error('runtime_retiring')}
   r.transferSaved=false;r.writable=true;if(r.held)r.replayUntil=Date.now()+Math.min(REPLAY_MAX_MS,REPLAY_MIN_MS+REPLAY_SHARE*(Date.now()-(r.heldSince??Date.now())));r.held=false;resumeViewing(r)
   if(asksForKeyboard(r)){
    await keyboardTaken(r)
    // Editing was taken away while Word was asked: whatever did that has already said so.
    if(!live(r)||!r.writable)return
    // On the screen before the next key, not whenever the page gets to it.
    flushSync(()=>setOwnsEditor(true))
   }else setOwnsEditor(true)
   display(r)
   if(workbook&&!r.lineVersion)void refreshLineOffer(r)
   if(attempted)setTakeNotice(!kept&&heldInput?'dropped':'taken')
   if(restore&&restoreRequest.current===restore)restoreRequest.current=undefined
   if(restoreRow){
    // Saved as the person's change on top of the version just read. The old row goes once this editor
    // holds the same work itself: saved on the server, or kept as its own draft.
    // Typed on while it was being saved, it is neither, but the version the server confirmed holds the old row's work.
    const row=restoreRow;r.ackedVersion=undefined
    void coordinator.save().catch(()=>{}).finally(()=>{if(!live(r))return;display(r);if(r.phase?.phase==='saved'||r.capture||r.receiptVersion!==undefined)void journal.discardRecovered(row).catch(()=>{})})
   }
   }catch(cause){
    let released:boolean|undefined
    if(acquireStage==='lease'||acquireStage==='read'||acquireStage==='mount'||acquireStage==='journal'||acquireStage==='recovery'){
     // A journal this take-over opened but never wrote through gives up its
     // exclusive custody now. privacyJournal keeps the closed handle, whose
     // retirement erases only its own row (#4348).
     if(opened){if(mounted?.journal===opened)mounted.journal=undefined;await opened.close().catch(()=>{})}
     // The editor never became writable, so nothing uncaptured is at stake:
     // give the fresh lease back instead of holding a document nobody can
     // edit. The release is fenced by holder and this generation; take-overs
     // are serialized, and no writable editor of this tab may exist.
     if(taken&&!dead&&!current?.writable)released=await releaseUnused(taken)
    }
    if(restore?.asked&&restoreLeft&&(released!==undefined||acquireStage==='lease'))cause=new RestoreLeft()
    // A refused take-over forgets what it was to restore, unless it is retried at the lapse of the earlier session.
    if(restore&&(!quietAcquire||cause instanceof RestoreOverUnseen||cause instanceof RestoreLeft)&&restoreRequest.current===restore)restoreRequest.current=undefined
    throw new AcquireFailure(acquireStage,released,cause)
   }finally{
    acquiring=false;leavingView=undefined;keyboardOffered=false;finishAdmission(startup)
    if(!dead){
     setOpeningToEdit(false);setWordUnlocking(false)
     // Editing did not start: the view can be read, scrolled and copied from again.
     if(leaving&&current===leaving&&live(leaving)&&!leaving.writable&&!leaving.retiring){
      keyboardOwed.current=undefined
      if(readable&&!networkRetired&&!authSuspended&&!offlineHold)resumeViewing(leaving)
     }
    }
   }
  }
  async function enableRealtime(snapshot:NativeDocumentSnapshot,r:Runtime){
   if(!realtimeGeneration||!owns(viewNow,r.generation)){setRealtimeRefused(realtimeReadOnly??'unknown');setRealtimeDetail('You can view this Sheet.');return}
   if(!workbookFile(snapshot)||!sameEngineBuild(r.editorBuild,r.engineBuild)||!SHEET_REALTIME_CAPABILITIES.every(capability=>r.capabilities?.includes(capability))){
    setRealtimeDetail('This editor version does not support live editing.');return
   }
   await acquire({snapshot,runtime:r})
  }
  async function refreshLineOffer(r:Runtime){
   if(!client.sheetAction||!live(r)||!r.writable)return
   const version=r.coordinator?.currentBase()
   r.lineVersion=version
   try{
    const response=await client.sheetAction(r.generation,r.abort.signal)
    const offer:SheetActions=response.ok?await response.json():undefined
    if(live(r)&&r.writable&&r.lineVersion===version)setLineOffer(offer?.version===r.coordinator?.currentBase()?offer:undefined)
   }catch{if(live(r)&&r.lineVersion===version)setLineOffer(undefined)}
  }

  // Reuse the structural reload. A lease editor keeps its own admission and
  // generation. A later head is never treated as proof of this exact action.
  async function reopenRealtimeAfterMutation(expected?:SheetActionReceipt){
   const snapshot=await client.read(lifetime.signal)
   if(expected){
    if(snapshot.version!==expected.version||'sha256:'+await digest(snapshot.bytes)!==expected.contentHash)throw Error('sheet_action_moved')
   }
   const proof=await currentLease(client,lifetime.signal)
   if(expected&&!owns(proof,current?.generation))throw Error('lease_not_current')
   const r=await mountEditor(snapshot,proof.generation??'1',Boolean(expected))
   if(realtimeSheet)await enableRealtime(snapshot,r)
   else await acquire({snapshot,runtime:r})
   if(expected&&(!live(r)||!r.ready||!r.writable||r.mountedVersion!==expected.version))throw Error('sheet_action_not_shown')
  }
  // A release whose answer or proof was lost may still have landed: read the lease again before asking again.
  async function releaseConfirmed(generation:string):Promise<boolean>{
   if(await releaseUnused(generation))return true
   try{const proof=await currentLease(client,lifetime.signal);if(!(proof.mine&&proof.generation===generation))return true}catch{return false}
   return releaseUnused(generation)
  }
  async function releaseUnused(generation:string):Promise<boolean>{
   try{
    await client.leaseAction('release',{generation},lifetime.signal)
    releasedGeneration=generation
    const proof=await currentLease(client,lifetime.signal)
    return !(proof.mine&&proof.generation===generation)
   }catch{return false}
  }
  async function flushBeforeTransfer(r:Runtime):Promise<boolean>{
   if(!live(r))return false
   // An editor that was never unlocked has no native draft to publish.
   if(!r.coordinator)return r.nativeReadOnly&&!r.writable&&!r.capture
   // Whoever leaves says so until they are gone or stay; what else saves first, until it is done (`endSaving`).
   if(!r.paused){savingFor=r;sayPaused(r)}
   let saved=false
   try{return saved=await flushLocked(r,r.coordinator)}finally{if(!saved)endSaving()}
  }
  async function flushLocked(r:Runtime,coordinator:NonNullable<Runtime['coordinator']>):Promise<boolean>{
   freezeInput(r);r.ackedVersion=undefined;r.receiptAck=undefined;r.receiptVersion=undefined;setSavedVersion(undefined)
   await coordinator.flush()
   const acknowledgement=r.receiptAck,version=r.receiptVersion
   // Nothing new to send: the final capture equals the confirmed server version.
   if(!acknowledgement&&!version){
    const confirmed=r.coordinator?.confirmedVersion()
    if(!confirmed||!live(r)||!r.writable||r.phase?.phase!=='saved'||r.phase.dirty)return false
    // A version confirmed by an earlier receipt moves custody only once the editor acknowledged it.
    if(r.lastAckVersion===confirmed&&!(r.lastAck&&await r.lastAck))return false
    if(!live(r)||!r.writable||r.coordinator?.confirmedVersion()!==confirmed)return false
    r.ackedVersion=confirmed;return true
   }
   if(!acknowledgement||!version||!await acknowledgement)return false
   return live(r)&&r.writable&&r.phase?.phase==='saved'&&!r.phase.dirty&&r.ackedVersion===version&&r.receiptAck===acknowledgement
  }
  runLine.current=async(action,base)=>{
   const r=current,own=client
   if(dead||transition||acquiring||!r?.writable||!r.coordinator||!live(r)||r.blocked||r.retiring||!own.sheetAction||!owns(viewNow,r.generation)||refusedSave.current)return
   transition=true
   setLineNote(undefined)
   let sent=false,committed=false,locked=false
   try{
    freezeInput(r)
    if(r.coordinator.currentBase()!==base)throw new ActionRefused('The Sheet changed. Select the range again.')
    if(!await flushBeforeTransfer(r)||!r.ackedVersion||r.capture||r.phase?.dirty||r.blocked||!live(r)||!owns(viewNow,r.generation))throw new ActionRefused('Finish editing and save the cells before changing rows or columns.')
    // Never reinterpret coordinates over a different version, including a
    // concurrent merge during the final save.
    if(r.ackedVersion!==base)throw new ActionRefused('Cells saved. Check the range on the saved Sheet and try again.')
    if(await r.port.setReadOnly(true,r.abort.signal)!==true)throw Error('native_read_only_unconfirmed')
    locked=true;r.nativeReadOnly=true
    if(!live(r)||r.blocked||r.phase?.dirty||r.capture||r.coordinator.confirmedVersion()!==base||client!==own)throw new ActionRefused('The Sheet changed. Check the range again.')
    sent=true
    const receipt=await submitSheetAction(request=>own.sheetAction!(r.generation,lifetime.signal,request),action,base,r.enginePin)
    committed=true
    if(!live(r)||client!==own)throw Error('editor_changed')
    r.writable=false;setOwnsEditor(false);setLineOffer(undefined)
    await r.coordinator.close();r.coordinator=undefined;r.journal=undefined
    await reopenRealtimeAfterMutation(receipt)
    pace.opened()
    setLineUndo(action.action==='undo'?undefined:receipt)
    setLineNote({text:action.action==='undo'?'Change undone.':'Saved. The Sheet reopened and your selection may have moved.'})
   }catch(err){
    if(client!==own)return
    if(sent&&!(err instanceof ActionRefused)){
     if(live(r)){r.writable=false;setOwnsEditor(false);await r.coordinator?.close().catch(()=>{});r.coordinator=undefined;r.journal=undefined;resumeViewing(r)}
     setLineNote({text:committed?'Saved. Refresh to see the latest Sheet.':'The result is unconfirmed. Refresh and check the Sheet before trying again.',refresh:true})
    }else if(live(r)){
     setLineNote({text:err instanceof ActionRefused?err.message:'The change was stopped. Check your saved cells.'})
     if(locked){
      try{
       const proof=await currentLease(own,lifetime.signal)
       if(!live(r)||!r.writable||!owns(proof,r.generation)||await r.port.setReadOnly(false,r.abort.signal)!==false)throw Error('read_only')
       if(live(r)){
        r.nativeReadOnly=false
        // Turning writable takes a while on a slow computer: the lease may have ended or moved meanwhile.
        if(r.retiring||!r.writable||!owns(viewNow,r.generation))await retireWrite(r)
       }
      }catch{if(live(r))failNative(r,`Editing access could not be confirmed. Refresh the ${nounNow.current}.`)}
     }
     if(live(r)){resumeViewing(r);void refreshLineOffer(r)}
    }
   }finally{transition=false;endSaving();if(!dead){setBusy(false);agentQueue.settled()}}
  }
  publishPreview.current=confirmed=>{void(async()=>{
   const r=current
   if(dead||networkRetired||transition||acquiring||!r?.ready||viewNow.can_edit!==true||viewNow.can_share!==true||!owns(viewNow,r.generation)||!r.writable)return
   transition=true;setBusy(true);setError(undefined);setShareAsk(undefined)
   let version:string|undefined
   try{
    if(!await flushBeforeTransfer(r)||!r.ackedVersion||!owns(viewNow,r.generation))throw Error('publish_save_unconfirmed')
    version=r.ackedVersion
    // The answer is for the version the person was asked about; another one asks again.
    if(confirmed===version&&client.decideCalculation)await client.decideCalculation('share_anyway',version,lifetime.signal)
    const receipt=await client.share({workspaceId,pageId,applicationId:sessionApplication!,enginePin:r.enginePin,sessionId,generation:r.generation,baseVersion:version,targetVersion:version},lifetime.signal)
    if(live(r))setPublishedVersion(receipt.version)
   }catch(refused){
    if(dead)return
    if(refused instanceof SheetShareUnconfirmedError&&version)setShareAsk({version,message:refused.message})
    else setError(refused instanceof SheetNotCalculatedError?refused.message:'Publishing the preview was not confirmed. The document and the local draft are kept.')
   }
   finally{transition=false;endSaving();if(live(r)){if(r.writable&&owns(viewNow,r.generation))resumeViewing(r);setBusy(false)}}
  })()}
  // Restore is the existing fenced write under this holder's generation and
  // confirmed base version; the reopened editor then starts from the new head.
  // A2 Compare: the person's kept copy against the Sheet as it is now (the agent's values), and before both when
  // the version history can be read. Read in this page only. Keeping theirs puts their values back into this
  // editor as one unsaved change (Undo takes it back); the next save checks it against the head as any edit.
  let compared:{signal:AbortSignal;edit:number;recovery:NativeRecovery}|undefined
  conflictTools.current={
   async load(recovery,signal){
    const cells=recovery.overlap?conflictCells(recovery.overlap):undefined
    if(!cells)return {error:'Too many cells to compare here.'}
    try{
     // The editor could not take the merged version (a cell was being typed in): what it holds now is the
     // person's latest, so their values are read from a fresh local copy of it.
     const r=current,edit=r?.edit,owner=client,epoch=privateEpoch
     const check=()=>{
      if(signal.aborted||!mayGiveOut()||client!==owner||privateEpoch!==epoch||current!==r||r?.edit!==edit)throw Error('comparison_changed')
     }
     check()
     // Read one workbook at a time. Never substitute the earlier submission
     // for a live revision that changed or could not be captured.
     const mine=await (async()=>{
      if(r&&live(r)&&r.writable&&!r.blocked&&r.coordinator?.mergeBlocked()){
       await r.coordinator.captureLocal()
       check()
       if(!r.capture||r.capture.incomplete||r.capture.editorRevision!==r.revision)throw Error('comparison_changed')
       return readConflictValues(r.capture.bytes,cells)
      }
      const draft=await selectedDraft(recovery)
      check()
      return readConflictValues(draft.bytes,cells)
     })()
     const readCells=(snapshot:{bytes:Uint8Array})=>{check();return readConflictCells(snapshot.bytes,cells)}
     const agent=await owner.read(signal).then(readCells)
     const was=await owner.version(recovery.draft.baseVersion,signal).then(readCells).then(read=>read.values).catch(()=>undefined)
     check()
     const rows:ConflictRow[]=cells.map(cell=>({...cell,mine:mine.get(cellKey(cell))??UNKNOWN,agent:agent.values.get(cellKey(cell))??UNKNOWN,entry:agent.entry.get(cellKey(cell))??UNKNOWN,...(was?{before:was.get(cellKey(cell))}:{})}))
     if(r)compared={signal:r.abort.signal,edit:r.edit,recovery}
     return {rows}
    }catch(error){if(signal.aborted)throw error;return {error:'The values could not be read here.'}}
   },
   async apply(recovery,mine){
    const r=current,again:NativeRecovery[]=[]
    const ensureCurrent=()=>{
     if(!r||!live(r)||!readable||offerStale||privacyRetirement||compared?.signal!==r.abort.signal||compared.recovery!==recovery||compared.edit!==r.edit)throw Error('The Sheet changed. Compare again before applying your choices.')
    }
    ensureCurrent()
    // The editor never took the version the server merged (the person was typing in one of these cells), so
    // nothing has saved since. It takes that version now; the person's choices then go on top of it and the
    // next save goes against the head. The same conflict archived again on the way is this one, already decided.
    if(r&&live(r)&&r.writable&&!r.blocked&&r.coordinator?.mergeBlocked()){
     const caught:NativeRecovery[]=[];resolvingMerge=caught
     let moved=false
     try{moved=await r.coordinator.retryMerge()}finally{resolvingMerge=undefined}
     if(live(r)&&r.edit!==compared?.edit)setRecoveries(rows=>[...rows,...caught])
     ensureCurrent()
     const decided=new Set((recovery.overlap?conflictCells(recovery.overlap):undefined)?.map(cellKey)??[])
     for(const row of caught){
      const cells=row.overlap?conflictCells(row.overlap):undefined
      // The newest copy of the same conflict: it goes only once the person's values are back.
      if(cells&&cells.every(cell=>decided.has(cellKey(cell))))again.push(row)
      else if(live(r))setRecoveries(rows=>[...rows,row])
     }
     // Not taken: the editor still holds that work itself.
     if(!moved&&live(r)){for(const row of again)if(row.source)await r.journal?.discardRecovered(row).catch(()=>{});again.length=0}
     if(!moved||!live(r)||!r.writable)throw Error('The Sheet could not take the latest version yet (finish the cell you are typing in, then try again). Your copy is still kept.')
    }
    if(mine.length){
     try{
      ensureCurrent()
      if(!r||!live(r)||!r.writable||r.blocked)throw Error('Start editing the Sheet to put your values back.')
      if(!recovery.source)throw Error('Your copy could not be kept in this browser, so the Sheet was not changed. Download your copy first.')
      if(transition||acquiring)throw Error('The Sheet is busy. Try again in a moment. Your copy is still kept.')
      const back=mine.filter(row=>canPutBack(row)||sameContent(row.mine,row.agent))
      transition=true;freezeInput(r)
      try{
       const put=back.length?await putProven(r,back,true):'done'
       if(!live(r))throw Error('The Sheet closed. Your copy is still kept.')
       if(put==='changed')throw Error('The Sheet changed. Compare again before applying your choices. Your copy is still kept.')
       if(put==='refused')throw Error('The Sheet could not take your values now (finish the cell you are typing in, then try again). Your copy is still kept.')
       if(back.length<mine.length)throw Error(`${back.length?'The other values are in the Sheet. ':''}${mine.length-back.length===1?'One of your values':`${mine.length-back.length} of your values`} can’t be put back here exactly, so your copy is still kept.`)
       // The copy goes only after the editor's own work is safe without it.
       await r.coordinator?.captureLocal()
       for(const until=Date.now()+PUT_BACK_WAIT_MS;live(r)&&!workKept(r)&&Date.now()<until;)await new Promise(resolve=>setTimeout(resolve,100))
       if(!live(r)||!workKept(r))throw Error('Your values are in the Sheet, but they are not saved yet. Your copy is still kept.')
      }catch(error){throw error instanceof SheetValuesUnproven?Error('The Sheet could not take your values and was closed. Your copy is still kept.'):error}
      finally{
       transition=false
       if(live(r)){if(r.writable&&r.phase?.phase==='read-only')retireLost(r);else resumeViewing(r)}
      }
     }catch(error){if(again.length&&!dead)setRecoveries(rows=>[...rows,...again]);throw error}
    }
    // The values are in the editor (or the agent's stay): the kept copy is retired, and the unsaved change is
    // kept in this browser like any other until it is saved.
    const journal=r?.journal
    for(const row of [recovery,...again])if(journal&&row.source)await journal.discardRecovered(row).catch(()=>{})
    setRecoveries(rows=>rows.filter(row=>row!==recovery))
   },
  }
  calculationSource.current={read:async signal=>{if(!client.calculation)throw Error('sheet_calculation_unavailable');return client.calculation(signal)},decide:async(action,version,signal)=>{if(!client.decideCalculation)throw Error('sheet_calculation_unavailable');return client.decideCalculation(action,version,signal)}}
  history.current={load:signal=>client.versions(signal).then(list=>{mayGiveOut();return list}),loadVersion:(version,signal)=>client.version(version,signal).then(old=>{mayGiveOut();return old}),restore:target=>{void(async()=>{
   const r=current
   if(r&&!r.writable&&uncalculated.current?.canRestore){await restoreUncalculated(r,uncalculated.current.version,target);return}
   if(dead||networkRetired||transition||acquiring||!r?.ready||viewNow.can_edit!==true||!owns(viewNow,r.generation)||!r.writable)return
   transition=true;setBusy(true);setError(undefined)
   let restored=false
   try{
    if(!await flushBeforeTransfer(r)||!r.ackedVersion||!owns(viewNow,r.generation))throw Error('restore_save_unconfirmed')
    await client.restore({workspaceId,pageId,applicationId:sessionApplication!,enginePin:r.enginePin,sessionId,generation:r.generation,baseVersion:r.ackedVersion,targetVersion:target},lifetime.signal)
    restored=true
    if(!await retireWrite(r))return
    if(realtimeSheet){await reopenRealtimeAfterMutation();if(!dead)setCalculationAsked(n=>n+1)}else{transition=false;await acquire()}
   }catch(cause){
    if(dead)return
    // Restored; its totals are calculated first. The Sheet opens again as a reader and the notice follows it.
    if(restored&&cause instanceof AcquireFailure&&cause.inner instanceof SheetNotCalculatedError){setReopened(n=>n+1);return}
    if(r.writable&&owns(viewNow,r.generation)&&r.phase?.phase!=='read-only')resumeViewing(r)
    setError('Restoring the version was not confirmed. The document and the local draft are kept.')
   }finally{transition=false;endSaving();if(!dead){setBusy(false);setHistoryKey(n=>n+1)}}
  })()}}
  // The way out of a Sheet that could not be calculated: nobody edits it, so the lease is taken only for the restore.
  async function restoreUncalculated(r:Runtime,version:string,target:string){
   if(dead||networkRetired||transition||acquiring||!r.ready||!live(r))return
   transition=true;setBusy(true);setError(undefined)
   let generation:string|undefined,restored=false
   try{
    if(realtimeSheet)generation=REALTIME_GENERATION
    else{
     const taken=leaseView(await client.leaseAction('acquire',{purpose:'restore'},lifetime.signal))
     if(!taken.mine||!taken.generation)throw Error('lease_not_current')
     generation=taken.generation
    }
    await client.restore({workspaceId,pageId,applicationId:sessionApplication!,enginePin:r.enginePin,sessionId,generation,baseVersion:version,targetVersion:target},lifetime.signal)
    restored=true
   }catch{
    if(!dead)setError('Restoring the version was not confirmed. The document is kept.')
   }
   // The server gave it back already when the restored version has to be calculated.
   if(generation&&!realtimeSheet&&!dead)await releaseUnused(generation)
   transition=false
   if(dead)return
   setBusy(false);setHistoryKey(n=>n+1);setCalculationAsked(n=>n+1)
   if(restored)setReopened(n=>n+1)
  }
  // Whether the administrator has this application off right now: a hand-over
  // would be refused, and the writer must not retire for it (#5381). Unknown is no.
  const appOffNow=async():Promise<string|null>=>{const now=await availabilityNow();return now?nativeAppOff(now):null}
  async function availabilityNow():Promise<Record<string,unknown>|null>{
   try{
    const response=await apiFetch(`/api/v1/pages/${encodeURIComponent('@'+pageId)}/craft/availability?${new URLSearchParams({workspace_id:workspaceId})}`,{signal:lifetime.signal,cache:'no-store',redirect:'error'})
    if(!response?.ok)return null
    const value:unknown=await response.json()
    return object(value)?value:null
   }catch{return null}
  }
  // Best effort when the editor goes away without the back arrow (the panel or the route changed, the tab
  // closed): the lease goes back with a keepalive request, and only while nothing is unsaved. Otherwise the
  // local draft stays and the lease lapses by itself (15 s once the event stream is gone).
  function releaseOnExit(){
   const r=current,generation=r?.generation
   if(realtimeSheet||dead||!r||!generation||releasedGeneration===generation||!holds(viewNow,generation))return
   const phase=r.phase?.phase
   if(refusedSave.current||r.blocked||r.capture||r.retiring&&!r.retirementFinished||r.phase?.dirty||phase==='dirty'||phase==='saving'||phase==='draft'||phase==='uncertain')return
   if(client.releaseOnExit?.(generation))releasedGeneration=generation
  }
  // The page closes for good with unsaved work: the lease stays, so nobody else can move the document on, but this
  // session says it is over and the same person's next window need not wait 15 s. Never from a page the browser
  // keeps (it comes back with this same session), and never while a save is being prepared, sent or is unconfirmed.
  function endOnExit(event:PageTransitionEvent){
   if(event.persisted)return
   const r=current,generation=r?.generation
   if(realtimeSheet||dead||!r||!generation||releasedGeneration===generation||!holds(viewNow,generation))return
   const phase=r.phase?.phase
   // A copy kept in this browser (r.capture) is the ordinary case here and holds nothing up.
   if(refusedSave.current||r.blocked||r.retiring&&!r.retirementFinished||phase==='saving'||phase==='uncertain'||r.coordinator?.saveUnsettled())return
   client.endOnExit?.()
  }
  const leavePage=(event:PageTransitionEvent)=>{releaseOnExit();endOnExit(event)}
  window.addEventListener('pagehide',leavePage)
  // Closing the window or reloading it is decided when it happens, from what this page was last told, not from what is
  // drawn: a change can be known and not drawn yet, or typed into the editor and not even told yet.
  function mayLoseInput(){
   const r=current,sheet=sessionApplication==='gridcraft'
   if(dead||!r)return false
   if(r.mayHold||r.phase?.dirty||r.phase?.phase==='saving'||r.inputWaiting||r.held===true&&mayEditSoon.current)return true
   // Being unlocked, wherever the keyboard is: it may take keys before this page hears that it does.
   if(acquiring&&r.unlocking)return true
   // A Sheet keeps what is typed into it before it can be edited.
   if(!(r.writable||sheet&&r.ready&&!r.retiring&&mayEditSoon.current))return false
   if(document.activeElement!==r.frame&&Date.now()-frameLeftAt>FRAME_LEFT_MS)return false
   // Silence proves nothing: messages of the editor wait behind the keys typed into it. Until the first change has
   // arrived Word may hold one, and after that only as long as something was just typed or clicked.
   return !sheet&&!r.heardChange||justUsed()
  }
  const askBeforeClosing=(event:BeforeUnloadEvent)=>{if(mayLoseInput()){event.preventDefault();event.returnValue=''}}
  // Only once there may be something to lose: some browsers do not keep a page that listens for the way back to it.
  const askFromNowOn=()=>window.addEventListener('beforeunload',askBeforeClosing)
  // Passes the access on only from a clean editor: it waits briefly for a save
  // already on its way, never forces one, and answers from the server's proof.
  handBack.current=async()=>{
   if(realtimeSheet||dead||!viewNow.mine)return {state:'not_held'}
   const deadline=Date.now()+HAND_BACK_SAVE_MS
   const unsettled=()=>transition||acquiring||!current?.ready||current.phase?.dirty===true
   while(!dead&&viewNow.mine&&unsettled()&&Date.now()<deadline)await new Promise(resolve=>setTimeout(resolve,100))
   if(!dead&&!viewNow.mine)return {state:'not_held'}
   const r=current
   if(dead||networkRetired||!r||!owns(viewNow,r.generation))return {state:'kept',reason:'unconfirmed'}
   if(r.phase?.dirty)return {state:'kept',reason:'unsaved'}
   if(unsettled())return {state:'kept',reason:'busy'}
   return new Promise(resolve=>control.current('release',{generation:r.generation},released=>resolve(released?{state:'returned'}:{state:'kept',reason:'unconfirmed'})))
  }
  control.current=(action,body,report)=>{
   // Answered once: a take-over that succeeded must never be reported as refused when it finishes.
   let answered=false
   const settled=report&&((released:boolean)=>{if(answered)return;answered=true;report(released)})
   if(dead||networkRetired||transition||viewNow.can_edit!==true||!current?.ready||acquiring){settled?.(false);return}
   // What saving here would change is said before the first edit, not after.
   if(realtimeSheet){settled?.(false);return}
   // Whoever is faster than the look at the array formulas waits for it, but not for long.
   if(action==='acquire'&&fidelity.current.scan&&!fidelity.current.accepted){
    const known=fidelity.current
    void Promise.race([known.scan,new Promise<void>(done=>setTimeout(done,ARRAY_SCAN_WAIT_MS))]).then(()=>{if(dead||fidelity.current!==known){settled?.(false);return}known.scan=undefined;control.current(action,body,report)})
    return
   }
   if(action==='acquire'&&fidelity.current.warnings>0&&!fidelity.current.accepted){settled?.(false);setFidelityAsk(true);return}
   transition=true;setBusy(true);setError(undefined)
   const restoring=action==='acquire'&&restoreRequest.current?.asked===true
   let handoffConfirmed=false,unseen:RestoreOverUnseen|undefined
   restoreNext=undefined
   void(async()=>{
    // Only the person's own press comes without a report to answer.
    if(action==='acquire'){editAsked=report===undefined;try{await acquire()}finally{editAsked=false}if(current?.writable)settled?.(true);return}
    if(action==='handoff'||action==='release'){
     const r=current;if(!r||body.generation!==r.generation||!owns(viewNow,r.generation))throw Error('lease_not_current')
     const active=()=>!dead&&!networkRetired&&!authSuspended&&!lifetime.signal.aborted&&current===r
     const transfer=async()=>{
      try{
       const proof=await transferProof(()=>client.leaseAction(action,body,lifetime.signal),
        ()=>currentLease(client,lifetime.signal),active,r.generation)
       unconfirmedTransfer=undefined
       if(proof.kind==='reacquired'){
        // A new generation needs its own snapshot, journal and final write proof.
        // On the discard path the old frame is still frozen at this point.
        if(r.writable){
         // The user explicitly discarded this refused draft. A final capture
         // would fail again and prevent the new admission from opening.
         if(await r.port.setReadOnly(true,r.abort.signal)!==true)throw Error('native_read_only_unconfirmed')
         if(!active())return
         r.writable=false;r.nativeReadOnly=true;setOwnsEditor(false)
         resumeViewing(r)
         refusedSave.current=false;setFidelityLoss(null);setFidelityKept(false)
         endRefusedHold(r,0)
        }
        if(!active())return
        await acquire(undefined,proof.view)
        if(!dead&&current?.writable&&current.generation===proof.view.generation)setTakeNotice('taken')
        return
       }
       return proof.view
      }catch(error){
       if(active()&&viewNow.mine&&viewNow.generation===r.generation)unconfirmedTransfer=r.generation
       throw error
      }
     }
     // During a drain the holder keeps editing and saving; only the hand-over is refused.
     if(action==='handoff'&&!r.transferSaved){const off=await appOffNow();if(dead)return;if(off){setAppOff(off);setError(appDrainHolderText(off));return}}
     // After a failed POST the final save is still proven and write stays retired;
     // the coordinator refuses a second flush, so a retry only sends the POST again.
     if(!r.transferSaved){
      if(!await flushBeforeTransfer(r).catch(cause=>{if(action==='release'&&!realtimeSheet&&refusedSave.current)return false;throw cause})){
       // The editor refused to save these changes: stopping gives them up, so only after the person said so.
       // The editor then reopens on the saved version.
       if(action!=='release'||realtimeSheet||!refusedSave.current)throw Error('final_save_unconfirmed')
       if(!await confirmStopEditingUnsaved(lifetime.signal))throw new KeepEditing()
       if(dead||current!==r||!owns(viewNow,r.generation))return
       freezeInput(r)
       if(!await transfer()||dead)return
       settled?.(true);setReopened(n=>n+1)
       return
      }
      r.transferVersion=versionOnScreen()
      if(!await retireWrite(r,false))return
      r.transferSaved=true
     }
     // The writer has retired, so nothing uncaptured is at stake: the transfer,
     // its proof and the reader mount all run under one admission deadline.
     const startup=armAdmissionDeadline()
     try{
      const proof=await transfer()
      if(!proof)return
      settled?.(true)
      try{
       const snapshot=await client.read(lifetime.signal)
       if(active())await mountEditor(snapshot,proof.generation??'1')
      }catch(cause){
       if(!active()||!(cause instanceof Error)||!['stale_transfer_snapshot','native_document_transport','native_document_unavailable'].includes(cause.message))throw cause
       setError(REFRESH_AFTER_TRANSFER)
      }
     }finally{finishAdmission(startup)}
     return
    }
    const holder=viewNow.holder?.actor_id
    const result=await client.leaseAction(action,body,lifetime.signal)
    // A successful POST confirms only a request, never custody. Tie its
    // indication to the server's generation and the holder it was sent to.
    if(action==='request-handoff'){
     if(!object(result)||!text(result.request_id)||!validNativeVersion(result.generation)||result.generation==='0'||!holder)throw Error('handoff_request_unconfirmed')
     if(dead||networkRetired||lifetime.signal.aborted)return
     setHandoffRequest({generation:result.generation,holder});handoffConfirmed=true
    }
    await observeLease(await currentLease(client,lifetime.signal))
   })().catch(async(cause:unknown)=>{
    // Codes only: no document content reaches these messages.
    if(action==='acquire'){const reached=cause instanceof AcquireFailure?cause.stage:'lease',inner=cause instanceof AcquireFailure?cause.inner:cause;console.warn(`native_acquire_failed stage=${reached} error=${(inner instanceof Error?inner.message:'unknown').slice(0,80)}`)}
    if(dead||nativeFailed)return
    const r=current
    if(r&&(action==='handoff'||action==='release')){
     if(r.writable&&owns(viewNow,r.generation)&&r.phase?.phase!=='read-only')resumeViewing(r)
     else if(!r.nativeReadOnly)await retireWrite(r).catch(()=>stop('Editor access was not confirmed.'))
     if(cause instanceof KeepEditing)return
    }
    const off=cause instanceof AcquireFailure?cause.inner:cause
    // Somebody saved while the person decided: ask again, about that version. The edit access went back.
    if(!dead&&off instanceof RestoreLeft&&cause instanceof AcquireFailure&&cause.released!==false){askingAgain=true;return}
    if(!dead&&off instanceof RestoreOverUnseen&&cause instanceof AcquireFailure&&cause.released!==false){unseen=off;askingAgain=true;return}
    // Its formulas have no results yet: the notice says so and follows the calculation.
    if(!dead&&off instanceof SheetNotCalculatedError){setCalculationAsked(n=>n+1);return}
    if(!dead&&off instanceof NativeAppOffError){setAppOff(off.label);setError(viewNow.mine&&current?.writable?appDrainHolderText(off.label):appOffText(off.label));setSavedVersion(undefined);return}
    if(!dead&&action==='acquire'&&quietAcquire&&!(cause instanceof AcquireFailure&&cause.released!==undefined))return
    if(!dead){setError(cause instanceof AcquireFailure&&cause.released!==undefined?acquireFailure(cause.stage,cause.released):handoffConfirmed?'The request was sent, but the current editing state cannot be loaded. The draft is kept.':'Couldn’t confirm changes.');setSavedVersion(undefined)}
   }).finally(()=>{settled?.(false);askingAgain=false;transition=false;endSaving();if(!dead){setBusy(false);catchUpReader();const next=unseen?{recovery:unseen.recovery,latest:unseen.version}:restoreNext;restoreNext=undefined
    // Restored in a document the person had left by then: it is saved, and nobody goes on editing it.
    if(restoring&&restoreLeft&&!inSight.current&&current?.writable)control.current('release',{generation:current.generation})
    else if(next&&!restoreLeft){carriedOn=true;try{restoreDraft.current(next.recovery,next.latest)}finally{carriedOn=false}}}})
  }
  downloadOriginalWorkbook.current=()=>{
   const recovery=createNativeDocumentClient({workspaceId,pageId})
   void(async()=>{
    const asked=Date.now()
    await recovery.open(readLossAbort.signal)
    if(!recovery.originalWorkbook)throw Error('original_workbook_unavailable')
    const bytes=await recovery.originalWorkbook(readLossAbort.signal)
    await stillConfirmed(recovery,asked)
    if(!closed&&!readLossAbort.signal.aborted)downloadNativeExport({name:'sheet-original.json',bytes})
   })().catch(()=>{if(!closed)setError('The original Sheet could not be downloaded. Check your access and try again.')}).finally(()=>recovery.close())
  }
  const initialStartup=armAdmissionDeadline()
  void(async()=>{
   const admission=client
   const opened=await(started?.admission??admission.open(lifetime.signal));if(dead||client!==admission)return
   if(opened.applicationId!=='wordcraft'&&opened.applicationId!=='gridcraft')throw Error('unsupported_native_application');sessionApplication=opened.applicationId;sessionId=opened.sessionId
   realtimeGeneration=realtimeSheet&&opened.realtime?.canWrite?opened.realtime.generation:undefined;realtimeReadOnly=opened.realtime?.readOnlyReason
   // Start authority monitoring before document delivery and the potentially
   // slow import. Lease events cannot start reader refreshes during bootstrap.
   watch();if(dead||client!==admission)return
   // Asked together: the editor stays unseen until the lease check after its import confirms access again.
   // Why the document could not be read is what the person is told, whichever answer comes first.
   const asked=currentLease(admission,lifetime.signal);asked.catch(()=>{})
   const snapshot=await(started?.snapshot??admission.read(lifetime.signal));if(dead||client!==admission)return
   await asked;if(dead||client!==admission)return
   const r=await mountEditor(snapshot,viewNow.generation??'1')
   if(dead||client!==admission)return
   finishAdmission(initialStartup)
   // The Sheet opened anew under somebody's typing: those keys went with the frame before this one.
   if(heldThrough.current===identityKey&&viewNow.can_edit===true){r.keysLostAt=Date.now();setTakeNotice('dropped')}
   heldThrough.current=undefined;document.removeEventListener('keydown',typedBetween)
   peekDrafts(r)
   if(realtimeSheet){
    if(!opened.realtime)setRealtimeDetail('Live editing is unavailable for this Sheet.')
    else await enableRealtime(snapshot,r).catch(()=>{if(!dead)setRealtimeDetail('Editing could not start. Reopen the Sheet to try again.')})
   }
   setBusy(false)
   void loadProposals();proposalWatch=setInterval(()=>{if(viewNow.can_edit===true)void loadProposals()},5000)
  })().catch(cause=>{
   if(dead)return
   if(cause instanceof EditorBrowserUnsupportedError){setBrowserUnsupported(sessionApplication??'wordcraft');stop(cause.says);setClosedOffer(false);return}
   if(cause instanceof WordProfileUnavailableError){
    stop('This Word document requires a WordCraft package that is unavailable on this server.');setClosedOffer(false)
    return
   }
   if(cause instanceof LegacyWorkbookError){
    setLegacySource(true)
    stop(cause.code==='legacy_workbook_fidelity'
     ? 'The Sheet could not be converted to Excel with its contents intact.'
     : cause.code==='legacy_workbook_needs_editor'
       ? 'Someone with edit access needs to open this Sheet to convert it to Excel.'
       : 'The Sheet could not be converted now. Reopen it to try again.')
    return
   }
   stop('The document cannot be opened safely.');proveReadLoss()
   if(cause instanceof Error&&OPENING_REFUSED.has(cause.message))reopenClosed()
  })
  function watch(){
   // Callbacks of a superseded admission never act on its fresh successor.
   const own=client
   // The server renews a human holder while this stream is open, but a stalled
   // renderer can read those renewals late. A lapsed cached expiry alone asks the
   // server once; loss, an invalid reply, a failed check or no answer within
   // RECHECK_MS still retires write.
   let recheckSince=0,recheckHeard:number|undefined
   leaseWatch=setInterval(()=>{
    const r=current;if(!r?.writable||owns(viewNow,r.generation))return
    const retire=()=>void retireWrite(r).catch(()=>stop('Editing expired.'))
    // Only a question that nothing at all came back for is a lost connection. A refusal or a broken answer is an answer.
    const failed=()=>{if(!r.retiring&&recheckHeard!==undefined&&own.heard?.()===recheckHeard)r.unanswered=recheckHeard;retire()}
    if(recheckSince){if(Date.now()-recheckSince>=RECHECK_MS)failed();return}
    if(!holds(viewNow,r.generation)){retire();return}
    const since=Date.now();recheckSince=since;recheckHeard=own.heard?.()
    void currentLease(own,lifetime.signal).then(raw=>{if(dead||client!==own||!r.writable)return;if(!owns(raw,r.generation)){retire();return}}).catch(()=>{if(!dead&&client===own&&r.writable)failed()}).finally(()=>{if(recheckSince===since)recheckSince=0})
   },1000)
   endRenewal()
   // An answer that did not arrive says nothing about the access, so it is asked for again. How long is fixed by the
   // last time the server confirmed the access (NATIVE_DETECTION_BOUND_MS): no failure and no late answer moves it.
   const renewalLost=(transport:boolean)=>{endRenewal();void retireConnection('The connection was closed.',networkLoss()||transport).catch(()=>stop('Editor access was not confirmed.'))}
   const overdue=()=>readLimitPassed(lastReadAt)
   const limit=readLimit=watchReadLimit({confirmedAt:()=>lastReadAt,active:()=>!dead&&client===own&&!networkRetired&&!metadataOnly,
    // Nobody could ask in time: what is held goes unseen at once, and a yes lets the same editor go on.
    ask:late=>{if(late)checkOnReturn();return late},end:()=>renewalLost(true)})
   renewNow=()=>{const asked=Date.now();void own.reauthorize(lifetime.signal).then(()=>{
    if(dead||client!==own||networkRetired&&!metadataOnly)return
    clearTimeout(renewRetry)
    const sent=own.confirmedAt?.()??asked
    readConfirmed(sent)
    // The answer belonged to a request that was already on its way: ask for this moment too.
    if(sent<asked)renewNow()
    if((offerStale&&readable||frameWithdrawn)&&!offerCheck&&client===own)askContent()}).catch(cause=>{
    if(dead||client!==own)return
    if(metadataOnly){retryMetadata();return}
    const transport=cause instanceof NativeMetadataTransportError
    if(transport&&!networkLoss()&&!networkRetired&&(!overdue()||limit.asking())){
     clearTimeout(renewRetry);renewRetry=setTimeout(()=>{if(!dead&&client===own&&!networkRetired)renewNow()},RENEW_RETRY_MS)
     return
    }
    renewalLost(transport)
   })}
   reauthorize=setInterval(renewNow,NATIVE_REAUTHORIZE_INTERVAL_MS)
   void own.events(lifetime.signal,(event,value)=>{
    if(dead||client!==own)return
    if(event==='sheet_agent_presence'||event==='sheet_agent_presence_snapshot'||event==='presence_disconnected'){receivePresence(event,value);return}
    // A Craft agent's version or its wait for the lease: the client already routed it to the page's
    // agent buses (routeCraftAgentStreamEvent → the subscriptions above). It is not a lease view, and
    // read as one it retired the connection ("Current access cannot be confirmed.").
    if(event==='agent_version'||event==='agent_waiting_for_lease')return
    if(event==='session_retired'&&value.draft==='purge'){
     void retirePrivacy(true).catch(()=>setError('Deleting the local draft was not confirmed.'));return
    }
    if(event==='session_retired'&&metadataOnly&&value.reason!=='write_revoked'){retryMetadata();return}
    if(event==='session_retired'&&nativeFailed&&!metadataOnly){void retireConnection('The connection was closed.').catch(()=>stop('Editor access was not confirmed.'));return}
    if(event==='session_retired'&&value.reason==='write_revoked'&&(initializing||current&&!current.ready)){stop('Edit access was removed while opening. The document did not open.');proveReadLoss();reopenClosed();return}
    if(event==='session_retired'&&value.reason==='write_revoked'){void reopenReadOnly().catch(()=>stop('Editor access was not confirmed.'));return}
    if(event==='session_retired'){void retireConnection('The connection was closed.').catch(()=>stop('Editor access was not confirmed.'));return}
    readConfirmed();void observeLease(value,true).catch(cause=>{
     if(dead||client!==own)return
     if(metadataOnly){retryMetadata();return}
     // A buffered lease event can trigger a read after the network drops.
     // Retry through fresh admission only for a lost transport, never a refused read.
     const offline=networkLoss()&&cause instanceof NativeMetadataTransportError
     void retireConnection('Current access cannot be confirmed.',offline).catch(()=>stop('Editor access was not confirmed.'))
    })
   }).catch(cause=>{if(!dead&&client===own&&metadataOnly){retryMetadata();return}if(!dead&&client===own)void retireConnection('Connection lost. The write is not confirmed.',networkLoss()||cause instanceof NativeMetadataTransportError).catch(()=>stop('Editor access was not confirmed.'))})
  }
  motion?.addEventListener('change',paintPresence)
  return()=>{heldThrough.current=(current?.held||current?.heldLost||current?.lostPaused)&&!current.writable||!current&&heldThrough.current===identityKey?identityKey:undefined;if(realtimeSheet&&mount.current?.contains(document.activeElement))swappedUnderKeys.current=identityKey;if(current?.writable&&document.activeElement===current.frame)keyboardOwed.current=identityKey;window.removeEventListener('beforeunload',askBeforeClosing);window.removeEventListener('blur',entered);window.removeEventListener('blur',enteredLocked);window.removeEventListener('keydown',typedTooSoon,true);window.removeEventListener('keydown',typedWhilePaused,true);keyboardWait?.abort();document.removeEventListener('keydown',meantForDocument);document.removeEventListener('pointerdown',meantForDocument);document.removeEventListener('focusin',wentElsewhere);document.removeEventListener('pointerdown',wentElsewhere,true);window.removeEventListener('keydown',keepOpen,true);document.removeEventListener('keydown',typedBetween);document.removeEventListener('focusout',frameLeft);document.removeEventListener('focusin',keysNeedClick);motion?.removeEventListener('change',paintPresence);clearTimeout(presenceTimer);clearTimeout(agentChangeTimer);unsubscribeAgent();unsubscribeLeaseWanted();unregisterUndo();agentQueue.dispose();closed=true;unwatchSave();unwatchAdmission();endRenewal();clearTimeout(metadataRetry);clearTimeout(selfReopen);clearTimeout(offlineHide);clearTimeout(resumeTimer);clearTimeout(accessNotice);clearInterval(keptDraftWatch);readLossAbort.abort();unregisterPrivacy();window.removeEventListener('message',windowMessage);window.removeEventListener('online',backOnline);window.removeEventListener('offline',wentOffline);document.removeEventListener('visibilitychange',backVisible);window.removeEventListener('pageshow',checkOnReturn);control.current=()=>{};retryRead.current=()=>{};copyRecovery.current=()=>{};publishPreview.current=()=>{};conflictTools.current={load:async()=>({error:'The Sheet is closed.'}),apply:async()=>{throw Error('The Sheet is closed.')}};history.current={load:async()=>null,loadVersion:async()=>{throw Error('native_editor_closed')},restore:()=>{}};stopAgent.current=()=>{};reconcile.current=()=>{};compare.current=()=>{};decide.current=()=>{};compareProposal.current=()=>{};downloadDraft.current=()=>{};retrySave.current=()=>{};downloadXlsx.current=()=>{};downloadOriginalWorkbook.current=()=>{};clearTimeout(reconnectTimer);clearTimeout(lapseTimer);window.removeEventListener('pagehide',leavePage);releaseOnExit();stop('Editor closed',true)}
 },[enabled,humanId,workspaceId,pageId,scopeKey,identityKey,realtimeChatId,realtimeSheet])
 function copy(draft:NativeDraft){
  // A workbook file draft is downloaded as the workbook it is (it starts with the zip signature).
  const named=draft as NativeDraft&{format?:unknown;name?:unknown},zip=draft.bytes[0]===0x50&&draft.bytes[1]===0x4b
  const ext=zip?(named.format==='xlsm'?'xlsm':'xlsx'):'json'
  const type=ext==='xlsm'?'application/vnd.ms-excel.sheet.macroEnabled.12':ext==='xlsx'?'application/vnd.openxmlformats-officedocument.spreadsheetml.sheet':'application/json'
  const base=zip&&typeof named.name==='string'&&named.name.length>0&&named.name.length<=255?named.name.replace(/\.(xlsx|xlsm)$/i,''):draft.applicationId
  const blob=new Blob([draft.bytes as BlobPart],{type}),url=URL.createObjectURL(blob),link=document.createElement('a');link.href=url;link.download=`${base}-${draft.lossy?'incomplete':'recovery'}.${ext}`;link.click();setTimeout(()=>URL.revokeObjectURL(url),0)}
 const shownProposals=readVerified&&!offerWithdrawn&&!retainedBuffer&&!connectionRetired?proposals:[],shownRecoveries=readVerified&&!offerWithdrawn?recoveries:[]
 // Compare reads both versions once per opening; a newer opening supersedes an older read.
 const openConflict=(recovery:NativeRecovery)=>{
  conflictLoad.current?.abort()
  const abort=new AbortController();conflictLoad.current=abort
  setConflictOpen({recovery})
  void conflictTools.current.load(recovery,abort.signal).then(comparison=>{
   if(abort.signal.aborted)return
   if('error' in comparison||comparison.rows.some(row=>row.mine===UNKNOWN||row.agent===UNKNOWN))setCompareFailed(true)
   setConflictOpen(open=>open?.recovery===recovery?{recovery,comparison}:open)
  },()=>{})
 }
 // Only an ordinary cell collision can rely on Compare. An adoption
 // refusal or failed comparison needs a way out with the live edits.
 const compareResolves=realtimeSheet&&agentConflicts>0&&!compareFailed&&saveTrace?.reason==='head_range_conflict'
 const mayPublish=!connectionRetired&&view.can_edit===true&&view.can_share===true&&ownsEditor
 // The Sheet opens again once it can be edited: the calculated results are a newer version.
 const calculation=useSheetCalculation({source:calculationSource,active:applicationId==='gridcraft'&&readVerified&&!connectionRetired,refreshKey:`${reopened}:${calculationAsked}:${savedVersion??''}`,refused:realtimeRefused&&!viewsOnly&&!ownsEditor?identityKey:undefined,onReady:edit=>{caughtUp.current='awaited';editAfterOpen.current=edit&&!realtimeSheet;setReopened(n=>n+1)}})
 // A calculation can end before anyone asks about it: the Sheet then opened on the version before it, only to
 // read. It opens again on the calculated one, once, and never over somebody's editing.
 // One that was waited for ('awaited') opened it already.
 const calculated=calculation.state?.canEdit?calculation.state.version:undefined,readsVersion=savedVersion??openedVersion
 const behindCalculation=calculated!==undefined&&readsVersion!==undefined&&BigInt(calculated)>BigInt(readsVersion)&&opening===reopened&&readVerified&&!connectionRetired&&!ownsEditor&&!busy&&!dirty&&!hostBlocked&&!hostRetiring&&!retainedBuffer
 React.useEffect(()=>{const key=`${pageId}:${calculated}`;if(caughtUp.current==='awaited'&&calculated!==undefined)caughtUp.current=key;if(!behindCalculation||caughtUp.current===key)return;caughtUp.current=key;setReopened(n=>n+1)},[behindCalculation,calculated,pageId])
 const waitsForResults=calculation.state?!calculation.state.canEdit:undefined
 React.useEffect(()=>{setResultsWait(waitsForResults);if(waitsForResults)setTakeNotice(notice=>notice==='viewer'?undefined:notice)},[waitsForResults])
 const calculationKind=!calculation.state?undefined:calculation.state.confirmed?'confirmed' as const:calculation.state.canEdit?undefined:calculation.state.state==='pending'||calculation.state.state==='unchecked'?'calculating' as const:'blocked' as const,calculationText=calculation.state?.message
 React.useEffect(()=>setCalculationStatus(calculationKind?{state:calculationKind,...(calculationText?{message:calculationText}:{})}:undefined),[calculationKind,calculationText])
 const notCalculated=calculation.state&&!calculation.state.canEdit?calculation.state:undefined
 uncalculated.current=notCalculated
 const mayTakeFile=readVerified&&!offerWithdrawn&&!retainedBuffer&&!connectionRetired&&exportRefused?.reason!=='forbidden'
 const mayDownload=mayTakeFile&&applicationId==='gridcraft',mayDownloadWord=mayTakeFile&&applicationId==='wordcraft'
 const downloadBlocked=exporting||(exportRefused?.reason==='too_large'&&exportRefused.version===(savedVersion??openedVersion??''))
 const savedValues=Boolean(openedFile&&readVerified&&!connectionRetired&&!openedFile.calculated)
 const historyInSheetPanel=Boolean(realtimeSheet&&toolbar)
 const historyReady=readVerified&&historyKey>0&&!connectionRetired
 const restoreHint=notCalculated?.state==='pending'?'You can restore a version when this Sheet is calculated.':realtimeSheet
  ? view.can_edit===true?'Editing must be ready before you can restore a version.':'You need permission to edit this Sheet to restore a version.'
  : view.can_edit===true?'Choose Edit to restore a version.':'Only the person editing the document now can restore a version.'
 const versionHistory=historyReady?<NativeCraftVersionHistory embedded={historyInSheetPanel||Boolean(placeHistory)}
  load={signal=>history.current.load(signal)} loadVersion={(version,signal)=>history.current.loadVersion(version,signal)}
  scope={{humanId,workspaceId,pageId}} refreshKey={`${historyKey}:${savedVersion??''}`}
  canRestore={view.can_edit===true&&ownsEditor||notCalculated?.canRestore===true} restoreHint={restoreHint} pending={busy} covered={offerWithdrawn}
  onRestore={version=>history.current.restore(version)}/>:null
 const mayEditLease=readVerified&&!retainedBuffer&&view.can_edit===true&&!connectionRetired&&!notCalculated&&!(appOff&&!view.mine)
 // "Edit anyway" starts editing itself once the Sheet is open again.
 React.useEffect(()=>{if(opening===reopened&&mayEditLease&&!busy&&editAfterOpen.current){editAfterOpen.current=false;control.current('acquire',{})}},[opening,reopened,mayEditLease,busy])
 // Someone asks while this person edits here (the agent only in Word). Save and hand over goes through the same hand-over as the lease bar.
 const waitingAgent=applicationId==='wordcraft'&&!connectionRetired&&ownsEditor&&leaseWanted&&view.mine&&view.generation===leaseWanted.generation&&!keptEditing.has(`${leaseWanted.runId}:${leaseWanted.generation}`)?leaseWanted:undefined
 const handover=waitingAgent?{requestId:`${waitingAgent.runId}:${waitingAgent.generation}`,generation:waitingAgent.generation,name:waitingAgent.agentName.trim()||'The agent',kind:'agent' as const,action:'release' as const}
  :!connectionRetired?(h=>h&&{...h,action:'handoff' as const})(handoverRequest(view,ownsEditor,keptEditing,applicationId==='wordcraft'?['human','agent']:['human'])):undefined
 const leaseRequested=Boolean(handoffRequest&&!connectionRetired&&!view.mine&&view.generation===handoffRequest.generation&&view.holder?.actor_id===handoffRequest.holder)
 // The lease is this person's, but this editor does not write yet (a reload, a reconnect): Edit binds it here.
 const reacquire=readVerified&&!retainedBuffer&&!connectionRetired&&view.can_edit===true&&view.mine&&view.can_write&&!ownsEditor&&!appOff
 // The holder said yes to this tab's request: it starts editing by itself, no second click.
 React.useEffect(()=>{
  if(!handoffRequest)return
  if(ownsEditor){setHandoffRequest(undefined);return}
  if(busy||!reacquire||view.generation===handoffRequest.generation)return
  setHandoffRequest(undefined);control.current('acquire',{})
 },[handoffRequest,ownsEditor,busy,reacquire,view.generation])
 const lease=useNativeLeaseStatus({view,self:humanId,mayEdit:mayEditLease,pending:busy||resuming,requested:leaseRequested,opening:openingToEdit&&!ownsEditor,onAction:(action,body)=>control.current(action,body),onStopAgent:()=>stopAgent.current()})
 const [savedAt,setSavedAt]=React.useState<string>()
 React.useEffect(()=>{if(label==='Saved')setSavedAt(new Date().toLocaleTimeString(undefined,{hour:'2-digit',minute:'2-digit'}))},[label,savedVersion])
 const arrayNote=arrayFormulaText(arrayFormulas)
 const sheetNotes=[...(openedFile?.warnings??[]).map(w=>({code:w.code,text:sheetWarningText(w.code,w.count)})).filter((note,i,all)=>all.findIndex(other=>other.text===note.text)===i),...(arrayNote?[{code:'array_formulas',text:arrayNote}]:[])]
 const refusedChange=fidelityLoss?refusedChangeText(fidelityLoss,arrayNote):''
 // Said once: in the question before the first edit, or, when there is nothing else to ask, beside the open editor.
 const [savesNote,setSavesNote]=React.useState(false),savesSeen=SHEET_SAVES_SEEN+humanId
 const savesRead=React.useCallback(()=>{setSavesNote(false);try{globalThis.localStorage?.setItem(savesSeen,'1')}catch{/* shown again next time */}},[savesSeen])
 const sheetEditing=Boolean(openedFile)&&ownsEditor&&!connectionRetired
 React.useEffect(()=>{
  if(!sheetEditing){setSavesNote(false);return}
  // The question before the first edit said it, and the person went on to edit.
  if(fidelity.current.accepted){savesRead();return}
  try{if(globalThis.localStorage?.getItem(savesSeen))return}catch{/* shown again next time */}
  setSavesNote(true)
 },[sheetEditing,savesSeen,savesRead])
 const [keepsOpen,setKeepsOpen]=React.useState(false)
 const keeps=!realtimeSheet&&openedFile&&readVerified&&!connectionRetired&&!fidelityAsk&&sheetNotes.length>0?sheetNotes:null
 // One dot and one sentence: what fails wins over what is proposed or recovered, and that over who edits.
 const barProposals=shownProposals.filter(p=>p.state==='open')
 // D3: kept drafts said in the bar without Edit first, with who edits now when that is someone else.
 const holderName=view.holder?.display_name.trim()||(view.holder?.kind==='agent'?'The agent':'Someone')
 const ownOtherSession=Boolean(view.holder&&!view.mine&&view.holder.kind==='human'&&(view.holder.actor_id===`user:${humanId}`||view.holder.actor_id===humanId))
 // A realtime Sheet edits from the start, so a kept draft is offered beside the editing one (never a conflict copy, those go to Compare).
 const mayComeBack=applicationId?shownRecoveries.filter(row=>!(realtimeSheet&&row.overlap)&&restorableDraft(row,{applicationId,format:openedFile?.format})):[]
 const restorable=realtimeSheet||!ownsEditor?mayComeBack:[]
 // While editing, a copy can't take the place of what is open: it is offered again once editing has stopped.
 const afterEditing=ownsEditor&&!realtimeSheet?mayComeBack:[]
 const newestDraft=restorable.reduce<NativeRecovery|undefined>((newest,row)=>!newest||(row.savedAt??0)>=(newest.savedAt??0)?row:newest,undefined)
 const takeOver=lease.actions.find(action=>action.key==='acquire')
 // Taking a free document over is the main action of the frame, so it gets it apart from the other lock controls.
 const leaseEdit:LeaseEdit|null=takeOver||reacquire?{label:LEASE_LABELS.acquire,hint:TAKE_OVER_HINT,disabled:takeOver?Boolean(takeOver.disabled):busy,onEdit:()=>control.current('acquire',{})}:null
 const mayRestore=mayEditLease&&!busy&&!resuming&&(!view.holder||view.mine||ownOtherSession&&view.holder.live===false)
 const draftText=!newestDraft?'':`${copyHolds(newestDraft)==='proven'?`You have unsaved changes ${copyFrom(newestDraft)}`:copyName(newestDraft)}. ${copySaid(newestDraft)}`
 // D12: "kept in this browser" only once the draft journal holds every edit; until then it is not saved anywhere.
 const said:{tone:CraftStatusTone;text:string}=
  // D16: a save the server refused as fidelity_loss (outside_edit_scope included) is "Not saved", as its banner says.
  accessLost?{tone:'error',text:ACCESS_REMOVED}
  :conflictShown||quotaFull||fidelityLoss&&!connectionRetired||saveTrace?.phase==='draft'&&saveTrace.reason==='fidelity_loss'&&!connectionRetired||saveTrace?.reason==='document_too_large'||saveTrace?.reason==='storage_headroom'?{tone:'error',text:'Not saved'}
  :offlineText?{tone:'other',text:offlineText}
  :notKept&&!connectionRetired?{tone:'error',text:'Not saved'}
  :label==='Result not confirmed'?{tone:'error',text:'Save not confirmed'}
  :connectionRetired?{tone:'error',text:'Not connected'}:retainedBuffer?{tone:'error',text:'Last changes not confirmed'}
  :resuming&&!ownsEditor?{tone:'other',text:'Reconnecting · resuming editing…'}
  :notCalculated?{tone:'other',text:notCalculated.state==='pending'?'Calculating…':'Not calculated'}
  :barProposals.length>0?{tone:'proposal',text:barProposals.length===1?`${barProposals[0].authorName} proposed changes`:`${barProposals.length} proposals to review`}
  :shownRecoveries.length>0&&!ownsEditor&&view.holder&&!view.mine?{tone:'other',text:ownOtherSession?`${lease.text} · your changes are kept`:`${holderName} is editing now · your changes are kept`}
  :newestDraft?{tone:'other',text:draftText}
  :agentConflicts>0&&shownRecoveries.some(row=>row.overlap)?{tone:'other',text:'Conflict · Compare below'}
  :shownRecoveries.length>0?{tone:'other',text:'Unsaved changes from your last session'}
  :lease.tone==='editing'&&ownsEditor?{tone:'editing',text:typingPaused?'Saving…':label==='Saving…'?'Editing · saving…':label==='Saved'&&savedAt?`Editing · saved ${savedAt}`:label.startsWith('Unsaved draft')?'Editing · not saved yet':'Editing'}
  :{tone:lease.tone,text:lease.text}
 const status={...said,text:said.text+noCopyText}
 const quotaNote=quota&&(quota.level==='full'||quota.level==='critical'||quota.warning)?quota.level==='full'?'Version history is full':quota.level==='critical'?'Version history is almost full':'Version history is nearing its limit':null
 const menu:CraftStatusMenuItem[]=[
  ...(mayDownload?[{key:'download',label:`Download as .${openedFile?.format??'xlsx'}`,detail:dirty?'Last saved version, without unsaved changes':undefined,disabled:downloadBlocked,onSelect:()=>downloadXlsx.current()}]:[]),
  ...(mayDownload&&openedFile?[{key:'original',label:'Download the original',detail:'Version 1, as it was uploaded',disabled:exporting,onSelect:()=>downloadXlsx.current('1')}]:[]),
  ...(mayDownloadWord?[{key:'download',label:'Download as .docx',detail:dirty?'Last saved version, without unsaved changes':undefined,disabled:downloadBlocked,onSelect:()=>downloadDocx.current(dirty)}]:[]),
  ...(historyHref?[{key:'history',label:'Version history',href:historyHref}]:[]),
  {key:'sep',separator:true},
  ...(mayPublish?[{key:'publish',label:'Publish preview',detail:calculation.state?.confirmed?'Some totals may be wrong. Readers see a note.':undefined,disabled:busy,onSelect:()=>publishPreview.current()}]:[]),
  ...(keeps?[{key:'keeps',label:'What this editor keeps',onSelect:()=>setKeepsOpen(true)}]:[]),
 ]
 const statusBar=<CraftStatusBar tone={status.tone} text={status.text} saidElsewhere={offlineText!==undefined&&said.text===offlineText&&Boolean(placeLease||inputLock)} note={<><SheetCalculationMark state={calculation.state}/>{!placeLease&&lease.note}{quotaNote&&<span>{quotaNote}</span>}</>}
  actions={placeLease?[]:[...(newestDraft&&mayRestore?[{key:'restore',label:'Restore',variant:'outline' as const,hint:`Opens this copy in the editor and immediately tries to save it to the server. ${copyName(newestDraft)}: ${copySaid(newestDraft)}`,onClick:()=>restoreDraft.current(newestDraft)}]:[]),...(reacquire?[{key:'reacquire',label:LEASE_LABELS.acquire,variant:'primary' as const,disabled:busy||resuming,hint:TAKE_OVER_HINT,onClick:()=>control.current('acquire',{})}]:[]),...lease.actions]}
  info={openedFile?<>{savedValues&&<p>{SAVED_VALUES_HINT}</p>}<p>{SHEET_SAVES_CELLS}</p></>:undefined} infoLabel={savedValues?SAVED_VALUES:'What saving keeps'} menu={placeLease?[]:menu} busy={busy} label={placeLease?'Document status':undefined}/>
 // A running tool names the change, then the live presence or the saved version does. Without either only the opening itself is said.
 const openingNotice=agentWorking?agentSaved??'Opening the new version…':undefined
 const word=applicationId==='wordcraft'
 const keysAway=clickToType&&ownsEditor&&!connectionRetired&&!editorHidden
 const activityVisible=readVerified&&view!==vacant&&!connectionRetired&&!offerWithdrawn&&!accessCheck&&!editorHidden&&!error&&!hostRetiring
 const editorActivity=activityVisible&&view.can_edit===true
 const agentLabel=useCraftAgentLabel(pageId,editorActivity?applicationId:undefined,editorActivity?(realtimeSheet?presenceNotice:openingNotice):undefined,workspaceId)
 const shownChange=editorActivity?agentChange:undefined
 const wordActivity=word&&editorActivity
 const readerVersion=activityVisible&&!editorActivity&&openedVersion?`Showing version ${openedVersion}`:undefined
 const runningWord=useCraftAgentActivity(pageId,wordActivity?'wordcraft':undefined,workspaceId)
 // A Sheet beside a chat says it in its panel.
 const pausedOr=(text?:string)=>typingPaused&&!realtimeSheet?TYPING_PAUSED:text
 const wordLine=<AgentActivityLine key={identityKey} text={word&&typingPaused?TYPING_PAUSED:wordActivity?runningWord??shownChange?.text??agentLabel:readerVersion} saved={wordActivity&&!typingPaused&&!runningWord&&!!shownChange}/>
 const shownPresence=realtimeSheet&&editorActivity
  ?sheetWaits??agentLabel
  :undefined
 const lineDisabled=busy||networkDown||uncertain||agentWorking
 const lineButton=sheetEditing&&lineOffer&&readVerified&&!hostBlocked&&!hostRetiring&&!fidelityAsk&&!refusalAsk&&
  (offeredActions(lineOffer)?<SheetLineActions key={lineOffer.version} offer={lineOffer} disabled={lineDisabled} undo={lineUndo}
    apply={(action,base)=>runLine.current(action,base)}/>:
   lineUndo?.version===lineOffer.version&&<Button size="sm" variant="outline" className="coarse:min-h-[44px]" disabled={lineDisabled}
    onClick={()=>void runLine.current({action:"undo",undoOf:lineUndo.operationId},lineOffer.version)}>Undo last Sheet change</Button>)
 const bar=toolbar&&stateScope===identityKey&&enabled?createPortal(<TooltipProvider><div className="flex w-full min-w-0 flex-wrap items-center gap-1.5">
  {!realtimeSheet&&<NativeCraftLeaseBar variant="inline" view={view} inlineAccess={{
   verified:opening===reopened&&readVerified&&view!==vacant&&!accessCheck&&!hostBlocked&&!hostRetiring&&!error,
   retainedBuffer,calculationBlocked:!!notCalculated,disconnected:connectionRetired||!!offlineText||resuming,appOff:!!appOff,
  }} self={humanId} mayEdit={mayEditLease} pending={busy} requested={leaseRequested} opening={openingToEdit&&!ownsEditor} onAction={(action,body)=>control.current(action,body)} onStopAgent={()=>stopAgent.current()}/>}
  {!realtimeSheet&&reacquire&&<HintTooltip hint={TAKE_OVER_HINT}><Button size="sm" disabled={busy} onClick={()=>control.current('acquire',{})}>{LEASE_LABELS.acquire}</Button></HintTooltip>}
  {lineButton}
  {/* What the agent just changed takes the place of what it is changing: one line, so the row keeps its height. */}
  {word?wordLine:<span aria-live="polite" className="min-w-0 flex-1 truncate text-xs text-muted-foreground">{pausedOr(readerVersion)}{shownChange&&<span data-testid="agent-change-note" title={shownChange.text}>{shownChange.text}</span>}</span>}
  {shownPresence&&!shownChange&&<span role="status" data-testid="sheet-agent-presence" className="flex min-w-0 items-center gap-1 truncate text-xs text-muted-foreground"><Bot aria-hidden className="size-3.5 shrink-0"/>{shownPresence}</span>}
  <SheetCalculationMark state={calculation.state}/>
  {/* No badges in the bar; the note about saved values is in the menu, and only until the Sheet is recalculated. */}
  <DropdownMenu><DropdownMenuTrigger asChild><Button variant="ghost" size="icon" className="ml-auto shrink-0" aria-label={`More for this ${noun}`}><MoreHorizontal className="size-4" aria-hidden/></Button></DropdownMenuTrigger>
   <DropdownMenuContent align="end" className="max-w-xs">
    {realtimeSheet&&(realtimeDetail||agentNotice)&&<p className="px-2 py-1.5 text-xs text-muted-foreground">{realtimeDetail??agentNotice}</p>}
    {realtimeSheet&&openedFile&&sheetNotes.length>0&&<details className="px-2 py-1.5 text-xs"><summary>Workbook details</summary><ul>{sheetNotes.map(note=><li key={note.code}>{note.text}</li>)}</ul></details>}
    {savedValues&&<><HintTooltip hint={SAVED_VALUES_HINT} side="left"><p className="px-2 py-1.5 text-xs text-muted-foreground">{SAVED_VALUES_NOTE}</p></HintTooltip><DropdownMenuSeparator/></>}
    {openedFile&&<details className="px-2 py-1.5 text-xs text-muted-foreground"><summary>What saving keeps</summary><p>{SHEET_SAVES_CELLS}</p></details>}
    {mayDownload&&<DropdownMenuItem disabled={downloadBlocked} onSelect={()=>downloadXlsx.current()}><span>{realtimeSheet?'Download Excel':`Download .${openedFile?.format??'xlsx'}`}{dirty&&<small className="block text-muted-foreground">Last saved version, without unsaved changes</small>}</span></DropdownMenuItem>}
    {mayDownload&&openedFile&&<DropdownMenuItem disabled={exporting} onSelect={()=>downloadXlsx.current('1')}>{realtimeSheet?'Download original':'Download original (version 1)'}</DropdownMenuItem>}
    {mayDownloadWord&&<DropdownMenuItem disabled={downloadBlocked} onSelect={()=>downloadDocx.current(dirty)}><span>Download .docx{dirty&&<small className="block text-muted-foreground">Last saved version, without unsaved changes</small>}</span></DropdownMenuItem>}
    {historyInSheetPanel?<DropdownMenuItem disabled={!historyReady} onSelect={()=>setSheetHistoryOpen(true)}>Version history</DropdownMenuItem>:historyHref&&<DropdownMenuItem asChild><a href={historyHref} target="_blank" rel="noopener noreferrer">Version history</a></DropdownMenuItem>}
    {mayPublish&&<DropdownMenuItem disabled={busy} onSelect={()=>publishPreview.current()}><span>Publish preview{calculation.state?.confirmed&&<small className="block text-muted-foreground">Some totals may be wrong. Readers see a note.</small>}</span></DropdownMenuItem>}
   </DropdownMenuContent></DropdownMenu>
 </div></TooltipProvider>,toolbar):null
 if(stateScope!==identityKey)return openingShown?null:<p role="status" className="p-6">Connecting…</p>
 if(!enabled)return <p className="p-6">The native editor is not turned on.</p>
 return <section className={editorHidden?'flex flex-col':'flex h-full min-h-[600px] flex-col'} aria-label={applicationId==='gridcraft'?'GridCraft workbook':'WordCraft document'}>
  {bar}
  {!toolbar&&lineButton&&<div className="px-2 py-1">{lineButton}</div>}
  {lineNote&&readVerified&&<div role="status" className="flex items-center gap-2 border-b px-3 py-2 text-sm">{lineNote.text}
   {lineNote.refresh?<Button variant="outline" size="sm" onClick={()=>window.location.reload()}>Refresh view</Button>:<Button variant="ghost" size="sm" onClick={()=>setLineNote(undefined)}>Dismiss</Button>}
  </div>}
  {/* The frame keeps the lock controls in its status popover; the route and the chat's Files get them in the one status bar. */}
  {placeLease&&!compact&&!realtimeSheet&&placeLease(<><NativeCraftLeaseBar variant="popover" editElsewhere view={view} self={humanId} mayEdit={mayEditLease} pending={busy} requested={leaseRequested} opening={openingToEdit&&!ownsEditor} onAction={(action,body)=>control.current(action,body)} onStopAgent={()=>stopAgent.current()}/>{savedValues&&<p className="text-xs text-muted-foreground">{SAVED_VALUES_HINT}</p>}{openedFile&&<p className="text-xs text-muted-foreground">{SHEET_SAVES_CELLS}</p>}</>,leaseEdit,menu)}
  {/* The frame's header says who edits and holds the menu, so there the row is drawn only for what the header cannot say: something was not saved. */}
  {!compact&&!realtimeSheet&&!browserUnsupported&&(!placeLease||status.tone==='error'||quotaNote)&&statusBar}
  <NativeCraftAgentTaskStatus workspaceId={workspaceId} pageId={pageId} humanId={humanId} enabled={readVerified&&!retainedBuffer&&view.can_edit===true&&!connectionRetired} workId={agentWork}/>
  <NativeCraftAgentStart workspaceId={workspaceId} pageId={pageId} humanId={humanId} enabled={readVerified&&!retainedBuffer&&view.can_edit===true&&!connectionRetired&&applicationId!==undefined&&!hostBlocked&&!hostRetiring} holder={view.holder?.kind??null} onStarted={agentStarted} place={placeAgentStart}/>
  {publishedVersion&&<p className="px-3 py-2">Shared preview · version {publishedVersion}</p>}
  {largeOpen&&!connectionRetired&&<p aria-live="polite" className={openingShown?'relative z-20 bg-background px-3 py-2 text-sm text-muted-foreground':'px-3 py-2 text-sm text-muted-foreground'}>Opening a large {largeOpen}… this can take a few minutes.</p>}
  {exportNote&&(exportNote.alert?<p role="alert" className="px-3 py-2">{exportNote.text}</p>:<p aria-live="polite" className="px-3 py-2 text-sm text-muted-foreground">{exportNote.text}</p>)}
  <div role="status" className="sr-only" data-save-phase={saveTrace?.phase} data-save-reason={saveTrace?.reason} data-quota-used={quota?.usedBytes} data-quota-limit={quota?.limitBytes} data-quota-level={quota?.level}>{(realtimeSheet||placeLease||inputLock)&&offlineText?<span>{offlineText}</span>:<><span>{openingShown&&label==='Connecting…'?'':label}</span>{savedVersion&&<span> · version {savedVersion}</span>}</>}{(compact||realtimeSheet)&&quota&&(quota.level==='full'||quota.level==='critical'||quota.warning)&&<span className="ml-3 text-muted-foreground">{quota.level==='full'?'Version history is full':quota.level==='critical'?'Version history is almost full':'Version history is nearing its limit'}</span>}</div>
  {savesNote&&sheetEditing&&!fidelityLoss&&<SheetSavesNote onRead={savesRead}/>}
  {/* Always there, so that a screen reader hears the notice arrive. */}
  {openedFile&&readVerified&&!connectionRetired&&<div role="status" data-craft-banner="sheet-entries">{entries&&!refusalAsk&&!fidelityAsk&&<div className="flex flex-wrap items-center gap-2 border-y px-3 py-2 text-sm"><p className="min-w-0 flex-1">{entryNoticeText(entries)}</p><Button size="sm" variant="outline" onClick={()=>{if(entries.found.some(e=>e.kind==='swapped'))entryDates.current.quiet=true;setEntries(null);const frame=mount.current?.querySelector<HTMLElement>('iframe:not([inert])');(frame??mount.current)?.focus()}}>Got it</Button></div>}</div>}
  {!realtimeSheet&&openedFile&&readVerified&&!connectionRetired&&fidelityAsk&&<div role="alertdialog" aria-labelledby="sheet-fidelity-title" aria-describedby="sheet-fidelity-body" className="space-y-2 border-y px-3 py-3">
   <p id="sheet-fidelity-title" className="font-medium">Before you edit this workbook</p>
   <div id="sheet-fidelity-body" className="space-y-2 text-sm">
    <ul className="list-disc space-y-1 pl-5"><li>{SHEET_SAVES_CELLS}</li>{sheetNotes.map(note=><li key={note.code}>{note.text}</li>)}</ul>
    <p className="text-muted-foreground">Saving stores a new version. The file as it was uploaded stays as version 1, and you can download it at any time.</p>
   </div>
   <div className="flex flex-wrap gap-2"><Button onClick={()=>{fidelity.current.accepted=true;setFidelityAsk(false);control.current('acquire',{})}}>Edit anyway</Button><Button variant="outline" onClick={()=>setFidelityAsk(false)}>Keep reading</Button></div>
  </div>}
  {keeps&&<CreateSurface open={keepsOpen} onOpenChange={setKeepsOpen} size="sm" ariaLabel="What this editor keeps as it is in this workbook">
   <CreateSurfaceHeader title="What this editor keeps as it is in this workbook" description="Saving stores a new version; the file as it was uploaded stays as version 1." onClose={()=>setKeepsOpen(false)}/>
   <CreateSurfaceBody><ul className="list-disc space-y-1 pl-5 text-sm">{keeps.map(note=><li key={note.code}>{note.text}</li>)}</ul></CreateSurfaceBody>
  </CreateSurface>}
  {versionHistory&&(historyInSheetPanel
   ? <CreateSurface open={sheetHistoryOpen} onOpenChange={setSheetHistoryOpen}
     restoreOpenerFocus restoreFocusTo={toolbar?.querySelector<HTMLButtonElement>('button[aria-label^="More for this "]')}>
     <CreateSurfaceHeader title="Version history" onClose={()=>setSheetHistoryOpen(false)}/>
     <CreateSurfaceBody>{versionHistory}</CreateSurfaceBody>
    </CreateSurface>
   : placeHistory?placeHistory(versionHistory):versionHistory)}
  {realtimeRefused&&!ownsEditor&&(viewsOnly?<p role="status" data-craft-banner="sheet-view-only" className="border-y px-3 py-1.5 text-sm text-muted-foreground">{viewsOnly}</p>
   :calculation.unanswered?<SheetReadOnlyNotice onAsk={calculation.ask}>Crewship couldn’t check whether this Sheet can be edited yet, so it is read-only. Try again in a moment.</SheetReadOnlyNotice>
   :calculation.stillRefused&&<SheetReadOnlyNotice onAsk={()=>setReopened(n=>n+1)}>Crewship opened this Sheet only to view. If you should be able to edit it, try again.</SheetReadOnlyNotice>)}
  <SheetCalculationNotice state={calculation.state} busy={calculation.busy} failed={calculation.failed} onDecide={calculation.decide} onDownload={mayDownload?()=>downloadXlsx.current():undefined}/>
  {shareAsk&&mayPublish&&<div role="alertdialog" aria-labelledby="sheet-share-title" aria-describedby="sheet-share-body" className="space-y-2 border-y px-3 py-3">
   <p id="sheet-share-title" className="font-medium">Share a version with totals that may be wrong?</p>
   <p id="sheet-share-body" className="text-sm">{shareAsk.message} They see a note about it.</p>
   <div className="flex flex-wrap gap-2"><Button disabled={busy} onClick={()=>publishPreview.current(shareAsk.version)}>Share anyway</Button><Button variant="outline" disabled={busy} onClick={()=>setShareAsk(undefined)}>Cancel</Button></div>
  </div>}
  {notKept&&!connectionRetired&&<div role="alert" data-craft-banner="not-kept" className="border-y px-3 py-2 text-sm">{notKept==='full'?'This browser has no room to keep your changes. Keep this page open and free some space.':'This browser can\'t keep your changes. Keep this page open.'}</div>}
  {saveTrace?.reason==='storage_headroom'&&<div role="alert" className="border-y px-3 py-2">{STORAGE_HEADROOM_MESSAGE} Your draft stays in this editor.{saveTrace.retrying?' Crewship keeps trying.':''}</div>}
  {saveTrace?.reason==='document_too_large'&&<div role="alert" className="space-y-2 border-y px-3 py-2"><p><b>The {applicationId==='gridcraft'?'workbook':'document'} exceeds the save limit. Your changes have not been saved on the server.</b> Your changes stay in this editor. Do not close the tab; {applicationId==='gridcraft'?'remove data or split the workbook':'remove content or split the document'}, or download it as a file.</p></div>}
  {/* One sentence and two actions; the detail folded, so the grid keeps its room. */}
  {conflictShown&&!compareResolves&&<div role="alert" className="flex flex-wrap items-center gap-x-3 gap-y-1 border-y px-3 py-1.5 text-sm">
   <p className="min-w-0 flex-1 basis-56">{saveTrace?.reason==='too_many_ranges'?'This change covers too many ranges. Try a smaller area.':saveTrace?.reason==='head_range_conflict'?'The same cell changed elsewhere. Your edit is still here.':saveTrace?.reason==='merge_adoption'?'The server saved a merged version. Load the latest version to see it and keep your local changes for comparison.':realtimeSheet?'Review changes':`Not saved: this ${noun} changed on the server meanwhile. Your changes are kept here.`}</p>
   <div className="flex shrink-0 flex-wrap gap-2">{/* It opens the document anew, and what is only in this editor would go with it. */!onlyHere&&<Button size="sm" onClick={()=>{if(realtimeSheet)void prepareLeave.current({keepLocal:true}).then(outcome=>{if(nativeLeaveCloses(outcome))setReopened(n=>n+1)});else setReopened(n=>n+1)}}>Load the latest version</Button>}<Button size="sm" variant="outline" onClick={()=>downloadDraft.current()}>Download my changes</Button></div>
   <details className="basis-full text-xs text-muted-foreground"><summary className="cursor-pointer">What happens</summary>{onlyHere?'This browser has no room for a copy of your changes, so they are only in this editor. Download them. The latest version can be loaded here once the browser keeps a copy.':realtimeSheet?'Your changes stay in this editor. Loading the latest version keeps a local draft for comparison or download.':'Your changes stay in this editor and in this browser. Load the latest version to see what changed; your changes are offered beside it to compare or keep as a copy. Saving again here would be refused, because the server already holds a newer version.'}</details>
  </div>}
  {fidelityLoss&&!connectionRetired&&fidelityLoss.some(part=>part.code==='formula_cache_type')?<div role={refusalAsk?undefined:'alert'} data-craft-banner="formula-result" className="space-y-1 border-y px-3 py-2"><p><b>Not saved: a formula result changed to an error (such as #VALUE! or #N/A) or to an empty value, and this editor can't save that yet.</b> Your changes are only in this editor, not on the server and not in this browser: leaving or reloading this page loses them.</p>{!refusalAsk&&<p className="text-sm text-muted-foreground">To save again, undo the change or enter a value the formula can use. {SHEET_UNDO_REFUSED} Saving is tried again after your next change.</p>}</div>
  :fidelityLoss&&!connectionRetired&&<div role={refusalAsk?undefined:'alert'} data-craft-banner="fidelity-loss" className="space-y-1 border-y px-3 py-2"><p><b>{refusedChange?`Not saved. ${refusedChange}`:`Saving here would drop parts of this workbook (${fidelityPartsText(fidelityLoss)}).`} Your changes stay in the editor.</b> {fidelityKept?'Nothing was saved on the server. This browser keeps a copy of the file without those parts, to download only.':'Nothing was saved, on the server or in this browser: leaving or reloading this page loses them.'}</p><p className="text-sm text-muted-foreground">{realtimeSheet&&fidelityLoss.some(part=>part.code==='package_edit')&&'The agent can only see the last saved workbook. New sheets and other unsaved changes are unavailable to the agent. '}The stored version and the original file (version 1) keep every part.{!refusalAsk&&` ${SHEET_UNDO_REFUSED} Saving is tried again after your next change.`}</p></div>}
  {fidelityLoss&&refusalAsk&&ownsEditor&&!connectionRetired&&<SheetRefusedSaveDialog hint={refusedChange} busy={busy} onUndo={()=>goBackToUndo.current()} onDiscard={()=>{if(view.generation)control.current('release',{generation:view.generation})}}/>}
  {saveTrace?.phase==='saving'&&saveTrace.reason==='slow_server'&&!connectionRetired&&<p role="status" className="border-y px-3 py-2 text-sm">This is taking longer than usual.</p>}
  {saveTrace?.phase==='draft'&&saveTrace.reason==='server_timeout'&&!connectionRetired&&<div role="alert" className="flex flex-wrap items-center gap-2 border-y px-3 py-2 text-sm">
   <p>Not saved. The server took too long.{saveTrace.retrying?' Crewship keeps trying.':''}</p>
   <Button variant="outline" onClick={()=>retrySave.current()}>Try again</Button>
  </div>}
  {saveTrace?.phase==='draft'&&saveTrace.reason==='busy'&&!connectionRetired&&<div role="alert" className="flex flex-wrap items-center gap-2 border-y px-3 py-2 text-sm"><p>{applicationId==='gridcraft'?'The Sheet':'The document'} engine is still busy. Your draft stays in this {onlyHere?'editor':'browser'}.{saveTrace.retrying?' Crewship keeps trying.':''}</p><Button size="sm" onClick={()=>retrySave.current()}>Save again</Button></div>}
  {saveTrace?.phase==='draft'&&saveTrace.reason==='fidelity_loss'&&!connectionRetired&&<p role="alert" data-craft-banner="save-refused" className="border-y px-3 py-2 text-sm">{refusedSaveText(saveTrace.parts,!onlyHere)}</p>}
  {quotaFull&&<div role="alert" className="space-y-2 border-y px-3 py-2"><p><b>Storage is full, so nothing more can be saved. Your changes are not saved on the server yet.</b> The editor keeps them{onlyHere?', but this browser has no copy':' and the draft stays in this browser'}. All earlier versions stay.</p><p className="text-sm text-muted-foreground">Do not close the editor. As soon as space is free, choose Save again (or Ctrl+S). To be safe, download your work as a file.</p><div className="flex flex-wrap gap-2"><Button onClick={()=>retrySave.current()}>Save again</Button><Button variant="outline" onClick={()=>downloadDraft.current()}>Download draft</Button></div></div>}
  {editorLost&&readVerified&&<div role="group" aria-label="Editor stopped" data-craft-banner="editor-lost" className="space-y-2 border-y px-3 py-2 text-sm">
   <p>{editorLost==='copy'?'This browser keeps a copy of your changes, but the last of them may be missing from it.':'Changes since the last save are not on the server, and this browser has no copy of them.'} You can still read them below. Copy out what you need: opening the {word?'document':'Sheet'} again shows the last saved version.</p>
   <Button variant="outline" className="coarse:min-h-[44px]" onClick={()=>setReopened(n=>n+1)}>{word?'Open the document again':'Open the Sheet again'}</Button>
  </div>}
  {retainedBuffer&&<div role="group" aria-label="Local copy recovery" className="space-y-2 border-y px-3 py-2"><p>The last changes were not captured with confirmation. The original editor stays locked; its content is not overwritten by a new document.</p>{readVerified&&!offerWithdrawn?<Button disabled={busy} variant="outline" onClick={()=>downloadDraft.current()}>Download the local copy</Button>:<Button disabled={busy||authEnded} variant="outline" onClick={()=>retryRead.current()}>Check access again</Button>}</div>}
  {saveTrace?.refused&&!connectionRetired&&<div role="alert" data-craft-banner="retry-refused" className="space-y-2 border-y px-3 py-2 text-sm"><p>{refusedRetryText(saveTrace.refused,word)}</p>{/* A smaller or repaired document can't go under this save: only for want of room is it worth sending again. */}
   <div className="flex flex-wrap gap-2">{(saveTrace.refused.reason!=='too_large'&&saveTrace.refused.reason!=='fidelity_loss')&&<Button size="sm" disabled={Boolean(offlineText)||saveTrace.phase==='saving'} onClick={()=>retrySave.current()}>Save again</Button>}<Button size="sm" variant="outline" onClick={()=>downloadDraft.current()}>Download my changes</Button></div></div>}
  {uncertain&&!saveTrace?.refused&&!offlineText&&<Button variant="outline" onClick={()=>reconcile.current(true)}>{realtimeSheet?'Check save':'Check the result'}</Button>}
  {browserUnsupported==='gridcraft'&&exportRefused?.reason!=='forbidden'&&<Button type="button" variant="outline" className="mx-3 self-start" disabled={exporting||exportRefused?.reason==='too_large'} onClick={()=>downloadWithoutEditor.current()}>Download as Excel file</Button>}
  {browserUnsupported==='wordcraft'&&exportRefused?.reason!=='forbidden'&&<Button type="button" variant="outline" className="mx-3 self-start" disabled={exporting||exportRefused?.reason==='too_large'} onClick={()=>downloadDocx.current(false)}>Download as Word file</Button>}
  {legacySource&&<Button type="button" variant="outline" className="mx-3 self-start" onClick={()=>downloadOriginalWorkbook.current()}>Download original Sheet</Button>}
  {handover&&<HandoverBar name={handover.name} kind={handover.kind} pending={busy} onHandOver={()=>control.current(handover.action,handover.action==='handoff'?{generation:handover.generation,request_id:handover.requestId}:{generation:handover.generation})} onKeepEditing={()=>{setKeptEditing(kept=>new Set(kept).add(handover.requestId));if(waitingAgent)void lastClient.current?.leaseAction('renew',{generation:waitingAgent.generation,agent_answer:'keep_editing'},new AbortController().signal).catch(()=>{})}}/>}
  {applicationId==='wordcraft'&&<WordImportDroppedNotice dropped={importDropped}/>}
  {!realtimeSheet&&view.can_edit===true&&agentNotice&&<p role="status" data-testid="agent-changed-notice" className="px-3 py-2">{agentNotice}</p>}
  {rebaseNote&&<RebaseNote key={`${rebaseNote.kind}:${rebaseNote.kind==='layout'?rebaseNote.head:rebaseNote.kind==='rebased'?rebaseNote.version:''}`} note={rebaseNote} savedVersion={savedVersion} historyHref={historyHref} loadHistory={readHistory} onDismiss={()=>setRebaseNote(undefined)} onKeepMine={layout=>{const c=keepMine.current;return Boolean(c&&keepLocalOver(layout,c))}}/>}
  {error&&<p role="alert" className="px-3 py-2">{error}{error===REFRESH_AFTER_TRANSFER&&<Button size="sm" variant="outline" disabled={busy} onClick={()=>refreshAfterTransfer.current()}>Refresh document</Button>}{closedOffer&&connectionRetired&&!retainedBuffer&&!offlineText&&<> <Button size="sm" variant="outline" className="coarse:min-h-[44px]" onClick={()=>retryClosed.current()}>Try again</Button></>}{mismatch&&error===mismatch.message&&<> <a className="underline" href={mismatch.address+window.location.pathname+window.location.search+window.location.hash} rel="noopener noreferrer">Open at {mismatch.address}</a></>}</p>}
  {(shownProposals.length>0||shownRecoveries.length>0)&&<div data-craft-banner={shownProposals.length>0?'proposal':'draft'} className={'mx-2 my-1.5 grid gap-0.5 rounded-lg border p-1 text-sm '+(shownProposals.length>0?'border-chip-violet-fg/30 bg-chip-violet-bg':'border-warn/40 bg-warn/10')}>
   {shownProposals.map(proposal=><div key={proposal.id} role="group" aria-label={`Proposal by ${proposal.authorName}`} className="flex flex-wrap items-center gap-2 px-2 py-1.5">
   {/* Never narrower than this: in a narrow panel the buttons go below the text. */}
   <div className="flex min-w-[min(100%,16rem)] flex-1 items-start gap-2"><Bot aria-hidden className="mt-0.5 size-4 shrink-0 text-chip-violet-fg"/><span className="min-w-0 flex-1"><b>{proposal.authorName} prepared a proposal on version {proposal.baseVersion}</b>{proposal.summary&&<span> · {proposal.summary}</span>}<small className="block text-muted-foreground">{proposal.state==='stale'?'Out of date: the document changed in the meantime, so the proposal cannot be applied.':'The document stays unchanged until you accept the proposal.'}</small></span></div>
   <div className="flex flex-wrap gap-2">
   <Button variant="outline" onClick={()=>compareProposal.current(proposal)}>Compare</Button>
   {proposal.state==='open'&&view.can_edit===true&&<Button variant="outline" disabled={busy} onClick={()=>decide.current(proposal.id,'reject')}>Reject</Button>}
   {proposal.state==='open'&&ownsEditor&&<Button disabled={busy} onClick={()=>decide.current(proposal.id,'accept')}>Accept</Button>}
   </div>
  </div>)}
   {shownRecoveries.map((recovery,index)=>recovery.overlap?<React.Fragment key={recovery.source?.id??index}>
    <SheetConflictNotice agentName={agentName?.trim()||'The agent'} cells={`${recovery.overlap.slice(0,3).map(range=>`${range.sheet}!${range.a1}`).join(', ')}${recovery.overlap.length>3?` and ${recovery.overlap.length-3} more`:''}`}
     onCompare={()=>openConflict(recovery)} onDownload={()=>copyRecovery.current(scopeKey,recovery)}/>
    {conflictOpen?.recovery===recovery&&<SheetConflictCompare agentName={agentName?.trim()||'the agent'} comparison={conflictOpen.comparison} editing={ownsEditor}
     onApply={mine=>conflictTools.current.apply(recovery,mine).then(()=>setConflictOpen(undefined),error=>{setCompareFailed(true);throw error})} onLater={()=>setConflictOpen(undefined)} onDownload={()=>copyRecovery.current(scopeKey,recovery)}/>}
   </React.Fragment>:recovery.draft.lossy?<div key={index} role="group" aria-label="Unsaved changes, incomplete file" className="flex flex-wrap items-center gap-2 px-2 py-1.5"><div className="flex min-w-[min(100%,16rem)] flex-1 items-start gap-2"><RotateCcw aria-hidden className="mt-0.5 size-4 shrink-0 text-warn"/><span className="min-w-0 flex-1">Unsaved changes on version {recovery.draft.baseVersion}, not saved: this copy lacks {fidelityPartsText(recovery.draft.lossy)}.<small className="block text-muted-foreground">The stored version keeps every part.</small></span></div><Button variant="outline" onClick={()=>copyRecovery.current(scopeKey,recovery)}>Download incomplete copy</Button></div>:<div key={index} className="flex flex-wrap items-center gap-2 px-2 py-1.5"><div className="flex min-w-[min(100%,16rem)] flex-1 items-start gap-2"><RotateCcw aria-hidden className="mt-0.5 size-4 shrink-0 text-warn"/><span className="min-w-0 flex-1">{copyName(recovery)} · version {recovery.draft.baseVersion}<small className="block text-muted-foreground">{copySaid(recovery)}{restorable.includes(recovery)&&mayEditLease?' Restore my changes immediately tries to save this copy to the server. If the server refused it before, it may refuse it again.':''}{afterEditing.includes(recovery)?' To restore this copy, stop editing first.':''}</small></span></div><div className="flex flex-wrap gap-2">{restorable.includes(recovery)&&mayEditLease&&<Button variant="outline" disabled={!mayRestore} onClick={()=>restoreDraft.current(recovery)}>Restore my changes</Button>}<Button variant="outline" onClick={()=>compare.current(recovery,scopeKey)}>Compare</Button><Button variant="outline" onClick={()=>copyRecovery.current(scopeKey,recovery)}>Keep a copy</Button></div></div>)}
  </div>}
  {readVerified&&!offerWithdrawn&&comparison&&<div className="grid gap-2 p-3 md:grid-cols-2">{comparison.text!==undefined?<WordTextCompare version={comparison.version} equal={comparison.equal} diff={comparison.text} proposal={comparison.draftLabel!==undefined}/>:<><p className="md:col-span-2">Server version {comparison.version} and {comparison.draftLabel?.toLowerCase()??'local draft'}: {comparison.equal?(comparison.files?'identical files':'identical data'):(comparison.files?'different files':'different data')}.{comparison.files?(comparison.draftLabel?' The change is described above. If you accept it, the version before it stays in the version history.':' Download the draft to open it next to the server version.'):' The native data is read-only.'}</p>{comparison.files?<><span className="break-all text-xs">Server SHA256 {comparison.serverHash}</span><span className="break-all text-xs">{comparison.draftLabel??'Local draft'} SHA256 {comparison.draftHash}</span></>:<><label>Server version<textarea aria-label="Server version" readOnly value={comparison.server} className="h-48 w-full font-mono text-xs"/><span className="break-all text-xs">SHA256 {comparison.serverHash}</span></label><label>{comparison.draftLabel??'Local draft'}<textarea aria-label={comparison.draftLabel??'Local draft'} readOnly value={comparison.draft} className="h-48 w-full font-mono text-xs"/><span className="break-all text-xs">SHA256 {comparison.draftHash}</span></label></>}</>}<Button variant="outline" onClick={()=>setComparison(undefined)}>Close comparison</Button></div>}
  {accessCheck&&<p className="px-3 py-2 text-sm text-muted-foreground">Checking access…</p>}
  {offline&&offlineHidden&&<p role="status" data-testid="sheet-offline-hidden" className="px-3 py-6 text-sm text-muted-foreground">{offline==='kept'?`Offline for over a minute, so the ${noun} is hidden until the connection is back. Your changes are kept in this browser and are saved once it is.`:`Offline for over a minute, so the ${noun} is hidden until the connection is back. It opens again by itself.`}</p>}
  {/* Over the top edge of the editor, so nothing below moves when a line comes or goes. */}
  <div className="pointer-events-none relative z-10 h-0"><div className="absolute inset-x-2 top-2 flex flex-col items-center gap-1 text-sm">
   {/* A realtime Sheet takes nothing over; it only says when it had to drop what was typed before editing started. */(!realtimeSheet||takeNotice==='dropped'||takeNotice==='paused')&&<div aria-live="polite" data-take-over-notice={takeNotice??''} data-edit-attempt={attemptState} className="max-w-full">{takeNotice&&!connectionRetired&&!(takeNotice==='dropped'&&unwritten)&&<div className="pointer-events-auto flex max-w-full flex-wrap items-center gap-2 rounded-md border bg-popover px-3 py-1.5 text-popover-foreground shadow-sm">
    <span>{takeNotice==='paused'?'What you typed while editing was paused was not entered.':takeNotice==='reconnecting'?'Your earlier session ends in a moment. Editing starts then.':takeNotice==='taking'?'Taking over editing…':takeNotice==='taken'?'You are editing now.':takeNotice==='viewer'?`You can view this ${noun} but not edit it.`:takeNotice==='dropped'?(applicationId==='gridcraft'?'What you typed was not entered. Click the cell and type it again.':'What you typed was not entered. Click in the document and type it again.'):view.holder?.kind==='agent'?`${view.holder.display_name.trim()||'The agent'} is changing this ${noun}. You can edit when it is done.`:view.holder&&(view.holder.actor_id===`user:${humanId}`||view.holder.actor_id===humanId)?`You are editing this ${noun} in another tab or window.`:`${view.holder?.display_name.trim()||'Someone'} is editing this ${noun}. Use Ask to take over to ask for it.`}</span>
    <Button size="xs" variant="ghost" className="coarse:min-h-[44px]" onClick={()=>setTakeNotice(undefined)}>Dismiss</Button>
   </div>}</div>}
   <div aria-live="polite" data-craft-banner="unwritten" className="max-w-full">{unwritten?.scope===identityKey&&readVerified&&!offerWithdrawn&&!connectionRetired&&<div className="pointer-events-auto flex max-w-full flex-wrap items-center gap-2 rounded-md border bg-popover px-3 py-1.5 text-popover-foreground shadow-sm">
    <span>The last text you typed is not in the Sheet. Copy it and paste it where it belongs.{unwritten.full&&' There was too much to keep all of it: what you typed last is missing.'}</span>
    <Button size="xs" variant="outline" className="coarse:min-h-[44px]" onClick={()=>{void copyToClipboard(unwritten.text).then(copied=>{if(copied){/* What came while it was copied stays. */setUnwritten(now=>now===unwritten?undefined:now);toast.success('Text copied')}else toast.error('The text could not be copied. Try again.')})}}>Copy text</Button>
    <Button size="xs" variant="ghost" className="coarse:min-h-[44px]" onClick={()=>setUnwritten(undefined)}>Dismiss</Button>
   </div>}</div>
   {/* It lets a click through to the document, and stays until the editor takes keys again. */}
   <div role={keysAway?'status':undefined} aria-live="polite" data-craft-banner="click-to-type" className="max-w-full">{keysAway&&<div className="flex max-w-full flex-wrap items-center gap-2 rounded-md border bg-popover px-3 py-1.5 text-popover-foreground shadow-sm">
    <span>{clickToType==='unsure'?'If typing doesn’t work, click in the text.':word?'Click or tap in the text to continue typing.':'Click or tap in the Sheet to continue typing.'}</span>
    <Button size="xs" variant="ghost" className="pointer-events-auto coarse:min-h-[44px]" onClick={()=>setClickToType(false)}>Dismiss</Button>
   </div>}</div>
  </div></div>
  {/* In place of the document, which nothing may show any more. */accessLost&&<div role="alert" data-craft-banner="access-removed" className="flex flex-1 flex-col items-center justify-center gap-1 px-4 py-8 text-center text-sm"><p>You no longer have access to this {realtimeSheet?'Sheet':noun}.</p>{accessLost.changes!=='none'&&<p>{accessLost.changes==='unknown'?'We couldn’t confirm whether your latest changes were saved.':'Your latest changes were not saved.'}</p>}</div>}
  <div ref={mount} data-craft-surface="" tabIndex={-1} className={editorHidden||accessLost?'hidden':'relative min-h-0 flex-1'} aria-busy={busy||accessCheck}/>
  {/* What the agent does, below the document and never over it. Always there at the same height, so the document does not move;
      a screen reader hears each text once. Beside the chat the panel's bar says it. */}
  {!bar&&!editorHidden&&<div data-testid="agent-line" className="h-7 shrink-0 truncate border-t px-3 text-xs leading-7 text-muted-foreground">
   {word?wordLine:<>
   {shownPresence&&!shownChange&&<span role="status" data-testid="sheet-agent-presence">{shownPresence}</span>}
   {!realtimeSheet&&editorActivity&&agentLabel&&!shownChange&&<span role="status" data-testid="agent-working">{agentLabel}</span>}
   <span aria-live="polite">{pausedOr(readerVersion)}{shownChange&&<span data-testid="agent-change-note" title={shownChange.text}>{shownChange.text}</span>}</span>
   </>}
  </div>}
 </section>
}

/** After the agent's version was added to the person's unsaved work: the cells where the person's value was kept, or why it could not be added. Cell texts stay in this page. */
function RebaseNote({note,savedVersion,historyHref,loadHistory,onDismiss,onKeepMine}:{note:RebaseOutcome;/** Their last confirmed save, while nothing newer is unsaved. */savedVersion?:string;historyHref?:string;loadHistory(signal:AbortSignal):Promise<VersionHistoryState>;onDismiss():void;onKeepMine(layout:{head:string;headHash?:string}):boolean}){
 const [kept,setKept]=React.useState<'saving'|'yes'|'no'>(),[history,setHistory]=React.useState<VersionHistoryState>('unknown')
 const layout=note.kind==='layout',head=note.kind==='layout'?note.head:undefined
 // Keep mine only starts the save: it may still be refused, so the note says it is saved once the server confirmed it.
 React.useEffect(()=>{if(kept==='saving'&&head&&savedVersion&&BigInt(savedVersion)>=BigInt(head))setKept('yes')},[kept,head,savedVersion])
 React.useEffect(()=>{
  if(!layout)return
  const abort=new AbortController()
  void loadHistory(abort.signal).then(state=>{if(!abort.signal.aborted)setHistory(state)})
  return()=>abort.abort()
 },[layout,loadHistory])
 // The sentence has its own row: beside the buttons in a narrow panel it got no width and wrapped word by word.
 if(note.kind==='layout')return <div role="status" data-testid="agent-rebase-note" className="space-y-2 px-3 py-2 text-sm">
  <p>{kept==='yes'?`Your changes are saved on top. ${note.actorName??'The agent'}'s change from version ${note.head} is not in the Sheet. ${keptVersionText(note.head,history)}`
   :kept==='saving'?`Your changes are not saved yet. Once they are, ${note.actorName??'the agent'}'s change from version ${note.head} will not be in the Sheet. ${keptVersionText(note.head,history)}`
   :kept==='no'?'Your changes could not be put on top right now. They are kept here; try again in a moment.'
   :`${note.actorName??'The agent'} saved version ${note.head}, which changes the sheet's layout, so it was not added to your unsaved changes. Your changes are kept. If you keep yours, ${note.actorName??'the agent'}'s change in version ${note.head} will not be in the Sheet. ${keptVersionText(note.head,history)}`}</p>
  <div className="flex flex-wrap items-center gap-2">
  {kept!=='yes'&&kept!=='saving'&&note.headHash&&<Button type="button" size="xs" variant="secondary" onClick={()=>setKept(onKeepMine(note)?'saving':'no')}>Keep mine</Button>}
  {historyHref&&history!=='off'&&<a className="underline underline-offset-2" href={agentVersionHref(historyHref,note.head)} target="_blank" rel="noopener noreferrer">Open the agent&apos;s version</a>}
  <Button type="button" size="xs" variant="ghost" onClick={onDismiss}>Dismiss</Button>
  </div>
 </div>
 if(note.kind!=='rebased')return null
 const shown=note.conflicts.slice(0,20),more=note.conflicts.length-shown.length
 return <div role="status" data-testid="agent-rebase-note" className="px-3 py-2 text-sm">
  <p>{note.actorName??'The agent'}&apos;s change (version {note.version}) is in your Sheet. In {note.conflicts.length}{note.truncated?'+':''} {note.conflicts.length===1?'cell':'cells'} you had changed too, your value was kept:</p>
  <ul className="mt-1 max-h-32 overflow-auto text-xs">{shown.map(c=><li key={`${c.sheet}!${c.cell}`}>{`'${c.sheet}'!${c.cell}`}: kept “{c.kept}”, {note.actorName??'the agent'} wanted “{c.agent}”</li>)}</ul>
  {(more>0||note.truncated)&&<p className="text-xs text-muted-foreground">and more</p>}
  <Button type="button" size="xs" variant="ghost" onClick={onDismiss}>Dismiss</Button>
 </div>
}

/** The agent's version itself in Artifacts: what Keep mine leaves out of the Sheet. */
export {agentVersionHref}
