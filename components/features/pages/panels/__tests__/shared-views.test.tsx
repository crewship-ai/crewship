import { cleanup, render, screen } from "@testing-library/react"
import { afterEach, describe, expect, it } from "vitest"
import { MetricView, useMetricFrames } from "../metric-view"
import type { MetricPayload } from "../types"

afterEach(cleanup)

function Metric({ payload, format }: { payload: MetricPayload; format?: (value: number) => string }) {
  return <MetricView payload={payload} drawing={useMetricFrames(payload, false)} format={format} />
}

describe("views drawn outside a panel", () => {
  it("writes every number of a metric in the given format", () => {
    render(<Metric payload={{ value: 0.5, delta: -0.1, target: 0.8 }} format={value => `${Math.round(value * 100)} %`} />)
    expect(screen.getByText("50 %")).toBeInTheDocument()
    expect(screen.getByText(/−10 %/)).toBeInTheDocument()
    expect(screen.getByRole("meter")).toHaveAccessibleName("50 % of a target of 80 %")
  })
  it("keeps the decimals of the measured values while a number moves", () => {
    const payload = { value: 1250 }, frames = new Map([["value", { from: 1000, value: 1114.197281, settled: false }]])
    const { container } = render(<MetricView payload={payload} drawing={{ hasValue: true, numeric: 1250, spark: [], frames } as unknown as ReturnType<typeof useMetricFrames>} format={value => `<${value}>`} />)
    expect(container).toHaveTextContent("<1114>")
  })
})
