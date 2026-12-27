// Nobody shares with people they were not told about.
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { ShareVersionConfirm } from "../sharing/share-files"

const request = vi.hoisted(() => vi.fn())
vi.mock("@/lib/api-fetch", () => ({ apiFetch: request }))
const session = vi.hoisted(() => ({ id: "me" }))
vi.mock("@/hooks/use-auth", () => ({ useSessionSafe: () => ({ data: { user: { id: session.id } }, status: "authenticated" }) }))

const person = (label: string, more: object = {}) => ({ subject_type: "user", label, sees: "shared", can_edit: false, can_comment: false, via_folder: false, ...more })
const opening = (more: object = {}) => ({ ends_private: true, version: 2, latest_version: 3, subjects: [person("eva@example.com")], withheld_crews: false, withheld_can_edit: false, folder: "Plans",
  folder_agents: "none", public_links: [], client_links: [], keep_public_links: false, keep_client_links: false, review_token: "one", ...more })
let asked: Record<string, unknown>[] = []
let reply: (body: Record<string, unknown>) => Response | Promise<Response>
beforeEach(() => {
  asked = []; session.id = "me"
  reply = () => Response.json(opening())
  request.mockImplementation(async (url: string, init?: RequestInit) => {
    if (!url.includes("/artifact/share")) return Response.json({ manifest: { version: 2, entrypoint: "index.html", files: [{ path: "index.html", media_type: "text/html", content: "<h1>x</h1>" }] }, attached_files: [] })
    const body = JSON.parse(String(init?.body)) as Record<string, unknown>
    asked.push(body)
    return reply(body)
  })
})
afterEach(() => { cleanup(); request.mockReset() })

const mount = ({ base = 3 } = {}) => {
  const onShare = vi.fn(), client = new QueryClient()
  const at = (more: object = {}) => <QueryClientProvider client={client}><ShareVersionConfirm workspaceId="w" slug="site" base={base} version={2} pending={false} stale={false} onShare={onShare} onCancel={() => {}} {...more} /></QueryClientProvider>
  const view = render(at())
  return { onShare, show: (more: object) => view.rerender(at(more)), refuse: () => { view.rerender(at({ pending: true })); view.rerender(at({ stale: true })) } }
}
/** An answer that waits until it is let go. */
const slow = () => { let go!: (body: object) => void; const wait = new Promise<Response>(resolve => { go = body => resolve(Response.json(body)) }); reply = () => wait; return go }
const share = () => screen.getByRole("button", { name: "Share v2" })
const list = () => document.querySelector("[data-share-opening]")

it("lists who gets in and what each may do, and confirms exactly that list", async () => {
  reply = () => Response.json(opening({ subjects: [person("eva@example.com", { via_folder: true }), person("jan@example.com", { sees: "latest", can_edit: true, can_comment: true }), { subject_type: "crew", label: "design", can_edit: false, can_comment: true, via_folder: false }],
    withheld_crews: true, withheld_can_edit: true, folder_agents: "propose" }))
  const { onShare } = mount()
  expect(share()).toBeDisabled()
  await waitFor(() => expect(share()).toBeEnabled())
  expect(screen.getByText("This artifact stops being private.")).toBeInTheDocument()
  expect(Array.from(list()!.querySelectorAll("li"), row => row.textContent)).toEqual(["eva@example.comCan view · through the folder", "jan@example.comCan edit · sees the latest, v3", "Crew designCan comment"])
  expect(list()).toHaveTextContent("One or more crews you can’t see. Their members can open it and some can edit")
  expect(list()).toHaveTextContent("By the rule of the folder Plans, agents of the folder’s crew can read it and propose changes.")
  fireEvent.click(share()); fireEvent.click(share())
  expect(asked).toEqual([{ base_version: 3, version: 2, dry_run: true }])
  expect(onShare.mock.calls).toEqual([[{ base_version: 3, version: 2, confirm: true, review_token: "one" }]])
})

it.each([
  ["a crew that is not named", { withheld_crews: true, withheld_can_edit: true }, true],
  ["a named crew", { subjects: [{ subject_type: "crew", label: "design", can_edit: true, can_comment: true, via_folder: false }] }, true],
  ["a crew that only reads", { withheld_crews: true }, false],
  ["a crew, when the latest is shared", { withheld_crews: true, withheld_can_edit: true, latest_version: 2 }, false],
])("says that editors see the latest version too: %s", async (_, more, says) => {
  reply = () => Response.json(opening({ subjects: [], ...more }))
  mount({ base: "latest_version" in more ? 2 : 3 })
  await waitFor(() => expect(share()).toBeEnabled())
  expect(screen.queryAllByText("Editors may also see the latest version, v3.")).toHaveLength(says ? 1 : 0)
})

it("turns old links off unless each kind is kept, and asks again for that choice", async () => {
  reply = body => Response.json(opening({ subjects: [], public_links: [{ expires_at: "2999-01-01T00:00:00Z" }], client_links: [{ label: "Jana (jana@example.com)" }], keep_client_links: body.keep_client_links === true, review_token: body.keep_client_links ? "clients" : "none" }))
  const { onShare } = mount()
  await waitFor(() => expect(share()).toBeEnabled())
  expect(list()).toHaveTextContent("Nobody new can open it yet")
  expect(screen.getByText("This public link from before is turned off for good:")).toBeInTheDocument()
  fireEvent.click(screen.getByRole("checkbox", { name: "Keep this client link" }))
  // The token at hand is for another choice.
  expect(share()).toBeDisabled()
  await waitFor(() => expect(share()).toBeEnabled())
  expect(screen.getByText("This client link works again:")).toBeInTheDocument()
  expect(screen.getByRole("checkbox", { name: "Keep this public link" })).not.toBeChecked()
  expect(list()).not.toHaveTextContent("Nobody new")
  fireEvent.click(share())
  expect(onShare.mock.calls).toEqual([[{ base_version: 3, version: 2, keep_client_links: true, confirm: true, review_token: "clients" }]])
})

it("shows the new list when the old one was refused, and shares only after another answer", async () => {
  const { onShare, refuse } = mount()
  await waitFor(() => expect(share()).toBeEnabled())
  fireEvent.click(share())
  reply = () => Response.json(opening({ subjects: [person("late@example.com")], review_token: "two" }))
  refuse()
  expect(await screen.findByText("late@example.com")).toBeInTheDocument()
  expect(screen.getByRole("alert")).toHaveTextContent("Who can open this artifact changed. Nothing was shared.")
  expect(onShare).toHaveBeenCalledTimes(1)
  await waitFor(() => expect(share()).toBeEnabled())
  fireEvent.click(share())
  expect(onShare.mock.lastCall![0]).toMatchObject({ review_token: "two" })
})

it.each([
  ["the server fails", () => new Response("{}", { status: 500 }), "could not be checked"],
  ["an entry cannot be read", () => Response.json(opening({ subjects: [{ label: 7 }] })), "could not be checked"],
  ["the token is missing", () => Response.json(opening({ review_token: "" })), "could not be checked"],
  ["it is another version's list", () => Response.json(opening({ version: 1 })), "could not be checked"],
  ["a newer version was saved", () => Response.json({ code: "artifact_version_conflict", error: "x" }, { status: 409 }), "newer version"],
])("does not share when %s, until a new try", async (_, broken, says) => {
  reply = broken
  mount()
  expect(await screen.findByRole("alert")).toHaveTextContent(says)
  expect(share()).toBeDisabled()
  reply = () => Response.json(opening())
  fireEvent.click(screen.getByRole("button", { name: "Try again" }))
  await waitFor(() => expect(share()).toBeEnabled())
})

it("asks nothing about people when the artifact is shared already", async () => {
  reply = () => Response.json({ ...opening({ subjects: [] }), ends_private: false, review_token: undefined })
  const { onShare } = mount()
  await waitFor(() => expect(share()).toBeEnabled())
  expect(list()).toBeNull()
  fireEvent.click(share())
  expect(onShare.mock.calls).toEqual([[{ base_version: 3, version: 2 }]])
})

const crew = { subject_type: "crew", label: "design", can_edit: false, can_comment: false, via_folder: true }
const without = (row: object, field: string) => Object.fromEntries(Object.entries(row).filter(([name]) => name !== field))
it.each<[string, object]>([
  ...["label", "sees", "can_edit", "can_comment", "via_folder", "subject_type"].map((field): [string, object] => [`a person without ${field}`, opening({ subjects: [without(person("eva@example.com"), field)] })]),
  ["a person with an empty name", opening({ subjects: [person(" ")] })],
  ["a person who edits but sees the shared version", opening({ subjects: [person("eva@example.com", { can_edit: true, can_comment: true })] })],
  ["a person who edits but may not comment", opening({ subjects: [person("eva@example.com", { sees: "latest", can_edit: true })] })],
  ["a crew that sees one version", opening({ subjects: [{ ...crew, sees: "latest" }] })],
  ["a crew that edits but may not comment", opening({ subjects: [{ ...crew, can_edit: true }] })],
  ["an unknown kind of reader", opening({ subjects: [{ ...crew, subject_type: "guest" }] })],
  ...["withheld_crews", "withheld_can_edit", "folder_agents", "public_links", "client_links", "keep_public_links", "keep_client_links", "latest_version", "subjects", "ends_private", "review_token"].map((field): [string, object] => [`no ${field}`, without(opening({ subjects: [] }), field)]),
  ["hidden editors without hidden crews", opening({ subjects: [], withheld_can_edit: true })],
  ["another latest version", opening({ subjects: [], latest_version: 4 })],
  ["the answer to another choice of links", opening({ subjects: [], keep_public_links: true })],
  ["a client link without a name", opening({ subjects: [], client_links: [{}] })],
  ["a link with an unreadable end", opening({ subjects: [], public_links: [{ expires_at: "soon" }] })],
  ["people of an artifact that is not private", opening({ ends_private: false })],
])("refuses an answer with a gap: %s", async (_, answer) => {
  reply = () => Response.json(answer)
  mount()
  expect(await screen.findByRole("alert")).toHaveTextContent("could not be checked")
  expect(share()).toBeDisabled()
  expect(list()).toBeNull()
  expect(document.body).not.toHaveTextContent("Nobody")
})

it("takes a public link that has neither a name nor an end", async () => {
  reply = () => Response.json(opening({ subjects: [crew], public_links: [{}] }))
  mount()
  await waitFor(() => expect(share()).toBeEnabled())
  expect(screen.getByText("Anyone with the link")).toBeInTheDocument()
})

it("promises nothing about later versions, which editors see", async () => {
  mount()
  await waitFor(() => expect(share()).toBeEnabled())
  expect(screen.getByText("v2 becomes the version that readers see.")).toBeInTheDocument()
  expect(document.body).not.toHaveTextContent("stay private")
})

it("asks again after every refusal and never shows a refused list as the new one", async () => {
  reply = () => Response.json(opening({ subjects: [] }))
  const { onShare, refuse } = mount()
  await waitFor(() => expect(share()).toBeEnabled())
  for (const [name, token] of [["first@example.com", "two"], ["second@example.com", "three"]]) {
    const before = list()!.textContent!
    fireEvent.click(share())
    const go = slow()
    refuse()
    expect(screen.getByRole("alert")).toHaveTextContent("Who can open this artifact changed. Nothing was shared.")
    expect(screen.getByRole("status")).toHaveTextContent("Checking who can open it…")
    expect(list()).toBeNull()
    expect(document.body).not.toHaveTextContent(before)
    expect(share()).toBeDisabled()
    go(opening({ subjects: [person(name)], review_token: token }))
    expect(await screen.findByText(name)).toBeInTheDocument()
    await waitFor(() => expect(share()).toBeEnabled())
  }
  fireEvent.click(share())
  expect(onShare.mock.calls.map(([body]) => (body as { review_token: string }).review_token)).toEqual(["one", "two", "three"])
})

it.each<[string, object | string]>([["another artifact", { slug: "other" }], ["a newer version", { base: 4 }], ["another person", "you"]])("starts over for %s", async (_, next) => {
  const links = { client_links: [{ label: "Jana (jana@example.com)" }] }
  reply = body => Response.json(opening({ ...links, keep_client_links: body.keep_client_links === true }))
  const { show } = mount()
  await waitFor(() => expect(share()).toBeEnabled())
  fireEvent.click(screen.getByRole("checkbox"))
  await waitFor(() => expect(share()).toBeEnabled())
  const go = slow()
  if (typeof next === "string") { session.id = next; show({}) } else show(next)
  expect(document.body).not.toHaveTextContent("eva@example.com")
  expect(document.body).not.toHaveTextContent("Jana")
  expect(share()).toBeDisabled()
  const base = typeof next === "object" && "base" in next ? 4 : 3
  go(opening({ ...links, latest_version: base }))
  await waitFor(() => expect(share()).toBeEnabled())
  expect(screen.getByRole("checkbox")).not.toBeChecked()
  expect(asked.at(-1)).toEqual({ base_version: base, version: 2, dry_run: true })
})

it("keeps the choice of links as it was sent", async () => {
  reply = () => Response.json(opening({ public_links: [{}] }))
  const { onShare } = mount()
  await waitFor(() => expect(share()).toBeEnabled())
  fireEvent.click(share())
  expect(screen.getByRole("checkbox")).toBeDisabled()
  expect(onShare).toHaveBeenCalledTimes(1)
})

it("hides the people, not the choice, while the choice is checked", async () => {
  reply = () => Response.json(opening({ public_links: [{}] }))
  mount()
  await waitFor(() => expect(share()).toBeEnabled())
  const go = slow()
  fireEvent.click(screen.getByRole("checkbox"))
  expect(list()).toBeNull()
  expect(screen.getByRole("status")).toHaveTextContent("Checking who can open it…")
  expect(screen.getByRole("checkbox")).toBeChecked()
  go(opening({ public_links: [{}], keep_public_links: true }))
  await waitFor(() => expect(share()).toBeEnabled())
})
