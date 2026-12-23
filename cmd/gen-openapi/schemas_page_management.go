package main

func pageManagementPermissionsSchema() map[string]any {
	props := map[string]any{}
	for _, name := range []string{"read", "comment", "edit", "produce", "propose"} {
		props[name] = map[string]any{"type": "boolean"}
	}
	return map[string]any{"type": "object", "additionalProperties": false, "properties": props, "required": []string{"read", "comment", "edit", "produce", "propose"}}
}

func pageManagementSchemas(subject map[string]any) (map[string]any, map[string]any, map[string]any) {
	text := map[string]any{"type": "string"}
	boolean := map[string]any{"type": "boolean"}
	requestVersion := map[string]any{"type": "integer", "minimum": 0, "maximum": 9007199254740990}
	responseVersion := map[string]any{"type": "integer", "minimum": 0, "maximum": 9007199254740991}
	aclVersion := map[string]any{"type": "integer", "minimum": 0}
	object := func(props map[string]any, required ...string) map[string]any {
		return map[string]any{"type": "object", "additionalProperties": false, "properties": props, "required": required}
	}
	array := func(item map[string]any) map[string]any { return map[string]any{"type": "array", "items": item} }
	request := object(map[string]any{"dry_run": boolean, "confirm": boolean, "pages_version": requestVersion, "review_token": text}, "pages_version")
	request["oneOf"] = []any{
		map[string]any{"required": []string{"dry_run"}, "properties": map[string]any{"dry_run": map[string]any{"enum": []bool{true}}, "confirm": map[string]any{"enum": []bool{false}}, "review_token": map[string]any{"enum": []string{""}}}},
		map[string]any{"required": []string{"confirm", "review_token"}, "properties": map[string]any{"dry_run": map[string]any{"enum": []bool{false}}, "confirm": map[string]any{"enum": []bool{true}}, "review_token": map[string]any{"type": "string", "minLength": 1}}},
	}
	request["description"] = "Preview with dry_run=true. Mutation requires confirm=true and the exact preview review_token. Changed content, identity, versions or authority requires another preview. Tokens confer no access rights."
	state := object(map[string]any{"archived": boolean}, "archived")
	response := object(map[string]any{
		"dry_run": boolean, "page_id": text, "page": text, "pages_version": responseVersion,
		"before": state, "after": state, "changed": boolean, "review_token": text,
		"impact": object(map[string]any{"removed_from_default_lists": boolean, "access_changed": boolean, "content_deleted": boolean, "client_links": map[string]any{"type": "integer", "minimum": 0, "description": "Links of clients without an account that stop working while the App is archived, or work again when it is restored."}}, "removed_from_default_lists", "access_changed", "content_deleted", "client_links"),
	}, "dry_run", "page_id", "page", "pages_version", "before", "after", "impact", "changed")
	folder := object(map[string]any{"id": text, "slug": text, "acl_version": aclVersion}, "id", "slug", "acl_version")
	snapshot := object(map[string]any{"subjects": array(subject), "withheld": boolean}, "subjects", "withheld")
	change := object(map[string]any{"subject_type": text, "subject_id": text, "label": text, "before": pageManagementPermissionsSchema(), "after": pageManagementPermissionsSchema()}, "subject_type", "subject_id", "before", "after")
	move := object(map[string]any{
		"dry_run": boolean, "page_id": text, "page": text, "pages_version": responseVersion,
		"from_folder": map[string]any{"oneOf": []any{folder, nullOnlySchema()}}, "to_folder": folder,
		"before": snapshot, "after": snapshot, "changes": array(change), "changed": boolean, "review_token": text,
	}, "dry_run", "page_id", "page", "pages_version", "from_folder", "to_folder", "before", "after", "changes", "changed")
	return request, response, move
}

// pageReturnPrivateSchema is the response of POST /api/v1/pages/{slug}/return-private
// (PX-11): the reviewed access impact of returning a shared artifact to its
// owner's personal space, plus the grants, public links and mandates it ends.
func pageReturnPrivateSchema(subject map[string]any) map[string]any {
	text := map[string]any{"type": "string"}
	boolean := map[string]any{"type": "boolean"}
	count := map[string]any{"type": "integer", "minimum": 0}
	responseVersion := map[string]any{"type": "integer", "minimum": 0, "maximum": 9007199254740991}
	object := func(props map[string]any, required ...string) map[string]any {
		return map[string]any{"type": "object", "additionalProperties": false, "properties": props, "required": required}
	}
	array := func(item map[string]any) map[string]any { return map[string]any{"type": "array", "items": item} }
	folder := object(map[string]any{"id": text, "slug": text, "acl_version": map[string]any{"type": "integer", "minimum": 0}}, "id", "slug", "acl_version")
	snapshot := object(map[string]any{"subjects": array(subject), "withheld": boolean}, "subjects", "withheld")
	change := object(map[string]any{"subject_type": text, "subject_id": text, "label": text, "before": pageManagementPermissionsSchema(), "after": pageManagementPermissionsSchema()}, "subject_type", "subject_id", "before", "after")
	grant := object(map[string]any{"subject_type": text, "subject_id": text, "label": text, "level": text, "retired": boolean}, "subject_type", "subject_id", "level", "retired")
	link := object(map[string]any{"id": text, "expires_at": text}, "id", "expires_at")
	kind := map[string]any{"type": "string", "enum": []string{"workbook", "artifact_project"}}
	out := object(map[string]any{
		"dry_run": boolean, "page_id": text, "page": text, "kind": kind, "pages_version": responseVersion,
		"from_folder": map[string]any{"oneOf": []any{folder, nullOnlySchema()}},
		"before":      snapshot, "after": snapshot, "changes": array(change),
		"removed_grants": array(grant), "revoked_public_links": array(link), "revoked_mandates": count,
		"released_edit_leases": count, "reshare": text, "notice": text, "changed": boolean, "review_token": text,
	}, "dry_run", "page_id", "page", "kind", "pages_version", "from_folder", "before", "after", "changes", "removed_grants", "revoked_public_links", "revoked_mandates", "released_edit_leases", "reshare", "notice", "changed")
	out["description"] = "Same Page ID afterwards. Grants are deleted (recorded as retired issuances) and public links revoked, so a later share starts from nothing. Only workbooks and HTML artifact projects can be returned, because only they can be shared again (reshare names how); Docs, native Word and Sheet are refused with 409 reason no_reshare_path (#5617). Workspace OWNER and ADMIN keep the audited read."
	return out
}

func pageArchiveDeleteSchema() DomainSchema {
	boolean := map[string]any{"type": "boolean"}
	version := map[string]any{"type": "integer", "minimum": 0}
	state := map[string]any{"type": "string", "minLength": 1, "description": "Digest of the stored content: versions, unshared changes, data, client answers and messages, attached files and comments."}
	only := func(field string) map[string]any {
		return map[string]any{field: map[string]any{"type": "boolean", "enum": []bool{true}}}
	}
	response := map[string]any{"type": "object", "additionalProperties": false, "required": []string{"dry_run", "page_id", "page", "pages_version", "content_state", "client_links"},
		"description": "What a confirmation would delete. The deletion was run in full and rolled back.",
		"properties": map[string]any{
			"dry_run": boolean, "page_id": map[string]any{"type": "string"}, "page": map[string]any{"type": "string"}, "pages_version": version, "content_state": state,
			"client_links": map[string]any{"type": "integer", "minimum": 0, "description": "Links of clients without an account that end for good."},
		}}
	return DomainSchema{
		Request: map[string]any{"type": "object", "additionalProperties": false,
			"description": "Preview with dry_run=true. Deletion needs confirm=true with the pages_version and content_state of the preview.",
			"properties":  map[string]any{"dry_run": boolean, "confirm": boolean, "pages_version": version, "content_state": state},
			"oneOf": []any{
				map[string]any{"required": []string{"dry_run"}, "properties": only("dry_run")},
				map[string]any{"required": []string{"confirm", "pages_version", "content_state"}, "properties": only("confirm")},
			}},
		RequestRequired: true,
		StatusResponses: map[string]map[string]any{
			"200": {"description": "Dry run; nothing was changed", "content": map[string]any{"application/json": map[string]any{"schema": response}}},
			"204": {"description": "Deleted for good"},
		},
	}
}
