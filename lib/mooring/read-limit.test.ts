import {afterEach,beforeEach,describe,expect,it,vi} from 'vitest'
import {laterConfirmation,readLimitPassed,watchReadLimit} from './read-limit'

describe('the limit after the last confirmed access',()=>{
 let confirmed=0,active=true,waits=true
 const ask=vi.fn((_late:boolean)=>waits),end=vi.fn()
 const watch=()=>watchReadLimit({confirmedAt:()=>confirmed,active:()=>active,ask,end})
 beforeEach(()=>{vi.useFakeTimers();vi.clearAllMocks();confirmed=Date.now();active=waits=true})
 afterEach(()=>{vi.useRealTimers()})
 it('does nothing while the access keeps being confirmed',()=>{
  const limit=watch();for(let i=0;i<10;i++){vi.advanceTimersByTime(30_000);confirmed=Date.now()}
  expect(ask).not.toHaveBeenCalled();expect(end).not.toHaveBeenCalled();limit.stop()
 })
 it('asks once at the limit, and ends when no yes came within one deadline',()=>{
  const limit=watch();vi.advanceTimersByTime(59_000);expect(ask).not.toHaveBeenCalled()
  vi.advanceTimersByTime(1_000);expect(ask).toHaveBeenCalledExactlyOnceWith(false);expect(limit.asking()).toBe(true)
  vi.advanceTimersByTime(29_000);expect(end).not.toHaveBeenCalled()
  vi.advanceTimersByTime(1_000);expect(end).toHaveBeenCalledOnce();limit.stop()
 })
 it('ends at the limit when there is nothing to wait for',()=>{
  waits=false;const limit=watch();vi.advanceTimersByTime(60_000);expect(end).toHaveBeenCalledOnce();limit.stop()
 })
 it('goes on after a yes and watches the next limit',()=>{
  const limit=watch();vi.advanceTimersByTime(60_000);confirmed=Date.now();vi.advanceTimersByTime(59_000)
  expect(limit.asking()).toBe(false);expect(end).not.toHaveBeenCalled();expect(ask).toHaveBeenCalledOnce()
  vi.advanceTimersByTime(1_000);expect(ask).toHaveBeenCalledTimes(2);limit.stop()
 })
 it('says that the look came late after sleep, within a second of waking',()=>{
  const limit=watch();vi.advanceTimersByTime(5_000);vi.setSystemTime(Date.now()+600_000);vi.advanceTimersByTime(1_000)
  expect(ask).toHaveBeenCalledExactlyOnceWith(true);limit.stop()
 })
 it('takes a confirmation from the future for none after the clock was set back, and the next real one counts',()=>{
  const limit=watch();vi.advanceTimersByTime(5_000);vi.setSystemTime(Date.now()-3_600_000);vi.advanceTimersByTime(1_000)
  expect(readLimitPassed(confirmed)).toBe(true);expect(ask).toHaveBeenCalledExactlyOnceWith(true)
  confirmed=laterConfirmation(confirmed,Date.now());vi.advanceTimersByTime(59_000)
  expect(ask).toHaveBeenCalledOnce();expect(end).not.toHaveBeenCalled();limit.stop()
 })
 it('looks at nothing while inactive or stopped',()=>{
  active=false;const limit=watch();vi.advanceTimersByTime(120_000);active=true;limit.stop();vi.advanceTimersByTime(120_000);limit.check()
  expect(ask).not.toHaveBeenCalled();expect(end).not.toHaveBeenCalled()
 })
})
