// Prints the Craft native agents QA results (results.jsonl from craft-native-qa.spec.ts) as a Markdown table:
// one row per owner scenario (01-16), one column per application, the worst outcome of each in a single run.
//   node e2e/craft-native/results-table.mjs <results.jsonl>
import { readFileSync } from "node:fs"

const rows = readFileSync(process.argv[2], "utf8").split("\n").filter(Boolean).map(line => JSON.parse(line))
// A partial rerun must not inherit passes from another deployment or task.
const first = rows[0]
if (!first?.run || !/^[a-f0-9]{9,40}$/.test(first.commit ?? "")) throw new Error("Missing QA run or deployed commit")
const inputs = new Map()
for (const r of rows) {
  if (r.run !== first.run || r.commit !== first.commit || r.base !== first.base) throw new Error("Mixed QA runs, deployments or servers")
  const input = JSON.stringify([r.file, r.prompt, r.component])
  if (inputs.has(r.app) && inputs.get(r.app) !== input) throw new Error("Mixed QA targets or components")
  inputs.set(r.app, input)
}
// Early captures used the raw check number for these two new scenarios.
const key = r => r.check === "15 catalog parity" ? "17" : r.check === "16 native CLI edit" ? "18" : r.scenario
const LABELS = { "01": "01 otevření z Files", "02": "02 rozpoznání bez jmenování", "03": "03 nabídnuté oficiální nástroje", "04": "04 Allow agent edits zap/vyp",
  "05": "05 skutečné nativní volání", "06": "06 nová verze uložena", "07": "07 viditelné v editoru bez reloadu", "08": "08 zavření + znovuotevření",
  "09": "09 stažení, nezávislá kontrola", "10": "10 neuložená práce člověka", "11": "11 konflikt / předání", "12": "12 výpadek sítě + obnova",
  "13": "13 opakování bez dvojího zápisu", "14": "14 undo změny agenta", "15": "15 zavřený editor pouze pro čtení", "15a": "15a zavřený prohlížeč", "16": "16 více záložek", "17": "17 shoda katalogů MCP a CLI", "18": "18 úprava přes CLI" }
const results = new Map()
const priority = { pass: 0, blocked: 1, fail: 2 }
for (const r of rows) {
  const k = `${r.app}\u0000${key(r)}`
  const prev = results.get(k)
  if (!prev || priority[r.status] >= priority[prev.status]) results.set(k, r)
}
for (const [k, r] of results) {
  if (r.scenario !== "04" || r.status !== "pass") continue
  const both = ["04a", "08"].every(id => rows.some(x => x.app === r.app && x.check.startsWith(id + " ") && x.status === "pass"))
  if (!both) results.set(k, { ...r, status: "blocked", note: "Both Allow on and off must pass" })
}
const apps = [...new Set(rows.map(r => r.app))]
const scenarios = [...new Set([...Object.keys(LABELS), ...rows.map(key)])].sort()
const mark = { pass: "PASS", fail: "FAIL", blocked: "BLOCKED" }
const cell = r => {
  if (!r) return "NOT RUN"
  const v = r.version_before != null ? ` v${r.version_before}→${r.version_after}` : ""
  const tool = r.tool ? ` [${r.tool}]` : ""
  return `${mark[r.status] ?? r.status}${v}${tool}: ${String(r.note).replace(/\|/g, "/").slice(0, 160)}`
}
console.log(`Run ${first.run} · ${first.commit} · ${first.base}\n`)
console.log(`| Scénář | ${apps.join(" | ")} |`)
console.log(`|---|${apps.map(() => "---").join("|")}|`)
for (const s of scenarios) console.log(`| ${LABELS[s] ?? s} | ${apps.map(a => cell(results.get(`${a}\u0000${s}`))).join(" | ")} |`)
