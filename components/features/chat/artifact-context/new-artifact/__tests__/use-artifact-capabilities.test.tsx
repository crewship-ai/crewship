import { renderHook } from "@testing-library/react"
import { beforeEach, expect, it, vi } from "vitest"

const m = vi.hoisted(() => ({ docs: {} as Record<string, unknown>, artifacts: { enabled: false, dashboards: false } }))
vi.mock("@/hooks/use-documents-availability", () => ({ useDocumentsAvailability: () => m.docs }))
vi.mock("@/hooks/use-page-creation-access", () => ({ usePageCreationAccess: () => true }))
vi.mock("../../projects/use-artifact-project-data", () => ({ useArtifactAvailability: () => m.artifacts }))

import { useArtifactCapabilities } from "../use-artifact-capabilities"

beforeEach(() => { m.artifacts = { enabled: false, dashboards: false }; m.docs = { data: false, wordcraftNative: false, gridcraftNative: false, wordcraftCommands: false } })

it.each([false,undefined,true])("offers collaborative Docs only for confirmed Docs availability (%s), independently of native crafts",data=>{
  m.docs={data,wordcraftNative:true,gridcraftNative:true}
  const caps=renderHook(()=>useArtifactCapabilities("ws1")).result.current
  expect(caps.docs).toBe(data===true);expect(caps.documents).toBe(true);expect(caps.sheets).toBe(true)
})

it("offers Sheet only when the server advertises gridcraft_native", () => {
  expect(renderHook(() => useArtifactCapabilities("ws1")).result.current.sheets).toBe(false)
  m.docs = { ...m.docs, gridcraftNative: true }
  expect(renderHook(() => useArtifactCapabilities("ws1")).result.current.sheets).toBe(true)
})

// #4897: dev3 serves native Word (wordcraft_native) with the legacy document
// flag off; Word must be offered exactly as Sheet is, and withdrawn otherwise.
it("offers Word when the server advertises wordcraft_native and only then", () => {
  expect(renderHook(() => useArtifactCapabilities("ws1")).result.current.documents).toBe(false)
  m.docs = { ...m.docs, wordcraftNative: true }
  expect(renderHook(() => useArtifactCapabilities("ws1")).result.current.documents).toBe(true)
  m.docs = { ...m.docs, wordcraftNative: undefined }
  expect(renderHook(() => useArtifactCapabilities("ws1")).result.current.documents).toBe(false)
})

it("offers Projects and Dashboards from the server's answer alone", () => {
  expect(renderHook(() => useArtifactCapabilities("ws1")).result.current).toMatchObject({ projects: false, dashboards: false })
  m.artifacts = { enabled: true, dashboards: true }
  expect(renderHook(() => useArtifactCapabilities("ws1")).result.current).toMatchObject({ projects: true, dashboards: true })
})
