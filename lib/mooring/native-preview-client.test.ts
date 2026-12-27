import {expect,it,vi} from 'vitest'
import {readNativePreview} from './native-preview-client'

const body=()=>({version:'2',bytes:btoa('{"shared":true}'),applicationId:'wordcraft',enginePin:'a'.repeat(64),editorBundle:'b'.repeat(64),editorURL:`https://native.example/b/${'b'.repeat(64)}/index.html`})
it('fetches only the published preview without admission, custody, or mutation',async()=>{
 const fetch=vi.fn().mockResolvedValue(new Response(JSON.stringify(body())))
 const signal=new AbortController().signal
 const result=await readNativePreview({workspaceId:'w',pageId:'p'},signal,fetch)
 expect(fetch).toHaveBeenCalledOnce()
 expect(fetch).toHaveBeenCalledWith('/api/v1/pages/%40p/craft/preview?workspace_id=w',{method:'GET',cache:'no-store',redirect:'error',signal,headers:{Accept:'application/octet-stream'}})
 expect(result.version).toBe('2');expect(new TextDecoder().decode(result.bytes)).toBe('{"shared":true}')
})
it.each([403,404,503])('never falls back to latest or creates a session after %s',async status=>{
 const fetch=vi.fn().mockResolvedValue(new Response('{}',{status}))
 await expect(readNativePreview({workspaceId:'w',pageId:'p'},new AbortController().signal,fetch)).rejects.toThrow()
 expect(fetch).toHaveBeenCalledOnce()
})
it.each([{version:'02'},{version:'0'},{applicationId:'unknown'},{enginePin:'bad'},{bytes:'!!'},{bytes:''}])('refuses malformed immutable preview metadata %j',async invalid=>{
 const fetch=vi.fn().mockResolvedValue(new Response(JSON.stringify({...body(),...invalid})))
 await expect(readNativePreview({workspaceId:'w',pageId:'p'},new AbortController().signal,fetch)).rejects.toThrow()
})
it('marks a crew reader\'s latest version only when the server says so',async()=>{
 const read=async(extra:object)=>readNativePreview({workspaceId:'w',pageId:'p'},new AbortController().signal,vi.fn().mockResolvedValue(new Response(JSON.stringify({...body(),...extra}))))
 expect((await read({latest:true})).latest).toBe(true)
 expect((await read({})).latest).toBeUndefined()
 expect((await read({latest:'yes'})).latest).toBeUndefined()
})
it('has what is on screen confirmed without its content, for the page it came from only',async()=>{
 const fetch=vi.fn(async(_:unknown,init?:RequestInit)=>new Headers(init?.headers).get('If-None-Match')==='"one"'?new Response(null,{status:304}):new Response(JSON.stringify(body()),{headers:{ETag:'"one"'}}))
 const signal=new AbortController().signal,send=fetch as unknown as typeof globalThis.fetch
 const shown=await readNativePreview({workspaceId:'w',pageId:'p'},signal,send)
 expect(await readNativePreview({workspaceId:'w',pageId:'p'},signal,send,shown)).toBeNull()
 expect((await readNativePreview({workspaceId:'w',pageId:'other'},signal,send,shown))?.version).toBe('2')
 expect((await readNativePreview({workspaceId:'other',pageId:'p'},signal,send,shown))?.version).toBe('2')
 expect((await readNativePreview({workspaceId:'w',pageId:'p'},signal,send,{...shown}))?.version).toBe('2')
})
it.each([304,403,404,503])('an unasked confirmation or a refusal (%s) is no content',async status=>{
 const fetch=vi.fn().mockResolvedValueOnce(new Response(JSON.stringify(body()),{headers:status===304?{}:{ETag:'"one"'}})).mockResolvedValue(new Response(status===304?null:'{}',{status}))
 const scope={workspaceId:'w',pageId:'p'},signal=new AbortController().signal,shown=await readNativePreview(scope,signal,fetch)
 await expect(readNativePreview(scope,signal,fetch,shown)).rejects.toThrow()
})
