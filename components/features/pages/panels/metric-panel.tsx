"use client";

import * as React from "react";
import { Gauge } from "lucide-react";

import { panelMotion } from "@/components/features/pages/panel-motion";
import {
  defaultEmptyHint,
  panelGate,
  provenanceProducedAt,
} from "./freshness";
import {
  FailedValue,
  NeverProducedValue,
  PanelAge,
  PanelFrame,
  resolveNow,
} from "./panel-frame";
import { MetricView, useMetricFrames } from "./metric-view";
import type { MetricPayload, PanelProps } from "./types";

/**
 * `metric.v1` — one number, delta, optional target and sparkline (§3).
 *
 * The sparkline is hand-written inline SVG. Under `output: "export"` a
 * recharts `ResponsiveContainer` measures with a client-side `ResizeObserver`
 * and paints nothing until hydration; these points are in the initial HTML.
 *
 * ## What moves, and what refuses to (epic #1935)
 *
 * The number counts to the value the producer sent, and the sparkline morphs
 * towards its new shape. Both are display transitions over values that WERE
 * measured, under the six rules in `panel-motion.ts` — the last frame is the
 * payload verbatim, it is over in 240 ms, and it never crosses the em-dash
 * boundary: a metric going from `—` to `12` cuts, because "no basis to
 * compute" is not a smaller number than twelve (§9b.4).
 *
 * Three things here deliberately do NOT move, and each is a claim rather than
 * a style preference:
 *
 *  · **The delta.** `▲ +12` is a statement about two payloads, not a magnitude
 *    on a scale; counting it up would animate an arithmetic result.
 *  · **The meter's caption and its ARIA.** `aria-valuenow` is the payload's own
 *    value from the first frame, so what a screen reader is told is never the
 *    interpolation. The fill's width is the only part that travels.
 *  · **The sparkline's `aria-label`.** It names the last measured value, not
 *    the frame on screen. A reader who cannot see the tween is never told one.
 */
export function MetricPanel({
  panel,
  data,
  now,
  publicView = false,
  className,
}: PanelProps) {
  const clock = resolveNow(now);
  const gate = panelGate(data);
  const payload = (data.payload ?? {}) as MetricPayload;
  const motion = panelMotion(panel, data);
  const drawing = useMetricFrames(payload, motion.tween);

  let body: React.ReactNode;
  if (gate.kind === "failed") {
    body = (
      <FailedValue
        failure={data.failure}
        publicView={publicView}
        producedAt={provenanceProducedAt(data.provenance)}
        now={clock}
      />
    );
  } else if (gate.kind === "never") {
    body = (
      <NeverProducedValue
        hint={data.emptyHint?.trim() || defaultEmptyHint(panel)}
      />
    );
  } else {
    body = (
      <MetricView
        payload={payload}
        drawing={drawing}
        dimmed={gate.dimmed}
        age={
          gate.dimmed ? (
            <PanelAge
              producedAt={provenanceProducedAt(data.provenance)}
              now={clock}
            />
          ) : null
        }
      />
    );
  }

  return (
    <PanelFrame
      panel={panel}
      data={data}
      now={clock}
      publicView={publicView}
      className={className}
      icon={Gauge}
    >
      {body}
    </PanelFrame>
  );
}
