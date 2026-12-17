import { describe, it, expect, beforeAll } from "vitest"
import { createHash } from "node:crypto"
import {
  AVATAR_STYLES,
  preloadAvatarStyle,
  getAgentAvatarUrl,
  _resetAvatarCacheForTest,
} from "@/lib/agent-avatar"

/**
 * Golden-hash pin on the rendered avatar output.
 *
 * Agent avatars are derived from (seed, style) at render time, so the
 * DiceBear version in package.json decides what an agent looks like. That
 * makes an avatar library upgrade a user-visible product change disguised as
 * a dependency bump: nothing in the type system, the build, or the existing
 * cache tests notices when the same seed starts drawing a different face.
 *
 * Agents CAN now keep a stored render (#1297), which pins their face against
 * exactly this drift — but only once one has been stored for them. Freshly
 * created agents, agents nobody with edit rights has viewed yet, and every
 * agent on an instance that has not backfilled are still live-generated, and
 * this generator is also what produces the bytes that get stored. So the
 * tripwire still matters; its blast radius is just bounded to the
 * not-yet-persisted population rather than every agent everywhere.
 *
 * This is not hypothetical. A @dicebear/core 9 -> 10 spike (2026-07-20)
 * re-rendered 10 styles x 5 seeds and found ZERO identical outputs — new
 * background colours, different feature variants for the same seed, SVG
 * payloads changing by 3x in both directions. Shipping it would silently
 * repaint every agent in every workspace.
 *
 * So: these hashes are a deliberate tripwire, not a correctness assertion.
 * There is no "right" hash — there is only "the same as what users are
 * already looking at".
 *
 * IF THIS TEST FAILS, the rendering changed. Do not just refresh the
 * hashes. Decide, explicitly, whether this is an intended visual refresh
 * that gets communicated — and remember that agents with a stored render
 * will NOT follow it, so an upgrade now splits the roster into old faces
 * (persisted) and new ones (not), which is its own product decision.
 * Regenerate the hashes only once that decision is made, in the same
 * commit as the change that justifies it.
 *
 * A version bump also has to regenerate the Go-side fixtures that pin the
 * generator/validator contract: `node scripts/gen-avatar-fixtures.mjs`.
 */
// Regenerated for DiceBear 11.2.0 (#5912), a decided visual refresh: every
// live face changes, stored renders keep theirs, and the changelog says so.
const GOLDEN_AVATAR_HASHES: Record<string, string> = {
  "bottts-neutral__alice": "5d0406e8b1838d45",
  "bottts-neutral__bob-the-builder": "220d52b27256db5c",
  "bottts-neutral__42": "f2dccb4ba6ee9c8b",
  "adventurer__alice": "1a8c298c698d2976",
  "adventurer__bob-the-builder": "ebed490b001680f9",
  "adventurer__42": "5cf3be1eadb894ea",
  "fun-emoji__alice": "2adb8df0bf0b635a",
  "fun-emoji__bob-the-builder": "8c262fdbd28855b9",
  "fun-emoji__42": "c4efd3bfaf9f3f82",
  "pixel-art__alice": "87a95d55ea9de58d",
  "pixel-art__bob-the-builder": "91582f753a85a6dd",
  "pixel-art__42": "1677442e2bef5cf2",
  "micah__alice": "b108cc805430cdcd",
  "micah__bob-the-builder": "9e0ff2dff87de4dc",
  "micah__42": "695d9619ffec74ab",
  "notionists__alice": "0358fc16cb031201",
  "notionists__bob-the-builder": "c014ccd37cdafe06",
  "notionists__42": "5d94ac7d1fd3dc33",
  "thumbs__alice": "f0de892fbd6d5660",
  "thumbs__bob-the-builder": "0e979f2e1070ebf1",
  "thumbs__42": "4cb42185851414c9",
  "lorelei__alice": "5ec26fd6fcd8c148",
  "lorelei__bob-the-builder": "63767faa9466ac84",
  "lorelei__42": "68d150b538f9598b",
  "big-smile__alice": "3d612482be4b05aa",
  "big-smile__bob-the-builder": "9e1107bbcef8a61d",
  "big-smile__42": "f0b37da36fd139a3",
  "avataaars__alice": "8cd1651414491857",
  "avataaars__bob-the-builder": "ddfa87b48f2571a5",
  "avataaars__42": "a61011c615ab5528",

  "bottts__alice": "80a5234e1b267420",
  "bottts__bob-the-builder": "65fe1066866f0d8d",
  "bottts__42": "32169278cf47af31",
  "adventurer-neutral__alice": "f219e51e0b6ed671",
  "adventurer-neutral__bob-the-builder": "a58837629e520aa3",
  "adventurer-neutral__42": "db2f9bc95fd4d946",
  "avataaars-neutral__alice": "b21cd24002c275c7",
  "avataaars-neutral__bob-the-builder": "22be72b9c4b6a47b",
  "avataaars-neutral__42": "5005cec3ae373ca0",
  "big-ears__alice": "945fc7c65346ecf1",
  "big-ears__bob-the-builder": "92e172febd1c7d2a",
  "big-ears__42": "d37cc3c278f9a762",
  "big-ears-neutral__alice": "11193364b9dd612c",
  "big-ears-neutral__bob-the-builder": "39578b7f3f5d7f73",
  "big-ears-neutral__42": "ba61800e9a424071",
  "croodles__alice": "9b9b4ba658fd69a9",
  "croodles__bob-the-builder": "02a2960f2c094e0f",
  "croodles__42": "fb9c31b3d740b119",
  "croodles-neutral__alice": "4324f7727e8bc362",
  "croodles-neutral__bob-the-builder": "2bc0ce974ea0d06b",
  "croodles-neutral__42": "616ac149742ad895",
  "dylan__alice": "e910ef52fc2e5d6b",
  "dylan__bob-the-builder": "ab7abeb33038eabc",
  "dylan__42": "022402a785410aeb",
  "lorelei-neutral__alice": "8840aeef1c30d3fb",
  "lorelei-neutral__bob-the-builder": "a3bb68662a4b1bde",
  "lorelei-neutral__42": "2dfc110e133c99a5",
  "miniavs__alice": "9a54539e3df5c506",
  "miniavs__bob-the-builder": "fac18fd014a327cf",
  "miniavs__42": "64227afc63d5c6ee",
  "notionists-neutral__alice": "f0788ed7219f71f9",
  "notionists-neutral__bob-the-builder": "e14af70ae8fcabd6",
  "notionists-neutral__42": "c92422460b199faf",
  "open-peeps__alice": "0ea1a2c2a053f83e",
  "open-peeps__bob-the-builder": "5f419dfd6fafba5e",
  "open-peeps__42": "81f4aa27fad7905b",
  "personas__alice": "c07c3fa3b021eef0",
  "personas__bob-the-builder": "0d3d7a38daf59369",
  "personas__42": "bd39ce3b1d37e025",
  "pixel-art-neutral__alice": "1049b76390bcb804",
  "pixel-art-neutral__bob-the-builder": "e039f46e5b84102f",
  "pixel-art-neutral__42": "801004a3b5c335d7",
  "toon-head__alice": "a860eaa152f081fc",
  "toon-head__bob-the-builder": "981263698e9c3a66",
  "toon-head__42": "e7b56d1d962a97b5",

  "voxel-bot__alice": "3bb17b66bf32feb8",
  "voxel-bot__bob-the-builder": "0430eed3d8696ba5",
  "voxel-bot__42": "e453a39b16b8ae6e",
  "voxel-art__alice": "e6669845449f9678",
  "voxel-art__bob-the-builder": "6bc0142dbacfffcf",
  "voxel-art__42": "1dc459fdccdc82ae",
}

// The moving renders of the same faces.
const GOLDEN_ANIMATED_HASHES: Record<string, string> = {
  "voxel-bot__alice": "315be2dc04f6602f",
  "voxel-bot__bob-the-builder": "3306fd8aa72ef725",
  "voxel-bot__42": "b7c2d17a83cfc16c",
  "voxel-art__alice": "1c2cd8603d1f055e",
  "voxel-art__bob-the-builder": "46ed51360bf2c637",
  "voxel-art__42": "f0de275526eaae94",
}

const SEEDS = ["alice", "bob-the-builder", "42"]

const hashOf = (uri: string) => createHash("sha256").update(uri).digest("hex").slice(0, 16)

describe("avatar rendering stability", () => {
  beforeAll(async () => {
    _resetAvatarCacheForTest()
    // Styles load lazily; getAgentAvatarUrl returns a placeholder until the
    // collection lands, so every style has to be resident before hashing or
    // the pin would lock in placeholders instead of real avatars.
    await Promise.all(Object.keys(AVATAR_STYLES).map((s) => preloadAvatarStyle(s)))
  })

  it("covers every style the picker offers", () => {
    // Guards the pin against silently going stale: a style added to
    // AVATAR_STYLES without a golden entry would otherwise be unpinned.
    const pinned = new Set(Object.keys(GOLDEN_AVATAR_HASHES).map((k) => k.split("__")[0]))
    expect([...pinned].sort()).toEqual(Object.keys(AVATAR_STYLES).sort())
    expect(Object.keys(GOLDEN_AVATAR_HASHES)).toHaveLength(
      Object.keys(AVATAR_STYLES).length * SEEDS.length,
    )
  })

  it.each(Object.keys(AVATAR_STYLES))("renders %s identically to the pinned output", (style) => {
    for (const seed of SEEDS) {
      const key = `${style}__${seed}`
      const uri = getAgentAvatarUrl(seed, style)
      // A placeholder here means the style never resolved — that is a
      // broken test setup, not a rendering change, so fail loudly on it
      // rather than pinning the placeholder's hash.
      expect(uri, `${key} rendered a placeholder — style failed to load`).toMatch(
        /^data:image\/svg\+xml/,
      )
      const hash = hashOf(uri)
      expect(hash, `avatar rendering changed for ${key} — see this file's header`).toBe(
        GOLDEN_AVATAR_HASHES[key],
      )
    }
  })

  it.each(["voxel-bot", "voxel-art"])("animates %s identically to the pinned output", (style) => {
    for (const seed of SEEDS) {
      const key = `${style}__${seed}`
      expect(hashOf(getAgentAvatarUrl(seed, style, { animated: true })), `animated rendering changed for ${key}`).toBe(
        GOLDEN_ANIMATED_HASHES[key],
      )
    }
  })

  it("is deterministic across repeated renders of the same seed", () => {
    _resetAvatarCacheForTest()
    const first = getAgentAvatarUrl("alice", "bottts-neutral")
    _resetAvatarCacheForTest()
    const second = getAgentAvatarUrl("alice", "bottts-neutral")
    expect(second).toBe(first)
  })
})
