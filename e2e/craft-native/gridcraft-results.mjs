// node e2e/craft-native/gridcraft-results.mjs RESULTS.jsonl [GRIDCRAFT_SOURCE]
// Only scenario 23 proves a call through the requested transport on a workbook.
import { readFileSync } from "node:fs"
import { join } from "node:path"

const [, , results, source] = process.argv
const policy = JSON.parse(readFileSync(new URL("../../internal/craftagent/policy/gridcraft.json", import.meta.url), "utf8"))
const rows = readFileSync(results, "utf8").trim().split("\n").filter(Boolean).map(line => JSON.parse(line))
  .filter(r => r.app === "gridcraft" && r.check?.startsWith("23 "))
const first = rows[0]
if (!first?.run || !/^[a-f0-9]{9,40}$/.test(first.commit ?? "") || !first.component || first.component === "?") throw Error("Missing deployment evidence")
const seen = new Map()
const runs = new Set()
for (const row of rows) {
  if (["run", "commit", "base", "component"].some(k => row[k] !== first[k])) throw Error("Mixed deployments or runs")
  const key = row.check.slice(3)
  if (seen.has(key)) throw Error("Duplicate case " + key)
  if (row.status === "pass") {
    const ids = row.evidence?.runs
    if (!row.evidence?.confirmed || !row.evidence?.facts?.opens || !ids?.length || !ids.every(id => id && !runs.has(id)))
      throw Error("Missing or repeated agent evidence for " + key)
    ids.forEach(id => runs.add(id))
  }
  seen.set(key, row.status)
}
console.log("# GridCraft " + first.commit + " · " + first.run)
console.log("\n| Crewship operation | MCP craft_call | CLI crewship agent craft call |\n|---|---|---|")
for (const { name, blocked } of policy.tools) {
  const status = ["MCP", "CLI"].map(route => seen.get(route + " " + name) ?? (blocked ? "blocked" : "not run"))
  console.log("| " + name + " | " + status.join(" | ") + " |")
  if (status.some(s => s !== "pass")) process.exitCode = 1
}
if (source) {
  const read = file => readFileSync(join(source, file), "utf8")
  const mcp = [...read("crates/mcp/src/tools.rs").matchAll(/\btool\(\s*"([a-z_]+)"/g)].map(m => m[1])
  const cli = [...read("apps/gridcraft-cli/src/main.rs").matchAll(/^  gridcraft-cli ([a-z-]+)/gm)].map(m => m[1])
  if (!mcp.includes("inspect_workbook") || !cli.includes("run")) throw Error("Unrecognized GridCraft source layout")
  console.log("\n## Upstream interfaces outside the tested Crewship operations")
  for (const name of mcp) {
    if (!policy.tools.some(t => t.name === name)) console.log("- MCP " + name + " — not tested directly")
  }
  for (const name of cli) console.log("- gridcraft-cli " + name + " — not tested directly")
}

// Export with the matching GridCraft binary using "commands --json".
// A successful Crewship wrapper call alone does not prove a direct engine command.
if (process.argv[4]) {
  const commands = JSON.parse(readFileSync(process.argv[4], "utf8"))
  if (!Array.isArray(commands) || !commands.length || commands.some(c => !c.id || !c.label) ||
      new Set(commands.map(c => c.id)).size !== commands.length) throw Error("Invalid engine command inventory")
  console.log("\n## Native engine commands (" + commands.length + ")")
  console.log("\n| Command | Label | Direct command on XLSX | Crewship wrapper |\n|---|---|---|---|")
  for (const {id, label} of commands) {
    const wrapper = policy.tools.find(t => t.upstream === id)?.name
    console.log("| " + id + " | " + label.replaceAll("|", "\\|") + " | not run | " + (wrapper ?? "—") + " |")
  }
  process.exitCode = 1
}
