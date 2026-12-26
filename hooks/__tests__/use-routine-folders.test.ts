import { act, renderHook, waitFor } from "@testing-library/react"
import { beforeEach, expect, it, vi } from "vitest"
import { useRoutineFolders } from "../use-routine-folders"

const { fetch } = vi.hoisted(() => ({ fetch: vi.fn() }))
vi.mock("@/lib/api-fetch", () => ({ apiFetch: fetch }))

const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status })
beforeEach(() => fetch.mockReset())

it("lists the folders and creates one, then reloads (ODCH-RT-01)", async () => {
  fetch
    .mockResolvedValueOnce(json([{ id: "f1", name: "Ops", routine_count: 1 }]))
    .mockResolvedValueOnce(json({ id: "f2", name: "Intel", routine_count: 0 }, 201))
    .mockResolvedValueOnce(json([{ id: "f1", name: "Ops", routine_count: 1 }, { id: "f2", name: "Intel", routine_count: 0 }]))
  const view = renderHook(() => useRoutineFolders("ws"))
  await waitFor(() => expect(view.result.current.folders).toHaveLength(1))
  let made: unknown
  await act(async () => {
    made = await view.result.current.create("Intel")
  })
  expect(made).toEqual({ id: "f2" })
  expect(fetch.mock.calls[1][0]).toBe("/api/v1/workspaces/ws/pipeline-folders")
  expect(JSON.parse(fetch.mock.calls[1][1].body)).toEqual({ name: "Intel" })
  expect(view.result.current.byId.get("f2")?.name).toBe("Intel")
})

it("says what the server said when a name is taken", async () => {
  fetch.mockResolvedValueOnce(json([])).mockResolvedValueOnce(json({ error: 'a folder named "Ops" already exists' }, 409))
  const view = renderHook(() => useRoutineFolders("ws"))
  let err: unknown = null
  await act(async () => {
    err = await view.result.current.create("Ops")
  })
  expect(err).toBe('a folder named "Ops" already exists')
})

it("moves routines in or out, then reloads and tells the list to reload", async () => {
  const moved = vi.fn()
  fetch.mockResolvedValue(json([]))
  const view = renderHook(() => useRoutineFolders("ws", moved))
  await act(async () => {
    expect(await view.result.current.move(["a", "b"], null)).toBeNull()
  })
  const call = fetch.mock.calls.find(([url]) => String(url).endsWith("/move"))!
  expect(JSON.parse(call[1].body)).toEqual({ slugs: ["a", "b"], folder_id: null })
  expect(moved).toHaveBeenCalled()
})

it("creates a subfolder, updates and deletes a folder, then reloads (#3768)", async () => {
  fetch.mockImplementation(async (_url: string, init?: RequestInit) => (init?.method === "POST" ? json({ id: "f9" }, 201) : json([])))
  const view = renderHook(() => useRoutineFolders("ws"))
  await act(async () => {
    expect(await view.result.current.create("Daily", "f1")).toEqual({ id: "f9" })
    expect(await view.result.current.update("f2", { icon: "rocket", color: "blue" })).toBeNull()
    expect(await view.result.current.update("f2", { parent_id: null })).toBeNull()
  })
  fetch.mockResolvedValueOnce(new Response(null, { status: 204 }))
  await act(async () => {
    expect(await view.result.current.remove("f2")).toBeNull()
  })
  const calls = fetch.mock.calls.filter(([, init]) => init?.method)
  expect(calls.map(([url, init]) => [init.method, url, init.body ? JSON.parse(init.body) : null])).toEqual([
    ["POST", "/api/v1/workspaces/ws/pipeline-folders", { name: "Daily", parent_id: "f1" }],
    ["PATCH", "/api/v1/workspaces/ws/pipeline-folders/f2", { icon: "rocket", color: "blue" }],
    ["PATCH", "/api/v1/workspaces/ws/pipeline-folders/f2", { parent_id: null }],
    ["DELETE", "/api/v1/workspaces/ws/pipeline-folders/f2", null],
  ])
})

it("hands back the server's refusal for an update", async () => {
  fetch.mockResolvedValueOnce(json([])).mockResolvedValueOnce(json({ error: "a folder cannot go inside itself or one of its subfolders" }, 400))
  const view = renderHook(() => useRoutineFolders("ws"))
  let err: unknown = null
  await act(async () => {
    err = await view.result.current.update("f1", { parent_id: "f2" })
  })
  expect(err).toBe("a folder cannot go inside itself or one of its subfolders")
})

it("reloads the routine folder name after a lost response", async () => {
  fetch.mockResolvedValueOnce(json([{ id: "f", name: "Old" }]))
    .mockRejectedValueOnce(new TypeError("offline"))
    .mockResolvedValueOnce(json([{ id: "f", name: "New" }]))
  const view = renderHook(() => useRoutineFolders("ws"))
  await waitFor(() => expect(view.result.current.byId.get("f")?.name).toBe("Old"))
  await act(async () => {
    expect(await view.result.current.update("f", { name: "New" })).toMatch(/couldn’t confirm/i)
  })
  expect(view.result.current.byId.get("f")?.name).toBe("New")
})

it("does not take a folder over by its name when the answer to a new one broke off", async () => {
  fetch.mockResolvedValueOnce(json([])).mockResolvedValueOnce(new Response('{"id":"f', { status: 201 })).mockResolvedValueOnce(json([{ id: "f2", name: "Intel", routine_count: 0 }]))
  const view = renderHook(() => useRoutineFolders("ws"))
  await act(async () => {
    await expect(view.result.current.create("Intel")).rejects.toThrow(/Check the folder list/)
  })
  expect(view.result.current.folders.map((f) => f.name)).toEqual(["Intel"])
})

it.each([["500", {}, 500], ["an answer without a list", {}, 200]])("says the folders could not be read after %s, and keeps the ones it had", async (_name, body, status) => {
  fetch.mockResolvedValueOnce(json(body, status))
  const view = renderHook(() => useRoutineFolders("ws"))
  await waitFor(() => expect(view.result.current.error).toBeTruthy())
  fetch.mockResolvedValueOnce(json([{ id: "f1", name: "Ops", routine_count: 1 }]))
  await act(async () => { await view.result.current.refresh() })
  expect(view.result.current).toMatchObject({ error: null, folders: [{ id: "f1" }] })
  fetch.mockResolvedValueOnce(json(body, status))
  await act(async () => { await view.result.current.refresh() })
  expect(view.result.current.folders).toHaveLength(1)
  expect(view.result.current.error).toBeTruthy()
})

it.each([401, 403, 404])("drops the folders once they are refused (%s)", async (status) => {
  fetch.mockResolvedValueOnce(json([{ id: "f1", name: "Ops", routine_count: 1 }]))
  const view = renderHook(() => useRoutineFolders("ws"))
  await waitFor(() => expect(view.result.current.folders).toHaveLength(1))
  fetch.mockResolvedValueOnce(json({}, status))
  await act(async () => { await view.result.current.refresh() })
  expect(view.result.current.folders).toEqual([])
  expect(view.result.current.error).toBeTruthy()
})

it("does not show one workspace's folders in another", async () => {
  fetch.mockResolvedValueOnce(json([{ id: "f1", name: "Ops", routine_count: 1 }]))
  const view = renderHook(({ ws }) => useRoutineFolders(ws), { initialProps: { ws: "a" } })
  await waitFor(() => expect(view.result.current.folders).toHaveLength(1))
  fetch.mockResolvedValueOnce(json({}, 500))
  view.rerender({ ws: "b" })
  await waitFor(() => expect(view.result.current.error).toBeTruthy())
  expect(view.result.current.folders).toEqual([])
})
