import {cleanup,render,screen} from '@testing-library/react'
import {afterEach,expect,it,vi} from 'vitest'
import {ArtifactNativeEditor} from '../native-editor'

// A file editor starts no agent task, so its Agent panel says where an agent can change the file.
const m=vi.hoisted(()=>({fetch:vi.fn()}))
// The parallel read and the surface over the opening have their own tests.
vi.mock('@/components/features/pages/native-early-open', () => ({ startEarlyOpen: () => undefined }))
vi.mock('@/hooks/use-content-preview', () => ({ useContentPreview: () => ({ state: 'none' }) }))
vi.mock('@/hooks/use-auth',()=>({useSessionSafe:()=>({status:'authenticated',data:{user:{id:'human'}}})}))
vi.mock('@/lib/api-fetch',async original=>({...await original<typeof import('@/lib/api-fetch')>(),apiFetch:m.fetch}))
vi.mock('@/lib/mooring/native-read-loss',()=>({verifyNativeReadLoss:()=>Promise.resolve(false)}))
vi.mock('@/components/features/pages/native-craft-editor-host',()=>({NativeCraftEditorHost:()=><div>host</div>}))
vi.mock('@/components/features/pages/file-craft-editor-host',()=>({FileCraftEditorHost:()=><div>file host</div>}))
vi.mock('../frame',async original=>({...await original<typeof import('../frame')>(),ArtifactAgentNote:({children}:{children:React.ReactNode})=><aside>{children}</aside>}))
const show=(application:string,canEdit:boolean)=>{
 m.fetch.mockImplementation(()=>Promise.resolve(new Response(JSON.stringify({enabled:true,can_edit:canEdit,preview_enabled:true,agents_enabled:canEdit,application,applications:{[application]:'open'}}))))
 render(<ArtifactNativeEditor workspaceId="w" pageId="p" fallback={null}/>)
}
const NOTE=/An agent can’t edit this file from here yet\..*turn on Allow agent edits/
afterEach(cleanup)

it.each(['pdfcraft','cadcraft','figcraft','deckcraft'])('%s: the Agent panel names the chat as the place',async application=>{
 show(application,true)
 expect(await screen.findByText('file host')).toBeTruthy()
 expect(screen.getByText(NOTE)).toBeTruthy()
})

it('says nothing to a person who cannot edit the file, nor on a Word document',async()=>{
 show('pdfcraft',false)
 expect(await screen.findByText('file host')).toBeTruthy()
 expect(screen.queryByText(NOTE)).toBeNull()
 cleanup();show('wordcraft',true)
 expect(await screen.findByText('host')).toBeTruthy()
 expect(screen.queryByText(NOTE)).toBeNull()
})
