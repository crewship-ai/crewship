package main

import (
	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/photo"
)

func artifactDashboardDataSchemaCatalog() (map[string]DomainSchema, map[string]any) {
	object := func(properties map[string]any, required ...string) map[string]any {
		return map[string]any{"type": "object", "properties": properties, "required": required, "additionalProperties": false}
	}
	counter := func(min int) map[string]any {
		return map[string]any{"type": "integer", "format": "int64", "minimum": min, "maximum": 9007199254740991}
	}
	text := func() map[string]any { return map[string]any{"type": "string"} }
	identifier := func() map[string]any {
		return map[string]any{"type": "string", "pattern": "^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$"}
	}
	described := func(schema map[string]any, text string) map[string]any {
		schema["description"] = text
		return schema
	}
	array := func(item string, max int) map[string]any {
		return map[string]any{"type": "array", "maxItems": max, "items": ref(item)}
	}
	value := map[string]any{"type": "object", "additionalProperties": true, "description": "At most 256 KiB of JSON; duplicate keys and nesting beyond 64 are rejected. Numbers are preserved without a floating-point conversion."}
	writeCounter := counter(0)
	writeCounter["maximum"] = 9007199254740990
	writeCounter["description"] = "Expected stored version of this document: 0 when it must not exist yet, otherwise its exact current version. Any mismatch rejects the whole batch with 409 artifact_data_conflict."
	writes := array("ArtifactDataWrite", 50)
	writes["minItems"] = 1
	writes["description"] = "1 to 50 documents with unique IDs; the whole request is limited to 1 MiB."
	schemas := map[string]any{
		"ArtifactDataWrite": object(map[string]any{"id": identifier(), "ifVersion": writeCounter, "value": value}, "id", "ifVersion", "value"),
		"ArtifactDataBatch": object(map[string]any{"base_version": described(counter(1), "Latest code version of the artifact. A different value returns 409 artifact_version_conflict and nothing is written."), "documents": writes, "run_id": described(map[string]any{"type": "string", "pattern": "^run_[a-f0-9]{24}$"}, "Optional active run owned by the authenticated producer. The run must still match the collection generation.")}, "base_version", "documents"),
		"ArtifactDataDocument": object(map[string]any{"id": identifier(), "version": described(counter(1), "Stored version of this document; 1 after the first write and incremented by every write."), "value": value, "updated_at": map[string]any{"type": "string", "format": "date-time"}, "source_label": described(text(), "Display attribution chosen by the server: You, Contributor, Agent or Former contributor. Account, agent and run identifiers are never returned."), "source_kind": map[string]any{"type": "string", "enum": []string{"human", "agent", "unknown"}},
			"author":        map[string]any{"allOf": []any{ref("ArtifactDataAuthor")}, "description": "Who wrote the document last. Only in a read, and only for an entry of a form with `author` in `app.json`, whose sender was told that the name is shown; such an entry holds `show_author` true. Absent when the person was erased or has no name."},
			"photos":        described(array("ArtifactEntryPhoto", 10), "Photos of the document in their order; left out when it has none. They are kept beside `value` and are never named in it."),
			"photos_shown":  described(map[string]any{"type": "boolean"}, "Clients of the App see the document as it is here. While false, a client sees neither this form of it nor its new photos; see `earlier_shown`. Present once the document had a photo, also when none is left, or once an agent wrote it after it had read what clients wrote; other documents are not held back. Absent while the App has no client, except in the answer to showing it."),
			"older_waiting": described(map[string]any{"type": "boolean"}, "Clients have not seen the document since before the server kept why. Present and true only for the owner signed in to the web, until the owner shows it or hides it."),
			"earlier_shown": described(map[string]any{"type": "boolean"}, "Present and true while `photos_shown` is false and clients go on seeing the document as its owner approved it last."),
			"kept_hidden":   described(map[string]any{"type": "boolean"}, "Present and true in data with a `waiting_set` for a document that the owner hid by itself; showing the set leaves it hidden."),
		}, "id", "version", "value", "updated_at", "source_label", "source_kind"),
		"ArtifactDataAuthor":   object(map[string]any{"name": described(text(), "Display name of the member; empty for an agent."), "kind": map[string]any{"type": "string", "enum": []string{"member", "agent"}}}, "name", "kind"),
		"ArtifactDataResponse": object(map[string]any{"collection": identifier(), "code_version": described(counter(1), "Code version whose dashboard.json declared the visible collections."), "documents": array("ArtifactDataDocument", 4096), "can_show_photos": described(map[string]any{"type": "boolean"}, "Present and true when the caller, the owner signed in to the web, may let clients see photos. Absent while the App has no client."), "has_clients": described(map[string]any{"type": "boolean"}, "Present and true when somebody outside the workspace can open the App now. Only for people who may change it, without names or numbers."), "waiting_set": described(ref("ArtifactWaitingSet"), "Only for the owner signed in to the web, while the rows of a chart or a number wait or are hidden: they are decided about as a whole.")}, "collection", "code_version", "documents"),
		"ArtifactWaitingSet": object(map[string]any{
			"digest": described(map[string]any{"type": "string"}, "Names the data as it was read; send it back to show exactly that."), "waiting": described(counter(0), "Documents that clients do not see as they are here."),
			"hidden": described(map[string]any{"type": "boolean"}, "The owner hid all of it; what is added stays hidden too."), "earlier_shown": described(map[string]any{"type": "boolean"}, "Clients see the data as the owner approved it last."),
			"refresh": map[string]any{"type": "string", "enum": []string{"running", "failed"}, "description": "The latest producer run is running, or failed and may have left the data incomplete."},
		}, "digest", "waiting", "hidden", "earlier_shown"),
		"ArtifactSetShow":           object(map[string]any{"digest": described(map[string]any{"type": "string"}, "`waiting_set.digest` of the read the owner looked at. Needed to show."), "shown": map[string]any{"type": "boolean"}}, "shown"),
		"ArtifactSetShown":          object(map[string]any{"shown": map[string]any{"type": "boolean"}}, "shown"),
		"ArtifactDataCollection":    object(map[string]any{"name": identifier(), "documents": map[string]any{"type": "integer", "minimum": 0, "maximum": 4096, "description": "Stored documents; a collection holds at most 4096."}, "bytes": map[string]any{"type": "integer", "minimum": 0, "maximum": 8388608, "description": "Stored JSON bytes; a collection holds at most 8 MiB."}}, "name", "documents", "bytes"),
		"ArtifactDataBatchResponse": object(map[string]any{"collection": identifier(), "code_version": described(counter(1), "Code version whose dashboard.json declared the visible collections."), "documents": array("ArtifactDataDocument", 50), "generation": described(map[string]any{"type": "integer", "format": "int64", "minimum": 0}, "The collection's data generation after this batch: the sum of its document versions, which only grows while a run is running. If run_id was supplied, name it as data_generation when you finish that run as succeeded.")}, "collection", "code_version", "documents", "generation"),
		"ArtifactDataRunStart":      object(map[string]any{"base_version": described(counter(1), "Latest code version; it must declare the collection."), "idempotency_key": described(map[string]any{"type": "string", "pattern": "^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$"}, "Repeating a key returns the same run with 200; a key used by another producer returns 409.")}, "base_version", "idempotency_key"),
		"ArtifactDataRunFinish":     object(map[string]any{"base_version": described(counter(1), "Latest code version; it must declare the collection."), "state": map[string]any{"type": "string", "enum": []string{"succeeded", "failed"}}, "reason": described(map[string]any{"type": "string", "maxLength": 2000}, "Only with state failed. Stored cleaned: control characters and common credential patterns removed, at most 500 bytes."), "data_generation": described(map[string]any{"type": "integer", "format": "int64", "minimum": 0}, "Required with state succeeded, refused with failed: the generation returned by the producer's last batch linked with run_id. It must equal the collection's current generation, or 409 artifact_data_run_generation."), "unchanged": described(map[string]any{"type": "boolean"}, "With state succeeded: the run verified that no data needed to change. Required when data_generation equals the run's start_generation, refused otherwise.")}, "base_version", "state"),
		"ArtifactDataRun":           object(map[string]any{"id": map[string]any{"type": "string", "pattern": "^run_[0-9a-f]{24}$"}, "collection": identifier(), "state": map[string]any{"type": "string", "enum": []string{"running", "succeeded", "failed"}}, "started_by": described(text(), "Display attribution chosen by the server: You, Contributor, Agent or Former contributor. The producer is the authenticated principal and is never accepted from the client."), "started_by_kind": map[string]any{"type": "string", "enum": []string{"human", "agent", "unknown"}}, "started_at": map[string]any{"type": "string", "format": "date-time"}, "code_version": described(counter(1), "The code version on which the run started."), "start_generation": described(map[string]any{"type": "integer", "format": "int64", "minimum": 0}, "The collection's data generation when the run started."), "finished_at": map[string]any{"type": "string", "format": "date-time"}, "finished_by": described(text(), "Who finished the run, as display attribution like started_by. Only the producer can finish a run as succeeded; any writer can finish it as failed."), "finished_by_kind": map[string]any{"type": "string", "enum": []string{"human", "agent", "unknown"}}, "data_generation": described(map[string]any{"type": "integer", "format": "int64", "minimum": 0}, "The collection's data generation when the run finished."), "partial": described(map[string]any{"type": "boolean"}, "True for a failed run during which the collection's data changed: batches apply as written, so some values may be from this run."), "failure_reason": described(text(), "Returned to the owner and editors only.")}, "id", "collection", "state", "started_by", "started_by_kind", "started_at", "code_version", "start_generation"),
		"ArtifactDataRunSummary":    object(map[string]any{"collection": identifier(), "latest": ref("ArtifactDataRun"), "last_attempt_at": map[string]any{"type": "string", "format": "date-time"}, "last_success_at": described(map[string]any{"type": "string", "format": "date-time"}, "Finish time of the newest retained succeeded run; absent when none succeeded."), "active_runs": described(array("ArtifactDataRun", artifacts.MaxDataRunsActive), "Every running run of the collection, newest first, so a run whose producer died stays findable. Returned to the owner and editors only.")}, "collection", "latest", "last_attempt_at"),
		"ArtifactDataRunError":      object(map[string]any{"error": text(), "code": text(), "blocking_runs": described(array("ArtifactDataRun", 16), "With 409 artifact_data_run_overlap: the runs that block this success. Any writer can finish one as failed.")}, "error"),
		"ArtifactDataRuns":          object(map[string]any{"code_version": counter(1), "stalled_after_seconds": described(map[string]any{"type": "integer", "format": "int64", "minimum": 60}, "Configured threshold after which clients show a running run as stalled (CREWSHIP_ARTIFACT_DATA_RUN_STALLED_AFTER, 1800 by default). A display default; the server never ends a run."), "runs": described(array("ArtifactDataRunSummary", 32), "One entry per collection declared in code_version that has at least one retained run.")}, "code_version", "stalled_after_seconds", "runs"),
		"ArtifactDataCollections":   object(map[string]any{"code_version": counter(1), "collections": described(array("ArtifactDataCollection", 32), "Collections declared by dashboard.json in code_version; an artifact has at most 32.")}, "code_version", "collections"),
	}
	schemas["ArtifactFormRequest"] = object(map[string]any{
		"version": described(counter(1), "The shared or the latest code version: the one the person has on screen. Another version answers 409 form_changed."),
		"key":     described(map[string]any{"type": "string", "pattern": "^[A-Za-z0-9_-]{16,64}$"}, "New for every filled-in form. The same key with the same answers is saved once, however often it is sent."),
		"values":  map[string]any{"type": "object", "additionalProperties": true, "description": "Answers by field name: text for text, long_text, date (YYYY-MM-DD) and choice, a number for number, true or false for yes_no. Leave out what is not filled in."},
	}, "version", "key", "values")
	schemas["ArtifactFormResponse"] = object(map[string]any{
		"id":       described(identifier(), "ID of the row in the collection of the form."),
		"repeated": described(map[string]any{"type": "boolean"}, "True when these answers had been saved before; nothing was written now."),
	}, "id", "repeated")
	schemas["ArtifactFormProblem"] = object(map[string]any{
		"field":   described(text(), "Name of the field; empty for a problem of the whole form."),
		"code":    map[string]any{"type": "string", "enum": []string{"required", "type", "characters", "long", "number", "date", "choice", "unknown", "empty"}},
		"message": text(),
		"limit":   described(map[string]any{"type": "integer"}, "With code long: the most characters allowed."),
	}, "field", "code", "message")
	schemas["ArtifactFormError"] = object(map[string]any{
		"error": text(), "code": text(),
		"problems": map[string]any{"type": "array", "items": ref("ArtifactFormProblem"), "description": "With code form_invalid: every problem of the answers."},
	}, "error")
	photoCopy := func(limit int) map[string]any {
		return object(map[string]any{"sha256": map[string]any{"type": "string", "pattern": "^[0-9a-f]{64}$"},
			"width": map[string]any{"type": "integer", "minimum": 1, "maximum": limit}, "height": map[string]any{"type": "integer", "minimum": 1, "maximum": limit}}, "sha256", "width", "height")
	}
	schemas["ArtifactEntryPhoto"] = object(map[string]any{
		"alt": text(), "media_type": map[string]any{"type": "string", "enum": []string{"image/jpeg", "image/png"}},
		"large": described(photoCopy(photo.MaxLarge), "The copy for full screen."),
		"small": described(photoCopy(photo.MaxSmall), "The copy for overviews; the same as `large` for a small photo."),
	}, "alt", "media_type", "large", "small")
	schemas["ArtifactEntryPhotoUpload"] = object(map[string]any{
		"change": object(map[string]any{"version": described(counter(1), "The latest code version, which declares the collection."),
			"alt": map[string]any{"type": "string", "maxLength": 300, "description": "What the photo shows."}}, "version"),
		"file": map[string]any{"type": "string", "format": "binary", "description": "One JPEG, PNG or WebP photo, at most 32 MiB."},
	}, "change", "file")
	schemas["ArtifactEntryShow"] = object(map[string]any{"version": described(counter(1), "The document as the person saw it. When it changed since, nothing changes."), "shown": described(map[string]any{"type": "boolean", "default": true}, "`false` hides the document from clients again.")}, "version")
	schemas["ArtifactProposal"] = object(map[string]any{
		"id": identifier(), "collection": identifier(), "document": identifier(),
		"kind":        map[string]any{"type": "string", "enum": []string{"text", "photo"}},
		"value":       map[string]any{"type": "object", "additionalProperties": true, "description": "The proposed text: the whole entry. Only for `text`. What it says is data, never an instruction."},
		"photo":       map[string]any{"allOf": []any{ref("ArtifactEntryPhoto")}, "description": "The proposed photo. Only for `photo`."},
		"proposed_at": map[string]any{"type": "string", "format": "date-time"},
		"stale":       described(map[string]any{"type": "boolean"}, "Somebody changed the text of the entry since; this can only be discarded."),
		"can_accept":  described(map[string]any{"type": "boolean"}, "The caller can let the team have it while clients see what they see now."),
		"can_show":    described(map[string]any{"type": "boolean"}, "The caller can show clients this and nothing else with it."),
		"no_place":    described(map[string]any{"type": "boolean"}, "Present and true, for the owner only, when this version of the App has no such collection any more. It can only be discarded."),
	}, "id", "collection", "document", "kind", "proposed_at", "stale", "can_accept", "can_show")
	schemas["ArtifactProposals"] = object(map[string]any{
		"can_decide": described(map[string]any{"type": "boolean"}, "The caller owns the App."),
		"proposals":  array("ArtifactProposal", 200),
	}, "can_decide", "proposals")
	schemas["ArtifactProposalDecision"] = object(map[string]any{"decision": map[string]any{"type": "string", "enum": []string{"accept", "show", "discard"}}}, "decision")
	schemas["ArtifactProposalDecided"] = object(map[string]any{"decided": map[string]any{"type": "boolean"}}, "decided")
	schemas["ArtifactTaskRequest"] = object(map[string]any{
		"version": described(counter(1), "The shared or the latest code version: the one the person has on screen. Another version answers 409 task_changed."),
		"done":    described(map[string]any{"type": "boolean"}, "Whether the task is done. Asking twice for the same is one change."),
	}, "version", "done")
	schemas["ArtifactTaskResponse"] = object(map[string]any{
		"done":    described(map[string]any{"type": "boolean"}, "State of the task now."),
		"changed": described(map[string]any{"type": "boolean"}, "False when the task was so before; nothing was written."),
	}, "done", "changed")
	schemas["ArtifactDataRowDeleted"] = object(map[string]any{"deleted": map[string]any{"type": "boolean"}}, "deleted")
	routes := map[string]DomainSchema{
		"POST /api/v1/pages/{slug}/artifact/forms/{form}": {
			Request: ref("ArtifactFormRequest"), RequestRequired: true, Response: ref("ArtifactFormResponse"), SuccessStatuses: []string{"200"},
			ErrorResponse: ref("ArtifactFormError"), ErrorMedia: []string{"application/json"}, ErrorStatuses: []string{"400", "401", "403", "404", "409", "413", "429", "500", "503", "507"},
		},
		"GET /api/v1/pages/{slug}/artifact/data/{collection}/{document}/photos/{sha256}": {
			NoRequest: true, Response: map[string]any{"type": "string", "format": "binary"}, ResponseMedia: []string{"image/jpeg", "image/png"}, SuccessStatuses: []string{"200", "206"},
			ErrorResponse: ref("ArtifactProjectError"), ErrorMedia: []string{"application/json"}, ErrorStatuses: []string{"400", "401", "403", "404", "500", "503"},
		},
		"POST /api/v1/pages/{slug}/artifact/data/{collection}/{document}/photos/add": {
			Request: ref("ArtifactEntryPhotoUpload"), RequestRequired: true, RequestMedia: []string{"multipart/form-data"}, Response: ref("ArtifactDataDocument"), SuccessStatuses: []string{"200"},
			ErrorResponse: ref("ArtifactProjectError"), ErrorMedia: []string{"application/json"}, ErrorStatuses: []string{"400", "401", "403", "404", "409", "413", "422", "500", "503", "507"},
		},
		"DELETE /api/v1/pages/{slug}/artifact/data/{collection}/{document}/photos/{sha256}": {
			NoRequest: true, Response: ref("ArtifactDataDocument"), SuccessStatuses: []string{"200"},
			ErrorResponse: ref("ArtifactProjectError"), ErrorMedia: []string{"application/json"}, ErrorStatuses: []string{"400", "401", "403", "404", "409", "500", "503"},
		},
		"POST /api/v1/pages/{slug}/artifact/data/{collection}/{document}/photos/show": {
			Request: ref("ArtifactEntryShow"), RequestRequired: true, Response: ref("ArtifactDataDocument"), SuccessStatuses: []string{"200"},
			ErrorResponse: ref("ArtifactProjectError"), ErrorMedia: []string{"application/json"}, ErrorStatuses: []string{"400", "401", "403", "404", "409", "500", "503"},
		},
		"POST /api/v1/pages/{slug}/artifact/data/{collection}/show": {
			Request: ref("ArtifactSetShow"), RequestRequired: true, Response: ref("ArtifactSetShown"), SuccessStatuses: []string{"200"},
			ErrorResponse: ref("ArtifactProjectError"), ErrorMedia: []string{"application/json"}, ErrorStatuses: []string{"400", "401", "403", "404", "409", "500", "503"},
		},
		"GET /api/v1/pages/{slug}/artifact/proposals": {
			NoRequest: true, Response: ref("ArtifactProposals"), SuccessStatuses: []string{"200"},
			ErrorResponse: ref("ArtifactProjectError"), ErrorMedia: []string{"application/json"}, ErrorStatuses: []string{"400", "401", "403", "404", "409", "500", "503"},
		},
		"GET /api/v1/pages/{slug}/artifact/proposals/{proposal}/photos/{sha256}": {
			NoRequest: true, Response: map[string]any{"type": "string", "format": "binary"}, ResponseMedia: []string{"image/jpeg", "image/png"}, SuccessStatuses: []string{"200", "206"},
			ErrorResponse: ref("ArtifactProjectError"), ErrorMedia: []string{"application/json"}, ErrorStatuses: []string{"400", "401", "403", "404", "409", "500", "503"},
		},
		"POST /api/v1/pages/{slug}/artifact/proposals/{proposal}": {
			Request: ref("ArtifactProposalDecision"), RequestRequired: true, Response: ref("ArtifactProposalDecided"), SuccessStatuses: []string{"200"},
			ErrorResponse: ref("ArtifactProjectError"), ErrorMedia: []string{"application/json"}, ErrorStatuses: []string{"400", "401", "403", "404", "409", "413", "500", "503", "507"},
		},
		"PUT /api/v1/pages/{slug}/artifact/tasks/{block}/{task}": {
			Request: ref("ArtifactTaskRequest"), RequestRequired: true, Response: ref("ArtifactTaskResponse"), SuccessStatuses: []string{"200"},
			ErrorResponse: ref("ArtifactProjectError"), ErrorMedia: []string{"application/json"}, ErrorStatuses: []string{"400", "401", "403", "404", "409", "413", "429", "500", "503", "507"},
		},
		"DELETE /api/v1/pages/{slug}/artifact/data/{collection}/{document}": {
			NoRequest: true, Response: ref("ArtifactDataRowDeleted"), SuccessStatuses: []string{"200"},
			ErrorResponse: ref("ArtifactProjectError"), ErrorMedia: []string{"application/json"}, ErrorStatuses: []string{"400", "401", "403", "404", "409", "500", "503"},
		},
	}
	for _, entry := range []struct{ method, path, response string }{
		{"GET", "/api/v1/pages/{slug}/artifact/data", "ArtifactDataCollections"},
		{"GET", "/api/v1/pages/{slug}/artifact/data/{collection}", "ArtifactDataResponse"},
		{"POST", "/api/v1/pages/{slug}/artifact/data/{collection}", "ArtifactDataBatchResponse"},
	} {
		schema := DomainSchema{NoRequest: entry.method == "GET", Response: ref(entry.response), SuccessStatuses: []string{"200"}, ErrorResponse: ref("ArtifactProjectError"), ErrorMedia: []string{"application/json"}, ErrorStatuses: []string{"400", "401", "403", "404", "409", "413", "500", "503"}}
		if entry.method == "POST" {
			schema.Request = ref("ArtifactDataBatch")
			schema.RequestRequired = true
		}
		routes[entry.method+" "+entry.path] = schema
	}
	for _, entry := range []struct{ method, path, request, response string }{
		{"GET", "/api/v1/pages/{slug}/artifact/data-runs", "", "ArtifactDataRuns"},
		{"POST", "/api/v1/pages/{slug}/artifact/data/{collection}/runs", "ArtifactDataRunStart", "ArtifactDataRun"},
		{"POST", "/api/v1/pages/{slug}/artifact/data/{collection}/runs/{run}", "ArtifactDataRunFinish", "ArtifactDataRun"},
	} {
		schema := DomainSchema{NoRequest: entry.request == "", Response: ref(entry.response), SuccessStatuses: []string{"200"}, ErrorResponse: ref("ArtifactProjectError"), ErrorMedia: []string{"application/json"}, ErrorStatuses: []string{"400", "401", "403", "404", "409", "500", "503"}}
		if entry.request != "" {
			schema.Request = ref(entry.request)
			schema.RequestRequired = true
		}
		if entry.request == "ArtifactDataRunFinish" {
			schema.ErrorResponse = ref("ArtifactDataRunError")
		}
		if entry.request == "ArtifactDataRunStart" {
			schema.SuccessStatuses = []string{"200", "201"}
			schema.ErrorStatuses = append(schema.ErrorStatuses, "413")
		}
		routes[entry.method+" "+entry.path] = schema
	}
	return routes, schemas
}
