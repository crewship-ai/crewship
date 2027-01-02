import { readFile } from "node:fs/promises"
import { join, resolve } from "node:path"

// An externally selected URL must never pick up a different installation's
// setup token from the operator's home directory.
export async function readSetupToken(file = process.env.CREWSHIP_SETUP_TOKEN_FILE) {
  if (!file) throw new Error("Set CREWSHIP_SETUP_TOKEN_FILE to this server's bootstrap-token file.")
  const token = (await readFile(file, "utf8")).trim()
  if (!/^[a-f0-9]{64}$/i.test(token)) throw new Error("Invalid bootstrap-token file.")
  return token
}

export async function readThrowawaySetupToken(base, manifest, root) {
  const data = join(root, "data")
  if (base !== `http://127.0.0.1:${manifest.port}` || resolve(manifest.data_dir) !== data) {
    throw new Error("The setup token must belong to this throwaway server.")
  }
  return readSetupToken(join(data, "bootstrap-token"))
}

export async function fillSetupCode(page, base) {
  const field = page.locator('input[name="setup_token"]')
  if (!base || new URL(page.url()).origin !== new URL(base).origin || (await field.getAttribute("type")) !== "password") {
    throw new Error("Expected a masked setup code field on the selected server.")
  }
  const code = await readSetupToken()
  await field.fill(code).catch(() => {
    // Playwright's fill error can include the supplied value.
    throw new Error("Could not fill the setup code field.")
  })
}
