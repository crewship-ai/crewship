package seeddata

import (
	"bytes"
	"fmt"
	"time"

	"gopkg.in/yaml.v3"

	pagesdemo "github.com/crewship-ai/crewship/examples/pages-apps"
	"github.com/crewship-ai/crewship/internal/pages"
)

// OperationsApp loads the same portable Crewship Lab source bundle offered as an example.
// Fail at startup on malformed built-in assets rather than seed half a demo.
var OperationsApp = mustLoadOperationsApp()

func mustLoadOperationsApp() *pages.TransferImport {
	b, err := pages.ParseProjectTransfer(bytes.NewReader(pagesdemo.Bundle))
	if err != nil {
		panic(fmt.Sprintf("seeddata: Crewship Lab: %v", err))
	}
	return b
}

func operationsPage() PageDef {
	b := OperationsApp.Page
	p := PageDef{Slug: b.Slug, Name: b.Name, Description: b.Description, Owner: "crew/ops", Project: OperationsApp.Project}
	for _, v := range b.Panels {
		panel := PagePanelDef{ID: v.ID, Schema: v.Schema, Title: v.Title, Icon: v.Icon, Tab: v.Tab, Owner: v.Owner, Producer: v.Producer, SLA: (time.Duration(v.SLASeconds) * time.Second).String(), Span: v.Span}
		if len(v.Actions) > 0 {
			panel.Actions = v.Actions
		}
		if len(v.Wake) > 0 {
			panel.Wake = v.Wake
		}
		if v.OnFailure != nil {
			panel.OnFailure = v.OnFailure
		}
		// Somebody presses a button for each reading, so an old one is not late.
		panel.SLA = "168h"
		panel.Demo = operationsSamples()[v.ID]
		p.Panels = append(p.Panels, panel)
	}
	p.Panels = append(p.Panels,
		PagePanelDef{ID: "sample", Schema: "status.v1", Title: "Sample metrics", Icon: "container", Owner: "crew/ops", Producer: "script/demo-fixture", SLA: "8760h", Span: 12, Demo: sampleStatus()},
		PagePanelDef{ID: "sample-response", Schema: "metric.v1", Title: "Sample response time", Icon: "clock", Owner: "crew/ops", Producer: "script/demo-fixture", SLA: "8760h", Span: 12,
			Demo: map[string]any{"value": 240, "unit": "ms (sample)", "sparkline": []int{310, 285, 292, 260, 274, 251, 246, 240}}})
	return p
}

// operationsSamples fill the live panels until the first real reading. They have
// the collector's shape, so the App draws both the same way.
func operationsSamples() map[string]any {
	row := func(crew, cpu, memory string) map[string]any {
		return map[string]any{"crew": crew, "container": "sample", "status": "running", "cpu": cpu, "memory": memory}
	}
	return map[string]any{
		"services": map[string]any{"items": []map[string]string{
			{"name": "Sample result", "state": "ok", "label": "Press Refresh metrics for a real reading. The Operations crew must be running."},
			{"name": "Crews in workspace", "state": "ok", "label": "3"},
			{"name": "Running containers", "state": "ok", "label": "3"},
			{"name": "Ops memory used", "state": "ok", "label": "348 MB"},
			{"name": "Ops memory limit", "state": "ok", "label": "4096 MB"},
			{"name": "Ops CPU used", "state": "ok", "label": "0.12 / 2 cores"},
		}},
		"memory": sampleMemory(),
		"fleet": map[string]any{
			"columns": []map[string]string{{"key": "crew", "label": "Sample crew"}, {"key": "container", "label": "Container"}, {"key": "status", "label": "Status"}, {"key": "cpu", "label": "CPU"}, {"key": "memory", "label": "Memory"}},
			"rows": []map[string]any{
				row("Sales & Shipping", "6.4%", "486 MB"), row("Finance & Marketing", "4.1%", "402 MB"), row("Operations", "6.0%", "348 MB"),
			},
		},
	}
}

func operationsRoutine() RoutineDef {
	var d map[string]interface{}
	if err := yaml.Unmarshal(pagesdemo.Routine, &d); err != nil {
		panic(err)
	}
	// The catalogue uses typed steps; keep its existing shape for validators.
	var steps []map[string]interface{}
	for _, v := range d["steps"].([]interface{}) {
		steps = append(steps, v.(map[string]interface{}))
	}
	d["steps"] = steps
	d["display_name"] = "Refresh crew telemetry"
	return RoutineDef{Slug: "pages-operations-sample", Name: "Refresh crew telemetry", Description: d["description"].(string), CrewSlug: "ops", Definition: d}
}
