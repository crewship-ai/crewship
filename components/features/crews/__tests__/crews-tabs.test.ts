import { describe, it, expect } from "vitest"

import { AGENT_TABS, CREW_TABS, agentTabFromParam, crewTabFromParam, opensFilesDock, tabParam } from "@/components/features/crews/crews-tabs"
import { activityHrefFor } from "@/components/features/crews/crews-bar"
import { restartsContainer } from "@/components/features/crews/crew-environment"
import { crewCommands } from "@/components/features/crews/crew-settings"

describe("crew and agent tabs", () => {
  it("are the Harbor 4 sets, in order (an agent has Files after Overview)", () => {
    expect(CREW_TABS.map((t) => t.label)).toEqual(["Overview", "Team", "Tools and access", "Environment", "Memory", "Settings"])
    expect(AGENT_TABS.map((t) => t.label)).toEqual(["Overview", "Files", "Instructions", "Model and limits", "Tools and access", "Memory", "Settings"])
  })

  it("?tab= opens the named tab; legacy values land where their content went", () => {
    expect(crewTabFromParam("settings")).toBe("settings")
    expect(crewTabFromParam("work")).toBe("overview")
    expect(crewTabFromParam("roster")).toBe("team")
    expect(crewTabFromParam("skills")).toBe("tools")
    expect(crewTabFromParam("credentials")).toBe("tools")
    expect(crewTabFromParam(null)).toBe("overview")
    expect(crewTabFromParam("banana")).toBe("overview")
    expect(agentTabFromParam("persona")).toBe("persona")
    expect(agentTabFromParam("skills")).toBe("tools")
    expect(agentTabFromParam("credentials")).toBe("tools")
    expect(agentTabFromParam("work")).toBe("overview")
    expect(agentTabFromParam("settings")).toBe("settings")
  })

  it("a crew's Files is the dock; an agent's Files is a tab (Harbor 4)", () => {
    expect(opensFilesDock("files")).toBe(true)
    expect(opensFilesDock("shared")).toBe(true)
    expect(opensFilesDock("output")).toBe(true)
    expect(opensFilesDock("settings")).toBe(false)
    expect(opensFilesDock(null)).toBe(false)
    expect(crewTabFromParam("files")).toBe("overview")
    // On an agent page ?tab=files stays a tab; the older ?tab=output lands there too.
    expect(opensFilesDock("files", true)).toBe(false)
    expect(opensFilesDock("output", true)).toBe(false)
    expect(opensFilesDock("shared", true)).toBe(true)
    expect(agentTabFromParam("files")).toBe("files")
    expect(agentTabFromParam("output")).toBe("files")
  })

  it("Overview stays out of the URL", () => {
    expect(tabParam("overview")).toBeNull()
    expect(tabParam("env")).toBe("env")
  })
})

describe("crew page helpers", () => {
  it("Activity opens filtered to the crew or the agent", () => {
    expect(activityHrefFor("crew", "c1", "Ops")).toBe("/activity?walk=crew%3Ac1")
    expect(activityHrefFor("agent", "a1", "Opsy")).toBe("/activity?walk=agent%3Aa1")
  })

  it("only network, resources, tools and the image restart the container", () => {
    expect(restartsContainer({ allowed_domains: ["example.org"] })).toBe(false)
    expect(restartsContainer({ network_mode: "free" })).toBe(true)
    expect(restartsContainer({ container_memory_mb: 2048 })).toBe(true)
    expect(restartsContainer({ mcp_config_json: "{}" })).toBe(false)
  })

  it("the command line names commands the CLI has", () => {
    expect(crewCommands("ops")).toEqual(["crewship crew get ops", "crewship export crew ops > ops.yaml", "crewship apply --file ops.yaml", "crewship agent list --crew ops"])
  })
})
