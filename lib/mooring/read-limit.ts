import {NATIVE_DETECTION_BOUND_MS,NATIVE_REAUTHORIZE_DEADLINE_MS} from './native-revocation-bounds'

/** How soon a renewal that got no answer is tried again. */
export const RENEW_RETRY_MS=3_000
/** A look this much later than the last one was held up: sleep, a background tab, a long import. */
const LATE_MS=5_000

/** The limit counted from `confirmed` has passed. A confirmation from the future (the clock was set back) is none. */
export function readLimitPassed(confirmed:number,now=Date.now()):boolean{return now<confirmed||now>=confirmed+NATIVE_DETECTION_BOUND_MS}
/** The later of two confirmations; one from the future gives way to a real one. */
export function laterConfirmation(last:number,next:number):number{return last>Date.now()?next:Math.max(last,next)}

export interface ReadLimit {
 /** The content is covered and the server still has time to answer. */
 asking():boolean
 check():void
 stop():void
}
/** Content of an open document may be shown for NATIVE_DETECTION_BOUND_MS after the last request that confirmed the
 * access. Looked at every second, also while an answer is awaited: one timer set for the limit would stand still while
 * the computer sleeps. `ask` covers what is held, asks the server and returns true; without a yes within one more
 * renewal deadline `end` follows. False from `ask` means there is nothing to wait for. */
export function watchReadLimit(o:{confirmedAt():number;active():boolean;ask(late:boolean):boolean;end():void}):ReadLimit{
 let looked=Date.now(),until=0,stopped=false,timer:ReturnType<typeof setTimeout>|undefined
 const check=()=>{
  if(stopped)return
  const now=Date.now(),confirmed=o.confirmedAt(),late=Math.abs(now-looked)>LATE_MS||now<confirmed
  looked=now
  if(!readLimitPassed(confirmed,now)){until=0;return}
  if(!o.active())return
  if(!until){until=now+NATIVE_REAUTHORIZE_DEADLINE_MS;if(o.ask(late))return;until=0}
  if(now>=until||until-now>NATIVE_REAUTHORIZE_DEADLINE_MS)o.end()
 }
 const look=()=>{check();if(!stopped)timer=setTimeout(look,1_000)}
 look()
 return {asking:()=>Date.now()<until,check,stop(){stopped=true;clearTimeout(timer)}}
}
