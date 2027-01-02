import { afterEach, beforeEach, expect, it, vi } from "vitest"
import { PhotoQueue, photoSent, type PhotoSent } from "../photo-queue"

const DIARY = { collection: "diary", id: "monday" }, OTHER = { collection: "diary", id: "tuesday" }
const file = (name: string) => new File([name], name, { type: "image/jpeg" })
const send = vi.fn<(entry: { collection: string; id: string }, body: Blob, name: string, signal: AbortSignal) => Promise<PhotoSent>>()
const saved = vi.fn(), shrink = vi.fn(async (photo: File): Promise<Blob> => photo)
let queue: PhotoQueue
const states = (entry = DIARY) => queue.read(entry.collection, entry.id).photos.map(({ name, state, why }) => [name, state, ...(why ? [why] : [])].join(" "))
const names = () => send.mock.calls.map(([, , name]) => name)
const settle = (ms = 0) => vi.advanceTimersByTimeAsync(ms)

beforeEach(() => {
  vi.useFakeTimers()
  send.mockReset().mockResolvedValue("saved"); saved.mockReset(); shrink.mockClear()
  queue = new PhotoQueue(shrink)
  queue.port = { send, saved }
})
afterEach(() => { queue.stop(); vi.useRealTimers() })

it("sends one photo at a time and goes on after a refused one", async () => {
  let answer: (sent: PhotoSent) => void = () => {}
  send.mockImplementationOnce(() => new Promise(done => { answer = done }))
  queue.add(DIARY, [file("a"), file("b")]); queue.add(OTHER, [file("c")])
  await settle()
  expect(names()).toEqual(["a"])
  expect(states()).toEqual(["a sending", "b waiting"])
  expect(queue.unsent()).toBe(3)
  answer({ refused: "damaged" })
  await settle()
  expect(states()).toEqual(["a failed damaged", "b saved"])
  expect(states(OTHER)).toEqual(["c saved"])
  expect(saved).toHaveBeenCalledTimes(2)
  expect(queue.unsent()).toBe(0)
})

it("sends the same bytes again after a lost answer", async () => {
  send.mockResolvedValueOnce({ again: true }).mockRejectedValueOnce(new Error("lost"))
  queue.add(DIARY, [file("a")])
  await settle(1999)
  expect(send).toHaveBeenCalledTimes(1)
  await settle(1)
  expect(send).toHaveBeenCalledTimes(2)
  await settle(5000)
  expect(states()).toEqual(["a saved"])
  expect(new Set(send.mock.calls.map(([, body]) => body)).size).toBe(1)
  expect(shrink).toHaveBeenCalledTimes(1)
})

it.each([
  ["fails", async () => { throw new Error("no memory") }], ["breaks at once", () => { throw new Error("no canvas") }], ["never ends", () => new Promise<Blob>(() => {})],
])("sends the photo itself when making it smaller %s", async (_, broken) => {
  shrink.mockImplementationOnce(broken)
  const photo = file("a")
  queue.add(DIARY, [photo, file("b")])
  await settle(30_000)
  expect(states()).toEqual(["a saved", "b saved"])
  expect(send.mock.calls[0][1]).toBe(photo)
})

it("waits as long as the server asks", async () => {
  send.mockResolvedValueOnce({ again: true, after: 12 })
  queue.add(DIARY, [file("a")])
  await settle(11_000)
  expect(send).toHaveBeenCalledTimes(1)
  await settle(1000)
  expect(send).toHaveBeenCalledTimes(2)
})

it("gives up on a lost connection and goes on when it is back", async () => {
  send.mockResolvedValue({ again: true })
  queue.add(DIARY, [file("a"), file("b")])
  await settle(120_000)
  expect(states()).toEqual(["a failed offline", "b failed offline"])
  expect(names()).toEqual(["a", "a", "a", "a", "a", "a"])
  // They would be lost with the App.
  expect(queue.unsent()).toBe(2)
  send.mockResolvedValue("saved")
  window.dispatchEvent(new Event("online"))
  await settle()
  expect(states()).toEqual(["a saved", "b saved"])
  expect(queue.unsent()).toBe(0)
})

it("tries at once when the connection is back during a pause", async () => {
  send.mockResolvedValueOnce({ again: true })
  queue.add(DIARY, [file("a")])
  await settle()
  window.dispatchEvent(new Event("online"))
  await settle()
  expect(states()).toEqual(["a saved"])
})

it.each([["full", 1], ["gone", 1], ["room", 0], ["denied", 0], ["version", 0]] as const)("stops what cannot be sent when the answer is %s", async (why, others) => {
  send.mockResolvedValueOnce("saved").mockResolvedValueOnce({ stopped: why })
  queue.add(DIARY, [file("a"), file("b"), file("c")]); queue.add(OTHER, [file("d")])
  await settle()
  expect(states()).toEqual(["a saved"])
  expect(queue.read("diary", "monday").stopped).toEqual({ why, count: 2 })
  expect(states(OTHER)).toEqual(others ? ["d saved"] : [])
})

it("tries a refused photo again only when asked, and forgets it", async () => {
  send.mockResolvedValue({ refused: "slow" })
  queue.add(DIARY, [file("a")])
  await settle()
  const [{ id }] = queue.read("diary", "monday").photos
  queue.retry(id)
  await settle()
  expect(send).toHaveBeenCalledTimes(2)
  queue.drop(id)
  expect(states()).toEqual([])
})

it("keeps every photo the App does not show, and sends them together when asked", async () => {
  const PLANS = { collection: "plans", id: "monday" }
  send.mockResolvedValueOnce({ refused: "off" })
  queue.add(DIARY, [file("a"), file("b")]); queue.add(OTHER, [file("c")]); queue.add(PLANS, [file("d")])
  await settle()
  expect(names()).toEqual(["a", "d"])
  expect([...states(), ...states(OTHER), ...states(PLANS)]).toEqual(["a failed off", "b failed off", "c failed off", "d saved"])
  expect(queue.read("diary", "monday").stopped).toBeUndefined()
  // Leaving the App would lose them.
  expect(queue.unsent()).toBe(3)
  window.dispatchEvent(new Event("online"))
  await settle()
  expect(names()).toHaveLength(2)
  queue.retry(queue.read("diary", "monday").photos[1].id)
  await settle()
  expect(names().slice(2)).toEqual(["a", "b", "c"])
  expect(queue.unsent()).toBe(0)
})

it("ends with the App and can be used again", async () => {
  send.mockImplementationOnce((_entry, _body, _name, signal) => new Promise((_, lost) => signal.addEventListener("abort", () => lost(new Error("aborted")))))
  queue.add(DIARY, [file("a"), file("b")])
  await settle()
  queue.stop()
  await settle(60_000)
  expect(send).toHaveBeenCalledTimes(1)
  expect(queue.unsent()).toBe(0)
  queue.add(DIARY, [file("c")])
  await settle()
  expect(states()).toEqual(["c saved"])
})

it("counts only the photos chosen now", async () => {
  queue.add(DIARY, [file("a")])
  await settle()
  queue.add(DIARY, [file("b")])
  expect(states()).toEqual(["b sending"])
})

it.each([
  [200, "", "saved"], [409, "entry_photos_full", { stopped: "full" }], [409, "artifact_version_conflict", { stopped: "version" }], [409, "artifact_data_refreshing", { again: true }],
  [409, "entry_photos_not_shown", { refused: "off" }],
  [413, "app_full", { stopped: "room" }], [413, "", { refused: "size" }], [422, "photo_heic", { refused: "heic" }], [422, "constructor", { refused: "other" }],
  [400, "upload_incomplete", { again: true }], [400, "", { refused: "other" }], [401, "", { stopped: "denied" }], [403, "", { stopped: "denied" }], [404, "", { stopped: "gone" }],
  [429, "", { again: true }], [502, "", { again: true }], [0, "", { again: true }],
])("reads %i %s", (status, code, sent) => expect(photoSent(status, code)).toEqual(sent))

it("passes on how long to wait", () => expect(photoSent(503, "photo_busy", 3)).toEqual({ again: true, after: 3 }))
