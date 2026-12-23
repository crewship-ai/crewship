package main

// artifactClientsSchemaCatalog describes client links: what a person without
// an account reaches under /api/v1/client, and how members manage it.
func artifactClientsSchemaCatalog() (map[string]DomainSchema, map[string]any) {
	object := func(properties map[string]any, required ...string) map[string]any {
		return map[string]any{"type": "object", "properties": properties, "required": required, "additionalProperties": false}
	}
	described := func(schema map[string]any, text string) map[string]any {
		schema["description"] = text
		return schema
	}
	text := func() map[string]any { return map[string]any{"type": "string"} }
	flag := func() map[string]any { return map[string]any{"type": "boolean"} }
	when := func() map[string]any { return map[string]any{"type": "string", "format": "date-time"} }
	count := func(min int) map[string]any {
		return map[string]any{"type": "integer", "format": "int64", "minimum": min}
	}
	oneOf := func(values ...string) map[string]any { return map[string]any{"type": "string", "enum": values} }
	list := func(item map[string]any) map[string]any { return map[string]any{"type": "array", "items": item} }
	key := func() map[string]any {
		return described(map[string]any{"type": "string", "pattern": "^[A-Za-z0-9_-]{16,64}$"}, "New for everything that is sent. The same key with the same content is saved once, however often it is sent.")
	}
	values := func() map[string]any {
		return map[string]any{"type": "object", "additionalProperties": true, "description": "Answers by field name: text for text, long_text, date (YYYY-MM-DD) and choice, a number for number, true or false for yes_no."}
	}
	revision := func() map[string]any {
		return described(count(0), "Revision of the answers on screen; 0 before the first save. Another one answers 409 client_answers_changed.")
	}
	fields := func() map[string]any {
		return map[string]any{"type": "object", "additionalProperties": list(text()), "description": "Fields by collection."}
	}
	sent := func() map[string]any {
		return object(map[string]any{
			"sent_at": when(), "version": described(count(1), "Version of the App whose form was answered."), "values": values(),
			"questions": described(list(object(map[string]any{"name": text(), "label": text(), "kind": text()}, "name", "label", "kind")), "The questions as they were worded."),
		}, "sent_at", "version", "values", "questions")
	}
	missing := func() map[string]any {
		return map[string]any{"type": "object", "additionalProperties": count(1), "description": "How many things the PDF does not show, by kind: image, solid, external, sheet or other."}
	}
	pdf := func(more map[string]any, required ...string) map[string]any {
		properties := map[string]any{"sha256": text(), "size": count(0), "pages": described(count(1), "The model and every sheet with something on it.")}
		for name, schema := range more {
			properties[name] = schema
		}
		return object(properties, append([]string{"sha256", "size", "pages"}, required...)...)
	}
	photoCopy := func() map[string]any {
		return object(map[string]any{"sha256": text(), "width": count(1), "height": count(1), "url": described(text(), "Where the reader of this response gets the photo; use it as it is.")}, "sha256", "width", "height", "url")
	}
	drawing := object(map[string]any{
		"path": described(text(), "The attached DXF."), "title": described(text(), "What the App calls it. Not set in the approved release."),
		"state":  described(oneOf("pending", "ready", "refused", "unavailable"), "Only a ready one can be approved. unavailable means that the server has no CAD application."),
		"reason": described(oneOf("unreadable", "incomplete", "dimension", "too_large", "timeout", "engine", "server", "storage", "space"), "Why it was refused."),
		"dimensions": map[string]any{"type": "array", "maxItems": 5, "description": "The first dimensions the PDF would show with another number.", "items": object(map[string]any{
			"kind": oneOf("length", "angle", "diameter", "radius", "ordinate"), "value": text(), "layer": text(),
		}, "kind", "value")},
		"unchecked_dimensions": described(count(0), "Dimensions that could not be verified. Tell the owner before the approval."),
		"missing":              missing(),
		"pdf":                  pdf(nil),
	}, "path", "state", "unchecked_dimensions", "missing")
	linkOptions := map[string]any{
		"expires_in_days": map[string]any{"type": "integer", "minimum": 1, "maximum": 365, "default": 30},
		"code":            described(map[string]any{"type": "string", "maxLength": 72}, "Access code of at least 6 characters, told to the client another way. An empty one removes the code of an existing link."),
		"send_email":      described(map[string]any{"type": "boolean", "default": true}, "Mail the link. With false the link is in the answer."),
	}
	create := map[string]any{"clients": map[string]any{"type": "array", "minItems": 1, "maxItems": 20, "items": object(map[string]any{
		"email": map[string]any{"type": "string", "format": "email", "maxLength": 254},
		"name":  described(map[string]any{"type": "string", "maxLength": 80}, "What the client is called in the App; the address without one."),
	}, "email")}}
	for name, schema := range linkOptions {
		create[name] = schema
	}
	schemas := map[string]any{
		"ArtifactClientOpenRequest": object(map[string]any{
			"token": described(text(), "The part of the link behind #."),
			"code":  described(text(), "Access code, when the link has one."),
		}, "token"),
		"ArtifactClientOpened": object(map[string]any{"opened": flag(), "expires_at": described(when(), "When this device has to open the link again.")}, "opened", "expires_at"),
		"ArtifactClientClosed": object(map[string]any{"closed": flag()}, "closed"),
		"ArtifactClientApp": object(map[string]any{
			"name": described(text(), "The title in app.json of the approved version."), "shared_by": described(text(), "Name of the workspace. Left out for a public link."),
			"release": described(count(1), "Goes back with every save."), "version": count(1),
			"files": described(list(object(map[string]any{"path": text(), "content": text(), "media_type": text()}, "path", "content", "media_type")), "app.json and, when it names collections, a dashboard.json with only those."),
			"attachments": described(list(object(map[string]any{
				"path": text(), "sha256": text(), "size": count(0), "media_type": text(),
				"inline": described(flag(), "False: the file is only a download."),
				"url":    described(text(), "Where the reader of this response gets the file; use it as it is."),
			}, "path", "sha256", "size", "media_type", "inline", "url")), "Approved files. The original of a drawing is one of them only when the owner approved it."),
			"drawings": described(list(pdf(map[string]any{
				"path": described(text(), "The file a drawing block of app.json names."), "missing": missing(),
				"unchecked_dimensions": described(count(0), "Dimensions that could not be verified, counted when the owner approved. Tell the client to have them confirmed."),
				"url":                  described(text(), "Where the reader of this response gets the PDF; use it as it is."),
			}, "path", "unchecked_dimensions", "missing", "url")), "The PDF of each drawing block, as it was when the owner approved it. The preview has the PDF an approval would copy, and leaves out a drawing that has none."),
			"forms":      described(list(text()), "IDs of the forms the client can fill in. Other forms of app.json are not to be shown."),
			"viewer":     object(map[string]any{"kind": described(oneOf("client", "public"), "public: anyone with the link, who has no name and never answers."), "name": text(), "can_answer": described(flag(), "False after the owner closed the answers, and for a public link.")}, "kind", "name", "can_answer"),
			"expires_at": described(when(), "Left out for a public link, which works until it is turned off."),
		}, "name", "release", "version", "files", "attachments", "drawings", "forms", "viewer"),
		"ArtifactClientData": object(map[string]any{
			"release": count(1),
			"collections": list(object(map[string]any{"collection": text(), "documents": list(object(map[string]any{
				"id":      described(text(), "The ID when app.json names this document, otherwise its place, such as #3."),
				"value":   map[string]any{"type": "object", "additionalProperties": true, "description": "The approved fields that hold text, a number or true or false."},
				"done_in": described(list(text()), "Collections of a tasks block in which this task is ticked."),
				"author":  described(object(map[string]any{"name": oneOf("Team", "Tým"), "kind": oneOf("member")}, "name", "kind"), "Set for an entry of a diary; never names the person."),
				"photos":  described(list(object(map[string]any{"alt": text(), "media_type": oneOf("image/jpeg", "image/png"), "large": photoCopy(), "small": photoCopy()}, "alt", "media_type", "large", "small")), "Photos of the document, when the approved version shows them in its cards. A document that waits for the owner is left out whole."),
			}, "id", "value"))}, "collection", "documents")),
		}, "release", "collections"),
		"ArtifactAnswers": object(map[string]any{
			"form": text(), "revision": described(count(0), "Goes back with the next save."),
			"draft": described(nullableObject(values()), "What this person saved and has not sent. Nobody else can read it."), "draft_saved_at": when(),
			"sent":     nullableObject(sent()),
			"repeated": described(flag(), "True when this request had been saved before; nothing was written now."),
		}, "form", "revision", "draft", "sent"),
		"ArtifactClientDraftRequest": object(map[string]any{"release": count(1), "revision": revision(), "values": values()}, "release", "revision", "values"),
		"ArtifactClientSendRequest":  object(map[string]any{"release": count(1), "revision": revision(), "key": key(), "values": values()}, "release", "revision", "key", "values"),
		"ArtifactOwnDraftRequest":    object(map[string]any{"version": count(1), "revision": revision(), "values": values()}, "version", "revision", "values"),
		"ArtifactOwnSendRequest":     object(map[string]any{"version": count(1), "revision": revision(), "key": key(), "values": values()}, "version", "revision", "key", "values"),
		"ArtifactClientMessages": object(map[string]any{"messages": list(object(map[string]any{
			"id": text(), "author_kind": described(oneOf("client", "member"), "Set by the server from the way the message came."),
			"author_name": text(), "body": text(), "created_at": when(),
		}, "id", "author_kind", "author_name", "body", "created_at"))}, "messages"),
		"ArtifactClientMessageRequest": object(map[string]any{"key": key(), "body": map[string]any{"type": "string", "minLength": 1, "maxLength": 2000}}, "key", "body"),
		"ArtifactClientMessageSent":    object(map[string]any{"sent": flag(), "repeated": flag()}, "sent", "repeated"),
		"ArtifactClientAskRequest": object(map[string]any{
			"email": map[string]any{"type": "string", "format": "email", "maxLength": 254},
			"id":    described(map[string]any{"type": "string", "maxLength": 64}, "The part of the old link after /c/, when the client has it."),
		}, "email"),
		"ArtifactClientAsked": object(map[string]any{"accepted": flag()}, "accepted"),
		"ArtifactClientReleaseRequest": object(map[string]any{
			"base_release": described(count(0), "Release this one replaces; 0 for the first."),
			"version":      described(count(1), "The shared version."),
			"collections":  fields(), "forms": list(text()), "files": described(list(text()), "Paths of attached files."),
			"remove_location": described(map[string]any{"type": "boolean", "default": false}, "Agrees that chosen pictures that can show where they were taken are replaced with clean copies in a new shared version, which is approved instead. Without such a picture it changes nothing."),
			"accept_location": described(list(text()), "Paths of chosen files that clients get as they are although they may show where they were made. Only for those listed with can_accept; a picture can't be accepted."),
		}, "base_release", "version", "collections", "forms", "files"),
		"ArtifactClientPreviewRequest": object(map[string]any{
			"version": described(count(1), "Any stored version of the App."), "collections": fields(), "forms": list(text()), "files": described(list(text()), "Paths of attached files."),
		}, "version", "collections", "forms", "files"),
		"ArtifactClientPreview": object(map[string]any{
			"app":  described(ref("ArtifactClientApp"), "release is the number this choice would get, and the viewer is called Client."),
			"data": ref("ArtifactClientData"),
			"not_seen": described(object(map[string]any{
				"blocks": described(list(object(map[string]any{
					"title": described(text(), "Empty when the block has none."), "type": text(), "screen": text(), "reason": oneOf("no_approved_field", "form_not_approved", "file_not_approved"),
				}, "title", "type", "screen", "reason")), "Blocks that are left out of the client's App."),
				"files": described(list(text()), "Attached files that are not approved although the client's App names them."),
			}, "blocks", "files"), "What this choice keeps from clients."),
		}, "app", "data", "not_seen"),
		"ArtifactClientRelease": object(map[string]any{
			"current": nullableObject(object(map[string]any{
				"release": count(1), "version": count(1), "collections": fields(), "forms": list(text()), "files": list(text()), "approved_at": when(),
				"drawings": described(list(drawing), "The drawings clients get with this release."),
				"in_use":   described(flag(), "False when the App has another owner now, who has to approve."),
			}, "release", "version", "collections", "forms", "files", "drawings", "approved_at", "in_use")),
			"shared": described(object(map[string]any{
				"version": described(count(0), "0 when nothing is shared."), "supported": described(flag(), "False for an App that is not made of blocks."),
				"collections": fields(), "forms": list(object(map[string]any{"id": text(), "title": text()}, "id", "title")),
				"files":    list(object(map[string]any{"path": text(), "sha256": text(), "size": count(0), "media_type": text(), "used": described(flag(), "app.json shows this file as it is. The original of a drawing is not used: readers see its PDF.")}, "path", "sha256", "size", "media_type", "used")),
				"drawings": described(list(drawing), "Drawings the App shows. They go with the approval, which every one that is not ready stops. Asking starts the work; ask again while one is pending."),
			}, "version", "supported", "collections", "forms", "files", "drawings"), "The most that can be approved."),
		}, "current", "shared"),
		"ArtifactClient": object(map[string]any{
			"id": text(), "name": text(), "email": described(text(), "Only for the owner of the App."),
			"state":      described(oneOf("active", "expired", "revoked", "paused"), "paused: the App is private or archived, or has another owner, who has to approve the release and make a new link."),
			"expires_at": when(), "answers_closed": flag(), "has_code": flag(), "devices": described(count(0), "Devices signed in now."),
			"link_issued_at": when(), "last_seen_at": when(), "answers_sent_at": when(),
		}, "id", "name", "state", "expires_at", "answers_closed", "has_code", "devices", "link_issued_at"),
		"ArtifactClients":            object(map[string]any{"email_configured": flag(), "links_enabled": described(flag(), "False when client links are turned off in the workspace: nobody can open the App with one, and only revoking and deleting works."), "standing": described(oneOf("owner", "edit", "admin"), "Why you may read this. What an admin reads is recorded, and only the owner and people with Edit write to clients."), "clients": list(ref("ArtifactClient"))}, "email_configured", "links_enabled", "standing", "clients"),
		"ArtifactClientLinksRequest": object(create, "clients"),
		"ArtifactClientLinkOptions":  object(linkOptions),
		"ArtifactClientLinks": object(map[string]any{"links": list(object(map[string]any{
			"client": ref("ArtifactClient"), "email": oneOf("sent", "failed", "not_configured", "not_requested"),
			"url": described(text(), "Only when the link was not mailed, and only in this answer. A path when the server does not know its public address."),
		}, "client", "email"))}, "links"),
		"ArtifactClientUpdate": object(map[string]any{"answers_closed": flag()}, "answers_closed"),
		"ArtifactClientErased": object(map[string]any{"erased": flag()}, "erased"),
		"ArtifactAllAnswers": object(map[string]any{"answers": list(object(map[string]any{
			"respondent_kind": oneOf("client", "member"), "respondent_id": text(), "respondent_name": text(), "form": text(), "sent": sent(),
		}, "respondent_kind", "respondent_id", "respondent_name", "form", "sent"))}, "answers"),
		"ArtifactPublicLinkRequest": object(map[string]any{
			"release":         described(count(1), "The approved release you looked at."),
			"accept_location": described(list(text()), "Files that anyone may get although they can show where they were made, by path. What was accepted for clients does not count. While the link is on, this shows the files in unconfirmed."),
		}, "release"),
		"ArtifactPublicLink": object(map[string]any{
			"enabled":      described(flag(), "The workspace allows public links."),
			"state":        described(oneOf("off", "on", "paused"), "paused: it opens nothing now, because the App is archived or public links are not allowed, and works again after that."),
			"release":      described(count(1), "The approved release the link shows, or would show."),
			"unconfirmed":  described(list(text()), "Approved files that can show where they were made. Clients get them; anyone with the link only after the owner confirms them with accept_location."),
			"url":          described(text(), "The address. A path when the server does not know its public address."),
			"turned_on_at": when(),
			"shows": described(object(map[string]any{
				"release": count(1), "version": count(1), "lists": described(count(0), "Collections shown with their rows."),
				"pictures":        described(count(0), "Attached pictures. Photos of entries come on top of them."),
				"documents":       described(list(text()), "Paths of all other files, drawings among them."),
				"agent_entries":   described(count(0), "Entries in the data that an agent wrote last and clients see."),
				"incomplete_data": described(flag(), "The last refresh of the data of a chart did not finish, so clients may see a part of it."),
			}, "release", "version", "lists", "pictures", "documents", "agent_entries", "incomplete_data"), "What anyone with the link sees, or would see. Left out without an approved release, and for an App with nothing but forms."),
		}, "enabled", "state"),
		"ArtifactClientError": object(map[string]any{
			"error": text(), "code": text(),
			"problems":          described(list(ref("ArtifactFormProblem")), "With code form_invalid: what is wrong in the answers."),
			"new_link_by_email": described(flag(), "With code client_link_unavailable: this server can mail a new link. The same for every link, whether it ever existed or not."),
			"emails":            described(list(text()), "With code client_exists: addresses that have a link already."),
			"drawings":          described(list(drawing), "With code client_drawings_not_ready: the drawings that stop the approval."),
			"pictures": described(list(object(map[string]any{
				"path": text(), "can_clean": described(flag(), "remove_location makes a clean copy. False: the file has to be replaced, left out or accepted."),
				"can_accept": described(flag(), "A video, or a file with pictures that can't be cleaned or checked: accept_location lets it through as it is."), "message": described(text(), "What is wrong with a file that can't be cleaned."),
			}, "path", "can_clean", "can_accept")), "With code client_pictures_location or public_link_pictures: the pictures and other files that stop it."),
		}, "error"),
	}

	routes := map[string]DomainSchema{}
	add := func(route, response, request, status string, errors ...string) {
		definition := DomainSchema{Response: ref(response), SuccessStatuses: []string{status}, ErrorResponse: ref("ArtifactClientError"), ErrorMedia: []string{"application/json"}, ErrorStatuses: errors, NoRequest: request == ""}
		if request != "" {
			definition.Request, definition.RequestRequired = ref(request), true
		}
		routes[route] = definition
	}
	own := []map[string]any{{"name": "X-Crewship-Client", "in": "header", "required": true, "description": "Always 1. With the Origin of this server it shows that the request came from the page of the link.", "schema": oneOf("1")}}
	const client, member = "/api/v1/client/{id}", "/api/v1/pages/{slug}/artifact"
	write := []string{"400", "403", "404", "409", "413", "429", "500", "503"}
	add("POST "+client+"/open", "ArtifactClientOpened", "ArtifactClientOpenRequest", "200", "400", "401", "403", "404", "409", "413", "429", "500", "503")
	add("POST "+client+"/close", "ArtifactClientClosed", "", "200", "403", "500")
	add("GET "+client+"/app", "ArtifactClientApp", "", "200", "404", "429", "500", "503")
	add("GET "+client+"/data", "ArtifactClientData", "", "200", "404", "429", "500")
	add("GET "+client+"/forms/{form}", "ArtifactAnswers", "", "200", "404", "429", "500")
	add("PUT "+client+"/forms/{form}", "ArtifactAnswers", "ArtifactClientDraftRequest", "200", write...)
	add("POST "+client+"/forms/{form}", "ArtifactAnswers", "ArtifactClientSendRequest", "200", write...)
	add("GET "+client+"/messages", "ArtifactClientMessages", "", "200", "404", "429", "500")
	add("POST "+client+"/messages", "ArtifactClientMessageSent", "ArtifactClientMessageRequest", "200", write...)
	add("POST /api/v1/client/links", "ArtifactClientAsked", "ArtifactClientAskRequest", "202", "400", "403", "413", "429", "503")
	for route, definition := range routes {
		if route[:3] != "GET" {
			definition.Parameters = own
			routes[route] = definition
		}
	}
	file := DomainSchema{NoRequest: true, Response: map[string]any{"type": "string", "format": "binary"}, ResponseMedia: []string{"application/octet-stream", "image/png", "image/jpeg", "image/gif", "image/webp", "application/pdf"},
		SuccessStatuses: []string{"200"}, ErrorResponse: ref("ArtifactClientError"), ErrorMedia: []string{"application/json"}, ErrorStatuses: []string{"404", "429", "500"}}
	routes["GET "+client+"/files/{sha256}"] = file

	read := []string{"400", "401", "403", "404", "500", "503"}
	change := []string{"400", "401", "403", "404", "409", "413", "500", "503"}
	limited := []string{"400", "401", "403", "404", "409", "413", "429", "500", "503"}
	add("GET "+member+"/client-release", "ArtifactClientRelease", "", "200", read...)
	add("PUT "+member+"/client-release", "ArtifactClientRelease", "ArtifactClientReleaseRequest", "200", append(change, "504")...)
	add("POST "+member+"/client-preview", "ArtifactClientPreview", "ArtifactClientPreviewRequest", "200", change...)
	previewFile := file
	previewFile.ErrorStatuses = read
	routes["GET "+member+"/client-preview/files/{sha256}"] = previewFile
	add("GET "+member+"/public-link", "ArtifactPublicLink", "", "200", read...)
	add("PUT "+member+"/public-link", "ArtifactPublicLink", "ArtifactPublicLinkRequest", "200", append(change, "504")...)
	add("DELETE "+member+"/public-link", "ArtifactPublicLink", "", "200", read...)
	add("GET "+member+"/client-links", "ArtifactClients", "", "200", read...)
	add("POST "+member+"/client-links", "ArtifactClientLinks", "ArtifactClientLinksRequest", "201", limited...)
	add("PATCH "+member+"/client-links/{client}", "ArtifactClient", "ArtifactClientUpdate", "200", change...)
	add("DELETE "+member+"/client-links/{client}", "ArtifactClient", "", "200", read...)
	add("POST "+member+"/client-links/{client}/renew", "ArtifactClientLinks", "ArtifactClientLinkOptions", "200", limited...)
	add("DELETE "+member+"/client-links/{client}/data", "ArtifactClientErased", "", "200", read...)
	add("GET "+member+"/client-links/{client}/messages", "ArtifactClientMessages", "", "200", read...)
	add("POST "+member+"/client-links/{client}/messages", "ArtifactClientMessageSent", "ArtifactClientMessageRequest", "200", change...)
	add("GET "+member+"/answers", "ArtifactAllAnswers", "", "200", read...)
	add("GET "+member+"/answers/{form}", "ArtifactAnswers", "", "200", read...)
	add("PUT "+member+"/answers/{form}", "ArtifactAnswers", "ArtifactOwnDraftRequest", "200", limited...)
	add("POST "+member+"/answers/{form}", "ArtifactAnswers", "ArtifactOwnSendRequest", "200", limited...)
	return routes, schemas
}
