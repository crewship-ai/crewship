import { readFile } from "node:fs/promises"
import type { JSONReport, JSONReportSuite, Reporter } from "@playwright/test/reporter"

// The JSON reporter finishes in onEnd. Print only test identities and durations,
// leaving request data, output, errors and attachments on the ephemeral runner.
export default class SlowTests implements Reporter {
  printsToStdio() { return false }

  async onExit() {
    const report: JSONReport = JSON.parse(await readFile("playwright-pr-report.json", "utf8"))
    const rows: { name: string; duration: number }[] = []
    function visit(suite: JSONReportSuite) {
      for (const spec of suite.specs) {
        for (const test of spec.tests) {
          for (const result of test.results) {
            if (result.status === "skipped") continue
            const name = `${spec.file}:${spec.line} ${spec.title}`.replace(/\s+/g, " ")
            rows.push({ name, duration: result.duration })
          }
        }
      }
      suite.suites?.forEach(visit)
    }
    report.suites.forEach(visit)
    console.log("Slowest Playwright PR tests")
    for (const row of rows.sort((a, b) => b.duration - a.duration).slice(0, 10)) {
      console.log(`${row.duration} ms  ${row.name}`)
    }
  }
}
