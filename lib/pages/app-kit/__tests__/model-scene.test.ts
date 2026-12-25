import { describe, expect, it } from "vitest"
import { drawnBySoftware } from "../model-scene"

describe("a computer without a graphics card", () => {
  it.each([
    "ANGLE (Google, Vulkan 1.3.0 (SwiftShader Device (Subzero) (0x0000C0DE)), SwiftShader driver)",
    "llvmpipe (LLVM 17.0.6, 256 bits)", "llvmpipe, or similar", "softpipe",
    "ANGLE (Microsoft, Microsoft Basic Render Driver (0x0000008C) Direct3D11 vs_5_0 ps_5_0, D3D11)",
  ])("is known by %s", name => expect(drawnBySoftware(name)).toBe(true))
  it.each([
    "ANGLE (Apple, ANGLE Metal Renderer: Apple M4, Unspecified Version)", "ANGLE (Intel, Mesa Intel(R) UHD Graphics 620 (KBL GT2), OpenGL 4.6)",
    "NVIDIA GeForce RTX 4070/PCIe/SSE2", "Adreno (TM) 740", "Apple GPU", "WebKit WebGL", "Mozilla", "", null, undefined,
  ])("is not assumed for %s", name => expect(drawnBySoftware(name)).toBe(false))
})
