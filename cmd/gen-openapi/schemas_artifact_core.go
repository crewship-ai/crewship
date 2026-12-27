package main

// Prepared components for incremental artifact HTTP handlers. This slice adds
// no routes; handlers register their request/response mapping when introduced.
func artifactProjectCoreComponents() map[string]any {
	str := func() map[string]any { return map[string]any{"type": "string"} }
	boolean := func() map[string]any { return map[string]any{"type": "boolean"} }
	integer := func(min int) map[string]any {
		return map[string]any{"type": "integer", "format": "int64", "minimum": min}
	}
	stamp := func() map[string]any { return map[string]any{"type": "string", "format": "date-time"} }
	object := func(props map[string]any, required ...string) map[string]any {
		return map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}
	}
	text := func(max int) map[string]any {
		return map[string]any{"type": "string", "maxLength": max, "description": "The server additionally enforces this bound in UTF-8 bytes."}
	}
	path := func() map[string]any {
		return map[string]any{"type": "string", "minLength": 1, "maxLength": 512, "description": "Canonical relative project path, at most 512 UTF-8 bytes; absolute paths, traversal, backslashes, query strings and fragments are refused."}
	}
	files := func(item string) map[string]any {
		return map[string]any{"type": "array", "minItems": 1, "maxItems": 256, "items": ref(item), "description": "Complete atomic file set; omitted files are not in the new version. Paths must be unique. The default server version limit is 32 MiB of content."}
	}
	described := func(schema map[string]any, description string) map[string]any {
		schema["description"] = description
		return schema
	}
	schemas := map[string]any{}
	schemas["ArtifactProjectFileInput"] = object(map[string]any{"path": path(), "content": str(), "media_type": text(255)}, "path", "content", "media_type")
	schemas["ArtifactProjectFile"] = object(map[string]any{"path": path(), "content": str(), "media_type": str()}, "path", "content", "media_type")
	schemas["ArtifactProjectManifest"] = object(map[string]any{
		"version": integer(1), "entrypoint": path(), "files": files("ArtifactProjectFile"), "created_at": stamp(), "message": str(), "restored_from": integer(0),
	}, "version", "entrypoint", "files", "created_at", "message", "restored_from")
	schemas["ArtifactProjectVersion"] = object(map[string]any{
		"version": integer(1), "entrypoint": path(), "message": str(), "actor": str(), "created_at": stamp(), "restored_from": integer(0),
	}, "version", "entrypoint", "message", "actor", "created_at", "restored_from")
	schemas["ArtifactProjectQuota"] = object(map[string]any{
		"used_bytes": integer(0), "limit_bytes": integer(0), "warning": map[string]any{"type": "boolean", "description": "True from the near threshold upwards; prefer level."},
		"level":         map[string]any{"type": "string", "enum": []string{"none", "near", "critical", "full"}, "description": "none below 80% of limit_bytes, near from 80%, critical from 95%, full when used_bytes reaches limit_bytes. Omitted when the quota is withheld (shared or editor views report limit_bytes 0)."},
		"storage_level": map[string]any{"type": "string", "enum": []string{"none", "near", "critical", "full"}, "description": "Coarse aggregate (workspace and instance) artifact storage level, using the same thresholds as level. It carries no byte counts; workspace owners and admins read those from GET /api/v1/pages/artifacts/storage. Omitted when the quota is withheld."},
		"retention":     map[string]any{"type": "string", "description": "Owner views use keep-all with history usage; non-owner editors use latest-version-only (they can also open the shared version) and other readers shared-version-only, with zero usage/limit values. These visibility labels do not prune stored versions; quota refusal preserves existing data."},
	}, "used_bytes", "limit_bytes", "warning", "retention")
	schemas["ArtifactProjectAvailability"] = object(map[string]any{"enabled": boolean(), "dashboards": described(boolean(), "Dashboard data is served in this workspace too."), "can_create": boolean(), "code": map[string]any{"type": "string", "enum": []string{"artifact_crew_not_allowed"}}}, "enabled", "dashboards")
	storageLevel := func() map[string]any {
		return map[string]any{"type": "string", "enum": []string{"none", "near", "critical", "full"}}
	}
	schemas["ArtifactStorageUsage"] = object(map[string]any{
		"used_bytes":     described(integer(0), "Bytes retained by every artifact family in this workspace: versions, proposals, Design, Data, documents, Slides, GridCraft and Mooring rows."),
		"reserved_bytes": described(integer(0), "Bytes held by in-flight uploads; released when they commit or end."),
		"limit_bytes":    integer(1),
		"level":          described(storageLevel(), "Workspace level from used_bytes+reserved_bytes against limit_bytes."),
		"instance_level": described(storageLevel(), "Coarse instance level; instance byte counts are never returned."),
		"retention":      map[string]any{"type": "string", "enum": []string{"keep-all"}, "description": "History is never deleted automatically."},
	}, "used_bytes", "reserved_bytes", "limit_bytes", "level", "instance_level", "retention")
	manifestProps := map[string]any{"entrypoint": path(), "files": files("ArtifactProjectFileInput"), "message": text(4096)}
	schemas["ArtifactProjectCreateRequest"] = object(mergeProps(manifestProps, map[string]any{
		"created_by_test": boolean(),
		"slug":            map[string]any{"type": "string", "pattern": "^[a-z0-9][a-z0-9_-]{0,63}$", "description": "New Page slug; reserved route names are refused."},
		"name":            map[string]any{"type": "string", "minLength": 1, "maxLength": 200}, "base_version": map[string]any{"type": "integer", "enum": []int{0}, "description": "Creation has no existing base; if supplied this must be 0."},
		"template":  map[string]any{"type": "string", "enum": []string{"garden"}, "description": "Start from an App that the server fills in with texts, pictures, documents and rows of data. It takes the place of entrypoint and files, which are required without it; together they return 422. Only a person can use it."},
		"language":  map[string]any{"type": "string", "enum": []string{"en", "cs"}, "description": "Language of the template; en when left out."},
		"time_zone": described(str(), "IANA time zone of the person, such as Europe/Prague. The dates in the template are moved to around today there; UTC when left out."),
	}), "slug", "name")
	schemas["ArtifactProjectPublishRequest"] = object(mergeProps(manifestProps, map[string]any{"base_version": described(integer(1), "Latest version the caller read; a stale value returns 409 artifact_version_conflict without writing.")}), "base_version", "entrypoint", "files")
	schemas["ArtifactProjectVersionRequest"] = object(map[string]any{"base_version": described(integer(1), "Latest version for compare-and-swap; a restore may not race a newer save."), "version": described(integer(1), "Retained version to restore as a new version.")}, "base_version", "version")
	schemas["ArtifactProjectShareRequest"] = object(map[string]any{
		"base_version": described(integer(1), "Latest version for compare-and-swap; a share may not race a newer save."), "version": described(integer(1), "Retained version to pin as the shared version."),
		"dry_run": described(boolean(), "Write nothing and return who can open the artifact once it is shared."), "confirm": described(boolean(), "Confirm exactly the list that `review_token` was returned with. Required for a private artifact."),
		"review_token":      described(str(), "From the dry run. It covers the versions, everyone who would get access and the chosen links."),
		"keep_public_links": described(boolean(), "Keep the listed public links, if there are any. Without it they are revoked. Send it in the dry run and in the confirmation."),
		"keep_client_links": described(boolean(), "The same for the listed client links."),
	}, "base_version", "version")
	schemas["ArtifactProjectConsentRequest"] = object(map[string]any{"run_id": str(), "page_id": str()}, "run_id")
	schemas["ArtifactProjectConsentResponse"] = object(map[string]any{"run_id": str(), "page_id": str(), "expires_at": stamp(), "authorized": boolean()}, "run_id", "page_id", "expires_at", "authorized")
	appProblems := func(description string) map[string]any {
		return map[string]any{"type": "array", "items": object(map[string]any{"path": described(str(), "Place in app.json, such as screens[0].blocks[3].type; empty for the whole file."), "message": str()}, "path", "message"), "description": description}
	}
	receipt := map[string]any{"page_id": str(), "slug": str(), "version": integer(1), "url": str(), "warnings": appProblems("Findings about a saved App made of blocks (app.json), such as a file that is not attached yet. Omitted when there are none.")}
	schemas["ArtifactProjectCreateResponse"] = object(receipt, "page_id", "slug", "version", "url")
	schemas["ArtifactProjectMutationResponse"] = object(mergeProps(receipt, map[string]any{"actor": str()}), "page_id", "slug", "version", "url", "actor")
	schemas["ArtifactAddress"] = object(map[string]any{
		"name": described(str(), "The short address in use; empty without one."), "url": str(),
		"earlier": described(map[string]any{"type": "array", "items": str()}, "Earlier addresses, which still open the artifact."),
	}, "name", "url", "earlier")
	schemas["ArtifactAddressRequest"] = object(map[string]any{
		"name":     map[string]any{"type": "string", "pattern": "^[a-z0-9][a-z0-9-]{1,62}[a-z0-9]$"},
		"reassign": described(boolean(), "A workspace owner or admin takes a name that another artifact of the workspace had."),
	}, "name")
	schemas["ArtifactAddressTarget"] = object(map[string]any{
		"page_id": str(), "workspace_id": str(), "version": described(integer(0), "The shared version; 0 tells the owner that nothing is shared yet."),
	}, "page_id", "workspace_id", "version")
	list := func(item map[string]any) map[string]any { return map[string]any{"type": "array", "items": item} }
	schemas["ArtifactContentAccess"] = object(map[string]any{
		"can_allow": described(boolean(), "The caller owns the App and is signed in here, so they may allow an agent."),
		"agents": described(list(object(map[string]any{
			"agent_id": str(), "name": str(), "granted_at": stamp(),
			"blocked": described(boolean(), "The permission stands, but the workspace's policy does not let the agent's crew change pages."),
		}, "agent_id", "name", "granted_at", "blocked")), "Agents that may add content now."),
		"ended": described(list(object(map[string]any{
			"agent_id": str(), "name": str(), "ended_at": stamp(), "owner": described(str(), "Who had allowed it."),
			"reason": map[string]any{"type": "string", "enum": []string{"withdrawn", "owner_changed", "owner_left", "agent_removed", "agent_moved", "restored"}},
		}, "agent_id", "name", "ended_at", "reason", "owner")), "The last permission of each agent that has none now, newest first, at most 20."),
	}, "can_allow", "agents", "ended")
	schemas["ArtifactContentAccessRequest"] = object(map[string]any{"agent_id": str()}, "agent_id")
	contentPage := object(map[string]any{"id": str(), "name": str()}, "id", "name")
	schemas["ArtifactContentRequest"] = object(map[string]any{
		"id": str(), "state": map[string]any{"type": "string", "enum": []string{"pending", "allowed", "declined"}},
		"agent_name": str(), "title": str(), "text": str(),
		"blocked": described(str(), "Why it cannot be allowed; empty when it can."),
		"pages": described(list(object(map[string]any{
			"id": str(), "name": str(),
			"collections": described(list(object(map[string]any{"collection": str(), "label": str()}, "collection", "label")), "The lists that allowing covers, with the title people see over each."),
		}, "id", "name", "collections")), "The person's own Apps to choose from; empty once answered."),
		"page":      described(nullableObject(contentPage), "The chosen App."),
		"active":    described(boolean(), "The agent may add to the chosen App now. False when a permission given here has ended since."),
		"continues": described(boolean(), "The agent finishes its work without another message."),
	}, "id", "state", "agent_name", "title", "text", "blocked", "pages", "page", "active", "continues")
	schemas["ArtifactContentRequestAnswer"] = object(map[string]any{
		"decision":    map[string]any{"type": "string", "enum": []string{"allow", "decline"}},
		"page_id":     described(str(), "The chosen App; required with allow and refused with decline."),
		"collections": described(list(str()), "The `collection` of every list shown for that App, in the same order; required with allow. When the App shows others by now, nothing is allowed."),
	}, "decision")
	schemas["ArtifactProjectShareResponse"] = object(map[string]any{"shared_version": integer(1), "url": str(), "warnings": appProblems("Findings about the shared App made of blocks (app.json), such as an attached file that is not the picture its name says. Omitted when there are none.")}, "shared_version", "url")
	shareLink := object(map[string]any{"label": str(), "expires_at": stamp()})
	schemas["ArtifactShareOpening"] = object(map[string]any{
		"ends_private": described(boolean(), "The artifact is private and sharing ends that. When false there is nothing to review."), "version": integer(1), "latest_version": integer(1),
		"subjects": list(object(map[string]any{
			"subject_type": map[string]any{"type": "string", "enum": []string{"user", "crew", "agent"}}, "label": str(),
			"sees":     map[string]any{"type": "string", "enum": []string{"shared", "latest", "name"}, "description": "Which version a person reads. Omitted for a crew and an agent. name is used for workbooks only: through this grant they see that it exists, not its contents."},
			"can_edit": boolean(), "can_comment": boolean(), "via_folder": described(boolean(), "Only the folder lets them in; otherwise something on the artifact does."),
		}, "subject_type", "label", "can_edit", "can_comment", "via_folder")),
		"withheld_crews":    described(boolean(), "Crews the caller may not see get access too. Nobody is listed, or listed with more rights, for being in one."),
		"withheld_can_edit": described(boolean(), "One of those crews can edit."),
		"folder":            str(), "folder_agents": map[string]any{"type": "string", "enum": []string{"none", "read", "propose"}, "description": "The folder's rule for the agents of its crew."},
		"public_links": described(list(shareLink), "Links to decide about. Those not kept are revoked by the share."), "client_links": list(shareLink),
		"keep_public_links": boolean(), "keep_client_links": boolean(), "review_token": str(),
		"warnings": appProblems("Findings about the App made of blocks (app.json). Omitted when there are none."),
	}, "ends_private", "version", "latest_version", "subjects", "withheld_crews", "withheld_can_edit", "folder_agents", "public_links", "client_links", "keep_public_links", "keep_client_links")
	schemas["ArtifactProjectError"] = object(map[string]any{"error": str(), "code": str(),
		"preview":    described(ref("ArtifactShareOpening"), "With code stale_review: the new list, with its own review_token."),
		"problems":   appProblems("With code app_invalid: what is wrong in app.json. At most 20 entries."),
		"missing":    map[string]any{"type": "array", "items": str(), "description": "With code app_files_missing: files the version shows that are not attached to it."},
		"suggestion": described(str(), "With code artifact_address_taken: a free address close to the one asked for."),
	}, "error")
	return schemas
}
