import { act, cleanup, fireEvent, render, screen } from "@testing-library/react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import JoinPage from "../join/page"
import { selectInvitedWorkspace } from "@/hooks/use-workspace"
import { serverFetch } from "@/lib/server-base"

const router=vi.hoisted(()=>({replace:vi.fn()}))
vi.mock("next/navigation",()=>({useRouter:()=>router}))
vi.mock("@/hooks/use-workspace",()=>({selectInvitedWorkspace:vi.fn().mockResolvedValue({ name: "Team" })}))
vi.mock("@/hooks/use-auth",()=>({useSessionSafe:()=>({status:"authenticated",data:{user:{id:"reader"}}})}))
vi.mock("@/lib/server-base",()=>({serverFetch:vi.fn()}))
beforeEach(()=>{vi.mocked(selectInvitedWorkspace).mockClear();vi.mocked(serverFetch).mockReset();router.replace.mockReset();window.sessionStorage.clear();window.history.replaceState({},"","/join#invitation_token=synthetic-proof")})
afterEach(()=>{cleanup();window.history.replaceState({},"","/")})
it("requires an explicit acceptance and sends only the presented token",async()=>{
 vi.mocked(serverFetch).mockResolvedValue(new Response('{"ok":true,"workspace_id":"team"}',{status:200}))
 render(<JoinPage/>);expect(serverFetch).not.toHaveBeenCalled()
 await act(async()=>{fireEvent.click(screen.getByRole("button",{name:"Accept invitation"}))})
 expect(serverFetch).toHaveBeenCalledWith("/api/v1/auth/invitation/accept",expect.objectContaining({method:"POST",body:JSON.stringify({token:"synthetic-proof"})}))
 expect(selectInvitedWorkspace).toHaveBeenCalledWith("reader", "team")
 expect(router.replace).toHaveBeenCalledWith("/")
})
it("preserves the invitation through sign in and signup without retrying",async()=>{
 vi.mocked(serverFetch).mockResolvedValue(new Response('{}',{status:401}))
 render(<JoinPage/>);await act(async()=>{fireEvent.click(screen.getByRole("button",{name:"Accept invitation"}))})
 expect(screen.getByRole("link",{name:"Sign in"})).toHaveAttribute("href","/login?redirect=%2Fjoin")
 expect(screen.getByRole("link",{name:"Create an account"})).toHaveAttribute("href","/signup")
 expect(serverFetch).toHaveBeenCalledTimes(1);expect(router.replace).not.toHaveBeenCalled()
})
it.each(['{}','{"error":"Invitation unavailable"}'])("shows an unavailable invitation without claiming membership (%s)",async(body)=>{
 vi.mocked(serverFetch).mockResolvedValue(new Response(body,{status:404}))
 render(<JoinPage/>);await act(async()=>{fireEvent.click(screen.getByRole("button",{name:"Accept invitation"}))})
 expect(screen.getByRole("alert")).toHaveTextContent("It may have expired, been withdrawn, or been sent to another address")
 expect(router.replace).not.toHaveBeenCalled()
})
it.each([
 ["the network fails",()=>Promise.reject(new TypeError("Failed to fetch"))],
 ["a proxy answers for the server",()=>Promise.resolve(new Response("<html>Bad gateway</html>",{status:502}))],
])("does not call the invitation unavailable when %s, also after a real refusal",async(_,answer)=>{
 vi.mocked(serverFetch).mockResolvedValueOnce(new Response('{}',{status:404})).mockImplementationOnce(answer)
 render(<JoinPage/>);const accept=screen.getByRole("button",{name:"Accept invitation"})
 await act(async()=>{fireEvent.click(accept)})
 expect(screen.getByRole("alert")).toHaveTextContent("This invitation is unavailable")
 await act(async()=>{fireEvent.click(accept)})
 expect(screen.getByRole("alert")).toHaveTextContent("We couldn’t confirm the invitation. Check your connection and try again.")
 expect(screen.getByRole("alert")).not.toHaveTextContent("unavailable")
 expect(window.sessionStorage.getItem("crewship.pending-invitation")).toBe("synthetic-proof");expect(router.replace).not.toHaveBeenCalled()
})
it("says so when there is neither a link nor an approved invitation",async()=>{
 vi.mocked(serverFetch).mockResolvedValue(new Response("[]"))
 window.history.replaceState({},"","/join");render(<JoinPage/>)
 expect(await screen.findByRole("heading",{name:"No invitation to accept"})).toBeVisible()
 expect(screen.queryByRole("button",{name:"Accept invitation"})).not.toBeInTheDocument();expect(serverFetch).toHaveBeenCalledTimes(1)
})
it.each([
 ["a server error",async()=>new Response('{"error":"x"}',{status:500})],
 ["no connection",async()=>{throw new TypeError("offline")}],
])("tells %s apart from having no invitation and reads again",async(_name,answer)=>{
 vi.mocked(serverFetch).mockImplementationOnce(answer)
  .mockResolvedValueOnce(new Response('[{"id":"i1","workspace_name":"First","role_meaning":"m","guest":false}]'))
 window.history.replaceState({},"","/join");render(<JoinPage/>)
 expect(await screen.findByText(/could not be read/)).toBeVisible()
 expect(screen.queryByText("No invitation to accept")).not.toBeInTheDocument()
 await act(async()=>{fireEvent.click(screen.getByRole("button",{name:"Try again"}))})
 expect(await screen.findByLabelText(/First/)).toBeVisible()
 expect(screen.getByRole("button",{name:"Accept invitation"})).toBeEnabled()
})
it("without a link offers what was approved for the account and accepts the chosen one",async()=>{
 vi.mocked(serverFetch).mockImplementation(async(url)=>String(url).endsWith("/invitations")
  ?new Response(JSON.stringify([{id:"i1",workspace_name:"First",role_meaning:"Member",guest:false},{id:"i2",workspace_name:"Second",role_meaning:"Manager",guest:false}]))
  :new Response('{"error":"Invitation unavailable"}',{status:404}))
 window.history.replaceState({},"","/join");render(<JoinPage/>)
 fireEvent.click(await screen.findByLabelText(/Second/))
 await act(async()=>{fireEvent.click(screen.getByRole("button",{name:"Accept invitation"}))})
 expect(JSON.parse(String(vi.mocked(serverFetch).mock.calls[1][1]?.body))).toEqual({invitation_id:"i2"})
})
it("without a link asks a signed-out person to sign in",async()=>{
 vi.mocked(serverFetch).mockResolvedValue(new Response("{}",{status:401}))
 window.history.replaceState({},"","/join");render(<JoinPage/>)
 expect(await screen.findByText("Sign in first. You'll come back here.")).toBeVisible()
})
it("401 shows Sign in as primary and keeps the token for return",async()=>{
 vi.mocked(serverFetch).mockResolvedValue(new Response('{}',{status:401}))
 render(<JoinPage/>);await act(async()=>{fireEvent.click(screen.getByRole("button",{name:"Accept invitation"}))})
 expect(screen.getByRole("status")).toHaveTextContent("Sign in first. You'll come back here.")
 const signIn=screen.getByRole("link",{name:"Sign in"})
 expect(signIn).toHaveAttribute("data-variant","default")
 expect(screen.getByRole("link",{name:"Create an account"})).toHaveAttribute("data-variant","outline")
 expect(screen.queryByRole("button",{name:"Accept invitation"})).not.toBeInTheDocument()
 expect(window.sessionStorage.getItem("crewship.pending-invitation")).toBe("synthetic-proof")
})

it("scrubs proof from the address and link URLs before interaction",()=>{
 render(<JoinPage/>);
 expect(window.location.href).not.toContain("synthetic-proof")
 for(const link of screen.getAllByRole("link")){expect(link.getAttribute("href")).not.toContain("synthetic-proof")}
})

it("discloses the Guest account restriction before explicitly accepting it",async()=>{
 vi.mocked(serverFetch).mockResolvedValueOnce(new Response('{"code":"guest_confirmation_required"}',{status:400})).mockResolvedValueOnce(new Response('{"ok":true,"workspace_id":"team"}',{status:200}))
 render(<JoinPage/>);await act(async()=>{fireEvent.click(screen.getByRole("button",{name:"Accept invitation"}))})
 expect(screen.getByRole("status")).toHaveTextContent("entire account across all workspaces")
 expect(screen.getByRole("status")).toHaveTextContent("own or administer any workspace cannot accept")
 expect(router.replace).not.toHaveBeenCalled()
 // guest confirmation requires the checkbox and sends confirm_account_restriction
 const accept=screen.getByRole("button",{name:"Accept Guest restrictions"})
 expect(accept).toBeDisabled()
 await act(async()=>{fireEvent.click(accept)})
 expect(serverFetch).toHaveBeenCalledTimes(1)
 fireEvent.click(screen.getByRole("checkbox",{name:"I understand this applies to the whole account"}))
 expect(accept).toBeEnabled()
 await act(async()=>{fireEvent.click(accept)})
 expect(JSON.parse(String(vi.mocked(serverFetch).mock.calls[1][1]?.body))).toEqual({token:"synthetic-proof",confirm_account_restriction:true})
 expect(router.replace).toHaveBeenCalledWith("/")
})
