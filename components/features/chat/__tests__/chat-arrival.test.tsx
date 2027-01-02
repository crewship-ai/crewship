import { act, cleanup, renderHook } from "@testing-library/react"
import { afterEach, beforeEach, expect, it, vi } from "vitest"

let params = new URLSearchParams()
vi.mock("next/navigation", () => ({ useSearchParams: () => params }))
import { chatHistoryState, useChatArrival } from "../chat-arrival"

beforeEach(() => window.history.replaceState({}, "", "/chat/casey"))
afterEach(() => { cleanup(); window.history.replaceState({}, "", "/") })

function page() {
  const view = renderHook(() => useChatArrival())
  const at = (state: unknown, url: string) => act(() => {
    window.history.replaceState(state, "", url)
    params = new URLSearchParams(window.location.search)
    view.rerender()
  })
  return { now: () => view.result.current, at, unmount: view.unmount }
}

it("starts afresh for a link to another agent, and Back to the first one returns to its arrival", () => {
  const chat = page()
  const first = chat.now(), entry = window.history.state
  chat.at({}, "/chat/riley")
  const second = chat.now()
  expect(second).not.toBe(first)
  chat.at(entry, "/chat/casey?session=s1")
  expect(chat.now()).toBe(first)
})

it("stays for choices made in the page, other agents included, and for an address something else rewrote", () => {
  const chat = page()
  const first = chat.now()
  chat.at(chatHistoryState(), "/chat/riley?session=r1")
  expect(chat.now()).toBe(first)
  chat.at(null, "/chat/riley?session=r1&panel=files")
  expect(chat.now()).toBe(first)
  expect(window.history.state).toMatchObject(chatHistoryState()!)
})

it("starts afresh for a new prompt to the same agent, once", () => {
  const chat = page()
  const first = chat.now()
  chat.at({}, "/chat/casey?prompt=Plan+it")
  const second = chat.now()
  expect(second).not.toBe(first)
  chat.at(null, "/chat/casey?prompt=Plan+it&panel=files")
  expect(chat.now()).toBe(second)
})

it("tags nothing once Chat is left", () => {
  const chat = page()
  expect(chatHistoryState()).not.toBeNull()
  chat.unmount()
  expect(chatHistoryState()).toBeNull()
})
