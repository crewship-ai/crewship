import { randomUUID } from "node:crypto"
import { closeSync, constants, fstatSync, linkSync, lstatSync, openSync, readFileSync, unlinkSync, writeFileSync } from "node:fs"
import { join } from "node:path"

const fresh = "Use a fresh CRAFT_QA_OUT for each build and set of prompts"

/**
 * Publish a complete marker once. A restarted worker must match the winner
 * byte for byte, and a directory with unmarked results cannot be adopted.
 * @param {string} out
 * @param {string} identity
 */
export function claimRunIdentity(out, identity) {
  const marker = join(out, "run.json")
  if (!lstatSync(join(out, "results.jsonl"), { throwIfNoEntry: false })) {
    const staging = join(out, `.run-${randomUUID()}.tmp`)
    const fd = openSync(staging, "wx", 0o600)
    try {
      writeFileSync(fd, identity)
      // A hard link publishes atomically without replacing another worker's marker.
      try {
        linkSync(staging, marker)
        return
      } catch (error) {
        if (error.code !== "EEXIST") throw error
      }
    } finally {
      closeSync(fd)
      unlinkSync(staging)
    }
  }

  let fd
  try {
    fd = openSync(marker, constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK)
    const stat = fstatSync(fd)
    if (!stat.isFile() || stat.size !== Buffer.byteLength(identity) || !readFileSync(fd).equals(Buffer.from(identity))) {
      throw new Error(fresh)
    }
  } catch (error) {
    if (error.code === "ENOENT" || error.code === "ELOOP") throw new Error(fresh)
    throw error
  } finally {
    if (fd !== undefined) closeSync(fd)
  }
}
