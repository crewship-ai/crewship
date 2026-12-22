import { beforeEach, describe, expect, it } from "vitest"
import { composerDraftKey, useComposerStore } from "../composer-store"

const key = composerDraftKey("u1", "s1")
const stored = () => JSON.parse(localStorage.getItem("crewship-composer") ?? "{}").state

beforeEach(() => { localStorage.clear(); useComposerStore.setState({ drafts: {}, pageContexts: {} }) })

describe("the artifact of an unsent question", () => {
  it("is stored beside the draft until it is settled", () => {
    useComposerStore.getState().setDraft(key, "What is this?")
    useComposerStore.getState().setPageContext(key, { slug: "plan", version: 3 })
    expect(stored()).toMatchObject({ drafts: { [key]: "What is this?" }, pageContexts: { [key]: { slug: "plan", version: 3 } } })
    useComposerStore.getState().clearPageContext(key)
    expect(stored().pageContexts).toEqual({})
    expect(stored().drafts[key]).toBe("What is this?")
  })

  it("reads what an older version of the app stored, which had no artifacts", async () => {
    localStorage.setItem("crewship-composer", JSON.stringify({ state: { modelId: null, drafts: { [key]: "Hello" } }, version: 0 }))
    await useComposerStore.persist.rehydrate()
    expect(useComposerStore.getState()).toMatchObject({ drafts: { [key]: "Hello" }, pageContexts: {} })
  })
})
