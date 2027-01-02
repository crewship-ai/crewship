import { afterEach, describe, it, expect, vi, beforeEach } from "vitest"
import { act, render, screen, fireEvent, waitFor, cleanup, within } from "@testing-library/react"

import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { InviteMemberDialog } from "../invite-member-dialog"

const apiFetch = vi.fn()
vi.mock("@/lib/api-fetch", () => ({ apiFetch: (...a: unknown[]) => apiFetch(...a) }))

const toastSuccess = vi.fn()
const toastError = vi.fn()
vi.mock("sonner", () => ({
  toast: { success: (...a: unknown[]) => toastSuccess(...a), error: (...a: unknown[]) => toastError(...a) },
}))

function jsonResponse(body: unknown, status = 200) {
  return { ok: status < 400, status, json: async () => body }
}

let writeText: ReturnType<typeof vi.fn>

const SETUP_URL = "https://crewship.example.com/reset-password?token=abc123"

async function submit(email = "new@example.com", onInvited = vi.fn()) {
  render(<InviteMemberDialog workspaceId="ws1" onInvited={onInvited} />)
  fireEvent.click(screen.getByRole("button", { name: /add member|invite/i }))
  fireEvent.change(await screen.findByLabelText(/email/i), { target: { value: email } })
  fireEvent.click(screen.getByRole("button", { name: /^(add|create|send)/i }))
}

describe("InviteMemberDialog", () => {
  beforeEach(() => {
    cleanup()
    apiFetch.mockReset()
    toastSuccess.mockReset()
    toastError.mockReset()
    // navigator.clipboard is getter-only in happy-dom, so it has to be
    // redefined rather than assigned.
    vi.stubGlobal("isSecureContext", true)
    writeText = vi.fn().mockResolvedValue(undefined)
    Object.defineProperty(navigator, "clipboard", {
      value: { writeText }, configurable: true, writable: true,
    })
  })

  // v67 parity (PAR-101): Add member is the page's blue primary action.
  it("opens from the primary button", () => {
    render(<InviteMemberDialog workspaceId="ws1" onInvited={vi.fn()} />)
    expect(screen.getByRole("button", { name: "Add member" })).toHaveAttribute("data-variant", "default")
  })

  it("provisions the account instead of writing an invitation nobody delivers", async () => {
    apiFetch.mockResolvedValue(jsonResponse({ setup_url: SETUP_URL, created_user: true, email: "new@example.com" }, 201))
    await submit()
    // The old endpoint wrote a workspace_invitations row and mailed nothing.
    await waitFor(() =>
      expect(apiFetch).toHaveBeenCalledWith(
        expect.stringContaining("/members/provision"),
        expect.objectContaining({ method: "POST" }),
      ),
    )
  })

  it("shows the setup link, because it is the only way the person hears about the account", async () => {
    apiFetch.mockResolvedValue(jsonResponse({ setup_url: SETUP_URL, created_user: true, email: "new@example.com" }, 201))
    await submit()
    expect(await screen.findByDisplayValue(SETUP_URL)).toBeTruthy()
  })

  it("does NOT close itself after success", async () => {
    apiFetch.mockResolvedValue(jsonResponse({ setup_url: SETUP_URL, created_user: true, email: "new@example.com" }, 201))
    await submit()
    await screen.findByDisplayValue(SETUP_URL)

    // The old dialog auto-closed after 1500ms. With a link on screen that
    // would destroy the only copy of it — the token is hashed server-side
    // and cannot be shown again.
    await new Promise((r) => setTimeout(r, 1800))
    expect(screen.getByDisplayValue(SETUP_URL)).toBeTruthy()
  })

  it("copies the link to the clipboard", async () => {
    apiFetch.mockResolvedValue(jsonResponse({ setup_url: SETUP_URL, created_user: true, email: "new@example.com" }, 201))
    await submit()
    await screen.findByDisplayValue(SETUP_URL)

    fireEvent.click(screen.getByRole("button", { name: /copy/i }))
    await waitFor(() => expect(writeText).toHaveBeenCalledWith(SETUP_URL))
  })

  describe("the check mark after copying", () => {
    beforeEach(() => { apiFetch.mockResolvedValue(jsonResponse({ setup_url: SETUP_URL, created_user: true, email: "new@example.com" }, 201)) })
    afterEach(() => { vi.useRealTimers() })
    const copy = async () => { fireEvent.click(screen.getByRole("button", { name: /cop/i })); await act(async () => { await vi.advanceTimersByTimeAsync(0) }) }
    const checked = () => screen.getByRole("button", { name: /cop/i }).querySelector(".lucide-check") !== null
    const pass = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })

    it("leaves no timer behind when the page closes first", async () => {
      await submit()
      await screen.findByDisplayValue(SETUP_URL)
      vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] })
      await copy()
      expect(checked()).toBe(true)
      cleanup()
      // The dialog's own short timers for giving the focus back.
      await vi.advanceTimersByTimeAsync(100)
      expect(vi.getTimerCount()).toBe(0)
    })

    it("leaves none either when the browser answers only after the page closed", async () => {
      let answer!: () => void
      writeText.mockReturnValue(new Promise<void>((resolve) => { answer = resolve }))
      await submit()
      await screen.findByDisplayValue(SETUP_URL)
      vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] })
      await copy()
      cleanup()
      await vi.advanceTimersByTimeAsync(100)
      answer()
      await vi.advanceTimersByTimeAsync(0)
      expect(vi.getTimerCount()).toBe(0)
    })

    it("stays its full time after the last copy", async () => {
      await submit()
      await screen.findByDisplayValue(SETUP_URL)
      vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] })
      await copy()
      await pass(1000)
      await copy()
      await pass(1000)
      expect(checked()).toBe(true)
      await pass(600)
      expect(checked()).toBe(false)
    })
  })

  // Over plain http the browser has no clipboard API; the only link the person gets must still leave the dialog.
  it("copies the link on a server that runs over http, and says so when the browser refuses", async () => {
    vi.stubGlobal("isSecureContext", false)
    Object.defineProperty(navigator, "clipboard", { value: undefined, configurable: true, writable: true })
    const execCommand = vi.fn().mockReturnValue(false)
    Object.defineProperty(document, "execCommand", { value: execCommand, configurable: true, writable: true })
    try {
      apiFetch.mockResolvedValue(jsonResponse({ setup_url: SETUP_URL, created_user: true, email: "new@example.com" }, 201))
      await submit()
      const field = await screen.findByDisplayValue<HTMLInputElement>(SETUP_URL)
      fireEvent.click(screen.getByRole("button", { name: /copy/i }))
      expect(await screen.findByText("Couldn’t copy the link. Select it and copy it by hand.")).toBeVisible()
      expect([field.selectionStart, field.selectionEnd]).toEqual([0, SETUP_URL.length])
      execCommand.mockReturnValue(true)
      fireEvent.click(screen.getByRole("button", { name: /copy/i }))
      await waitFor(() => expect(screen.queryByText(/Couldn’t copy the link/)).toBeNull())
      expect(execCommand).toHaveBeenLastCalledWith("copy")
    } finally { vi.unstubAllGlobals(); Reflect.deleteProperty(document, "execCommand") }
  })

  // `created_user` and `setup_url` answer different questions, and this
  // copy used to key off the first while the link rendered off the second.
  // An existing-but-unclaimed account gets created_user=false AND a link,
  // so the paragraph announced "no setup link is issued" directly above the
  // setup link. Found on dev3 against the real server.
  it("does not deny the link it is showing, for an existing unclaimed account", async () => {
    apiFetch.mockResolvedValue(jsonResponse({ setup_url: SETUP_URL, created_user: false, email: "old@example.com" }, 201))
    await submit("old@example.com")

    expect((await screen.findByLabelText("Setup link")).getAttribute("value")).toBe(SETUP_URL)
    expect(screen.queryByText(/no setup link is issued/i)).toBeNull()
    expect(screen.queryByText(/existing password/i)).toBeNull()
  })

  it("says an existing person was added, and issues nothing, when the account is claimed", async () => {
    apiFetch.mockResolvedValue(jsonResponse({ created_user: false, email: "claimed@example.com" }, 201))
    await submit("claimed@example.com")

    expect(await screen.findByText(/already had an account|existing account/i)).toBeTruthy()
    expect(screen.queryByLabelText("Setup link")).toBeNull()
    // The heading is part of the same claim. "Send them this link" over a
    // dialog that deliberately issues no link is the conflation this pair of
    // commits exists to remove, one surface at a time.
    expect(screen.queryByText("Send them this link")).toBeNull()
  })

  it("surfaces the server's reason for a refusal", async () => {
    apiFetch.mockResolvedValue(jsonResponse({ error: "that person is already a member of this workspace" }, 409))
    await submit()
    expect(await screen.findByText(/already a member/i)).toBeTruthy()
  })

  it("explains a missing public URL instead of a generic failure", async () => {
    apiFetch.mockResolvedValue(
      jsonResponse({ error: "CREWSHIP_PUBLIC_URL is not configured, so no setup link can be produced" }, 503),
    )
    await submit()
    expect(await screen.findByText(/CREWSHIP_PUBLIC_URL/i)).toBeTruthy()
  })
})

// A provisioned account has no name until the person sets one, so the
// roster showed them by email alone. The admin usually knows the name at
// the moment they add someone — asking then costs one optional field and
// saves a stranger-looking row.
describe("InviteMemberDialog — optional name", () => {
  beforeEach(() => {
    cleanup()
    apiFetch.mockReset()
  })

  it("sends the name when one is given", async () => {
    apiFetch.mockResolvedValue(jsonResponse({ setup_url: SETUP_URL, created_user: true, email: "ada@example.com" }, 201))
    render(<InviteMemberDialog workspaceId="ws1" onInvited={vi.fn()} />)
    fireEvent.click(screen.getByRole("button", { name: /add member/i }))
    fireEvent.change(await screen.findByLabelText(/email/i), { target: { value: "ada@example.com" } })
    fireEvent.change(screen.getByLabelText(/name/i), { target: { value: "Ada Lovelace" } })
    fireEvent.click(screen.getByRole("button", { name: /^add member$/i }))

    await waitFor(() => {
      const body = JSON.parse(String(apiFetch.mock.calls.at(-1)?.[1]?.body))
      expect(body.full_name).toBe("Ada Lovelace")
    })
  })

  it("stays optional — an empty name is not sent as a blank string", async () => {
    apiFetch.mockResolvedValue(jsonResponse({ setup_url: SETUP_URL, created_user: true, email: "x@example.com" }, 201))
    await submit("x@example.com")
    await waitFor(() => {
      const body = JSON.parse(String(apiFetch.mock.calls.at(-1)?.[1]?.body))
      // "" would be stored as a name and defeat the email fallback — the
      // exact bug this pair of changes fixes.
      expect(body.full_name ?? "").toBe("")
    })
  })
})

// The link never appeared on screen. Not a rendering bug — a lifecycle one:
// onInvited fired the instant provisioning succeeded, the settings layout
// set loading=true for the refetch, MembersSection was replaced by a
// skeleton, and the dialog inside it was unmounted with the link still in
// its state. It flashed and died.
//
// The roster can wait a few seconds. The link cannot: it is shown once.
describe("InviteMemberDialog — the link outlives the roster refresh", () => {
  beforeEach(() => {
    cleanup()
    apiFetch.mockReset()
  })

  async function provision(onInvited: () => void) {
    apiFetch.mockResolvedValue(jsonResponse({ setup_url: SETUP_URL, created_user: true, email: "new@example.com" }, 201))
    render(<InviteMemberDialog workspaceId="ws1" onInvited={onInvited} />)
    fireEvent.click(screen.getByRole("button", { name: /add member/i }))
    fireEvent.change(await screen.findByLabelText(/email/i), { target: { value: "new@example.com" } })
    fireEvent.click(screen.getByRole("button", { name: /^add member$/i }))
    await screen.findByDisplayValue(SETUP_URL)
  }

  it("does not trigger the parent refresh while the link is on screen", async () => {
    const onInvited = vi.fn()
    await provision(onInvited)
    // Refreshing here unmounts this very dialog in the real layout.
    expect(onInvited).not.toHaveBeenCalled()
  })

  it("refreshes once the admin is done with the link", async () => {
    const onInvited = vi.fn()
    await provision(onInvited)
    fireEvent.click(screen.getByRole("button", { name: /^done$/i }))
    await waitFor(() => expect(onInvited).toHaveBeenCalled())
  })

  it("does NOT refresh on Add another — that unmounts the dialog just the same", async () => {
    const onInvited = vi.fn()
    await provision(onInvited)
    fireEvent.click(screen.getByRole("button", { name: /add another/i }))

    // Same trap as the success path: onInvited flips the layout to
    // loading, MembersSection is swapped for a skeleton, and the form the
    // admin just asked for is unmounted mid-keystroke.
    expect(onInvited).not.toHaveBeenCalled()
    expect(await screen.findByLabelText(/email/i)).toBeTruthy()
  })

  it("refreshes once at the end, after several additions", async () => {
    const onInvited = vi.fn()
    await provision(onInvited)
    fireEvent.click(screen.getByRole("button", { name: /add another/i }))
    await screen.findByLabelText(/email/i)
    fireEvent.click(screen.getByRole("button", { name: /cancel/i }))
    // One refresh for the whole session, on the way out.
    await waitFor(() => expect(onInvited).toHaveBeenCalledTimes(1))
  })
})

// Provisioning an email that already has a password withholds the setup
// link server-side — a token there would let whoever holds it change that
// person's password, and any user can self-serve a workspace to reach this
// endpoint. The dialog must not promise a link it will not get.
describe("InviteMemberDialog — existing account", () => {
  beforeEach(() => { cleanup(); apiFetch.mockReset() })

  it("shows no link when the server withholds one", async () => {
    apiFetch.mockResolvedValue(jsonResponse({ created_user: false, email: "old@example.com" }, 201))
    await submit("old@example.com")
    expect(await screen.findByText(/credential they already have/i)).toBeTruthy()
    expect(screen.queryByLabelText("Setup link")).toBeNull()
    expect(screen.queryByRole("button", { name: /copy/i })).toBeNull()
  })
})

// What the person may do is chosen with the role: a preset is the full set,
// sent as one `{"set"}` PATCH once the account exists. "Role default" sends
// nothing, and a preset that could not be applied is said next to the link —
// the person is added either way.
describe("InviteMemberDialog — abilities", () => {
  beforeEach(() => { cleanup(); apiFetch.mockReset() })

  async function addWith(access: string, patchStatus = 200) {
    apiFetch.mockImplementation(async (_url: string, init?: RequestInit) =>
      init?.method === "PATCH"
        ? jsonResponse({}, patchStatus)
        : jsonResponse({ setup_url: SETUP_URL, created_user: true, email: "new@example.com", user_id: "u-new" }, 201))
    render(<InviteMemberDialog workspaceId="ws1" onInvited={vi.fn()} />)
    fireEvent.click(screen.getByRole("button", { name: /add member/i }))
    fireEvent.change(await screen.findByLabelText(/email/i), { target: { value: "new@example.com" } })
    fireEvent.click(screen.getByRole("radio", { name: "Manager" }))
    fireEvent.click(screen.getByRole("radio", { name: access }))
    fireEvent.click(screen.getByRole("button", { name: /^add member$/i }))
    await screen.findByDisplayValue(SETUP_URL)
  }

  it("provisions with the picked role, then sets the preset", async () => {
    await addWith("Power user")
    expect(JSON.parse(String(apiFetch.mock.calls[0][1].body)).role).toBe("MANAGER")
    expect(apiFetch.mock.calls[1][0]).toBe("/api/v1/workspaces/ws1/members/u-new/capabilities?workspace_id=ws1")
    expect(JSON.parse(String(apiFetch.mock.calls[1][1].body))).toEqual({ set: ["chat", "routine.create", "routine.run", "issue.create", "memory.write"] })
  })

  it("sends no capabilities for the role's default", async () => {
    await addWith("Role default")
    expect(apiFetch).toHaveBeenCalledTimes(1)
  })

  it("keeps the setup link visible when the preset response is uncertain", async () => {
    await addWith("Builder", 502)
    expect(await screen.findByText(/couldn’t confirm the preset/i)).toBeTruthy()
    expect(screen.getByDisplayValue(SETUP_URL)).toBeTruthy()
  })

  it("says so when the preset could not be applied, and still shows the link", async () => {
    await addWith("Builder", 403)
    expect(await screen.findByText(/preset could not be applied/)).toBeTruthy()
    expect(screen.getByDisplayValue(SETUP_URL)).toBeTruthy()
  })
})

it("creates a Guest with selected initial grants in one request", async () => {
  cleanup();apiFetch.mockReset()
  apiFetch.mockImplementation(async (_url:string,init?:RequestInit)=>init?.method==="POST"
    ?jsonResponse({id:"i1",email:"guest@example.test",delivery:"email"},201)
    :jsonResponse([{id:"routine-1",name:"Shared routine"}]))
  const client=new QueryClient({defaultOptions:{queries:{retry:false}}})
  render(<QueryClientProvider client={client}><InviteMemberDialog workspaceId="ws1" /></QueryClientProvider>)
  fireEvent.click(screen.getByRole("button",{name:"Add member"}))
  fireEvent.change(await screen.findByLabelText(/Email address/),{target:{value:"guest@example.test"}})
  fireEvent.click(screen.getByLabelText("Guest access"))
  await screen.findByRole("option",{name:"Shared routine"})
  fireEvent.change(screen.getByLabelText("Which one"),{target:{value:"routine-1"}})
  fireEvent.click(screen.getByRole("button",{name:"Share"}))
  // What was shared is named for people: "Run it", never the id "run".
  expect(screen.getByText("Routine · Shared routine · Run it")).toBeInTheDocument()
  fireEvent.click(screen.getByRole("button",{name:/^(add|create|send)/i}))
  await waitFor(()=>expect(apiFetch.mock.calls.some(([,init])=>init?.method==="POST")).toBe(true))
  const writes=apiFetch.mock.calls.filter(([,init])=>init?.method==="POST"||init?.method==="PATCH")
  expect(writes).toHaveLength(1)
  expect(writes[0][0]).toContain("/invitations?")
  expect(JSON.parse(writes[0][1].body)).toMatchObject({access_mode:"restricted",rights:[{kind:"routine",id:"routine-1",operation:"run"}]})
})

describe("InviteMemberDialog — the page's words", () => {
  beforeEach(() => { cleanup(); apiFetch.mockReset() })

  it("lists the roles with one line each, and names abilities and the Guest choice in the page's words", async () => {
    render(<InviteMemberDialog workspaceId="ws1" callerRole="OWNER" onInvited={vi.fn()} />)
    fireEvent.click(screen.getByRole("button", { name: /add member/i }))
    const roles = await screen.findByRole("radiogroup", { name: "Role" })
    expect(within(roles).getAllByRole("radio").map((r) => r.getAttribute("aria-checked"))).toEqual(["false", "false", "true", "false"])
    expect(within(roles).getByRole("radio", { name: "Manager" })).toHaveAccessibleDescription("Crews, agents and credentials")
    expect(within(roles).getByRole("radio", { name: "Viewer" })).toHaveAccessibleDescription("Reads, changes nothing")
    expect(screen.getByText("Abilities")).toBeInTheDocument()
    expect(screen.queryByText("What they can do")).toBeNull()
    expect(screen.getByText(/Guest: reaches only what you share with them/)).toBeInTheDocument()
  })

  it("keeps Admin out of a Guest invitation, and says why", async () => {
    apiFetch.mockResolvedValue(jsonResponse([]))
    render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}><InviteMemberDialog workspaceId="ws1" callerRole="OWNER" onInvited={vi.fn()} /></QueryClientProvider>)
    fireEvent.click(screen.getByRole("button", { name: /add member/i }))
    fireEvent.click(await screen.findByLabelText("Guest access"))
    expect(screen.getByRole("radio", { name: "Admin" })).toBeDisabled()
    expect(screen.getByRole("radio", { name: "Admin" })).toHaveAttribute("title", "Administrators cannot be guests")
  })

  // Provisioning refuses ADMIN from anyone but an OWNER ("Only workspace owner
  // can assign ADMIN role", workspaces_provision.go), so only an OWNER sees it.
  it.each([
    ["OWNER", true],
    ["ADMIN", false],
    [undefined, false],
  ] as const)("offers the Admin role to a caller who is %s: %s", async (callerRole, offered) => {
    render(<InviteMemberDialog workspaceId="ws1" callerRole={callerRole} onInvited={vi.fn()} />)
    fireEvent.click(screen.getByRole("button", { name: /add member/i }))
    const group = await screen.findByRole("radiogroup", { name: "Role" })
    expect(within(group).queryByRole("radio", { name: "Admin" }) !== null).toBe(offered)
    expect(within(group).getByRole("radio", { name: "Manager" })).toBeInTheDocument()
    if (offered) expect(screen.queryByText("Only an Owner can add an Admin.")).toBeNull()
    else expect(screen.getByText("Only an Owner can add an Admin.")).toBeInTheDocument()
  })
})

it("leaves membership unconfirmed after losing the response", async () => {
  apiFetch.mockRejectedValue(new TypeError("offline"))
  const refresh = vi.fn()
  await submit("new@example.com", refresh)
  expect(await screen.findByText(/couldn’t confirm.*Members/i)).toBeTruthy()
  fireEvent.click(screen.getByRole("button", { name: "Cancel" }))
  expect(refresh).toHaveBeenCalledTimes(1)
})

describe("the next person typed while one is being added", () => {
  let answer: (v: unknown) => void
  beforeEach(async () => {
    cleanup()
    apiFetch.mockReset()
    apiFetch.mockReturnValue(new Promise((r) => { answer = r }))
    await submit("first@example.com")
    fireEvent.change(screen.getByLabelText(/email/i), { target: { value: "second@example.com" } })
  })
  const added = async () => {
    answer(jsonResponse({ setup_url: SETUP_URL, created_user: true, email: "first@example.com" }, 201))
    await screen.findByDisplayValue(SETUP_URL)
  }

  it("is still in the form after Add another", async () => {
    await added()
    fireEvent.click(screen.getByRole("button", { name: "Add another" }))
    expect(await screen.findByLabelText(/email/i)).toHaveValue("second@example.com")
  })

  it("is not thrown away by Done without asking", async () => {
    await added()
    fireEvent.click(screen.getByRole("button", { name: "Done" }))
    expect(await screen.findByText(/You typed somebody else/)).toBeInTheDocument()
  })

  it("is not sent by Enter before the first one is answered", async () => {
    fireEvent.submit(screen.getByLabelText(/email/i).closest("form")!)
    await added()
    expect(apiFetch).toHaveBeenCalledTimes(1)
  })
})

it.each([
  ["by email", { delivery: "email" }, /on its way to that address/],
  ["through an administrator", { delivery: "administrator", contacts: ["root@example.com"] }, /Ask root@example\.com to check the person/],
])("an invitation shows where it goes %s, never a link or whether an account exists", async (_, extra, text) => {
  apiFetch.mockReset()
  apiFetch.mockResolvedValue(jsonResponse({ status: "invited", invitation_id: "i1", email: "new@example.com", role: "MEMBER", ...extra }, 202))
  await submit()
  expect(await screen.findByText(text)).toBeInTheDocument()
  expect(screen.getByRole("heading", { name: "Invitation created" })).toBeInTheDocument()
  expect(screen.queryByLabelText("Setup link")).toBeNull()
  expect(screen.queryByText(/account/i)).toBeNull()
})

it("asks before inviting an administrator", async () => {
  apiFetch.mockReset()
  apiFetch.mockResolvedValue(jsonResponse({ status: "invited", email: "boss@example.com", delivery: "email" }, 202))
  render(<InviteMemberDialog workspaceId="ws1" callerRole="OWNER" />)
  fireEvent.click(screen.getByRole("button", { name: "Add member" }))
  fireEvent.change(await screen.findByLabelText(/Email address/), { target: { value: "boss@example.com" } })
  fireEvent.click(screen.getByRole("radio", { name: "Admin" }))
  fireEvent.click(screen.getByRole("button", { name: /^(add|create|send)/i }))
  expect(await screen.findByText(/Confirm that this person/)).toBeInTheDocument()
  expect(apiFetch).not.toHaveBeenCalled()
  fireEvent.click(screen.getByLabelText(/is to administer the workspace/))
  fireEvent.click(screen.getByRole("button", { name: /^(add|create|send)/i }))
  await waitFor(() => expect(apiFetch).toHaveBeenCalled())
  expect(JSON.parse(apiFetch.mock.calls[0][1].body)).toMatchObject({ role: "ADMIN", confirm_admin: true })
})

it("does not ask for a Guest's name, which the invitation would drop", () => {
  cleanup(); apiFetch.mockReset(); apiFetch.mockResolvedValue(jsonResponse([]))
  render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}><InviteMemberDialog workspaceId="ws1" /></QueryClientProvider>); fireEvent.click(screen.getByRole("button", { name: "Add member" }))
  fireEvent.change(screen.getByLabelText(/^Name/), { target: { value: "Ada" } })
  fireEvent.click(screen.getByLabelText("Guest access"))
  expect(screen.queryByLabelText(/^Name/)).toBeNull()
  fireEvent.click(screen.getByLabelText("Guest access"))
  expect(screen.getByLabelText(/^Name/)).toHaveValue("Ada")
})

describe("what the person who invites should know", () => {
  const guestForm = async (setup: unknown) => {
    cleanup(); apiFetch.mockReset()
    apiFetch.mockImplementation(async (url: string) => jsonResponse(url.includes("/system/setup-status") ? setup : []))
    render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}><InviteMemberDialog workspaceId="ws1" /></QueryClientProvider>)
    fireEvent.click(screen.getByRole("button", { name: "Add member" }))
    const asked = () => apiFetch.mock.calls.some(([url]) => String(url).includes("/system/setup-status"))
    expect(asked()).toBe(false)
    fireEvent.click(await screen.findByLabelText("Guest access"))
    await waitFor(() => expect(asked()).toBe(true))
  }

  it("warns that a new Guest can't sign up where sign-up is closed", async () => {
    await guestForm({ needs_bootstrap: false, allow_signup: false })
    expect(await screen.findByText(/Sign-up is closed on this server/)).toBeInTheDocument()
    fireEvent.click(screen.getByLabelText("Guest access"))
    expect(screen.queryByText(/Sign-up is closed on this server/)).toBeNull()
  })

  it.each([[{ needs_bootstrap: false, allow_signup: true }], [[]]])("says nothing when sign-up is open or unknown (%j)", async (setup) => {
    await guestForm(setup)
    await new Promise((r) => setTimeout(r, 20))
    expect(screen.queryByText(/Sign-up is closed/)).toBeNull()
  })

  it.each([
    ["https://crew.example.com", false],
    ["http://crew.example.com:8080", true],
    ["http://192.168.1.5:8080", true],
    ["http://localhost:8080", false],
    ["http://127.0.0.1:8080", false],
  ])("says who issues a new link, and what http means, for %s: %s", async (origin, warns) => {
    cleanup(); apiFetch.mockReset()
    const link = `${origin}/reset-password?token=abc123`
    apiFetch.mockResolvedValue(jsonResponse({ setup_url: link, created_user: true, email: "new@example.com" }, 201))
    await submit()
    // The link itself is never rewritten.
    expect(await screen.findByDisplayValue(link)).toBeInTheDocument()
    expect(screen.getByText(/a server administrator can issue a new one in Admin, People & workspaces/)).toBeInTheDocument()
    expect(screen.queryByText(/This link starts with http/) !== null).toBe(warns)
  })
})
