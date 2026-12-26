import { expect, it } from "vitest"
import { uncertainWrite, writeResponse } from "../uncertain-write"

it.each([200, 201, 204, 299])("passes successful HTTP %i through but treats a body error as uncertain", async status => {
  const response = new Response(null, { status })
  expect(await writeResponse(Promise.resolve(response))).toBe(response)
  expect(uncertainWrite(Object.assign(new Error("Invalid body"), { status }))).toBe(true)
})
