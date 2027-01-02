package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"fmt"
	gomaps "maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/auth/sessions"
	"github.com/crewship-ai/crewship/internal/config"
	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/encryption"
	"github.com/crewship-ai/crewship/internal/pipeline"
	"github.com/crewship-ai/crewship/internal/testutil"
)

// sweepRow is one seeded row. Columns that are not named keep their default.
type sweepRow struct {
	table string
	cols  map[string]any
}

// sweepSeed adds, on top of fenceSeedTenant, the kinds of things that have an
// id of their own and that the matrix does not seed.
func sweepSeed(t *testing.T, db *sql.DB, root string, ten *fenceTenant) {
	t.Helper()
	id := func(kind string) string {
		v := kind + "-sweep-" + ten.tag
		ten.ids[kind] = v
		return v
	}
	mark := ten.marker("sweep")
	now := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	later := time.Now().UTC().Add(48 * time.Hour).Format("2006-01-02T15:04:05.000Z")
	ws, crew, agent, chat := ten.wsID, ten.ids["crewId"], ten.ids["agentId"], ten.ids["chatId"]
	file := filepath.Join(root, "attachment-"+ten.tag)
	if err := os.WriteFile(file, []byte(mark), 0o600); err != nil {
		t.Fatal(err)
	}
	digest, blob, err := storeAttachmentBlob(filepath.Join(root, "storage"), ws, []byte(mark))
	if err != nil {
		t.Fatal(err)
	}
	rows := []sweepRow{
		{"mission_tasks", map[string]any{"id": id("task"), "mission_id": ten.ids["missionId"], "title": mark}},
		{"mission_comments", map[string]any{"id": id("comment"), "mission_id": ten.ids["issueId"], "author_type": "user", "author_id": ten.userID, "body": mark}},
		{"mission_relations", map[string]any{"id": id("relation"), "source_id": ten.ids["issueId"], "target_id": ten.ids["missionId"], "relation_type": "relates_to"}},
		{"mission_code_links", map[string]any{"id": id("link"), "workspace_id": ws, "mission_id": ten.ids["issueId"], "provider": "github", "host": "github.com", "owner": "o", "repo": "r", "number": 1, "url": "https://github.com/o/r/pull/1", "title": mark}},
		{"attachments", map[string]any{"id": id("issueFile"), "workspace_id": ws, "owner_type": "issue", "mission_id": ten.ids["issueId"], "filename": mark + ".txt", "content_type": "text/plain", "size_bytes": len(mark), "sha256": digest, "storage_key": blob, "storage": "blob"}},
		{"attachments", map[string]any{"id": id("chatFile"), "workspace_id": ws, "owner_type": "chat", "chat_id": chat, "filename": mark + ".txt", "content_type": "text/plain", "size_bytes": len(mark), "sha256": digest, "storage_key": blob, "storage": "blob", "shared_crew_id": crew}},
		{"approvals_queue", map[string]any{"id": id("approval"), "workspace_id": ws, "crew_id": crew, "agent_id": agent, "requested_by": agent, "kind": "tool", "reason": mark}},
		{"automations", map[string]any{"id": id("automation"), "workspace_id": ws, "name": mark, "event_type": "run.failed", "action_kind": "routine", "created_at": now, "updated_at": now}},
		{"hooks_config", map[string]any{"id": id("hook"), "workspace_id": ws, "crew_id": crew, "event": "run.started", "handler_kind": "http", "handler_config": `{"url":"https://` + strings.ToLower(mark) + `.example.com"}`}},
		{"workspace_mcp_servers", map[string]any{"id": id("integration"), "workspace_id": ws, "name": "mcp-" + ten.tag, "display_name": mark, "endpoint": "https://example.com"}},
		{"crew_mcp_servers", map[string]any{"id": id("crewIntegration"), "crew_id": crew, "name": "mcp-" + ten.tag, "display_name": mark, "endpoint": "https://example.com"}},
		{"credential_folders", map[string]any{"id": id("credentialFolder"), "workspace_id": ws, "name": mark, "created_at": now, "updated_at": now}},
		{"credential_fields", map[string]any{"credential_id": ten.ids["credentialId"], "key": "region", "value": mark, "is_secret": 0}},
		{"credential_bindings", map[string]any{"id": id("binding"), "workspace_id": ws, "credential_id": ten.ids["credentialId"], "scope": "CREW", "crew_id": crew, "slot": "SLOT_" + strings.ToUpper(ten.tag)}},
		{"agent_credentials", map[string]any{"id": id("assignment"), "agent_id": agent, "credential_id": ten.ids["credentialId"], "env_var_name": "SWEEP"}},
		{"provider_login_pools", map[string]any{"id": id("pool"), "workspace_id": ws, "name": mark, "provider": "ANTHROPIC", "mode": "api_key"}},
		{"crew_members", map[string]any{"id": id("crewMember"), "crew_id": crew, "user_id": ten.userID}},
		{"workspace_invitations", map[string]any{"id": id("invitation"), "workspace_id": ws, "email": strings.ToLower(mark) + "@example.com", "invited_by": ten.userID, "token": "inv-" + ten.tag, "expires_at": later}},
		{"pages", map[string]any{"id": id("page"), "workspace_id": ws, "slug": "page-" + ten.tag, "name": mark, "owner_user_id": ten.userID, "spec_json": `{"title":"` + mark + `","panels":[{"id":"panel-` + ten.tag + `","schema":"narrative.v1","title":"` + mark + `","producer":"script/x","sla_seconds":60}]}`}},
		{"page_folders", map[string]any{"id": id("pageFolder"), "workspace_id": ws, "slug": "folder-" + ten.tag, "name": mark, "owner_crew_id": crew, "created_at": now, "updated_at": now}},
		{"peer_conversations", map[string]any{"id": id("peer"), "workspace_id": ws, "crew_id": crew, "chat_id": chat, "from_agent_id": agent, "to_agent_id": agent, "question": mark, "created_at": now}},
		{"port_exposures", map[string]any{"id": id("port"), "workspace_id": ws, "crew_id": crew, "agent_id": agent, "token": "port-" + ten.tag, "container_id": "c", "container_ip": "127.0.0.1", "container_port": 80, "description": mark, "expires_at": later}},
		{"pending_runs", map[string]any{"id": id("pending"), "workspace_id": ws, "pipeline_id": ten.ids["pipelineId"], "pipeline_slug": ten.ids["pipelineSlug"], "inputs_json": `{"mark":"` + mark + `"}`, "fire_at": later}},
		{"pipeline_runs", map[string]any{"id": id("pipelineRun"), "workspace_id": ws, "pipeline_id": ten.ids["pipelineId"], "pipeline_slug": ten.ids["pipelineSlug"], "status": "completed", "started_at": now, "ended_at": now, "output": mark, "invoking_user_id": ten.userID}},
		{"pipeline_waitpoints", map[string]any{"token": id("waitpoint"), "workspace_id": ws, "pipeline_run_id": ten.ids["pipelineRun"], "step_id": "s", "kind": "approval", "prompt": mark, "timeout_at": later}},
		{"work_items", map[string]any{"id": id("work"), "workspace_id": ws, "source": "manual", "agent_id": agent, "crew_id": crew, "input_json": `{"mark":"` + mark + `"}`, "state": "queued", "eligible_at": later, "created_at": now, "updated_at": now}},
		{"webhook_deliveries", map[string]any{"id": id("delivery"), "workspace_id": ws, "endpoint_id": ten.ids["webhookId"], "endpoint_kind": "routine", "profile": "github", "source_delivery_id": mark, "body_sha256": digest, "filter_decision": "accepted", "received_at": now, "dedup_expires_at": later}},
		{"routine_webhook_receipts", map[string]any{"id": id("receipt"), "workspace_id": ws, "endpoint_id": ten.ids["webhookId"], "source_delivery_id": mark, "body_sha256": digest, "run_id": ten.ids["pipelineRun"]}},
		{"routine_folders", map[string]any{"id": id("routineFolder"), "workspace_id": ws, "name": mark, "created_at": now, "updated_at": now}},
		{"routine_templates", map[string]any{"id": id("routineTemplate"), "workspace_id": ws, "name": mark, "definition_json": `{"steps":[]}`, "created_at": now, "updated_at": now}},
		{"workspace_conversations", map[string]any{"id": id("conversation"), "workspace_id": ws, "kind": "group", "title": mark, "created_by": ten.userID, "created_at": now, "updated_at": now}},
		{"workspace_conversation_members", map[string]any{"conversation_id": ten.ids["conversation"], "user_id": ten.userID, "joined_at": now}},
		{"chat_read_shares", map[string]any{"id": id("share"), "workspace_id": ws, "agent_id": agent, "chat_id": chat, "issued_by_user_id": ten.userID, "token_hash": []byte("h-" + ten.tag), "created_at": now, "expires_at": later}},
		{"memory_proposals", map[string]any{"id": id("proposal"), "workspace_id": ws, "crew_id": crew, "proposal_path": file, "evidence_json": `{"mark":"` + mark + `"}`}},
		{"onboarding_proposals", map[string]any{"id": id("onboarding"), "workspace_id": ws, "created_by": ten.userID, "payload_json": `{"crew":{"name":"` + mark + `"}}`}},
		{"eval_runs", map[string]any{"id": id("evalRun"), "workspace_id": ws, "kind": "replay", "status": "completed", "result": `{"mark":"` + mark + `"}`}},
		{"project_files", map[string]any{"id": id("projectFile"), "workspace_id": ws, "project_id": ten.ids["projectId"], "name": mark, "revision": 1, "head_version_id": "fileVersion-sweep-" + ten.tag, "created_at": now}},
		{"project_file_versions", map[string]any{"id": id("fileVersion"), "workspace_id": ws, "project_id": ten.ids["projectId"], "file_id": ten.ids["projectFile"], "name": mark, "revision": 1, "size_bytes": len(mark), "sha256": digest, "created_at": now}},
		{"project_file_blobs", map[string]any{"version_id": ten.ids["fileVersion"], "workspace_id": ws, "project_id": ten.ids["projectId"], "content_base64": base64.StdEncoding.EncodeToString([]byte(mark))}},
		{"crew_file_trash", map[string]any{"id": id("trash"), "workspace_id": ws, "crew_id": crew, "original_path": mark, "trash_path": mark, "name": mark}},
		{"crew_file_grants", map[string]any{"id": id("grant"), "workspace_id": ws, "crew_id": crew, "user_id": ten.userID, "storage_key": mark, "level": "viewer"}},
		{"crew_network_requests", map[string]any{"id": id("network"), "crew_id": crew, "host": strings.ToLower(mark) + ".example.com", "port": 443, "created_at": now, "last_requested_at": now}},
		{"keeper_requests", map[string]any{"id": id("keeper"), "requesting_agent_id": agent, "requesting_crew_id": crew, "credential_id": ten.ids["credentialId"], "intent": mark, "decision": "ESCALATE", "created_at": now}},
		{"issue_agent_sessions", map[string]any{"id": id("session"), "workspace_id": ws, "mission_id": ten.ids["issueId"], "agent_id": agent, "state": "active"}},
		{"page_panels", map[string]any{"id": id("panel"), "page_id": ten.ids["page"], "panel_id": "panel-" + ten.tag, "schema": "narrative.v1", "title": mark, "owner_crew_id": crew, "producer_kind": "webhook", "producer_ref": "x", "sla_seconds": 60}},
		{"page_webhooks", map[string]any{"id": id("pageWebhook"), "panel_id": ten.ids["panel"], "token_hash": "ph-" + ten.tag, "name": mark, "created_by_user_id": ten.userID}},
		{"agent_mcp_bindings", map[string]any{"id": id("mcpBinding"), "agent_id": agent, "mcp_server_id": ten.ids["crewIntegration"], "mcp_server_scope": "crew"}},
		{"artifact_content_requests", map[string]any{"id": id("contentRequest"), "workspace_id": ws, "chat_id": chat, "agent_id": agent, "human_user_id": ten.userID, "run_id": ten.ids["runId"], "created_at": now}},
		{"chat_memory_saves", map[string]any{"id": id("memorySave"), "workspace_id": ws, "chat_id": chat, "agent_id": agent, "user_id": ten.userID, "operation_id": "op-" + ten.tag, "state": "saved", "saved_at": now, "items": "[]", "created_at": now}},
		{"credential_rotations", map[string]any{"id": id("rotation"), "credential_id": ten.ids["credentialId"], "old_value": "enc", "expires_at": later, "rotated_by": ten.userID}},
		{"pages", map[string]any{"id": id("craftPage"), "workspace_id": ws, "slug": "craft-" + ten.tag, "name": mark, "owner_user_id": ten.userID, "spec_json": `{"title":"` + mark + `","panels":[]}`}},
		{"craft_native_documents", map[string]any{"page_id": ten.ids["craftPage"], "workspace_id": ws, "application_id": "wordcraft", "engine_revision": strings.Repeat("a", 40), "engine_sha256": sweepEngine, "editor_bundle": strings.Repeat("c", 64)}},
		{"page_public_tokens", map[string]any{"id": id("publicToken"), "page_id": ten.ids["page"], "token_hash": "pt-" + ten.tag, "expires_at": later, "created_by_user_id": ten.userID}},
		{"workflow_templates", map[string]any{"id": id("workflowTemplate"), "workspace_id": ws, "name": mark, "template_json": `{"tasks":[]}`}},
		{"user_sessions", map[string]any{"id": id("userSession"), "user_id": ten.userID, "expires_at": later}},
		{"waitpoint_trust_grants", map[string]any{"id": id("trust"), "workspace_id": ws, "pipeline_id": ten.ids["pipelineId"], "step_id": "s", "definition_hash": "h", "granted_by_user_id": ten.userID}},
		{"notification_channel_agents", map[string]any{"id": id("channelAgent"), "workspace_id": ws, "channel_id": ten.ids["channelId"], "agent_id": agent}},
		{"agent_skills", map[string]any{"id": id("agentSkill"), "agent_id": agent, "skill_id": ten.ids["skillId"]}},
		{"message_reactions", map[string]any{"id": id("reaction"), "chat_id": chat, "message_id": "x", "emoji": "x", "user_id": ten.userID}},
		{"agent_operations", map[string]any{"id": id("operation"), "workspace_id": ws, "operation_key": mark, "request_hash": "h", "actor_type": "human", "actor_id": ten.userID, "provenance": "human", "kind": "issue", "verb": "created", "entity_id": ten.ids["issueId"], "status": "completed", "created_at": now}},
		{"crew_network_request_runs", map[string]any{"request_id": ten.ids["network"], "run_id": ten.ids["runId"], "chat_id": chat, "agent_id": agent}},
		{"assignments", map[string]any{"id": id("issueRun"), "workspace_id": ws, "chat_id": chat, "assigned_by_id": agent, "assigned_to_id": agent, "mission_id": ten.ids["issueId"], "task": mark, "status": "COMPLETED", "result_summary": mark}},
		{"assignments", map[string]any{"id": id("handedRun"), "workspace_id": ws, "chat_id": chat, "assigned_by_id": agent, "assigned_to_id": agent, "task": mark, "status": "PENDING"}},
		{"chat_run_audits", map[string]any{"chat_id": chat, "run_id": ten.ids["runId"], "status": "omitted"}},
		{"pipeline_versions", map[string]any{"id": id("routineVersion"), "pipeline_id": ten.ids["pipelineId"], "version": 1, "definition_json": sweepRecipe(mark), "definition_hash": "v-" + ten.tag, "author_type": "user", "author_id": ten.userID}},
		{"pipeline_signal_waits", map[string]any{"id": id("signal"), "workspace_id": ws, "run_id": ten.ids["pipelineRun"], "step_id": "s", "event_type": "go", "created_at": now}},
		{"workflow_templates", map[string]any{"id": id("oldTemplate"), "workspace_id": ws, "name": mark + "-old", "template_json": `{"tasks":[]}`}},
		{"agents", map[string]any{"id": id("tempAgent"), "workspace_id": ws, "crew_id": crew, "name": mark, "slug": "temp-" + ten.tag, "ephemeral": 1, "expires_at": later, "hire_reason": mark}},
		{"credentials", map[string]any{"id": id("bedrock"), "workspace_id": ws, "name": "BEDROCK_" + strings.ToUpper(ten.tag), "type": "PROVIDER_LOGIN", "provider": "AWS_BEDROCK", "status": "ACTIVE", "encrypted_value": "enc", "scope": "WORKSPACE", "created_by": ten.userID}},
		{"feature_flag_overrides", map[string]any{"id": "inbox-" + ten.tag, "flag_id": "ffl_agent_human_inbox", "workspace_id": ws, "enabled": 1}},
		{"keeper_request_events", map[string]any{"id": id("keeperEvent"), "request_id": ten.ids["keeper"], "workspace_id": ws, "seq": 1, "state": "ESCALATE", "recorded_at": "2026-12-27T00:00:00Z", "requesting_agent_id": agent, "reason": mark}},
	}
	for _, row := range rows {
		cols := map[string]bool{}
		info, err := db.Query(`SELECT name,"notnull",COALESCE(dflt_value,''),pk FROM pragma_table_info(?)`, row.table)
		if err != nil {
			t.Fatal(err)
		}
		var need []string
		for info.Next() {
			var name, def string
			var notNull, pk int
			if err := info.Scan(&name, &notNull, &def, &pk); err != nil {
				t.Fatal(err)
			}
			cols[name] = true
			if _, named := row.cols[name]; !named && notNull == 1 && def == "" {
				need = append(need, name)
			}
		}
		_ = info.Close()
		var names, marks []string
		var args []any
		for name := range row.cols {
			if !cols[name] {
				t.Logf("SEED %s has no column %s", row.table, name)
				continue
			}
			names, marks, args = append(names, name), append(marks, "?"), append(args, row.cols[name])
		}
		// #nosec G202 -- fixed names from this file.
		if _, err := db.Exec("INSERT INTO "+row.table+" ("+strings.Join(names, ",")+") VALUES ("+strings.Join(marks, ",")+")", args...); err != nil {
			var ddl string
			_ = db.QueryRow(`SELECT sql FROM sqlite_master WHERE name=?`, row.table).Scan(&ddl)
			t.Errorf("SEED %s: %v; missing %v\n%s", row.table, err, need, ddl)
		}
	}
	ten.ids["pageSlug"], ten.ids["pageFolderSlug"] = "page-"+ten.tag, "folder-"+ten.tag
	ten.ids["memberId"] = "wm-fence-" + ten.tag
	mustExec(t, db, `UPDATE agents SET avatar_svg=?,webhook_secret='enc' WHERE id=?`, "<svg>"+mark+"</svg>", agent)
	mustExec(t, db, `UPDATE pipelines SET definition_json=? WHERE id=?`, sweepRecipe(mark), ten.ids["pipelineId"])
}

func sweepRecipe(mark string) string {
	return `{"name":"sweep","steps":[{"id":"s","type":"agent_run","agent_slug":"x","prompt":"` + mark + `"}]}`
}

// sweepGhost is a tenant whose ids do not exist. A request that names the
// owner's thing must answer exactly as one that names nothing.
func sweepGhost(owner *fenceTenant) *fenceTenant {
	g := *owner
	g.tag, g.userID, g.ids = owner.tag+"9", owner.userID+"9", map[string]string{}
	for k, v := range owner.ids {
		g.ids[k] = v + "9"
	}
	return &g
}

// sweepAnswer is a reply without the id that was asked for.
func sweepAnswer(rr *httptest.ResponseRecorder, rt sweepRoute, whose *fenceTenant) string {
	body := rr.Body.String()
	for _, n := range rt.names {
		if v := sweepValue(whose, rt.pattern, n); n != "workspaceId" && len(v) > 2 {
			body = strings.ReplaceAll(body, v, "ID")
		}
	}
	return fmt.Sprint(rr.Code, " ", body)
}

// sweepValue says whose id a wildcard of a route takes. The name of the
// wildcard is not enough: {id} and {slug} mean something else in every family.
func sweepValue(ten *fenceTenant, path, name string) string {
	has := func(part string) bool { return strings.Contains(path, part) }
	key := ""
	switch name {
	case "slug":
		switch {
		case has("/pipelines/"):
			key = "pipelineSlug"
		case has("/page-folders/"):
			key = "pageFolderSlug"
		case has("/draft-key"):
			return "@" + ten.ids["page"]
		case has("/craft/"):
			return "craft-" + ten.tag
		case has("/artifact"):
			return "artifact-" + ten.tag
		case has("/design"):
			return "design-" + ten.tag
		case has("/document"):
			return "document-" + ten.tag
		case has("/crew-templates/"):
			return "template-" + ten.tag
		case has("/pages/"):
			key = "pageSlug"
		}
	case "id":
		if has("/auth/sessions/") {
			return ten.ids["userSession"]
		}
		longest := 0
		for part, k := range map[string]string{"/approvals/": "approval", "/automations/": "automation", "/hooks/": "hook", "/inbox/": "inboxId", "/notification-channels/": "channelId", "/consolidate/proposed/": "proposal", "/onboarding/proposals/": "onboarding", "/eval/runs/": "evalRun", "/pipeline-folders/": "routineFolder", "/pipeline-templates/": "routineTemplate", "/journal/": "journalId", "/port-expose/": "port", "/memory/versions/": "memoryVersionId", "/projects/": "projectId", "/checkpoints/": "checkpointId", "/escalations/": "escalationId", "/runs/": "runId", "/users/": "user", "/workflow-templates/": "workflowTemplate"} {
			if has(part) && len(part) > longest { // "/eval/runs/" also contains "/runs/"
				key, longest = k, len(part)
			}
		}
	case "attachmentId":
		key = "chatFile"
		if has("/issues/") {
			key = "issueFile"
		}
	case "integrationId":
		key = "integration"
		if has("/crews/") {
			key = "crewIntegration"
		} else if has("/agents/") {
			key = "mcpBinding"
		}
	case "runId":
		key = "runId"
		if has("/pipeline") || has("/restricted-routine") {
			key = "pipelineRun"
		} else if has("/issues/") {
			key = "issueRun"
		}
	case "memberId":
		key = "memberId"
		if has("/crews/") {
			key = "crewMember"
		} else if has("/capabilities") {
			return ten.userID
		}
	case "token":
		if has("/waitpoints/") {
			key = "waitpoint"
		}
	case "panelId":
		if ten.ids["panel"] == "" {
			return ""
		}
		return "panel-" + ten.tag
	case "requestId":
		key = "keeper"
		if has("/content-requests/") {
			key = "contentRequest"
		}
	case "agentId":
		key = "agentId"
		if has("/rehire") || has("/release") {
			key = "tempAgent"
		}
	case "credentialId":
		key = "credentialId"
		if has("/bedrock-assign") {
			key = "bedrock"
		}
	case "webhookId":
		key = "webhookId"
		if has("/pages/") {
			key = "pageWebhook"
		}
	case "assignmentId":
		key = "assignment" // the credential of an agent
		if strings.HasPrefix(path, "/api/v1/assignments/") {
			key = "handedRun"
		}
	case "fieldKey":
		return "region"
	case "stepId":
		return "s"
	case "collection":
		return "sales"
	case "document":
		return "row-" + ten.tag
	case "n", "seq", "version":
		return "1"
	case "anchor":
		key = "issueIdent"
	case "commentId":
		key = "comment"
		if has("/artifact/") {
			key = "artifactComment"
		}
	case "pageID":
		key = "page"
		if has("/page-ownership/") {
			return "documentPage-sweep-" + ten.tag
		}
	case "tokenId":
		if has("/cli-tokens/") {
			key = "spareToken"
		}
		if has("/public/") {
			key = "publicToken"
		}
	case "sessionId":
		key = "session"
		if has("/users/") {
			key = "userSession"
		}
	case "grantId":
		key = "grant"
		if has("/trust/") {
			key = "trust"
		}
	case "name":
		if has("/artifact-addresses/") {
			return "address-" + ten.tag
		}
		key = name
	case "subject_type":
		return "user"
	case "userId", "subject_id":
		return ten.userID
	default:
		key = map[string]string{"identifier": "issueIdent", "routineId": "pipelineId", "taskId": "task", "linkId": "link", "relationId": "relation", "folderId": "credentialFolder", "bindingId": "binding", "poolId": "pool", "invitationId": "invitation", "page": "pageSlug", "pendingId": "pending", "deliveryId": "delivery", "receiptId": "receipt", "workItemId": "work", "conversationId": "conversation", "shareId": "share", "fileId": "projectFile", "trashId": "trash", "request": "network", "versionId": "fileVersion", "rotationId": "rotation", "saveId": "memorySave", "operationId": "operation", "commentId": "comment", "templateId": "oldTemplate"}[name]
		if key == "" {
			key = name
		}
	}
	if key == "user" {
		return ten.userID
	}
	return ten.ids[key]
}

type sweepRoute struct {
	method, pattern string
	names           []string
}

// path fills a route. Every wildcard takes owner's id with foreign -1, and
// otherwise only the one at that place, the rest stays with the caller.
func (r sweepRoute) path(caller, owner *fenceTenant, foreign int) string {
	path := r.pattern
	for i, n := range r.names {
		value := caller.wsID
		if n != "workspaceId" {
			from := caller
			if foreign == -1 || foreign == i {
				from = owner
			}
			if value = sweepValue(from, r.pattern, n); value == "" {
				value = "x"
			}
		}
		path = strings.Replace(path, "{"+n+"}", value, 1)
	}
	return path
}

// sweepSnapshot is every row of the database that belongs to the tenant or
// names one of its things, by table.
func sweepSnapshot(t *testing.T, db *sql.DB, tag string) map[string]string {
	t.Helper()
	// The last use of a session is written a few seconds after its request.
	// Write what waits now, so it counts to the requests before this snapshot.
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if !sessions.FlushDeferredTouches(ctx) {
		t.Fatal("the last use of the sessions was not written")
	}
	out := map[string]string{}
	rows, err := db.Query(`SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' AND name NOT LIKE '%fts%'`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var n string
		_ = rows.Scan(&n)
		tables = append(tables, n)
	}
	_ = rows.Close()
	for _, table := range tables {
		// #nosec G202 -- names come from sqlite_master of the test database.
		data, err := db.Query("SELECT * FROM " + table)
		if err != nil {
			continue
		}
		cols, _ := data.Columns()
		var kept []string
		for data.Next() {
			vals, ptrs := make([]any, len(cols)), make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := data.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			mine := true
			for i, col := range cols {
				switch {
				case table == "cli_tokens" && col == "last_used_at":
					vals[i] = nil // the owner's own requests move it
				case table == "gdpr_actions" && col == "workspace_id":
					// A workspace's own log keeps the id it was asked about.
					mine = fmt.Sprintf("%s", vals[i]) == "ws-fence-"+tag
				}
			}
			if !mine {
				continue
			}
			line := fmt.Sprintf("%s", vals)
			if strings.Contains(line, "-fence-"+tag) || strings.Contains(line, "-sweep-"+tag) || strings.Contains(line, "FENCEMARK-"+strings.ToUpper(tag)) {
				kept = append(kept, line)
			}
		}
		_ = data.Close()
		sort.Strings(kept)
		out[table] = strings.Join(kept, "\n")
	}
	return out
}

func sweepDo(r *Router, who *fenceTenant, ws, method, pattern, path string) *httptest.ResponseRecorder {
	body := sweepBodies[method+" "+strings.TrimPrefix(pattern, "/api/v1")]
	if body == "" {
		body = "{}"
	}
	body = strings.NewReplacer("$USER", who.userID, "$AGENT", who.ids["agentId"], "$CREDENTIAL", who.ids["credentialId"]).Replace(body)
	query := "&path=work.txt&from=1&to=1&tier=crew&publication=1"
	if own, ok := sweepQueries[method+" "+strings.TrimPrefix(pattern, "/api/v1")]; ok {
		query = strings.NewReplacer("$AGENT", who.ids["agentId"], "$CHAT", who.ids["chatId"]).Replace(own)
	}
	if _, rest, ok := strings.Cut(path, "/pipelines/"); ok {
		// The draft of the routine in the address, whoever asks.
		slug, _, _ := strings.Cut(rest, "/")
		body = strings.ReplaceAll(body, "$DRAFT", "draft-"+slug)
	}
	req := httptest.NewRequest(method, path+"?workspace_id="+ws+query, strings.NewReader(body))
	ctx, cancel := context.WithTimeout(req.Context(), 5*time.Second)
	defer cancel()
	req = req.WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+who.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "sweep-"+who.tag)
	if strings.Contains(body, `"request_id":"sweep-0001"`) {
		req.Header.Set("Idempotency-Key", "sweep-0001")
	}
	if strings.Contains(pattern, "/provider-logins/pools/") {
		req.Header.Set("If-Match", `"1"`)
	}
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	return rr
}

// sweepArtifacts makes an artifact with data and a drawing the way a person
// does, so their routes have something to refuse.
// sweepChildren gives the tenant the records that hang off an artifact, an
// operation and an agent, for the routes that answer "none" without them.
func sweepChildren(t *testing.T, db *sql.DB, ten *fenceTenant) {
	t.Helper()
	const now = "2026-12-27T00:00:00Z"
	mark := "FENCEMARK-" + strings.ToUpper(ten.tag)
	var page string
	if err := db.QueryRow(`SELECT id FROM pages WHERE workspace_id=? AND slug=?`, ten.wsID, "artifact-"+ten.tag).Scan(&page); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `UPDATE artifact_addresses SET is_current=0 WHERE page_id=?`, page)
	mustExec(t, db, `INSERT INTO artifact_addresses(name,workspace_id,page_id,created_at) VALUES(?,?,?,?)`, "address-"+ten.tag, ten.wsID, page, now)
	pin := `{"mark":"` + mark + `"}`
	mustExec(t, db, `INSERT INTO artifact_library_pins(workspace_id,page_id,library_page_id,library_version,library_name,content,sha256,copied_by,copied_at) VALUES(?,?,?,1,?,?,?,?,?)`,
		ten.wsID, page, "library-sweep-"+ten.tag, mark, []byte(pin), fmt.Sprintf("%x", sha256.Sum256([]byte(pin))), "user:"+ten.userID, now)
	mustExec(t, db, `INSERT INTO chat_entity_refs(event_id,chat_id,operation_id,run_id,trigger_message_id,created_at) VALUES(?,?,?,?,'m',?)`,
		"ref-sweep-"+ten.tag, ten.ids["chatId"], ten.ids["operation"], ten.ids["runId"], now)
	mustExec(t, db, `INSERT INTO pipeline_drafts(id,workspace_id,slug,revision,base_pipeline_id,document_json,updated_by,created_at,updated_at) VALUES(?,?,?,1,?,?,?,?,?)`,
		"draft-"+ten.ids["pipelineSlug"], ten.wsID, ten.ids["pipelineSlug"], ten.ids["pipelineId"], pin, ten.userID, now, now)
	mustExec(t, db, `INSERT INTO artifact_content_consents(id,workspace_id,page_id,agent_id,granted_by_user_id,granted_at,collections_json) VALUES(?,?,?,?,?,?,'["sales"]')`,
		"consent-sweep-"+ten.tag, ten.wsID, page, ten.ids["agentId"], ten.userID, now)
	ten.ids["spareToken"] = "spare-" + ten.tag
	mustExec(t, db, `INSERT INTO cli_tokens(id,user_id,name,token_hash,created_at) VALUES(?,?,?,?,?)`, "spare-"+ten.tag, ten.userID, mark, "spare-"+ten.tag, now)
	var comment string
	if err := db.QueryRow(`SELECT id FROM artifact_project_comments WHERE page_id=?`, page).Scan(&comment); err != nil {
		t.Fatal(err)
	}
	ten.ids["artifactComment"] = comment
	mustExec(t, db, `INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES(?,?,?,?,?,'{}')`, "documentPage-sweep-"+ten.tag, ten.wsID, "document-"+ten.tag, mark, ten.userID)
	mustExec(t, db, `INSERT INTO documents(workspace_id,page_id,schema_version,snapshot,projection) VALUES(?,?,5,X'01',CAST('{}' AS BLOB))`, ten.wsID, "documentPage-sweep-"+ten.tag)
	mustExec(t, db, `INSERT INTO crew_templates(id,name,slug,agents_json,workspace_id) VALUES(?,?,?,'[{"name":"A","slug":"a"}]',?)`, "template-sweep-"+ten.tag, mark, "template-"+ten.tag, ten.wsID)
	version := filepath.Join(t.TempDir(), "version-"+ten.tag)
	if err := os.WriteFile(version, []byte(mark), 0o600); err != nil {
		t.Fatal(err)
	}
	ten.ids["sha"] = fmt.Sprintf("%x", sha256.Sum256([]byte(mark)))
	mustExec(t, db, `INSERT INTO memory_versions(id,workspace_id,path,tier,sha256,bytes,payload_ref) VALUES(?,?,'crews/x/AGENT.md','crew',?,?,?)`, "version-sweep-"+ten.tag, ten.wsID, ten.ids["sha"], len(mark), version)
	server := "composio-sweep-" + ten.tag
	mustExec(t, db, `INSERT INTO workspace_mcp_servers(id,workspace_id,name,display_name,endpoint,icon) VALUES(?,?,?,?,?,'composio')`,
		server, ten.wsID, "composio-"+ten.ids["agentId"]+"-gmail", mark, "https://mcp.example.com/v3/mcp?user_id="+mark)
	mustExec(t, db, `INSERT INTO agent_mcp_bindings(id,agent_id,mcp_server_id,mcp_server_scope) VALUES(?,?,?,'workspace')`, "composioBinding-sweep-"+ten.tag, ten.ids["agentId"], server)
}

func sweepArtifacts(t *testing.T, r *Router, ten *fenceTenant) {
	t.Helper()
	mark := "FENCEMARK-" + strings.ToUpper(ten.tag)
	for _, step := range []struct{ path, body string }{
		{"artifacts", `{"slug":"artifact-` + ten.tag + `","name":"` + mark + `",` + strings.TrimPrefix(strings.ReplaceAll(dashboardBody(0, "sales"), "Dashboard", mark), "{")},
		{"artifact-" + ten.tag + "/artifact/data/sales", `{"base_version":1,"documents":[{"id":"row-` + ten.tag + `","ifVersion":0,"value":{"note":"` + mark + `"}}]}`},
		{"artifact-" + ten.tag + "/artifact/comments", `{"version":1,"path":"index.html","selector":"#hero","quote":"` + mark + `","text":"` + mark + `","send_to_agent":false}`},
		{"design", `{"slug":"design-` + ten.tag + `","name":"` + mark + `"}`},
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/pages/"+step.path+"?workspace_id="+ten.wsID, strings.NewReader(step.body))
		req.Header.Set("Authorization", "Bearer "+ten.token)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code/100 != 2 {
			t.Errorf("SEED %s: %d %s", step.path, rr.Code, fenceTrim(rr.Body.String()))
		}
	}
}

func TestCrossWorkspaceEveryRoute(t *testing.T) {
	t.Run("stranger", func(t *testing.T) { sweepEveryRoute(t, "") })
	t.Run("member_there", func(t *testing.T) { sweepEveryRoute(t, "MEMBER") })
}

// sweepDB is a database file with the settings the server itself uses: durable
// artifact storage refuses to work on anything weaker.
func sweepDB(t *testing.T, root string) *sql.DB {
	t.Helper()
	data, err := os.ReadFile(testutil.MigratedTemplatePath(t))
	if err != nil {
		t.Fatal(err)
	}
	path := testutil.ActualEvidenceDBPath(t, filepath.Join(root, "sweep.db"))
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := database.Open("file:" + path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	drainBackgroundWork(t)
	return db.DB
}

const sweepEngineScript = "#!/bin/sh\nexit 9\n"

var sweepEngine = fmt.Sprintf("%x", sha256.Sum256([]byte(sweepEngineScript)))

// sweepRouter is a server with everything switched on that a test can give it,
// so a route answers about the caller and not about a missing part.
func sweepRouter(t *testing.T, db *sql.DB, root string, more ...RouterOption) *Router {
	t.Helper()
	engine := filepath.Join(root, "engine")
	if err := os.WriteFile(engine, []byte(sweepEngineScript), 0o700); err != nil { // #nosec G306 -- a stand-in program
		t.Fatal(err)
	}
	sockets, err := os.MkdirTemp("", "sweep-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockets) })
	secret := filepath.Join(sockets, "service.token")
	if err := os.WriteFile(secret, []byte("sweep-synthetic-document-service-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(outside.Close)
	bundle := strings.Repeat("c", 64)
	r, err := NewRouter(db, "this-is-a-32-char-test-secret-pad", newTestLogger(), append([]RouterOption{
		WithOutputBasePath(root), WithStoragePath(filepath.Join(root, "storage")),
		WithPageProjectsPath(filepath.Join(root, "projects")), WithMemoryVersionsBlobRoot(filepath.Join(root, "blobs")),
		WithDocumentAuthority(filepath.Join(sockets, "a.sock"), secret), WithDocumentService(filepath.Join(sockets, "s.sock")),
		WithComposioConfig(&config.ComposioConfig{Enabled: true, BaseURL: outside.URL}),
		WithCraftNativeHTTP(CraftNativeHTTPConfig{Enabled: true, Profiles: map[string]CraftNativeDocumentProfile{"wordcraft": {
			Application: "wordcraft", EngineRevision: strings.Repeat("a", 40), CLIPath: engine, CLISHA256: sweepEngine,
			EditorBundle: bundle, EditorURL: "/_editor/b/" + bundle + "/index.html",
		}}})}, more...)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Shutdown)
	r.PipelinesHandler.SetScheduleStore(pipeline.NewScheduleStore(db))
	r.PipelinesHandler.SetWebhookStore(pipeline.NewWebhookStore(db))
	r.PipelinesHandler.SetRunStore(pipeline.NewRunStore(db))
	r.PipelinesHandler.SetRunRegistry(pipeline.NewRunRegistry())
	r.PipelinesHandler.SetSignalRegistry(pipeline.NewSignalRegistry())
	r.PipelinesHandler.SetWaitpointStore(pipeline.NewSQLWaitpointStore(db))
	r.PipelinesHandler.SetRunner(fenceNoopRunner{})
	return r
}

func sweepEveryRoute(t *testing.T, roleThere string) {
	ensureEncryptionKey(t)
	root := t.TempDir()
	db := sweepDB(t, root)
	admin := fenceSeedTenant(t, db, "z")
	mustExec(t, db, `UPDATE users SET instance_role='ADMIN' WHERE id=?`, admin.userID)
	caller, owner := fenceSeedTenant(t, db, "a"), fenceSeedTenant(t, db, "b")
	sweepSeed(t, db, root, caller)
	sweepSeed(t, db, root, owner)
	for _, env := range []string{"CREWSHIP_ARTIFACT_PROJECTS_ENABLED", "CREWSHIP_ARTIFACT_DASHBOARD_DATA_ENABLED", "CREWSHIP_ARTIFACTS_DESIGN_ENABLED"} {
		t.Setenv(env, "true")
	}
	r := sweepRouter(t, db, root)
	registry := pipeline.NewRunRegistry()
	r.PipelinesHandler.SetRunRegistry(registry)
	for _, ten := range []*fenceTenant{caller, owner} {
		key, err := encryption.Encrypt("ak_" + ten.tag)
		if err != nil {
			t.Fatal(err)
		}
		mustExec(t, db, `INSERT INTO composio_settings (workspace_id,encrypted_api_key,label) VALUES (?,?,'')`, ten.wsID, key)
		sweepArtifacts(t, r, ten)
		sweepChildren(t, db, ten)
	}

	for _, ten := range []*fenceTenant{caller, owner} {
		_, done, err := registry.Acquire(context.Background(), pipeline.AcquireOpts{RunID: ten.ids["pipelineRun"], WorkspaceID: ten.wsID, PipelineID: ten.ids["pipelineId"], PipelineSlug: ten.ids["pipelineSlug"]})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(done)
	}

	var routes []sweepRoute
	for path, methods := range r.mux.Routes() {
		if !strings.HasPrefix(path, "/api/v1/") || strings.HasPrefix(path, "/api/v1/internal/") {
			continue
		}
		var names []string
		own := false
		for _, m := range fencePlaceholderRe.FindAllStringSubmatch(path, -1) {
			names = append(names, m[1])
			own = own || m[1] != "workspaceId"
		}
		if !own {
			continue
		}
		for _, m := range methods {
			routes = append(routes, sweepRoute{m, path, names})
		}
	}
	sort.Slice(routes, func(i, j int) bool { return routes[i].pattern+routes[i].method < routes[j].pattern+routes[j].method })

	control, content := map[string]int{}, map[string]string{}
	ghost := sweepGhost(owner)
	for _, rt := range routes {
		if rt.method == http.MethodGet {
			rr := sweepDo(r, owner, owner.wsID, rt.method, rt.pattern, rt.path(owner, owner, -1))
			control[rt.pattern], content[rt.pattern] = rr.Code, sweepAnswer(rr, rt, owner)
		}
	}
	if roleThere != "" {
		mustExec(t, db, `INSERT INTO workspace_members (id,workspace_id,user_id,role) VALUES ('wm-second',?,?,?)`, owner.wsID, caller.userID, roleThere)
	}
	// The owner's own requests above finish some of their writes later.
	before := sweepSnapshot(t, db, "b")
	for same, deadline := 0, time.Now().Add(10*time.Second); same < 3 && time.Now().Before(deadline); {
		time.Sleep(100 * time.Millisecond)
		now := sweepSnapshot(t, db, "b")
		if same++; !gomaps.Equal(now, before) {
			same = 0
		}
		before = now
	}
	type reply struct {
		code, answer string
		foreign      int
	}
	stranger := map[string][]reply{}
	for _, rt := range routes {
		var codes []reply
		tried := map[string]bool{rt.path(caller, caller, -1): true}
		for foreign := -1; foreign < len(rt.names); foreign++ {
			path := rt.path(caller, owner, foreign)
			if tried[path] {
				continue // the caller's own request, or one already sent
			}
			tried[path] = true
			rr := sweepDo(r, caller, caller.wsID, rt.method, rt.pattern, path)
			note := ""
			if strings.Contains(strings.ToUpper(rr.Body.String()), "FENCEMARK-B") {
				note = "!LEAK"
				t.Errorf("LEAK %s %s: %s", rt.method, path, fenceTrim(rr.Body.String()))
			}
			codes = append(codes, reply{fmt.Sprintf("%d%s", rr.Code, note), sweepAnswer(rr, rt, owner), foreign})
			if note != "" || rr.Code != http.StatusNotFound {
				t.Logf("LOOK %s %s foreign=%d %d%s %s", rt.method, path, foreign, rr.Code, note, fenceTrim(rr.Body.String()))
			}
		}
		if strings.Contains(rt.pattern, "{workspaceId}") {
			// The victim's workspace in the address, the caller's own in the
			// query: the higher role at home must not count there.
			path := strings.Replace(rt.path(caller, owner, -1), caller.wsID, owner.wsID, 1)
			rr := sweepDo(r, caller, caller.wsID, rt.method, rt.pattern, path)
			t.Logf("MIXED %s %s %d %s", rt.method, rt.pattern, rr.Code, fenceTrim(rr.Body.String()))
			if roleThere == "" {
				codes = append(codes, reply{fmt.Sprint(rr.Code), sweepAnswer(rr, rt, owner), -2})
			}
		}
		stranger[rt.method+" "+rt.pattern] = codes
	}
	after := sweepSnapshot(t, db, "b")
	for table, rows := range before {
		if rows != after[table] {
			t.Errorf("CHANGED %s\n- %s\n+ %s", table, fenceTrim(rows), fenceTrim(after[table]))
		}
	}
	for table, rows := range after {
		if _, ok := before[table]; !ok && rows != "" {
			t.Errorf("CHANGED new %s", table)
		}
	}
	// The same requests about things that do not exist, once the victim's rows
	// have been compared.
	nothing := map[string]string{}
	for _, rt := range routes {
		for _, c := range stranger[rt.method+" "+rt.pattern] {
			if c.foreign >= -1 {
				rr := sweepDo(r, caller, caller.wsID, rt.method, rt.pattern, rt.path(caller, ghost, c.foreign))
				nothing[fmt.Sprint(rt.method, rt.pattern, c.foreign)] = sweepAnswer(rr, rt, ghost)
			}
		}
	}
	// The owner's turn comes last, removals at the very end: what the owner may
	// change is gone afterwards.
	sort.SliceStable(routes, func(i, j int) bool {
		a, b := routes[i].method == http.MethodDelete, routes[j].method == http.MethodDelete
		if a != b {
			return b
		}
		depth := func(rt sweepRoute) int {
			if strings.Contains(rt.pattern, "/relations/") {
				return 99 // goes with its issue otherwise
			}
			return strings.Count(rt.pattern, "/")
		}
		return a && depth(routes[i]) > depth(routes[j])
	})
	shownProven, open := map[string]bool{}, map[string]sweepOpen{}
	for _, rt := range routes {
		code, body, answer := control[rt.pattern], "", content[rt.pattern]
		if rt.method != http.MethodGet {
			rr := sweepDo(r, owner, owner.wsID, rt.method, rt.pattern, rt.path(owner, owner, -1))
			code, body, answer = rr.Code, fenceTrim(rr.Body.String()), sweepAnswer(rr, rt, owner)
		}
		codes := stranger[rt.method+" "+rt.pattern]
		proven := len(codes) > 0 // nothing sent: no id to swap
		allRefused := proven
		var shown []string
		for _, c := range codes {
			refused := (c.code == "404" || c.code == "403") && (c.code != fmt.Sprint(code) || c.foreign == -2 && c.answer != answer)
			unseen := c.answer != "" && c.answer == nothing[fmt.Sprint(rt.method, rt.pattern, c.foreign)] && c.answer != answer
			if !refused && !unseen {
				proven = false
			}
			if c.code != "403" && c.code != "404" {
				allRefused = false
			}
			mark := ""
			if unseen {
				mark = "="
			}
			shown = append(shown, c.code+mark)
		}
		t.Logf("ROUTE %s %s owner=%d other=%s proven=%v %s", rt.method, rt.pattern, code, strings.Join(shown, ","), proven, body)
		name := rt.method + " " + strings.TrimPrefix(rt.pattern, "/api/v1/")
		if proven {
			shownProven[name] = true
		} else {
			open[name] = sweepOpen{code, len(codes) == 0, allRefused}
		}
	}
	sweepDecide(t, shownProven, open)
}

// sweepQueries replace the usual query where a route reads its own.
var sweepQueries = map[string]string{
	"GET /memory/versions/{sha}":                                                 "&path=crews/x/AGENT.md",
	"DELETE /pages/{slug}/artifact/content-access":                               "&agent_id=$AGENT",
	"DELETE /pages/{slug}/artifact/data/{collection}/{document}":                 "&version=1&if_version=1",
	"GET /pages/{slug}/artifact/data/{collection}/{document}/photos/{sha256}":    "&version=1",
	"DELETE /pages/{slug}/artifact/data/{collection}/{document}/photos/{sha256}": "&row_version=1",
	"GET /pages/{slug}/artifact/proposals/{proposal}/photos/{sha256}":            "&version=1",
	"GET /pages/{slug}/artifact/slides":                                          "&version=1",
	"GET /pages/{slug}/artifact/export.pdf":                                      "&version=1",
	"GET /pages/{slug}/craft/agent-access":                                       "&chat_id=$CHAT",
}

// sweepBodies are requests the owner could send. Without one a route may refuse
// the request before it looks at who asks.
var sweepBodies = map[string]string{
	"POST /workspaces/{workspaceId}/work-items/{workItemId}/resolve":             `{"state":"failed","generation":1,"runtime_stopped":true,"reason":"r"}`,
	"POST /pages/{slug}/artifact/comments/{commentId}/reply":                     `{"text":"hi","version":1,"needs_clarification":true}`,
	"POST /pages/{slug}/artifact/data/{collection}/{document}/photos/show":       `{"version":1,"shown":true}`,
	"POST /pages/{slug}/draft-key":                                               `{"human":"$USER","operation":"wrap","key":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}`,
	"DELETE /workspaces/{workspaceId}/pipelines/{slug}/draft":                    `{"id":"$DRAFT","revision":1}`,
	"POST /workspaces/{workspaceId}/pipelines/{slug}/publish":                    `{"id":"$DRAFT","revision":1}`,
	"PUT /crews/{crewId}/issues/{identifier}/review-policy":                      `{"revision":0,"client_review_required":true}`,
	"POST /workspaces/{workspaceId}/pipelines/{slug}/origin-binding":             `{"action":"clear","reason":"r","expected_origin_id":null}`,
	"POST /pages/{slug}/document/restore":                                        `{"page_id":"x","id":"x","schema":2,"epoch":"e","ifRev":0,"checkpoint":"x"}`,
	"POST /pages/{slug}/document/proposals/{proposal}/reject":                    `{"request_id":"sweep-0001","expected_rev":0}`,
	"POST /pages/{slug}/document/proposals/{proposal}/accept":                    `{"request_id":"sweep-0001","expected_rev":0}`,
	"PUT /pages/{slug}/artifact/tasks/{block}/{task}":                            `{"version":1,"done":true}`,
	"POST /pages/{slug}/application/actions/{panelId}/{actionId}":                `{"publication":1,"inputs":{}}`,
	"PUT /feature-flags/{key}/override":                                          `{"enabled":true}`,
	"POST /crew-templates/{slug}/deploy":                                         `{"crew_name":"n","crew_slug":"n"}`,
	"PATCH /agents/{agentId}/peers/{userId}":                                     `{"entry_id":"x","revision":1,"reason":"Next time, keep answers concise."}`,
	"POST /workspaces/{workspaceId}/projects/{projectId}/files":                  `{"name":"n.txt","expected_revision":0,"content_base64":"eA=="}`,
	"DELETE /workspaces/{workspaceId}/projects/{projectId}/files/{fileId}":       `{"expected_revision":1}`,
	"POST /conversations/{conversationId}/participants":                          `{"user_id":"$USER"}`,
	"POST /admin/keeper/requests/{requestId}/resolve":                            `{"decision":"DENY","reason":"no"}`,
	"PUT /agents/{agentId}/approval-owner":                                       `{"user_id":"$USER"}`,
	"PUT /agents/{agentId}/avatar":                                               `{"svg":"<svg xmlns=\"http://www.w3.org/2000/svg\"/>","avatar_svg":"<svg/>"}`,
	"POST /agents/{agentId}/chats/start":                                         `{"client_request_id":"sweep-0001","message":"hi","text":"hi"}`,
	"PUT /agents/{agentId}/files/save":                                           `{"path":"work.txt","content":"x"}`,
	"PATCH /agents/{agentId}/learning":                                           `{"enabled":false,"reason":"r"}`,
	"POST /agents/{agentId}/rehire":                                              `{"reason":"r"}`,
	"POST /approvals/{id}/decide":                                                `{"status":"denied"}`,
	"PUT /conversations/{conversationId}/activity":                               `{"issues":true,"routines":true}`,
	"POST /conversations/{conversationId}/continue":                              `{"kind":"group","title":"t","member_ids":["$USER"],"client_id":"sweep-0001"}`,
	"POST /conversations/{conversationId}/messages":                              `{"client_id":"sweep-0001","content":"hi"}`,
	"POST /conversations/{conversationId}/mute":                                  `{"muted":true}`,
	"PUT /credentials/{credentialId}/agent-delivery/exception":                   `{"reason":"needed"}`,
	"PUT /credentials/{credentialId}/allowed-hosts":                              `{"allowed_hosts":["example.com"]}`,
	"POST /credentials/{credentialId}/bedrock-assign":                            `{"agent_ids":["x"],"model":"anthropic.claude"}`,
	"POST /credentials/{credentialId}/rotate":                                    `{"value":"v2"}`,
	"PUT /credentials/{credentialId}/sensitivity":                                `{"sensitivity":"STANDARD"}`,
	"PUT /crew-connections/{connectionId}/file-access":                           `{"level":"read","expected_version":1}`,
	"POST /crews/{crewId}/files/grants":                                          `{"path":"work.txt","user_id":"$USER","level":"viewer"}`,
	"PUT /crews/{crewId}/files/save":                                             `{"path":"work.txt","content":"x"}`,
	"POST /crews/{crewId}/issues":                                                `{"title":"t"}`,
	"POST /crews/{crewId}/missions":                                              `{"title":"t","goal":"g","lead_agent_id":"$AGENT"}`,
	"PUT /crews/{crewId}/policy":                                                 `{"autonomy_level":"guided"}`,
	"POST /escalations/{escalationId}/supply":                                    `{"value":"v"}`,
	"POST /inbox/{id}/act":                                                       `{"action":"dismiss"}`,
	"PATCH /inbox/{id}":                                                          `{"state":"read"}`,
	"POST /journal/{id}/priority":                                                `{"priority":"high"}`,
	"PATCH /labels/{labelId}":                                                    `{"name":"n"}`,
	"POST /memory/versions/{sha}/restore":                                        `{"path":"AGENT.md","canonical_path":"AGENT.md","tier":"crew"}`,
	"POST /pages/{slug}/archive":                                                 `{"pages_version":1,"dry_run":true}`,
	"POST /pages/{slug}/unarchive":                                               `{"pages_version":1,"dry_run":true}`,
	"POST /pages/{slug}/return-private":                                          `{"pages_version":1,"dry_run":true}`,
	"POST /pages/{slug}/archive/delete":                                          `{"dry_run":true}`,
	"PUT /pages/{slug}/artifact/content-access":                                  `{"agent_id":"x"}`,
	"DELETE /pages/{slug}/artifact/content-access":                               `{"agent_id":"x"}`,
	"DELETE /admin/users/{userId}/data":                                          `{"reason":"asked for"}`,
	"POST /agents/{agentId}/chats/{chatId}/content-requests/{requestId}":         `{"decision":"decline"}`,
	"PATCH /agents/{agentId}/chats/{chatId}":                                     `{"title":"t"}`,
	"POST /agents/{agentId}/chats/{chatId}/craft-confirmations/{confirmationId}": `{"decision":"decline"}`,
	"POST /chats/{chatId}/network-requests/{request}/feedback":                   `{"reason":"r"}`,
	"POST /crews/{crewId}/issues/{identifier}/comments":                          `{"body":"b"}`,
	"POST /crews/{crewId}/issues/{identifier}/relations":                         `{"relation_type":"blocks","target_identifier":"FEN-1","target_id":"x"}`,
	"POST /crews/{crewId}/issues/{identifier}/review":                            `{"action":"approve"}`,
	"POST /crews/{crewId}/issues/{identifier}/work":                              `{"operation_id":"sweep-0001","revision":1,"action":"take_over","note":"n"}`,
	"POST /pages/{slug}/craft/presence":                                          `{"client":"tab-0001-sweep-0001"}`,
	"POST /pages/{slug}/document/presence":                                       `{"client":"tab-0001-sweep-0001"}`,
	"PUT /pages/{slug}/craft/agent-access":                                       `{"chat_id":"x","allowed":true}`,
	"POST /integrations/composio/agents/{agentId}/bind":                          `{"user_id":"someone","apps":[{"toolkit":"gmail"}]}`,
	"PATCH /workspaces/{workspaceId}/pipeline-runs/{runId}/metadata":             `{"set":{"k":"v"}}`,
	"POST /workspaces/{workspaceId}/pipeline-runs/{runId}/signal":                `{"event_type":"go"}`,
	"PUT /provider-logins/pools/{poolId}":                                        `{"name":"n","members":[{"credential_id":"$CREDENTIAL"}]}`,
	"POST /crews/{crewId}/network-requests/{request}/approve":                    `{"source":"cli"}`,
	"PUT /crews/{crewId}/services/{serviceName}/state":                           `{"desired_state":"stopped","expected_version":0}`,
	"PATCH /workspaces/{workspaceId}/members/{memberId}":                         `{"role":"MEMBER"}`,
	"POST /workspaces/{workspaceId}/page-ownership/{pageID}":                     `{"expected_owner_user_id":"$USER","successor_user_id":"$USER"}`,
	"POST /workspaces/{workspaceId}/pipeline-templates/{id}/use":                 `{"slug":"from-template","name":"n"}`,
	"POST /workspaces/{workspaceId}/pipelines/{slug}/rollback":                   `{"version":1}`,
	"POST /workspaces/{workspaceId}/pipelines/{slug}/step_run":                   `{"step_id":"s"}`,
	"POST /workspaces/{workspaceId}/pipelines/{slug}/trust":                      `{"step_id":"s","reason":"r"}`,
	"POST /chats/{chatId}/messages/{messageId}/reactions":                        `{"emoji":"x"}`,
	"PUT /credentials/{credentialId}/fields/{fieldKey}":                          `{"value":"v"}`,
	"PATCH /crews/{crewId}/integrations/{integrationId}/tools/{toolName}":        `{"enabled":false}`,
	"DELETE /page-folders/{slug}/pages/{page}":                                   `{"pages_version":1}`,
}
