package main

import (
	"encoding/base64"
	"slices"

	"github.com/crewship-ai/crewship/internal/ratelimitcfg"
)

// Keep the JSON contract intact for existing clients. Workbook profiles
// additionally accept raw files and return framed bytes on explicit opt-in.
func addWorkbookTransfers(routes map[string]DomainSchema, prefix string) {
	const media = "application/octet-stream"
	for _, path := range []string{"/initialize", "/document/save"} {
		key := "POST " + prefix + path
		route := routes[key]
		route.Parameters = append(route.Parameters, map[string]any{
			"name": "X-Craft-Metadata", "in": "header", "schema": map[string]any{"type": "string", "maxLength": 16384, "pattern": "^[A-Za-z0-9_-]+$"},
			"description": "Required for application/octet-stream. Unpadded base64url of the UTF-8 JSON request with bytes omitted. Only workbook Sheets support this encoding.",
		})
		route.AdditionalRequestSchemas = map[string]map[string]any{media: {"type": "string", "format": "binary", "description": "Raw XLSX or XLSM without gzip, up to 256 MiB. New uploads also follow uploads.file_mib (80 MiB by default)."}}
		routes[key] = route
	}
	for _, key := range []string{"GET " + prefix + "/document", "GET " + prefix + "/preview", "GET " + prefix + "/document/versions/{version}", "GET " + prefix + "/proposals/{proposalID}", "POST " + prefix + "/document/save", "POST " + prefix + "/document/reconcile"} {
		route := routes[key]
		route.StatusResponses = map[string]map[string]any{"200": {"content": map[string]any{
			"application/json": map[string]any{"schema": route.Response},
			media:              map[string]any{"schema": map[string]any{"type": "string", "format": "binary", "description": "With Accept: application/octet-stream, workbook reads and merged save receipts carry a four-byte unsigned big-endian metadata length, the UTF-8 JSON response without bytes, then the XLSX or XLSM. Proposal metadata also includes applicationId and format. Ordinary receipts remain JSON."}},
		}}}
		routes[key] = route
	}
	// The two reads an open page repeats. Both check and audit the read before they compare.
	for _, key := range []string{"GET " + prefix + "/document", "GET " + prefix + "/preview"} {
		route := routes[key]
		route.SuccessStatuses = append(slices.Clone(route.SuccessStatuses), "304")
		route.StatusResponses["304"] = map[string]any{"description": "The caller may still read this and already has exactly this answer"}
		route.Parameters = append(slices.Clone(route.Parameters), map[string]any{
			"name": "If-None-Match", "in": "header", "required": false, "schema": map[string]any{"type": "string"},
			"description": "The ETag of the answer the caller still shows. When the same request would get exactly that answer again, metadata included, it gets 304 without content. Access is checked and an administrator's read is audited as for the whole answer.",
		})
		routes[key] = route
	}
}

// The 32 MiB native JSON request limit does not bound a saved workbook
// returned as base64 to an older client.
func craftDocumentResponseBytes() map[string]any {
	return map[string]any{"type": "string", "format": "byte", "maxLength": base64.StdEncoding.EncodedLen(ratelimitcfg.MaxWorkbookMiB << 20), "description": "Complete file as base64. Workbook Sheets allow up to 256 MiB decoded. Other documents retain the 32 MiB limit."}
}

func craftNativeDocumentSchemaCatalog() (map[string]DomainSchema, map[string]any) {
	str := func() map[string]any { return map[string]any{"type": "string"} }
	ref := func(n string) map[string]any { return map[string]any{"$ref": "#/components/schemas/" + n} }
	obj := func(p map[string]any, required ...string) map[string]any {
		out := map[string]any{"type": "object", "properties": p, "additionalProperties": false}
		if len(required) > 0 {
			out["required"] = required
		}
		return out
	}
	version := func(zero bool) map[string]any {
		pattern := "^[1-9][0-9]{0,18}$"
		if zero {
			pattern = "^(0|[1-9][0-9]{0,18})$"
		}
		return map[string]any{"type": "string", "pattern": pattern, "maxLength": 19, "description": "Canonical bounded int64 decimal string; maximum 9223372036854775807. Never parse as a JavaScript number."}
	}
	pin := func() map[string]any { return map[string]any{"type": "string", "pattern": "^[a-f0-9]{64}$"} }
	hash := func() map[string]any { return map[string]any{"type": "string", "pattern": "^sha256:[a-f0-9]{64}$"} }
	bytes := func() map[string]any {
		return map[string]any{"type": "string", "format": "byte", "maxLength": 44739244, "description": "Base64 of the complete native document, at most 32 MiB decoded; never an HTML export."}
	}
	properties := func() map[string]any {
		return map[string]any{"workspaceId": str(), "pageId": str(), "applicationId": map[string]any{"type": "string", "enum": []string{"wordcraft", "gridcraft"}}, "enginePin": pin(), "sessionId": str(), "generation": version(false), "baseVersion": version(false), "editorRevision": map[string]any{"type": "string", "minLength": 1, "maxLength": 256, "description": "Opaque snapshot revision/RPC correlation binding, at most 256 UTF-8 bytes."}, "contentHash": hash(), "bytes": bytes(), "targetVersion": version(false)}
	}
	required := []string{"workspaceId", "pageId", "applicationId", "enginePin", "sessionId", "generation", "baseVersion"}
	// attemptId identifies one save attempt so a reconcile can retire it (#4899).
	attempt := func() map[string]any {
		p := properties()
		p["attemptId"] = map[string]any{"type": "string", "pattern": "^[A-Za-z0-9_-]{8,64}$", "description": "Client nonce of one save attempt. Required for real-time chat workbook saves and reconciliation. An exact committed attempt returns its original receipt even if the head advanced. A proved absent attempt is retired and answered with 410; a late save of it is refused with 409."}
		return p
	}
	snapshot := obj(attempt(), append(append([]string{}, required...), "editorRevision", "contentHash", "bytes")...)
	reconcile := obj(attempt(), append(append([]string{}, required...), "editorRevision", "contentHash")...)
	restore := obj(properties(), append(append([]string{}, required...), "targetVersion")...)
	receipt := properties()
	delete(receipt, "bytes")
	delete(receipt, "targetVersion")
	receipt["version"] = version(false)
	receipt["candidateHash"] = hash()
	receipt["durability"] = map[string]any{"type": "string", "enum": []string{"node"}}
	receipt["issuedBy"] = map[string]any{"type": "string", "enum": []string{"crewship"}}
	receipt["phase"] = map[string]any{"type": "string", "enum": []string{"committed"}}
	receipt["unchanged"] = map[string]any{"type": "boolean", "enum": []bool{true}, "description": "No version was created: version equals baseVersion, which already holds this snapshot."}
	receiptRequired := append(append([]string{}, required...), "editorRevision", "contentHash", "version", "candidateHash", "durability", "issuedBy", "phase")
	quota := obj(map[string]any{"usedBytes": version(true), "limitBytes": version(false), "warning": map[string]any{"type": "boolean"}, "level": map[string]any{"type": "string", "enum": []string{"none", "near", "critical", "full"}}, "retention": str()}, "usedBytes", "limitBytes", "warning", "retention")
	engineBuild := map[string]any{"type": "string", "description": "Qualified workbook engine build, when named by the installed package."}
	dropped := map[string]any{
		"type":        "array",
		"description": "Word document parts and markup namespaces omitted during import.",
		"items": obj(map[string]any{
			"part":       str(),
			"namespaces": map[string]any{"type": "array", "items": str()},
		}, "part", "namespaces"),
	}
	document := obj(map[string]any{"version": version(false), "bytes": craftDocumentResponseBytes(), "applicationId": properties()["applicationId"], "enginePin": pin(), "engineBuild": engineBuild, "editorBundle": pin(), "editorURL": str(), "format": map[string]any{"type": "string", "enum": []string{"xlsx", "xlsm"}}, "legacySource": map[string]any{"type": "boolean", "description": "The original native Sheet remains available for download."}, "quota": ref("NativeCraftDocumentQuota"), "importDropped": dropped}, "version", "bytes", "applicationId", "enginePin", "editorBundle", "editorURL", "quota")
	saveReceipt := map[string]any{}
	for k, v := range receipt {
		saveReceipt[k] = v
	}
	saveReceipt["signature_invalidated"] = map[string]any{"type": "boolean", "description": "A workbook Sheet only: its XML package signature was kept byte for byte but no longer matches the changed workbook; absent when it has none."}
	schemas := map[string]any{"NativeCraftSnapshotRequest": snapshot, "NativeCraftReconcileRequest": reconcile, "NativeCraftRestoreRequest": restore, "NativeCraftSnapshotReceipt": obj(saveReceipt, receiptRequired...), "NativeCraftDocumentQuota": quota, "NativeCraftDocument": document, "NativeCraftRestoreReceipt": obj(map[string]any{"version": version(false), "durability": receipt["durability"], "issuedBy": receipt["issuedBy"], "phase": receipt["phase"]}, "version", "durability", "issuedBy", "phase")}
	schemas["NativeCraftInitializeRequest"] = obj(map[string]any{"application_id": map[string]any{"type": "string", "enum": []string{"wordcraft", "gridcraft"}}, "bytes": bytes()}, "application_id", "bytes")
	schemas["NativeCraftInitializeReceipt"] = obj(map[string]any{"session_token": map[string]any{"type": "string", "pattern": "^[a-f0-9]{64}$", "description": "Private process-local human admission, issued only after atomic initialization. Never send to the editor iframe or local journal."}, "session_id": str(), "application_id": map[string]any{"type": "string", "enum": []string{"wordcraft", "gridcraft"}}, "page_id": str(), "generation": version(false), "version": map[string]any{"type": "string", "enum": []string{"1"}}, "contentHash": map[string]any{"type": "string", "pattern": "^sha256:[a-f0-9]{64}$", "description": "A workbook Sheet started from an uploaded file: that file's SHA-256, computed by the server."}, "format": map[string]any{"type": "string", "enum": []string{"xlsx", "xlsm"}, "description": "A workbook Sheet started from an uploaded file: the file's format."}, "chatRef": map[string]any{"type": "boolean", "description": "The Sheet was added to the chat named by X-Craft-Chat, in the transaction that stored version 1."}}, "session_token", "session_id", "application_id", "page_id", "generation", "version")
	integer := func() map[string]any { return map[string]any{"type": "integer", "format": "int64"} }
	nonnegative := func() map[string]any { return map[string]any{"type": "integer", "format": "int64", "minimum": 0} }
	enum := func(values ...string) map[string]any { return map[string]any{"type": "string", "enum": values} }
	array := func(items map[string]any) map[string]any { return map[string]any{"type": "array", "items": items} }
	rangeName := ref("NativeCraftSheetRange")
	presenceRanges := array(rangeName)
	presenceRanges["maxItems"] = 32
	mergeRanges := array(rangeName)
	mergeRanges["maxItems"] = 256
	schemas["NativeCraftSheetRange"] = obj(map[string]any{"sheet": str(), "a1": str()}, "sheet", "a1")
	schemas["NativeCraftSheetPresence"] = obj(map[string]any{
		"op_id": str(), "run_id": str(),
		"agent": obj(map[string]any{"id": str(), "name": str()}, "id", "name"),
		"phase": enum("started", "updated", "ended"), "ranges": presenceRanges, "ttl_ms": nonnegative(), "truncated": map[string]any{"type": "boolean"},
	}, "op_id", "run_id", "agent", "phase", "ranges", "ttl_ms")
	schemas["NativeCraftSheetPresenceSnapshot"] = obj(map[string]any{"operations": array(ref("NativeCraftSheetPresence"))}, "operations")
	schemas["NativeCraftMergedSheetSave"] = obj(map[string]any{
		"kind": enum("merged"),
		"submitted": obj(map[string]any{
			"attempt_id": map[string]any{"type": "string", "pattern": "^[A-Za-z0-9_-]{8,64}$"}, "base_version": version(false), "editor_revision": receipt["editorRevision"],
			"content_hash": receipt["contentHash"],
		}, "attempt_id", "base_version", "editor_revision", "content_hash"),
		"receipt": ref("NativeCraftSnapshotReceipt"), "head_content_hash": receipt["contentHash"],
		"bytes": craftDocumentResponseBytes(), "overlap": mergeRanges, "agent_ranges": mergeRanges,
		"head_ranges": map[string]any{"type": "array", "items": rangeName, "maxItems": 256,
			"description": "Proved net cell changes from the authorized head that are outside the effective agent ranges. Excludes the submitting attempt and inputs restored to their base."},
	}, "kind", "submitted", "receipt", "head_content_hash", "bytes", "overlap", "agent_ranges", "head_ranges")
	jobID := map[string]any{"type": "string", "pattern": "^[a-f0-9]{64}$"}
	schemas["NativeCraftWorkbookImportUpload"] = map[string]any{"type": "string", "format": "binary", "description": "Raw .xlsx workbook, up to 64 MiB."}
	schemas["NativeCraftWorkbookImportAccepted"] = obj(map[string]any{"id": jobID, "state": enum("converting")}, "id", "state")
	schemas["NativeCraftWorkbookImportLostCells"] = obj(map[string]any{
		"sheet": map[string]any{"type": "integer", "minimum": 1, "description": "One-based position in the source workbook."},
		"name":  str(), "kind": str(), "count": nonnegative(),
	}, "sheet", "name", "kind", "count")
	schemas["NativeCraftWorkbookImportArchive"] = obj(map[string]any{
		"entries": nonnegative(), "uncompressed_bytes": nonnegative(), "worksheets": nonnegative(),
		"cells": nonnegative(), "formulas": nonnegative(), "largest_part_elements": nonnegative(),
		"macros": map[string]any{"type": "boolean"}, "external_links": nonnegative(), "pivot_tables": nonnegative(),
		"charts": nonnegative(), "notes": array(str()),
	}, "entries", "uncompressed_bytes", "worksheets", "cells", "formulas", "largest_part_elements", "macros", "external_links", "pivot_tables", "charts")
	schemas["NativeCraftWorkbookImportStatus"] = obj(map[string]any{
		"id": jobID, "state": enum("converting", "ready", "failed"), "code": enum("not_xlsx", "too_large", "truncated", "failed"),
		"lost": array(ref("NativeCraftWorkbookImportLostCells")), "cells": nonnegative(), "document_bytes": nonnegative(),
		"archive": ref("NativeCraftWorkbookImportArchive"),
	}, "id", "state")
	// The response is the engine's workbook JSON itself. Keep the engine's
	// additional document and sheet fields open.
	schemas["NativeCraftWorkbookImportDocument"] = map[string]any{
		"type": "object", "required": []string{"sheets"},
		"properties": map[string]any{"sheets": array(map[string]any{
			"type": "object", "required": []string{"name"},
			"properties": map[string]any{"name": str()},
		})},
	}
	proposalState := map[string]any{"type": "string", "enum": []string{"open", "accepted", "rejected", "stale"}}
	schemas["NativeCraftDecider"] = obj(map[string]any{"actor_id": map[string]any{"type": "string", "description": "Recorded decider, `user:<id>` or `system:superseded`."}, "display_name": str(), "kind": map[string]any{"type": "string", "enum": []string{"human", "system"}}}, "actor_id", "display_name", "kind")
	schemas["NativeCraftProposal"] = obj(map[string]any{"id": map[string]any{"type": "string", "pattern": "^ncp_[a-f0-9]{24}$"}, "author": ref("NativeCraftHolder"), "base_version": integer(), "summary": map[string]any{"type": "string", "maxLength": 500}, "created_at": str(), "state": proposalState, "result_version": integer(), "decided_by": map[string]any{"allOf": []any{ref("NativeCraftDecider")}, "description": "Who decided a non-open proposal. kind human: the person who accepted or rejected it, or whose accept found the document content changed and recorded it stale. kind system (system:superseded): only when a newer proposal's sweep marked it stale before anyone decided. Absent while open."}, "decided_at": map[string]any{"type": "string", "format": "date-time", "description": "When the proposal was decided. Absent while open."}}, "id", "author", "base_version", "summary", "created_at", "state")
	schemas["NativeCraftProposalList"] = obj(map[string]any{"proposals": map[string]any{"type": "array", "maxItems": 16, "items": ref("NativeCraftProposal")}}, "proposals")
	schemas["NativeCraftProposalDocument"] = obj(map[string]any{"proposal": ref("NativeCraftProposal"), "bytes": craftDocumentResponseBytes(), "content_hash": hash(), "engine_pin": pin()}, "proposal", "bytes", "content_hash", "engine_pin")
	schemas["NativeCraftProposalAcceptRequest"] = obj(map[string]any{"sessionId": str(), "generation": version(false)}, "sessionId", "generation")
	schemas["NativeCraftProposalAcceptReceipt"] = obj(map[string]any{"proposal": ref("NativeCraftProposal"), "receipt": ref("NativeCraftSnapshotReceipt")}, "proposal", "receipt")
	routes := map[string]DomainSchema{}
	routes["POST /api/v1/pages/{slug}/craft/initialize"] = DomainSchema{Request: ref("NativeCraftInitializeRequest"), Response: ref("NativeCraftInitializeReceipt"), RequestRequired: true, SuccessStatuses: []string{"201"}, Parameters: []map[string]any{
		{"name": "X-Craft-Chat", "in": "header", "schema": str(), "description": "Optional chat owned by the caller. Attach the new Sheet in the same transaction as version 1."},
	}}
	// The crew's document made from a shared chat file: 201 with the
	// initialize receipt when this request made it, 200 with the document
	// when it exists. The server reads the stored file; no body.
	schemas["CrewSharedDocument"] = obj(map[string]any{"page_id": str(), "slug": str(), "application": map[string]any{"type": "string", "enum": []string{"gridcraft", "wordcraft", "pdfcraft", "cadcraft", "figcraft", "deckcraft"}}, "state": map[string]any{"type": "string", "enum": []string{"preparing", "ready"}}}, "page_id", "slug", "application", "state")
	routes["POST /api/v1/crews/{crewId}/shared-files/{attachmentId}/document"] = DomainSchema{
		NoRequest: true, Response: map[string]any{"oneOf": []any{ref("NativeCraftInitializeReceipt"), ref("CrewSharedDocument")}},
		SuccessStatuses: []string{"200", "201"}, ErrorStatuses: []string{"403", "404", "409", "413", "422", "502", "503"},
	}
	// A chat's file opened in its Craft application: 201 with the initialize
	// receipt when this request made the chat's document, 200 with it when it
	// exists. Out of the Artifacts library until /share.
	schemas["ChatAttachmentDocument"] = obj(map[string]any{"page_id": str(), "slug": str(), "application": map[string]any{"type": "string", "enum": []string{"gridcraft", "wordcraft", "pdfcraft", "cadcraft", "figcraft", "deckcraft"}}, "state": map[string]any{"type": "string", "enum": []string{"preparing", "ready"}}, "shared": map[string]any{"type": "boolean"}}, "page_id", "slug", "application", "state", "shared")
	chatDocPath := "/api/v1/agents/{agentId}/chats/{chatId}/attachments/{attachmentId}/document"
	routes["POST "+chatDocPath] = DomainSchema{
		NoRequest: true, Response: map[string]any{"oneOf": []any{ref("NativeCraftInitializeReceipt"), ref("ChatAttachmentDocument")}},
		SuccessStatuses: []string{"200", "201"}, ErrorStatuses: []string{"403", "404", "409", "413", "422", "502", "503"},
	}
	schemas["ChatAttachmentDocumentShareRequest"] = obj(map[string]any{"share_anyway": map[string]any{"type": "string", "pattern": "^[1-9][0-9]{0,18}$", "description": "Only for a Sheet with formulas Crewship cannot calculate, after 409 share_unconfirmed: the version it named."}})
	routes["POST "+chatDocPath+"/share"] = DomainSchema{
		Request: ref("ChatAttachmentDocumentShareRequest"), Response: ref("ChatAttachmentDocument"), SuccessStatuses: []string{"200"}, ErrorStatuses: []string{"400", "403", "404", "409", "422", "503"},
	}
	// The person's answer to an agent write that changes original content
	// (craft_call needs_confirmation, KONTRAKT 7b).
	confirmState := map[string]any{"type": "string", "enum": []string{"pending", "confirmed", "declined", "used", "expired"}}
	schemas["CraftAgentConfirmation"] = obj(map[string]any{"id": str(), "page_id": str(), "app": str(), "tool": str(), "base_version": map[string]any{"type": "integer", "minimum": 1},
		"summary": map[string]any{"type": "string", "maxLength": 500}, "state": confirmState, "expires_at": map[string]any{"type": "string", "format": "date-time"},
		"version": map[string]any{"type": "integer", "minimum": 1}, "reason": str(), "message": str()},
		"id", "page_id", "app", "tool", "base_version", "summary", "state", "expires_at")
	schemas["CraftAgentConfirmationAnswer"] = obj(map[string]any{"decision": map[string]any{"type": "string", "enum": []string{"confirm", "cancel"}}}, "decision")
	confirmPath := "/api/v1/agents/{agentId}/chats/{chatId}/craft-confirmations/{confirmationId}"
	routes["GET "+confirmPath] = DomainSchema{NoRequest: true, Response: ref("CraftAgentConfirmation"), SuccessStatuses: []string{"200"}, ErrorStatuses: []string{"403", "404"}}
	routes["POST "+confirmPath] = DomainSchema{Request: ref("CraftAgentConfirmationAnswer"), RequestRequired: true, Response: ref("CraftAgentConfirmation"), SuccessStatuses: []string{"200"}, ErrorStatuses: []string{"400", "403", "404", "409"}}
	importPath := "/api/v1/pages/{slug}/craft/import"
	jobPath := importPath + "/{id}"
	routes["POST "+importPath] = DomainSchema{
		Request: ref("NativeCraftWorkbookImportUpload"), RequestRequired: true, RequestMedia: []string{"application/octet-stream"},
		Response: ref("NativeCraftWorkbookImportAccepted"), SuccessStatuses: []string{"202"}, ErrorStatuses: []string{"400", "403", "404", "409", "413", "503"},
	}
	routes["GET "+jobPath] = DomainSchema{
		NoRequest: true, Response: ref("NativeCraftWorkbookImportStatus"), SuccessStatuses: []string{"200"}, ErrorStatuses: []string{"404"},
	}
	routes["GET "+jobPath+"/document"] = DomainSchema{
		NoRequest: true, Response: ref("NativeCraftWorkbookImportDocument"), SuccessStatuses: []string{"200"}, ErrorStatuses: []string{"404", "409"},
	}
	routes["POST "+jobPath+"/initialize"] = DomainSchema{
		NoRequest: true, Response: ref("NativeCraftInitializeReceipt"), SuccessStatuses: []string{"201"}, ErrorStatuses: []string{"400", "403", "404", "409", "413", "503"},
		Parameters: routes["POST /api/v1/pages/{slug}/craft/initialize"].Parameters,
	}
	add := func(method, path, req, res string) {
		d := DomainSchema{Response: ref(res), SuccessStatuses: []string{"200"}, NoRequest: req == "", Parameters: []map[string]any{{"name": "X-Craft-Session", "in": "header", "required": true, "schema": map[string]any{"type": "string", "pattern": "^[a-f0-9]{64}$"}, "description": "Private original-human admission for this exact Page; sessionId in JSON is the distinct public connection ID."}}}
		if req != "" {
			d.Request = ref(req)
			d.RequestRequired = true
		}
		routes[method+" /api/v1/pages/{slug}/craft/document"+path] = d
	}
	schemas["NativeCraftWorkbookMigrationReceipt"] = obj(map[string]any{"version": version(false)}, "version")
	add("POST", "/migrate-workbook", "", "NativeCraftWorkbookMigrationReceipt")
	add("GET", "/original-workbook", "", "NativeCraftDocument")
	original := routes["GET /api/v1/pages/{slug}/craft/document/original-workbook"]
	original.Response = map[string]any{"type": "string", "format": "binary", "description": "Exact original native Sheet JSON bytes, returned as an attachment."}
	routes["GET /api/v1/pages/{slug}/craft/document/original-workbook"] = original

	add("GET", "", "", "NativeCraftDocument")
	add("POST", "/save", "NativeCraftSnapshotRequest", "NativeCraftSnapshotReceipt")
	saveKey := "POST /api/v1/pages/{slug}/craft/document/save"
	save := routes[saveKey]
	concurrentSave := map[string]any{"oneOf": []any{ref("NativeCraftSnapshotReceipt"), ref("NativeCraftMergedSheetSave")}}
	save.Response = concurrentSave
	save.Parameters = append(save.Parameters,
		map[string]any{"name": "X-Craft-Touched", "in": "header", "schema": map[string]any{"type": "string"}, "description": "Workbook Sheet only. ASCII JSON list of at most 2000 sheet-qualified ranges, up to 64 KiB, or unknown."},
		map[string]any{"name": "X-Craft-Rebase", "in": "header", "schema": map[string]any{"type": "string", "enum": []string{"keep-local"}}, "description": "Workbook Sheet only. Audits an explicit choice to keep the local snapshot. The base still must equal the head."},
		map[string]any{"name": "X-Craft-Uncompressed-Length", "in": "header", "schema": map[string]any{"type": "string"}, "description": "Required with Content-Encoding: gzip. Exact JSON request length after decompression."},
	)
	routes[saveKey] = save
	add("POST", "/import", "NativeCraftSnapshotRequest", "NativeCraftSnapshotReceipt")
	add("POST", "/reconcile", "NativeCraftReconcileRequest", "NativeCraftSnapshotReceipt")
	reconcileKey := "POST /api/v1/pages/{slug}/craft/document/reconcile"
	reconcileRoute := routes[reconcileKey]
	reconcileRoute.Response = concurrentSave
	routes[reconcileKey] = reconcileRoute
	add("POST", "/restore", "NativeCraftRestoreRequest", "NativeCraftRestoreReceipt")
	schemas["NativeCraftUndoRequest"] = obj(map[string]any{"operation_id": map[string]any{"type": "string", "minLength": 1, "maxLength": 300, "description": "The operation_id of the agent change, as its apply result and the operations listing name it."}}, "operation_id")
	schemas["NativeCraftUndoReceipt"] = obj(map[string]any{"signature_invalidated": map[string]any{"type": "boolean", "description": "The workbook's XML package signature was kept byte for byte but no longer matches the changed workbook; absent when it has none."}, "version": version(false), "restored": map[string]any{"type": "integer", "minimum": 0, "description": "Cells that got their value from before the agent's change back."}, "skipped": map[string]any{"type": "integer", "minimum": 0, "description": "Cells kept because they were touched since the agent's change."}}, "version", "restored", "skipped")
	routes["GET /api/v1/pages/{slug}/craft/document/undo"] = DomainSchema{NoRequest: true, Response: ref("NativeCraftUndoReceipt"), SuccessStatuses: []string{"200"}}
	add("POST", "/undo", "NativeCraftUndoRequest", "NativeCraftUndoReceipt")
	undo := routes["POST /api/v1/pages/{slug}/craft/document/undo"]
	undo.SuccessStatuses = []string{"200", "201"}
	generationHeader := map[string]any{"name": "X-Craft-Generation", "in": "header", "required": true, "schema": map[string]any{"type": "string", "pattern": "^[1-9][0-9]{0,18}$"}, "description": "The edit lease generation the caller holds, or the generation of a writable real-time chat Sheet admission."}
	undo.Parameters = append(undo.Parameters, generationHeader)
	routes["POST /api/v1/pages/{slug}/craft/document/undo"] = undo
	schemas["NativeSheetActionRequest"] = obj(map[string]any{
		"sessionId": str(), "enginePin": str(), "baseVersion": version(false),
		"attemptId": map[string]any{"type": "string", "pattern": "^[A-Za-z0-9_-]{8,64}$"},
		"action":    map[string]any{"type": "string", "enum": []string{"insert_rows", "delete_rows", "insert_columns", "delete_columns", "sort", "undo"}},
		"sheet":     str(), "range": map[string]any{"type": "string", "description": "The row or column to insert before, or the inclusive range to delete, such as 3:5 or B:D. For sort, supply the whole list such as A1:D20."},
		"count":    map[string]any{"type": "integer", "minimum": 1, "description": "Insert only. Defaults to one."},
		"header":   map[string]any{"type": "boolean", "description": "Sort only. Keep the first row in place."},
		"language": map[string]any{"type": "string", "enum": []string{"cs", "sk", "en"}},
		"by":       map[string]any{"type": "array", "minItems": 1, "maxItems": 5, "items": obj(map[string]any{"column": str(), "order": map[string]any{"type": "string", "enum": []string{"asc", "desc"}}}, "column", "order")},
		"undoOf":   map[string]any{"type": "string", "description": "Undo only. The operationId of your own action at the current head."},
	}, "sessionId", "enginePin", "baseVersion", "attemptId", "action")
	schemas["NativeSheetActionReceipt"] = obj(map[string]any{"version": version(false), "baseVersion": version(false), "contentHash": str(), "operationId": str()}, "version", "baseVersion", "contentHash", "operationId")
	option := obj(map[string]any{"available": map[string]any{"type": "boolean"}, "reason": str()}, "available", "reason")
	hint := obj(map[string]any{"range": str(), "headings": map[string]any{"type": "array", "items": str()}, "header": map[string]any{"type": "boolean", "description": "True only when the first row looks like headings."}}, "range", "header")
	schemas["NativeSheetActions"] = obj(map[string]any{"sortHints": map[string]any{"type": "object", "additionalProperties": hint}, "version": version(false), "sheets": map[string]any{"type": "array", "items": str()}, "actions": obj(map[string]any{"insert_rows": option, "delete_rows": option, "insert_columns": option, "delete_columns": option, "sort": option}, "insert_rows", "delete_rows", "insert_columns", "delete_columns", "sort")}, "version", "sheets", "actions")
	add("POST", "/action", "NativeSheetActionRequest", "NativeSheetActionReceipt")
	add("GET", "/action", "", "NativeSheetActions")
	for _, method := range []string{"GET", "POST"} {
		key := method + " /api/v1/pages/{slug}/craft/document/action"
		route := routes[key]
		route.Parameters = append(route.Parameters, generationHeader)
		if method == "POST" {
			route.SuccessStatuses = []string{"200", "201"}
		} else {
			route.Response = map[string]any{"oneOf": []any{ref("NativeSheetActions"), ref("NativeSheetActionReceipt")}}
		}
		routes[key] = route
	}
	author := obj(map[string]any{"actorId": map[string]any{"type": "string", "description": "Recorded actor, `user:<id>`, `agent:<id>` or a system actor."}, "kind": map[string]any{"type": "string", "enum": []string{"human", "agent", "system"}}, "displayName": str()}, "actorId", "kind", "displayName")
	schemas["NativeCraftVersionAuthor"] = author
	schemas["NativeCraftVersionProposal"] = obj(map[string]any{"id": map[string]any{"type": "string", "pattern": "^ncp_[a-f0-9]{24}$"}, "author": ref("NativeCraftVersionAuthor")}, "id", "author")
	versionProposal := map[string]any{"allOf": []any{ref("NativeCraftVersionProposal")}, "description": "Present when a person saved this version by accepting an agent proposal: the version's author is that person (approver and writer), proposal.author is the agent."}
	schemas["NativeCraftVersion"] = obj(map[string]any{"version": version(false), "createdAt": str(), "author": ref("NativeCraftVersionAuthor"), "restoredFrom": version(false), "proposal": versionProposal, "current": map[string]any{"type": "boolean", "description": "True only for the newest version, the one the editor opens."}, "format": map[string]any{"type": "string", "enum": []string{"xlsx", "xlsm", "native"}, "description": "Workbook Sheets only: the version's file format; native marks a version from before workbook files (readable, not restorable)."}, "calculationWarning": map[string]any{"type": "string", "description": "Workbook Sheets only: results in this version may be missing or wrong, in words. Absent when nothing is known; a version is checked when it is opened, downloaded or shared."}, "contentHash": map[string]any{"type": "string", "pattern": "^sha256:[a-f0-9]{64}$", "description": "Workbook Sheets only: SHA-256 of the version's file."}, "size": map[string]any{"type": "string", "pattern": "^[0-9]+$", "description": "Workbook Sheets only: the version's file size in bytes."}}, "version", "createdAt", "author", "current")
	schemas["NativeCraftVersionList"] = obj(map[string]any{"currentVersion": version(false), "versions": map[string]any{"type": "array", "maxItems": 200, "description": "Newest first. Metadata only; never document bytes.", "items": ref("NativeCraftVersion")}, "truncated": map[string]any{"type": "boolean", "description": "True when older versions exist beyond this listing. They stay stored."}}, "currentVersion", "versions", "truncated")
	add("GET", "/versions", "", "NativeCraftVersionList")
	schemas["NativeCraftSheetCalculation"] = obj(map[string]any{
		"state":        map[string]any{"type": "string", "enum": []string{"current", "unchecked", "pending", "incomplete", "failed"}, "description": "current: the formula results in the stored file can be used. unchecked: nobody checked them yet, or the file was just saved from a checked one; canEdit says which. pending: they wait to be calculated. incomplete: some formulas cannot be calculated. failed: the calculation did not finish."},
		"version":      version(false),
		"message":      map[string]any{"type": "string", "description": "What to tell the person; absent when current."},
		"cell":         map[string]any{"type": "string", "description": "The first formula without a result, with its sheet."},
		"count":        map[string]any{"type": "integer", "minimum": 0, "description": "How many formulas have no result."},
		"canEdit":      map[string]any{"type": "boolean", "description": "The results do not stand in the way of editing. Says nothing about the caller's rights."},
		"confirmed":    map[string]any{"type": "boolean", "description": "This person decided to edit the Sheet anyway, in this editor."},
		"canRetry":     map[string]any{"type": "boolean"},
		"canConfirm":   map[string]any{"type": "boolean"},
		"canCalculate": map[string]any{"type": "boolean", "description": "The workbook is digitally signed and is calculated only after calculate_signed, which saves a new version whose signature is no longer valid."},
		"canRestore":   map[string]any{"type": "boolean", "description": "The caller can restore an earlier version although this one cannot be edited."},
	}, "state", "version", "canEdit")
	schemas["NativeCraftSheetCalculationRequest"] = obj(map[string]any{"action": map[string]any{"type": "string", "enum": []string{"retry", "calculate_signed", "edit_anyway", "share_anyway"}}, "version": version(false)}, "action", "version")
	add("GET", "/calculation", "", "NativeCraftSheetCalculation")
	add("POST", "/calculation", "NativeCraftSheetCalculationRequest", "NativeCraftSheetCalculation")
	opsVersion := obj(map[string]any{
		"version":               version(false),
		"base_version":          version(false),
		"actor_kind":            map[string]any{"type": "string", "enum": []string{"agent", "human", "system"}},
		"actor_name":            map[string]any{"type": "string", "description": "The display name of the agent, or of the person who undid an agent change, that saved this version; empty otherwise."},
		"operation_id":          str(),
		"engine_pin":            str(),
		"calculate":             map[string]any{"type": "string", "enum": []string{"saved", "calculated"}},
		"replayable":            map[string]any{"type": "boolean"},
		"ops":                   map[string]any{"type": "array", "items": map[string]any{"type": "object"}, "description": "The resolved engine commands (addresses and literals) the agent change applied, in order; present only when replayable. Carries cell content."},
		"digest":                str(),
		"signature_invalidated": map[string]any{"type": "boolean", "description": "The workbook's XML package signature was kept byte for byte but no longer matches the changed workbook; absent when it has none."},
	}, "version", "base_version", "actor_kind", "actor_name", "replayable")
	schemas["NativeCraftOperationsVersion"] = opsVersion
	schemas["NativeCraftOperations"] = obj(map[string]any{
		"from":              version(false),
		"to":                version(false),
		"head":              version(false),
		"head_content_hash": map[string]any{"type": "string", "pattern": "^sha256:[a-f0-9]{64}$", "description": "SHA-256 of the head's stored workbook bytes."},
		"replayable":        map[string]any{"type": "boolean", "description": "Every version after from has its operations, so they replay over the editor's own work."},
		"versions":          map[string]any{"type": "array", "maxItems": 50, "items": ref("NativeCraftOperationsVersion"), "description": "Oldest first, from+1 to the head."},
	}, "from", "to", "head", "head_content_hash", "replayable", "versions")
	add("GET", "/operations", "", "NativeCraftOperations")
	schemas["NativeCraftVersionDocument"] = obj(map[string]any{"version": version(false), "currentVersion": version(false), "current": map[string]any{"type": "boolean", "description": "True when this version is the current head."}, "createdAt": str(), "author": ref("NativeCraftVersionAuthor"), "restoredFrom": version(false), "proposal": versionProposal, "calculationWarning": map[string]any{"type": "string", "description": "Workbook Sheets only: results in this version may be missing or wrong, in words."}, "applicationId": properties()["applicationId"], "enginePin": pin(), "engineBuild": engineBuild, "editorBundle": pin(), "editorURL": str(), "format": map[string]any{"type": "string", "enum": []string{"xlsx", "xlsm", "native"}}, "bytes": craftDocumentResponseBytes()}, "version", "currentVersion", "current", "createdAt", "author", "applicationId", "enginePin", "editorBundle", "editorURL", "bytes")
	add("GET", "/versions/{version}", "", "NativeCraftVersionDocument")
	exportVersion := map[string]any{"name": "version", "in": "query", "required": false, "schema": map[string]any{"type": "string", "pattern": "^[1-9][0-9]{0,18}$"}, "description": "Saved version to export; omitted, the confirmed head. Needs the `craft_version_history` workspace flag, like Read Craft document version, except version 1 of a workbook Sheet: the file it was started from."}
	routes["GET /api/v1/pages/{slug}/craft/document/export.xlsx"] = DomainSchema{NoRequest: true, Response: map[string]any{"type": "string", "format": "binary"}, ResponseMedia: []string{"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"}, SuccessStatuses: []string{"200"}, Parameters: []map[string]any{routes["GET /api/v1/pages/{slug}/craft/document"].Parameters[0], exportVersion},
		SuccessHeaders: map[string]any{"X-Craft-Calculation": map[string]any{"description": "Whether the formula results in this file can be used; unchecked when that could not be found out.", "schema": map[string]any{"type": "string", "enum": []string{"current", "unchecked", "pending", "incomplete", "failed"}}}}}
	exportWordVersion := map[string]any{"name": "version", "in": "query", "required": false, "schema": exportVersion["schema"], "description": "Saved version to export; omitted, the confirmed head. Needs the `craft_version_history` workspace flag, like Read Craft document version."}
	routes["GET /api/v1/pages/{slug}/craft/document/export.docx"] = DomainSchema{NoRequest: true, Response: map[string]any{"type": "string", "format": "binary"}, ResponseMedia: []string{"application/vnd.openxmlformats-officedocument.wordprocessingml.document"}, SuccessStatuses: []string{"200"}, Parameters: []map[string]any{routes["GET /api/v1/pages/{slug}/craft/document"].Parameters[0], exportWordVersion},
		SuccessHeaders: map[string]any{"X-Craft-Import-Loss": map[string]any{"description": "What the import of the original file left out, so this file does not have it either: a comma-separated list of table-changes (tracked changes that insert, delete or merge table rows or cells), extension (extension markup) and unchecked (table changes could not be checked), or unknown when that could not be found out. Absent when nothing was left out.", "schema": map[string]any{"type": "string"}}}}
	session := map[string]any{"name": "X-Craft-Session", "in": "header", "required": true, "schema": map[string]any{"type": "string", "pattern": "^[a-f0-9]{64}$"}, "description": "Private original-human admission for this exact Page."}
	proposals := "/api/v1/pages/{slug}/craft/proposals"
	routes["GET "+proposals] = DomainSchema{NoRequest: true, Response: ref("NativeCraftProposalList"), SuccessStatuses: []string{"200"}, Parameters: []map[string]any{session}}
	routes["GET "+proposals+"/{proposalID}"] = DomainSchema{NoRequest: true, Response: ref("NativeCraftProposalDocument"), SuccessStatuses: []string{"200"}, Parameters: []map[string]any{session}}
	routes["POST "+proposals+"/{proposalID}/accept"] = DomainSchema{Request: ref("NativeCraftProposalAcceptRequest"), RequestRequired: true, Response: ref("NativeCraftProposalAcceptReceipt"), SuccessStatuses: []string{"200"}, Parameters: []map[string]any{session}}
	routes["POST "+proposals+"/{proposalID}/reject"] = DomainSchema{Request: ref("NativeCraftEmptyRequest"), Response: ref("NativeCraftProposal"), SuccessStatuses: []string{"200"}, Parameters: []map[string]any{session}}
	return routes, schemas
}
