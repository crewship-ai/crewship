package main

func artifactFilesSchemaCatalog() (map[string]DomainSchema, map[string]any) {
	str := func(description string) map[string]any {
		return map[string]any{"type": "string", "description": description}
	}
	integer := func(min int, description string) map[string]any {
		return map[string]any{"type": "integer", "format": "int64", "minimum": min, "description": description}
	}
	boolean := func(description string) map[string]any {
		return map[string]any{"type": "boolean", "description": description}
	}
	object := func(props map[string]any, required ...string) map[string]any {
		return map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}
	}
	path := func() map[string]any {
		return map[string]any{"type": "string", "minLength": 1, "maxLength": 512, "description": "Canonical relative path inside the artifact, for example photos/a.jpg. A file and a source file cannot share a path."}
	}
	digest := func() map[string]any {
		return map[string]any{"type": "string", "pattern": "^[0-9a-f]{64}$", "description": "SHA-256 of the bytes."}
	}
	paths := func(description string) map[string]any {
		return map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": description}
	}
	schemas := map[string]any{
		"ArtifactFile": object(map[string]any{
			"path": path(), "sha256": digest(), "size": integer(0, "Size in bytes."),
			"media_type": str("Type decided by the server from the extension and the bytes."),
			"inline":     boolean("True when a browser may display the file (PNG, JPEG, GIF, WebP, PDF); otherwise it is served as a download."),
			"source":     object(map[string]any{"crew_id": str("Source crew."), "path": str("Path inside the crew.")}, "crew_id", "path"),
		}, "path", "sha256", "size", "media_type", "inline"),
		"ArtifactFilesDiff": object(map[string]any{
			"since": integer(1, "The older version compared with."),
			"added": paths("Paths only in the listed version."), "changed": paths("Paths whose content or type differs."), "removed": paths("Paths only in the older version."),
		}, "since", "added", "changed", "removed"),
		"ArtifactFiles": object(map[string]any{
			"version": integer(1, "The version the list belongs to."),
			"files":   map[string]any{"type": "array", "items": ref("ArtifactFile")}, "diff": ref("ArtifactFilesDiff"),
		}, "version", "files"),
		"ArtifactFilesChangeRequest": object(map[string]any{
			"base_version": integer(1, "Latest version the caller read; a stale value returns 409 artifact_version_conflict."),
			"add": map[string]any{"type": "array", "maxItems": 256, "items": object(map[string]any{
				"path": path(),
				"source": object(map[string]any{
					"crew_id": str("Crew of this workspace. Required for a person."),
					"path":    str("Path inside the crew: shared/… for the shared folder or <crew_id>/<agent>/… for an agent's output."),
					"sha256":  digest(),
				}, "path"),
			}, "path", "source")},
			"remove":  map[string]any{"type": "array", "maxItems": 256, "items": path()},
			"message": map[string]any{"type": "string", "maxLength": 4096},
		}, "base_version"),
		"ArtifactFilesReceipt": object(map[string]any{
			"version":   integer(1, "The latest version after the change."),
			"added":     integer(0, "Files added or replaced."),
			"removed":   integer(0, "Files removed."),
			"unchanged": boolean("The version already held exactly this; no version was written."),
			"replayed":  boolean("This exact request had already produced the version."),
		}, "version", "added", "removed", "unchanged", "replayed"),
		"ArtifactFilesError": object(map[string]any{
			"error": str("What happened and what to do next."), "code": str("Machine-readable code."),
			"path":                str("The refused source, as the caller named it."),
			"limit":               map[string]any{"type": "string", "enum": []string{"file_bytes", "change_bytes", "version_files", "version_bytes", "history_bytes"}},
			"allowed":             integer(0, "The limit, in files for version_files and in bytes otherwise."),
			"used":                integer(0, "What the artifact holds now. Omitted for history_bytes unless the caller owns the artifact."),
			"needed":              integer(0, "What it would hold after the change."),
			"required_free_bytes": integer(0, "Free disk space the server needs for artifact_files_disk."),
		}, "error"),
	}
	version := map[string]any{"name": "version", "in": "query", "schema": integer(1, ""), "description": "Exact version. The owner and workspace administrators may read any, an editor the latest or the shared one, other readers and Guests the shared one. Without it the caller's default version is used."}
	errorStatuses := []string{"400", "401", "403", "404", "500", "503"}
	const base = "/api/v1/pages/{slug}/artifact/files"
	routes := map[string]DomainSchema{
		"GET " + base:               {NoRequest: true, Parameters: []map[string]any{version, {"name": "since", "in": "query", "schema": integer(1, ""), "description": "Also compare with this older version. Owner and workspace administrators only; other callers get 404."}}, Response: ref("ArtifactFiles"), SuccessStatuses: []string{"200"}, ErrorResponse: ref("ArtifactFilesError"), ErrorMedia: []string{"application/json"}, ErrorStatuses: errorStatuses},
		"GET " + base + "/{sha256}": {NoRequest: true, Parameters: []map[string]any{version}, Response: map[string]any{"type": "string", "format": "binary"}, ResponseMedia: []string{"application/octet-stream", "image/png", "image/jpeg", "image/gif", "image/webp", "application/pdf"}, SuccessStatuses: []string{"200", "206"}, ErrorResponse: ref("ArtifactFilesError"), ErrorMedia: []string{"application/json"}, ErrorStatuses: errorStatuses},
		"POST " + base:              {Request: ref("ArtifactFilesChangeRequest"), RequestRequired: true, Response: ref("ArtifactFilesReceipt"), SuccessStatuses: []string{"200"}, ErrorResponse: ref("ArtifactFilesError"), ErrorMedia: []string{"application/json"}, ErrorStatuses: []string{"400", "401", "403", "404", "409", "413", "500", "503", "504", "507"}},
	}
	return routes, schemas
}
