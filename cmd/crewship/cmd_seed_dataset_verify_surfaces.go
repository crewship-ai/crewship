package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"

	"github.com/crewship-ai/crewship/cmd/crewship/seeddata"
	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/craftapps"
)

func (v *datasetVerifier) board() {
	const marker = "Keeps the spring orders on track from packing to courier pickup."
	base := "/api/v1/crews/" + url.PathEscape(v.crew) + "/missions"
	find := func(area, path, field, name string, attrs map[string]string) verifyObject {
		rows, e := v.list(path)
		var ids []string
		var result verifyObject
		for _, r := range rows {
			if vfString(r, field) != name {
				continue
			}
			match := true
			for k, s := range attrs {
				if s == "" || vfString(r, k) != s {
					match = false
					break
				}
			}
			if match {
				ids = append(ids, vfString(r, "id"))
				result = r
			}
		}
		v.evidence(area, e, ids...)
		return result
	}
	project := find("board.project", "/api/v1/projects", "name", "Order desk", map[string]string{"description": marker})
	pid := vfString(project, "id")
	var milestone verifyObject
	if pid != "" {
		milestone = find("board.milestone", "/api/v1/projects/"+url.PathEscape(pid)+"/milestones", "name", "Spring orders checkpoint", map[string]string{"description": marker})
	} else {
		v.row("board.milestone", "MISSING")
	}
	attrs := map[string]string{"project_id": pid, "milestone_id": vfString(milestone, "id"), "crew_id": v.crew, "description": marker}
	for _, item := range []struct{ area, title string }{{"board.issue", "Confirm the spring orders are ready to ship"}, {"board.triage", "Find the missing order confirmation"}} {
		issue := find(item.area, "/api/v1/issues?q="+url.QueryEscape(item.title)+"&crew_id="+url.QueryEscape(v.crew), "title", item.title, attrs)
		if item.area == "board.issue" {
			v.issue = vfString(issue, "id")
		}
	}
	find("board.recurrence", "/api/v1/recurring-issues", "title", "Weekly order reconciliation", attrs)
	views, e := v.list("/api/v1/saved-views")
	var viewIDs []string
	for _, r := range views {
		var filter map[string]string
		if vfString(r, "name") == "Orders to ship" && json.Unmarshal([]byte(vfString(r, "filters_json")), &filter) == nil && filter["project_id"] == pid && pid != "" && filter["crew_id"] == v.crew {
			viewIDs = append(viewIDs, vfString(r, "id"))
		}
	}
	v.evidence("board.view", e, viewIDs...)
	mission := find("board.mission", base, "title", "Ship the spring orders", map[string]string{"description": marker})
	var tasks []verifyObject
	e = nil
	if id := vfString(mission, "id"); id != "" {
		var obj verifyObject
		obj, e = v.object(base + "/" + url.PathEscape(id))
		tasks, _ = vfArray(obj["tasks"])
	}
	review := vfFind(tasks, "title", "Review the packing list")
	var reviewID string
	if vfString(review, "description") == marker {
		reviewID = vfString(review, "id")
	}
	v.evidence("board.review-task", e, reviewID)
	var visible, depID string
	// Same criterion as the seed and the server scenario: a NEEDS_HUMAN
	// handoff leaves the task AWAITING_APPROVAL (and the product shows the
	// owner a run_needs_human card); a low confidence also flags it for review.
	if verifyBoardReviewVisible(review) {
		visible = reviewID
	}
	dep := vfFind(tasks, "title", "Hand the parcels to the courier")
	var deps []string
	if reviewID != "" && json.Unmarshal([]byte(vfString(dep, "depends_on")), &deps) == nil && len(deps) == 1 && deps[0] == reviewID {
		depID = vfString(dep, "id")
	}
	v.evidence("board.dependency", e, depID)
	v.scenarioEvidence("inbox.issue_task_review", e, reviewID == "" || vfBool(review, "needs_review") || vfString(review, "status") == "AWAITING_APPROVAL", visible)
}

// datasetFileEditorUnavailable says why a file editor cannot create a file.
// Only a release without the editor's package, or an installation that locks
// the editor off, is a prerequisite. An editor the seed turned on that did not
// install or start is a failure.
func datasetFileEditorUnavailable(apps []verifyObject, app string) string {
	for _, a := range apps {
		if vfString(a, "id") != app {
			continue
		}
		if vfString(vfObject(a, "component"), "reason") == string(craftapps.ReasonComponentMissing) ||
			(vfBool(a, "locked") && vfString(a, "desired") != "enabled") {
			return "PREREQ"
		}
		return "FAILED"
	}
	return "PREREQ"
}

func (v *datasetVerifier) showcase() {
	status, statusErr := v.object("/api/v1/documents/status")
	docKey := "showcase." + seeddata.MirrorQakfDoc.Slug
	switch {
	case statusErr != nil:
		v.evidence(docKey, statusErr)
	case status["enabled"] == false:
		v.row(docKey, "PREREQ")
	case status["enabled"] != true:
		v.row(docKey, "FAILED")
	default:
		p, e := v.object("/api/v1/pages/" + seeddata.MirrorQakfDoc.Slug)
		id := ""
		if vfBool(p, "has_document") {
			id = vfString(p, "id")
		}
		v.evidence(docKey, e, id)
	}
	instanceApps := sync.OnceValues(func() ([]verifyObject, error) {
		return v.list(datasetCraftAppsPath, "applications")
	})
	for _, c := range seeddata.ShowcaseCrafts {
		key := "showcase." + c.Slug
		if statusErr != nil {
			v.evidence(key, statusErr)
			continue
		}
		enabled, ok := status[c.Application+"_native"].(bool)
		if craftapps.IsFileApp(c.Application) {
			// Older servers omit craft_files. Only offered editors have a sample.
			files := vfObject(status, "craft_files")
			if files == nil {
				v.row(key, "PREREQ")
				continue
			}
			raw, offered := files[c.Application]
			if !offered || raw == false {
				if apps, err := instanceApps(); err != nil {
					v.evidence(key, err)
				} else {
					v.row(key, datasetFileEditorUnavailable(apps, c.Application))
				}
				continue
			}
			enabled, ok = raw.(bool)
		}
		if !ok {
			v.row(key, "FAILED")
			continue
		}
		if !enabled {
			if vfString(vfObject(status, "applications"), c.Application) == "closed" {
				v.row(key, "PREREQ")
			} else {
				v.row(key, "FAILED")
			}
			continue
		}
		p, e := v.object("/api/v1/pages/" + url.PathEscape(c.Slug))
		var id string
		if vfString(p, "native_craft_application") == c.Application {
			id = vfString(p, "id")
		}
		v.evidence(key, e, id)
	}
	for _, a := range seeddata.ShowcaseArtifacts {
		base := "/api/v1/pages/" + url.PathEscape(a.Slug)
		p, e := v.object(base)
		complete := vfBool(p, "has_artifact_project")
		for _, data := range a.Data {
			batch, err := artifacts.DecodeDataBatch(seeddata.ShowcaseFile(data.File))
			if err != nil {
				e = err
				break
			}
			rows, err := v.list(base+"/artifact/data/"+url.PathEscape(data.Collection)+queryString("version", fmt.Sprint(batch.BaseVersion)), "documents")
			if err != nil {
				e = err
				break
			}
			complete = complete && len(rows) > 0
		}
		id := ""
		if complete {
			id = vfString(p, "id")
		}
		v.evidence("showcase."+a.Slug, e, id)
	}
	for _, d := range seeddata.ShowcaseDesigns {
		base := "/api/v1/pages/" + url.PathEscape(d.Slug)
		p, e := v.object(base)
		id := ""
		if e == nil {
			var nodes []verifyObject
			nodes, e = v.list(base+"/design", "nodes")
			if len(nodes) > 0 {
				id = vfString(p, "id")
			}
		}
		v.evidence("showcase."+d.Slug, e, id)
	}
}

func (v *datasetVerifier) operations() {
	base := "/api/v1/workspaces/" + url.PathEscape(v.ws)
	const slug = "order-confirmation"
	receiver, e := v.object(base + "/pipelines/" + slug)
	rid := ""
	if vfString(receiver, "status") == "active" && vfString(receiver, "author_crew_id") == v.crew {
		rid = vfString(receiver, "id")
	}
	v.evidence("ops.receiver", e, rid)
	hooks, e := v.list(base + "/pipeline-webhooks")
	hook := vfFind(hooks, "name", "Order confirmation webhook")
	by := vfString(hook, "id")
	runID := vfString(hook, "last_run_id")
	var hookID string
	if rid != "" && vfString(hook, "target_pipeline_id") == rid && vfBool(hook, "enabled") && runID != "" {
		var run verifyObject
		run, e = v.object(base + "/pipeline-runs/" + url.PathEscape(runID))
		if verifyDispatchRun(run, "webhook", by) {
			hookID = by
		}
	}
	v.evidence("ops.workspace-webhook", e, hookID)
	automations, e := v.list("/api/v1/automations", "automations")
	rule := vfFind(automations, "name", "Log order status changes")
	var autoID string
	if rid != "" && verifyDispatchRule(rule, v.issue) {
		autoID, e = v.automationReceipt(base, rid, vfString(rule, "id"))
	}
	v.evidence("ops.automation", e, autoID)
	var ids []string
	var saved struct {
		ID       string
		Verified bool
	}
	receiptErr := v.receipt("dispatch-notification.json", &saved)
	if errors.Is(receiptErr, os.ErrNotExist) && os.Getenv("SEED_NOTIFY_KIND") == "" {
		v.row("ops.notification-channel", "SKIP")
	} else if receiptErr != nil {
		v.evidence("ops.notification-channel", receiptErr)
	} else {
		channels, e := v.list("/api/v1/notification-channels", "channels")
		for _, ch := range channels {
			if vfBool(ch, "enabled") && vfString(ch, "id") == saved.ID && saved.Verified && vfString(ch, "scope") == "user" {
				ids = append(ids, vfString(ch, "id"))
			}
		}
		v.evidence("ops.notification-channel", e, ids...)
	}
	_, e = v.list("/api/v1/hooks", "hooks")
	if errors.Is(e, errDatasetHooksPaused) {
		v.row("ops.hook", "POLICY")
	} else {
		v.evidence("ops.hook", e)
	}
	reqs, e := v.list("/api/v1/admin/keeper/requests?limit=200", "rows")
	ids = nil
	for _, r := range reqs {
		if vfString(r, "crew_id") == v.crew && vfString(r, "intent") == "Behavior check on orders.check_delivery_receipt" && vfString(r, "request_type") == "behavior" && verifyKeeperDecision(r) {
			ids = append(ids, vfString(r, "id"))
		}
	}
	if e == nil && len(ids) == 0 {
		config, err := v.object("/api/v1/admin/keeper/aux")
		if err == nil && verifyDefaultKeeper(config) {
			v.row("ops.keeper", "SKIP")
			v.rows[len(v.rows)-1].detail = "no stored adverse verdict or explicitly configured behavior judge"
		} else {
			v.evidence("ops.keeper", err)
		}
	} else {
		v.evidence("ops.keeper", e, ids...)
	}
	backups, e := v.list("/api/v1/admin/backups", "data")
	ids = nil
	for _, r := range backups {
		if vfString(r, "scope") != "crew" || !vfBool(r, "encrypted") {
			continue
		}
		manifest, err := v.object("/api/v1/admin/backups/inspect?path=" + url.QueryEscape(vfString(r, "path")))
		if err != nil {
			e = err
			break
		}
		crews, _ := vfArray(vfObject(manifest, "contents")["crews"])
		if len(crews) == 1 && vfString(crews[0], "id") == v.crew {
			checked, err := v.object("/api/v1/admin/backups/verify?path=" + url.QueryEscape(vfString(r, "path")))
			if err != nil {
				e = err
				break
			}
			checkedManifest := vfObject(checked, "manifest")
			digest := vfString(vfObject(manifest, "checksums"), "payload_sha256")
			if vfBool(checked, "valid") && digest != "" && vfString(vfObject(checkedManifest, "checksums"), "payload_sha256") == digest {
				ids = append(ids, strings.TrimPrefix(digest, "sha256:"))
			}
		}
	}
	v.evidence("ops.backup", e, ids...)
}
func verifyDispatchRun(r verifyObject, via, by string) bool {
	return by != "" && vfString(r, "pipeline_slug") == "order-confirmation" && vfString(r, "triggered_via") == via && vfString(r, "triggered_by_id") == by && vfString(r, "status") == "completed" && vfString(r, "outcome") == "SUCCEEDED" && vfString(r, "output") == "true"
}

func verifyKeeperDecision(r verifyObject) bool {
	decision := vfString(r, "decision")
	if decision != "WARN" && decision != "DENY" && decision != "ESCALATE" {
		return false
	}
	raw := vfString(r, "ollama_raw_response")
	start, end := strings.IndexByte(raw, '{'), strings.LastIndexByte(raw, '}')
	if start < 0 || end < start {
		return false
	}
	var model struct{ Decision string }
	return json.Unmarshal([]byte(raw[start:end+1]), &model) == nil && strings.EqualFold(strings.TrimSpace(model.Decision), decision)
}

func verifyDispatchRule(rule verifyObject, issue string) bool {
	matcher := vfObject(rule, "matcher")
	ids, _ := matcher["mission_ids"].([]any)
	return issue != "" && len(matcher) == 1 && len(ids) == 1 && ids[0] == issue && vfBool(rule, "enabled") && vfString(rule, "event_type") == "mission.status_change" && vfString(vfObject(rule, "action"), "routine_slug") == "order-confirmation"
}
func (v *datasetVerifier) automationReceipt(base, receiver, rule string) (string, error) {
	seen := map[string]bool{}
	cursor := ""
	for {
		page, err := v.object("/api/v1/journal?entry_type=pipeline.run.completed&limit=200&cursor=" + url.QueryEscape(cursor))
		if err != nil {
			return "", err
		}
		entries, ok := vfArray(page["entries"])
		if !ok {
			return "", errors.New("invalid journal page")
		}
		for _, entry := range entries {
			payload := vfObject(entry, "payload")
			runID := vfString(payload, "run_id")
			if vfString(payload, "pipeline_id") != receiver || runID == "" {
				continue
			}
			run, e := v.object(base + "/pipeline-runs/" + url.PathEscape(runID))
			if e != nil {
				return "", e
			}
			if vfString(run, "id") == runID && verifyDispatchRun(run, "automation", rule) {
				return rule, nil
			}
		}
		cursor = vfString(page, "next_cursor")
		if cursor == "" {
			return "", nil
		}
		if seen[cursor] {
			return "", errors.New("journal cursor repeated")
		}
		seen[cursor] = true
	}
}

func verifyDefaultKeeper(config verifyObject) bool {
	if vfString(config, "judge_model") != "" {
		return false
	}
	slots, _ := vfArray(config["slots"])
	slot := vfFind(slots, "slot", "behavior")
	model := vfObject(slot, "model")
	provider := vfObject(slot, "provider")
	return slot != nil && vfString(model, "value") != "" && !vfBool(slot, "overridden") && vfString(vfObject(slot, "credential_id"), "value") == "" && vfString(model, "source") == "default" && vfString(provider, "source") == "default" && vfString(provider, "value") != "ollama"
}

func verifyBoardReviewVisible(review verifyObject) bool {
	st := vfString(review, "status")
	return (vfBool(review, "needs_review") || st == "AWAITING_APPROVAL") && st != "COMPLETED" && st != "SKIPPED"
}
