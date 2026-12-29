package main

import "maps"

// pagesSchemaCatalog describes the /api/v1/pages surface — docs/specs/pages.md
// §11 (the routes), §11b (the wire decisions), §4 (freshness) and §7
// (permissions).
//
// The shapes here are the WIRE, not the tables. Three differences are
// deliberate and are the ones a client gets wrong if the document does not say
// so:
//
//   - `sla_seconds` is an integer (§11b.3). `sla: 30s` is YAML sugar the CLI
//     converts; nothing on the wire carries the duration string.
//   - provenance is a nested object (§11b.4), because flat fields would
//     collide with payload keys the moment a producer emits `produced_at`
//     itself.
//   - `state` has FOUR members (§11b.8) and the server sends all four. A
//     client that infers `never_produced` from an absent field is a client
//     that will disagree with the next one.
//   - a panel the caller may not see is a SEALED PLACEHOLDER (§11b.14), not an
//     omission, and the index carries a freshness rollup per row (§11b.15).
//
// The panel data body has no schema beyond "an object": it is the producer's
// payload, validated against the panel's own declared schema
// (internal/pages/schemas), and describing it here as anything narrower would
// document one of the five panel kinds as if it were all of them.
func pagesSchemaCatalog() map[string]DomainSchema {
	str := func() map[string]any { return map[string]any{"type": "string"} }
	integer := func() map[string]any { return map[string]any{"type": "integer"} }
	boolean := func() map[string]any { return map[string]any{"type": "boolean"} }
	arr := func(item map[string]any) map[string]any { return map[string]any{"type": "array", "items": item} }
	obj := func(props map[string]any) map[string]any {
		return map[string]any{"type": "object", "properties": props}
	}
	anyObject := func() map[string]any { return map[string]any{"type": "object", "additionalProperties": true} }
	timeString := func() map[string]any { return map[string]any{"type": "string", "format": "date-time"} }

	provenance := obj(map[string]any{
		"producer": map[string]any{"type": "string",
			"description": "The panel's declared producer, `<kind>/<ref>`. Server-attached (§4 rule 5): a producer never claims it."},
		"run_id": map[string]any{"type": "string",
			"description": "The pipeline run that produced the payload. A script or webhook producer has no run, and carries the push's own server-side reference (`push:<panel>:<seq>`) instead."},
		"produced_at": timeString(),
	})

	panelSpec := map[string]any{
		"id": map[string]any{"type": "string",
			"description": "The author-chosen panel id. It is the address a producer pushes to, so it is stable across edits."},
		"schema": map[string]any{"type": "string",
			"enum":        []string{"metric.v1", "series.v1", "status.v1", "table.v1", "narrative.v1", "embed.v1"},
			"description": "The set is CLOSED — a new panel kind is a server release. Five are always producible; embed.v1 is producible only where the operator has vetted an allow-list (CREWSHIP_PAGES_EMBED_SOURCES), so on an instance with none a page spec cannot declare one."},
		"title": str(),
		"icon": map[string]any{"type": "string",
			"enum": []string{"memory", "cpu", "disk", "network", "container",
				"database", "queue", "clock", "calendar", "money", "people",
				"deploy", "alert"},
			"description": "Optional. The panel's glyph, from a CLOSED set (internal/pages/icons.go) — a name the client has no glyph for would render a blank header, which is a quieter failure than an unknown schema. Absent means the icon the panel's schema implies. There is no per-icon colour: colour on a panel means state."},
		"tab": map[string]any{"type": "string",
			"description": "Optional. The tab this panel renders under (internal/pages/tabs.go). Bar order is FIRST APPEARANCE in the panel list, and a panel with no tab lands on the first tab; a page where no panel declares one has no bar. Each tab carries the worst state of its own panels, and the page's freshness summary is computed over ALL tabs — a hidden tab must never be a place a panel can go stale quietly (§4)."},
		"owner": map[string]any{"type": "string",
			"description": "`crew/<slug>`. This is the ACL, not a label: a viewer outside the crew never receives the panel (§7.1 rule 2)."},
		"producer": map[string]any{"type": "string",
			"description": "`<kind>/<ref>`, kind ∈ {routine, script, agent, webhook}. Only the declared producer may write the panel's payload (§7.1 rule 4)."},
		"sla_seconds": map[string]any{"type": "integer",
			"description": "Required and greater than zero: a panel without an SLA does not validate, and there is no default that means \"never mind\" (§4 rule 1)."},
		"span":   map[string]any{"type": "integer", "description": "1–12 columns of the grid. Absent means 12."},
		"public": boolean(),
	}

	panel := obj(mergeProps(panelSpec, map[string]any{
		"state": map[string]any{"type": "string",
			"enum":        []string{"fresh", "stale", "failed", "never_produced"},
			"description": "Computed SERVER-side on every read (§4 rule 2, §11b.8). fresh and stale are functions of the clock and are never stored."},
		"reason": map[string]any{"type": "string",
			"description": "Why a failed panel failed. Internal vocabulary — never rendered on a public page (§7.3.2b)."},
		"producer_authorization": obj(map[string]any{
			"producer":      map[string]any{"type": "string", "description": "agent/<slug>, the declared producer awaiting the owner's authorization."},
			"can_authorize": map[string]any{"type": "boolean", "description": "True only for the page's owner, a person: POST .../producer/authorize."},
		}),
		"data":       map[string]any{"description": "The last payload, exactly as the producer sent it. Absent when nothing has ever been pushed."},
		"provenance": provenance,
	}))

	// §11b.14: a panel the viewer may not see is serialised as EXACTLY this —
	// no schema, no payload, no producer, no SLA. The slot keeps its width so
	// the page has the same shape for everyone, and `sealed` is present rather
	// than inferred, so a serialisation bug cannot be read as a permission
	// decision.
	// The one addition to that list is `tab`, and it is there for the
	// placeholder's own reason: the page must have the same shape for everyone,
	// and a tab whose panels are all sealed to this reader must still appear on
	// their bar. It is authored page structure, exactly like `span`, and says
	// nothing about the panel's data, producer or health.
	sealedPanel := obj(map[string]any{
		"panel_id":        str(),
		"span":            integer(),
		"sealed":          map[string]any{"type": "boolean", "enum": []any{true}},
		"owner_crew_name": str(),
		"tab":             str(),
	})

	// Folders (#2527, pages_folders.go). folderRef is what a page row carries;
	// folder is the folder endpoints' own document.
	folderRef := obj(map[string]any{
		"slug": str(), "name": str(),
		"icon":  map[string]any{"type": "string", "description": "A crew icon name, or empty for the client's default folder glyph."},
		"color": map[string]any{"type": "string", "description": "A crew palette key (blue, emerald, violet, amber, rose, cyan, lime, fuchsia), or empty."},
	})
	folderOnPage := map[string]any{
		"folder": map[string]any{"oneOf": []any{folderRef, nullOnlySchema()},
			"description": "The folder this page is filed in, or null when unfiled. Always sent, never omitted."},
		"pages_version": map[string]any{"type": "integer",
			"description": "Changes with every change to the page's folder membership. A move or removal carries it as its fence and is refused with 409 when it is stale."},
	}
	folder := obj(map[string]any{
		"id": str(), "slug": str(), "name": str(),
		"icon":            map[string]any{"type": "string", "description": "A crew icon name (the crew icon picker's set, lib/crew-icons.ts), or empty."},
		"color":           map[string]any{"type": "string", "description": "A crew palette key, or empty."},
		"owner":           map[string]any{"type": "string", "description": "`crew/<slug>` — a folder is owned by a crew, always."},
		"owner_crew_name": str(),
		"page_count": map[string]any{"type": "integer",
			"description": "The number of pages in the folder the CALLER reaches — the rows Show would return — never the folder's true size."},
		"shared": map[string]any{"type": "string", "enum": []string{"none", "people", "crews", "people_and_crews", "workspace"},
			"description": "The no-names sharing label every reader gets: `none` (the owning crew and admins only), `people` (shared with named people), `crews` (shared with named crews), `people_and_crews` (both), `workspace` (shared with everyone in the workspace). The entries themselves are behind GET …/acl and its gate."},
		"acl_version": map[string]any{"type": "integer",
			"description": "Changes with every change to the folder's permissions. A move carries it as its second fence and is refused with 409 when it is stale."},
		"created_at": timeString(), "updated_at": timeString(),
	})
	for _, field := range []string{"can_rename", "can_share", "can_delete", "can_accept_pages"} {
		folder["properties"].(map[string]any)[field] = map[string]any{"type": "boolean", "description": "The caller's current authority for this operation; mutation checks and version/empty-folder constraints still apply."}
	}
	folder["required"] = []string{"id", "slug", "name", "icon", "color", "owner", "owner_crew_name",
		"page_count", "shared", "acl_version", "created_at", "updated_at", "can_rename", "can_share", "can_delete", "can_accept_pages"}

	// Inherited permissions (#2533, pages_folder_acl.go).
	folderACLEntry := obj(map[string]any{
		"subject_type": map[string]any{"type": "string", "enum": []string{"user", "crew", "workspace"},
			"description": "Never `agent`: an agent reaches a page only by a grant on that page."},
		"subject_id": map[string]any{"type": "string", "description": "The stored id; empty for the workspace subject."},
		"label":      map[string]any{"type": "string", "description": "The reference a person recognises: an email, a crew slug, or `workspace`."},
		"can_read":   map[string]any{"type": "boolean", "description": "Always true: an entry exists (can view) or exists with can_write (can view and edit)."},
		"can_write":  boolean(),
		"set_by": map[string]any{"type": "string",
			"description": "Who set the entry, as an email; empty once that account is gone. Audit only — the entry belongs to the folder and outlives its setter."},
		"set_by_user_id": str(),
		"set_at":         timeString(),
	})
	folderACLEntry["required"] = []string{"subject_type", "subject_id", "label", "can_read", "can_write", "set_by", "set_by_user_id", "set_at"}
	folderACL := obj(map[string]any{
		"folder":      str(),
		"acl":         arr(folderACLEntry),
		"acl_version": integer(),
		"entry":       folderACLEntry,
		"agent_access": map[string]any{"type": "string", "enum": []string{"none", "read", "propose"},
			"description": "What the owning crew's agents may do with the folder's non-private pages (#5317 D2)."},
		"agent_access_available": map[string]any{"type": "boolean", "description": "True where agent_access takes effect (the artifact_agent_access_modes flag is on)."},
		"agent_propose_kinds": map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": []string{"docs"}},
			"description": "Artifact kinds on which agent_access propose gives the agents a real proposal (Docs); on every other kind propose reads like read. Absent where the flag is off."},
	})
	folderACL["required"] = []string{"folder", "acl", "acl_version"}
	accessMe := obj(map[string]any{
		"page":         str(),
		"subject_type": map[string]any{"type": "string", "enum": []string{"user"}},
		"subject_id":   str(),
		"label":        str(),
		"paths": map[string]any{"type": "array", "items": str(),
			"description": "The CALLER's paths to the page, in the index's vocabulary and order: `owner`, `role`, `crew:<slug>`, `panel_crew:<slug>`, `folder:<slug>`, `grant`. Never empty — no path is the 404."},
		"folder": map[string]any{"type": "string", "description": "The slug of the folder the page is in; absent when unfiled."},
		"shared": map[string]any{"type": "string", "enum": []string{"none", "people", "crews", "people_and_crews", "workspace"}, "description": "The folder's sharing label; absent when unfiled."},
		"ask": obj(map[string]any{
			"agents": map[string]any{"type": "array", "items": obj(map[string]any{"id": str(), "slug": str(), "name": str()}),
				"description": "Agents that could read this page for the caller, read only, from the caller's own new chat. Checked again when the message is sent."},
			"reason": map[string]any{"type": "string", "enum": []string{"agent_access_off", "agent_policy", "unsupported", "personal_only", "role_only", "no_agents"}, "description": "Why `agents` is empty; absent otherwise."},
		}),
	})
	accessMe["required"] = []string{"page", "subject_type", "subject_id", "label", "paths", "ask"}

	// The page's own icon and colour (#2563): the folder's vocabulary exactly,
	// stored on the row, never in the spec — a rollback restores the contract,
	// not the picture beside it. Never omitted: "" is "none".
	avatarOnPage := map[string]any{
		"icon":  map[string]any{"type": "string", "description": "The page's icon: a crew icon name (the crew icon picker's set, lib/crew-icons.ts), or empty for the default page glyph. Refused by name outside the set."},
		"color": map[string]any{"type": "string", "description": "The page's colour: a crew palette key (blue, emerald, violet, amber, rose, cyan, lime, fuchsia), or empty for none."},
	}

	kindMetadata := map[string]any{"type": "string", "enum": []string{"project", "dashboard", "slides", "word", "sheet"}, "description": "Artifact family derived from the authorized code manifest: the current owner's latest code, other readers' current shared pin. Dashboard and Slides classifications require their enabled backends."}
	sharedMetadata := map[string]any{"type": "integer", "minimum": 1, "description": "Current shared code pin; omitted when nothing has been shared."}
	createdByAgent := map[string]any{"type": "boolean", "description": "True when an agent created it in a chat. Omitted when that is not recorded; its absence does not mean that a person created it."}
	page := obj(map[string]any{
		"private_audience":          map[string]any{"type": "boolean", "readOnly": true, "description": "Whether the page is private now. Always present. A page returned to private is true even while artifact_shared_version still names a version: other members cannot open it until a version is shared again, apart from the audited access of a workspace OWNER or ADMIN. A reader of a shared page gets false."},
		"rules_on_hold":             pageRulesOnHoldSchema("The page's rules that do nothing until a person allows them. Only for a caller who may edit the page, and only on panels they may see; absent when there are none."),
		"rules_on_hold_unavailable": pageRulesUnavailableSchema(),
		"artifact_kind":             kindMetadata, "artifact_shared_version": sharedMetadata,
		"created_by_test": boolean(), "archived": boolean(), "archived_at": timeString(),
		"created_by_agent":         createdByAgent,
		"has_document":             boolean(),
		"native_craft_application": map[string]any{"type": "string", "enum": []string{"wordcraft", "gridcraft"}, "description": "Existing whole-native Craft profile; open through the native editor and its independent admission."},
		"has_workbook":             map[string]any{"type": "boolean", "description": "This Page holds a workbook (read through GET /api/v1/pages/{slug}/workbook). A workbook Page carries no panels."},
		"has_project":              map[string]any{"type": "boolean", "description": "This Page has application source (a project draft) at all, published or not. Distinct from has_application, which is true only while a publication is running: a Page awaiting its FIRST publication has has_project true and has_application false, and that is the case the publication review exists for."}, "has_application": boolean(), "publication_version": integer(),
		"id": str(), "slug": str(), "name": str(), "description": str(),
		"owner": map[string]any{"type": "string",
			"description": "`user/<id>` or `crew/<slug>` — exactly one of the two (§7.1 rule 1)."},
		"panels": map[string]any{"type": "array",
			"items":       map[string]any{"oneOf": []any{panel, sealedPanel}},
			"description": "Every panel on the page, in spec order. A panel owned by a crew the caller does not belong to arrives as the sealed placeholder — decided server-side, before serialisation, never hidden client-side (§7.1 rule 5, §11b.14)."},
		"created_at": timeString(), "updated_at": timeString(),
		"folder": folderOnPage["folder"], "pages_version": folderOnPage["pages_version"],
		"icon": avatarOnPage["icon"], "color": avatarOnPage["color"],
	})

	pageRow := obj(map[string]any{
		"artifact_kind": kindMetadata, "artifact_shared_version": sharedMetadata,
		"created_by_test": boolean(), "archived": boolean(), "archived_at": timeString(),
		"created_by_agent":         createdByAgent,
		"private_audience":         map[string]any{"type": "boolean", "readOnly": true, "description": "Explicit private-audience classification of this authorized index row. A personal view also requires that the caller is its owner; workspace OWNER custody is separate. This read-only field does not grant permission to publish, move or change an audience."},
		"has_document":             boolean(),
		"native_craft_application": map[string]any{"type": "string", "enum": []string{"wordcraft", "gridcraft"}, "description": "Existing whole-native Craft profile; open through the native editor and its independent admission."},
		"has_workbook":             map[string]any{"type": "boolean", "description": "This Page holds a workbook (read through GET /api/v1/pages/{slug}/workbook). A workbook Page carries no panels."},
		"can_move":                 map[string]any{"type": "boolean", "description": "The caller may initiate movement as page owner or workspace administrator; the destination must also accept them."},
		"can_remove_from_folder":   map[string]any{"type": "boolean", "description": "The page is filed and the caller is its owner, workspace administrator, or a live folder ACL writer."},
		"has_project":              map[string]any{"type": "boolean", "description": "This Page has application source (a project draft) at all, published or not. Distinct from has_application, which is true only while a publication is running: a Page awaiting its FIRST publication has has_project true and has_application false, and that is the case the publication review exists for."}, "has_application": boolean(), "publication_version": integer(),
		"id": str(), "slug": str(), "name": str(), "description": str(),
		"owner": str(), "owner_crew_slug": str(),
		"panel_count": map[string]any{"type": "integer",
			"description": "Every panel on the page, sealed ones included — the grid draws a placeholder for those, so a count that skipped them would disagree with what the page renders."},
		"panel_states": obj(map[string]any{
			"fresh": integer(), "stale": integer(), "failed": integer(), "never_produced": integer(),
		}),
		"state": map[string]any{"type": "string",
			"enum":        []string{"fresh", "stale", "failed", "never_produced"},
			"description": "The page's worst panel."},
		"last_produced_at": map[string]any{"type": "string", "format": "date-time",
			"description": "Newest produced_at across the page's visible panels. NOT updated_at, which §10 defines as the SPEC's modification time — a page edited an hour ago whose data last arrived a week ago must not read as \"updated today\"."},
		"created_at": timeString(), "updated_at": timeString(),
		"folder": folderOnPage["folder"], "pages_version": folderOnPage["pages_version"],
		"icon": avatarOnPage["icon"], "color": avatarOnPage["color"],
		"reach": map[string]any{"type": "array", "items": str(),
			"description": "The paths by which the CALLER reaches this page, in a fixed order: `owner` (the caller is owner_user_id), `role` (the caller's workspace role carries manage), `crew:<slug>` (the caller belongs to the owning crew), `panel_crew:<slug>` (one per distinct crew of the caller's that owns a panel, in panel order), `folder:<slug>` (the folder the page is in is shared with the caller), `grant` (a live grant names the caller or one of their crews). Never empty and never omitted on the index: a page is listed because the caller reaches it. The one exception is the row a removal returns to a `w` holder who just took away their own path, which carries an empty reach. It describes the caller and nobody else — the page's ACL is the grants endpoint's, behind its own gate."},
	})

	// `folder` is already wrapped (obj + required), so the page rows go into
	// its PROPERTIES, not beside them: merged at the top level, "pages" was an
	// ignored keyword next to "properties" and the required list named a
	// property the document never defined (CodeRabbit on #2542).
	folderShow := obj(mergeProps(folder["properties"].(map[string]any), map[string]any{
		"pages": map[string]any{"type": "array", "items": pageRow,
			"description": "The pages in this folder the caller reaches, as index rows."},
	}))
	folderShow["required"] = append(append([]string{}, folder["required"].([]string)...), "pages")
	folderList := obj(map[string]any{"folders": arr(folder)})
	folderList["required"] = []string{"folders"}
	folderPage := obj(map[string]any{"page": pageRow})
	folderPage["required"] = []string{"page"}
	folderPages := obj(map[string]any{"pages": arr(pageRow), "acl_version": integer()})
	folderPages["required"] = []string{"pages", "acl_version"}

	// The write half carries three fields the read half does not echo to an
	// ordinary reader: the sensor (§5, §4 rule 4) and the refresh trigger
	// (§12 v1.1). They are stored in the page spec and read from there by the
	// rule compiler and the freshness sweeper; a panel document coming BACK
	// repeats them only for a caller who may edit the spec, so the in-app
	// editor is not a lossy copy of the page. Documenting them on the response
	// would promise every reader a round-trip they do not get.
	writePanelSpec := mergeProps(panelSpec, map[string]any{
		"wake": map[string]any{"type": "array",
			"items": obj(map[string]any{
				"when": map[string]any{"type": "string",
					"description": "The threshold, in one of two forms: `any(state == \"critical\")` / `all(state == \"ok\")` over a status.v1 panel, or `value > 90` over a metric.v1 panel. Not an expression language; a predicate the panel's schema cannot satisfy is refused at save time rather than never matching (§5)."},
				"for": map[string]any{"type": "string",
					"description": "Go duration. The condition must hold this long, continuously, before the gate fires, so one bad scrape wakes nobody. Max 24h."},
				"agent": map[string]any{"type": "string",
					"description": "`crew/<slug>` — the crew woken when the gate fires. A crew and never a single agent."},
				"writes": map[string]any{"type": "string",
					"description": "The panel the woken agent is expected to write. Must exist on this page. A declaration, not a grant: the agent still needs produce authority on it."},
			}),
			"description": "Thresholds that turn this panel into a sensor (§5). Each compiles to an `automations` row owned by the page spec. Max 4 per panel."},
		"on_failure": obj(map[string]any{
			"issue": map[string]any{"type": "string",
				"description": "`crew/<slug>` — the crew an SLA lapse or a producer failure opens an issue on, once per lapse (§4 rule 4)."},
		}),
		"refresh": map[string]any{"type": "string",
			"enum": []string{"on:wake", "on:panels-changed"},
			"description": "Optional, and CLOSED. The event that RUNS this panel's producer — a trigger, not a hint: a page holds no query, so nothing polls and a refresh that does not run the producer refreshes nothing. " +
				"`on:wake` fires when a wake gate ANYWHERE on this page fires; `on:panels-changed` fires when the page's panel list changes (a rename is not a panel change). " +
				"Each compiles to an `automations` row with `action_kind: routine`, so the producer run is debounced, coalesced, rate-capped and priced against the chain-depth budget like any other automation. " +
				"Refused at save time: a value outside the set; a producer that is not `routine/<slug>` (the server cannot run a script, call a webhook producer, or dispatch an agent — an agent is woken by a gate's `writes:`); " +
				"`on:wake` on a page that declares no gate; and `on:wake` on a panel that declares its own gate, which is a loop."},
	})

	writeBody := obj(map[string]any{
		"slug": str(), "name": str(), "description": str(),
		"panels": map[string]any{"type": "array", "items": obj(writePanelSpec),
			"description": "The parsed spec (§11b.2). The CLI parses the YAML document and sends this; the server validates it and checks that every declared owner crew and producer routine or agent resolves (§10b.1)."},
		"icon":  map[string]any{"type": "string", "description": "The page's icon, a crew icon name. On PATCH an omitted field keeps the stored one and \"\" clears it; a name outside the crew icon registry is refused by name (400)."},
		"color": map[string]any{"type": "string", "description": "The page's colour, a crew palette key. Same pointer rule as icon; a value outside the palette is refused by name (400)."},
	})

	patchBody := obj(mergeProps(writeBody["properties"].(map[string]any), map[string]any{
		"approve_rules": pageApproveRulesSchema("Rules on hold this caller allows, by the values rules_on_hold gave. Needs the same right as writing the rule (403), and a rule that has changed since is a 409; nothing is saved in either case. Rules not named stay on hold, whatever else is saved. A request with nothing else records no version."),
	}))

	createBody := obj(mergeProps(writeBody["properties"].(map[string]any), map[string]any{
		"created_by_test": map[string]any{"type": "boolean", "description": "Explicit creation-only QA marker. No naming heuristic or legacy backfill. Human creation only unless server-recorded intent authorizes it."},
		"allow_empty":     map[string]any{"type": "boolean", "description": "Explicitly stage an empty Page owned by the current human for a Document. Panels are refused in this mode."},
	}))

	// ── Grants (§7.1, §7.1b) ────────────────────────────────────────────────
	//
	// `live` is the field worth documenting rather than the columns behind it.
	// A grant is only as wide as the human who issued it, so liveness is
	// recomputed on every read against that human's CURRENT reach; a client
	// that cached `level` and skipped `live` would show a permission that
	// stopped working the moment its issuer left the crew.
	grant := obj(map[string]any{
		"subject_type":       map[string]any{"type": "string", "enum": []string{"user", "crew", "agent", "workspace"}},
		"subject":            str(),
		"subject_id":         str(),
		"level":              map[string]any{"type": "string", "enum": []string{"read", "comment", "propose", "produce", "write"}},
		"panels":             arr(str()),
		"granted_by":         str(),
		"granted_by_user_id": str(),
		"granted_at":         timeString(),
		"live": map[string]any{"type": "boolean",
			"description": "Recomputed on read, never stored (§7.1b). False when the issuing human no longer reaches what the grant names — the grant stops working at the same moment."},
		"inert_reason": map[string]any{"type": "string",
			"description": "Present only when `live` is false, naming why in a sentence an operator can act on."},
	})
	grantsResponse := obj(map[string]any{
		"page":   str(),
		"grants": arr(grant),
		"changed": map[string]any{"type": "integer",
			"description": "Rows affected by an issue or a revoke. 0 on a revoke naming a subject that held no grant — a revoke that changed nothing still succeeded."},
		"can_delegate_agent_edit": map[string]any{"type": "boolean",
			"description": "Whether the caller may grant an agent `write` or `produce`, or a crew `produce`. Only the page's owner (the owning user, or a member of the owning crew) delegates Edit, of the spec or of the data, to an agent or to the crew its agents push with; a workspace ADMIN/OWNER role does not imply it. Anyone else gets 403 for `subject_type=agent, level=write|produce` and `subject_type=crew, level=produce`, and such a grant the owner did not issue is listed with `live: false` and stays retired."},
		"creator_agent": map[string]any{"type": "object",
			"description": "Only for the owner of a Craft document that an agent made in their private chat. While `edits_on`, that agent may change the document in that chat without any grant, so removing its grant does not stop it; `PUT /api/v1/pages/{slug}/craft/agent-access` with `chat_id` and `allowed: false` does.",
			"properties":  map[string]any{"agent_id": str(), "chat_id": str(), "edits_on": boolean()}},
	})

	// ── Effective access (pages-collections-access-analysis §5/10, F2) ─────
	//
	// A rendering of the model above, read-only: every path is one of
	// pageReach's, with the grant arm spelled out per level. The anonymous
	// row — subject_id `withheld`, no label, one `panel_crew:withheld` path —
	// stands for every crew the caller cannot see, so the listing never says
	// which crew owns a panel the caller may not read.
	accessPath := map[string]any{"type": "string",
		"description": "One path: `owner`, `role`, `crew:<slug>` (member of the owning crew), `panel_crew:<slug>` (member of a crew owning a panel), `grant:page:<level>` (a live grant of that level), or `panel_crew:withheld` (a crew the caller may not see). For a crew subject `owner` means the crew owns the page and `panel_crew:<its slug>` that it owns a panel; an agent reaches only through `grant:page:<level>`."}
	permissions := pageManagementPermissionsSchema()
	accessSubject := obj(map[string]any{
		"subject_type":          map[string]any{"type": "string", "enum": []string{"user", "crew", "agent", "workspace"}},
		"subject_id":            map[string]any{"type": "string", "description": "The stored id, or `withheld` on the anonymous row that stands for the crews the caller cannot see."},
		"label":                 map[string]any{"type": "string", "description": "An email, a crew slug or an agent slug. Absent on the withheld row."},
		"paths":                 arr(accessPath),
		"effective_permissions": permissions,
		"sources":               arr(obj(map[string]any{"path": str(), "inherited": boolean(), "permissions": permissions})),
	})
	accessResponse := obj(map[string]any{
		"page":    str(),
		"page_id": str(), "pages_version": integer(),
		"subjects": arr(accessSubject),
		"next_cursor": map[string]any{"type": "string",
			"description": "Present when more rows follow; pass it back as `cursor`. Opaque."},
	})
	accessResponse["required"] = []string{"page", "page_id", "pages_version", "subjects"}
	accessSubject["required"] = []string{"subject_type", "subject_id", "paths", "effective_permissions", "sources"}
	subjectAccessResponse := obj(map[string]any{
		"subject": obj(map[string]any{
			"subject_type": map[string]any{"type": "string", "enum": []string{"user", "crew", "agent", "workspace"}},
			"subject_id":   str(),
			"label":        str(),
		}),
		"pages": arr(obj(map[string]any{
			"slug":  str(),
			"name":  str(),
			"paths": arr(accessPath),
		})),
		"next_cursor": map[string]any{"type": "string",
			"description": "Present when more rows follow; pass it back as `cursor`. Opaque."},
	})
	subjectAccessResponse["required"] = []string{"subject", "pages"}

	// ── Versions and rollback (§10b.1) ──────────────────────────────────────
	version := obj(map[string]any{
		"seq": integer(), "created_at": timeString(),
		"author": str(), "author_label": str(), "name": str(),
		"panel_count": integer(),
		"current":     boolean(),
	})

	// ── Transfer (§10b.2) ───────────────────────────────────────────────────
	//
	// A bundle carries the page's SHAPE and nothing else: no payloads, no
	// grants, no tokens, and no `public` flag on a panel. Publication is a
	// property of the install, not of the document, so a bundle that could
	// carry it would publish panels nobody in the receiving workspace has
	// looked at.
	bundleRef := obj(map[string]any{
		"ref":     str(),
		"kind":    map[string]any{"type": "string", "enum": []string{"crew", "agent", "routine"}},
		"used_by": arr(str()),
		"reason":  str(),
	})
	bundlePanelSpec := withoutKey(writePanelSpec, "public")
	bundlePanelSpec["actions"] = map[string]any{"type": "array", "description": "V2 only: authored actions retained in the draft, never activated by import. Only call and toggle are portable.", "items": obj(map[string]any{
		"id": str(), "kind": map[string]any{"type": "string", "enum": []string{"call", "toggle"}},
		"label": str(), "style": str(), "routine": str(), "params": anyObject(),
		"inputs": arr(anyObject()), "target": arr(str()), "confirm": anyObject(),
	})}
	bundleProps := map[string]any{
		"project": pageProjectSourceSchema(),
		"format": map[string]any{"type": "string",
			"description": "crewship-page-bundle/v1 for legacy panels; crewship-page-bundle/v2 requires a project source draft. Unknown formats are refused."},
		"page": obj(map[string]any{
			"name": str(), "slug": str(), "description": str(), "owner": str(),
			// The bundle's panel is the spec MINUS `public`. The prose above
			// says a bundle cannot carry it and the schema said it could,
			// which is worse than either alone: a client generated from this
			// document would send a field the importer is documented to
			// refuse. Publication is a property of the install (§7.3.2 rule 2),
			// so it has no place in a document that travels.
			"panels": arr(obj(bundlePanelSpec)),
		}),
		"references": map[string]any{"type": "array", "items": bundleRef,
			"description": "Every reference the page makes to something outside itself. The importer must bind each one explicitly; an unbound reference is refused (422), because guessing would hand the page to whoever happens to hold that name in the receiving workspace."},
		"metadata": obj(map[string]any{"exported_at": timeString(), "panel_count": integer(), "created_by_test": boolean()}),
	}
	bundle := obj(bundleProps)

	// ── Public links (§7.3) ─────────────────────────────────────────────────
	publicToken := obj(map[string]any{
		"id": str(),
		"token": map[string]any{"type": "string",
			"description": "Returned ONCE, by the publish call. The column holds a SHA-256 digest, so no later read can produce it."},
		"url":             str(),
		"expires_at":      timeString(),
		"show_provenance": boolean(),
		"has_password":    boolean(),
		"created_by":      str(),
		"created_at":      timeString(),
		"revoked_at":      timeString(),
		"last_seen_at":    timeString(),
		"live": map[string]any{"type": "boolean",
			"description": "Not revoked and not yet expired. Two columns and a clock is a calculation every reader would otherwise repeat, and one of them would get it wrong."},
		"panels": map[string]any{"type": "array", "items": str(),
			"description": "The panel ids this link exposes — the human-attested set (§7.3.2), so \"what does this link show\" is answerable without reading the spec."},
	})
	revoked := obj(map[string]any{
		"id": str(), "revoked": boolean(),
		"already": map[string]any{"type": "boolean",
			"description": "Present when the row was already revoked. Revoking twice succeeds; it is the state that matters, not who got there first."},
	})

	// The public READ shape. Deliberately narrower than the authenticated one:
	// no producer names, no run ids, no owner crews (§7.3.4). A stale panel
	// carries its AGE and never its reason — "last updated 3 days ago" is
	// useful to a stranger, "producer script/watch-services.sh has not run
	// since Tuesday" describes the operator's infrastructure to them.
	publicPage := obj(map[string]any{
		"slug": str(), "name": str(), "description": str(),
		"generated_at":    timeString(),
		"show_provenance": boolean(),
		"panels": arr(obj(map[string]any{
			"id": str(), "schema": str(), "title": str(), "span": integer(),
			"state":       map[string]any{"type": "string", "enum": []string{"fresh", "stale", "failed", "never_produced"}},
			"produced_at": timeString(),
			"data":        map[string]any{"description": "The payload as the producer sent it."},
			// Present only on a link published with show_provenance.
			"provenance": provenance,
		})),
	})

	// ── Webhooks (§10b.4) ───────────────────────────────────────────────────
	webhook := obj(map[string]any{
		"id": str(),
		"panel": map[string]any{"type": "string",
			"description": "A token is bound to exactly ONE panel, so a leaked token can write that panel and nothing else."},
		"name": str(),
		"token": map[string]any{"type": "string",
			"description": "Returned once, by the mint call, and stored as a digest thereafter."},
		"url":           str(),
		"created_by":    str(),
		"created_at":    timeString(),
		"revoked_at":    timeString(),
		"last_fired_at": timeString(),
		"fire_count":    integer(),
		"live":          boolean(),
	})

	// ── Actions (§8b) ───────────────────────────────────────────────────────
	actionInput := obj(map[string]any{
		"name": str(), "label": str(),
		"type":     map[string]any{"type": "string", "enum": []string{"string", "number", "boolean", "select"}},
		"required": boolean(), "default": str(),
		"options": arr(str()),
	})
	action := obj(map[string]any{
		"id": str(),
		"kind": map[string]any{"type": "string", "enum": []string{"call", "link", "toggle", "custom"},
			"description": "Closed set. A `link` carries an ENTITY reference, never a URL — a panel that could render an arbitrary link is a phishing surface a producer controls."},
		"label":   str(),
		"style":   map[string]any{"type": "string", "enum": []string{"default", "primary", "danger"}},
		"confirm": obj(map[string]any{"title": str(), "body": str()}),
		"routine": map[string]any{"type": "string",
			"description": "Read-only. The caller dispatches an ACTION ID, never a routine name, so a button cannot be redirected at something the panel author did not declare."},
		"routine_changed_since_publication": boolean(),
		"params":                            anyObject(),
		"inputs":                            arr(actionInput),
		"target":                            arr(str()),
		"ref":                               obj(map[string]any{"kind": str(), "id": str()}),
	})

	archiveRequest, archiveResponse, folderReview := pageManagementSchemas(accessSubject)
	page["required"] = []string{"created_by_test", "archived"}
	pageRow["required"] = []string{"created_by_test", "archived"}
	// Only the two reads can return recipient choices. Mutations share the base schemas.
	sharingRead := func(base map[string]any, levels ...string) DomainSchema {
		response := maps.Clone(base)
		props := maps.Clone(base["properties"].(map[string]any))
		props["conditional_writes"] = map[string]any{"type": "boolean", "description": "The server checks sharing preconditions in the write transaction."}
		props["recipient_levels"] = map[string]any{
			"type": "object", "description": "Available sharing levels by user ID. An empty array means no level is available. The map is omitted when no options were requested, visible or found.",
			"additionalProperties": arr(map[string]any{"type": "string", "enum": levels}),
		}
		response["properties"] = props
		return DomainSchema{Response: response, Parameters: []map[string]any{
			{"name": "recipient_options", "in": "query", "required": false,
				"description": "Set to 1 to request sharing choices. Without recipient_id, only callers allowed to view member access receive the directory-wide list.",
				"schema":      map[string]any{"type": "string", "enum": []string{"1"}}},
			{"name": "recipient_id", "in": "query", "required": false,
				"description": "Limit sharing choices to this workspace user ID. Requires recipient_options=1.",
				"schema":      str()},
		}}
	}

	aclVersion := []map[string]any{{"name": "acl_version", "in": "query", "required": false, "description": "Apply this entry change only at this folder ACL version.", "schema": map[string]any{"type": "integer", "minimum": 0}}}
	return map[string]DomainSchema{
		"POST /api/v1/pages/{slug}/archive":        {Request: archiveRequest, RequestRequired: true, Response: archiveResponse},
		"POST /api/v1/pages/{slug}/archive/delete": pageArchiveDeleteSchema(),
		"POST /api/v1/pages/{slug}/unarchive":      {Request: archiveRequest, RequestRequired: true, Response: archiveResponse},
		"POST /api/v1/pages/{slug}/return-private": {Request: archiveRequest, RequestRequired: true, Response: pageReturnPrivateSchema(accessSubject)},
		"GET /api/v1/pages": {
			Response:   arr(pageRow),
			Parameters: pageCatalogQueryParameters(),
			SuccessHeaders: map[string]any{"X-Total-Count": map[string]any{
				"description": "Authorized rows matching all catalog filters, before limit and offset.",
				"schema":      map[string]any{"type": "integer", "minimum": 0},
			}},
		},
		"DELETE /api/v1/pages/{slug}": {
			// 204, no body. Declared so the document says "nothing comes back"
			// rather than leaving a client to guess at an empty object.
			Response: obj(map[string]any{}),
		},
		"GET /api/v1/pages/{slug}/grants": sharingRead(grantsResponse, "read", "comment", "write"),
		"PUT /api/v1/pages/{slug}/grants": {
			Request: obj(map[string]any{
				"subject_type": map[string]any{"type": "string", "enum": []string{"user", "crew", "agent", "workspace"}},
				"subject":      str(),
				"subject_id":   str(),
				"level":        map[string]any{"type": "string", "enum": []string{"read", "comment", "propose", "produce", "write"}},
				"expected_levels": map[string]any{"type": "array", "maxItems": 3, "uniqueItems": true,
					"items":       map[string]any{"type": "string", "enum": []string{"read", "comment", "propose", "write"}},
					"description": "Add only if these direct levels still match. An empty set requires no direct non-producer access. Exclusive with replace_levels."},
				"replace_levels": map[string]any{"type": "array", "minItems": 1, "maxItems": 3, "uniqueItems": true,
					"items":       map[string]any{"type": "string", "enum": []string{"read", "comment", "propose", "write"}},
					"description": "Replace this exact set of direct levels in one transaction. Producer grants are preserved. Omit for an additive grant."},
				"panels": map[string]any{"type": "array", "items": str(),
					"description": "Optional. Restricts a produce grant to named panels; omitted means every panel on the page."},
			}),
			Response: grantsResponse,
		},
		"DELETE /api/v1/pages/{slug}/grants": {Response: grantsResponse},
		"POST /api/v1/pages/{slug}/panels/{panelId}/producer/authorize": {
			// No fields: the page, the panel and the producer are all in the path
			// and the stored spec. An empty object (or no body) is the request.
			Request: map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{}},
			Response: obj(map[string]any{
				"page":       str(),
				"panel":      str(),
				"producer":   map[string]any{"type": "string", "description": "agent/<slug>, the producer the panel's spec declares."},
				"authorized": map[string]any{"type": "boolean"},
				"changed":    map[string]any{"type": "boolean", "description": "False when this owner had already authorized it."},
			}),
		},
		"GET /api/v1/pages/{slug}/access": {Response: accessResponse},
		"GET /api/v1/pages/access":        {Response: subjectAccessResponse},

		// Folders (#2527). Reads are filtered to what the caller reaches
		// (§5/12); the two membership writes carry version fences (§5/8).
		"GET /api/v1/page-folders": {Response: folderList},
		"POST /api/v1/page-folders": {
			Request: obj(map[string]any{
				"name":  str(),
				"slug":  map[string]any{"type": "string", "description": "Optional; derived from the name when omitted."},
				"icon":  map[string]any{"type": "string", "description": "Optional. A crew icon name; anything outside the crew icon set is refused."},
				"color": map[string]any{"type": "string", "description": "Optional. A crew palette key; anything else is refused."},
				"owner": map[string]any{"type": "string", "description": "`crew/<slug>`, required. The creator must be a workspace admin, or a MANAGER (or higher) who belongs to that crew."},
			}),
			RequestRequired: true,
			Response:        folder,
		},
		"GET /api/v1/page-folders/{slug}": {Response: folderShow},
		"PATCH /api/v1/page-folders/{slug}": {
			Request: obj(map[string]any{
				"name":  str(),
				"icon":  map[string]any{"type": "string", "description": "An empty string clears the icon; an omitted field keeps it."},
				"color": map[string]any{"type": "string", "description": "An empty string clears the colour; an omitted field keeps it."},
			}),
			RequestRequired: true,
			Response:        folder,
		},
		"DELETE /api/v1/page-folders/{slug}": {
			// 204, no body. Refused with 409 while any page — reachable by
			// the caller or not — is in the folder.
			Response: obj(map[string]any{}),
		},
		"POST /api/v1/page-folders/{slug}/pages": {
			Request: obj(map[string]any{
				"page":          map[string]any{"type": "string", "description": "The slug of the page to file here; it leaves any other folder it was in."},
				"pages_version": map[string]any{"type": "integer", "description": "The page's pages_version as last read. Required."},
				"acl_version":   map[string]any{"type": "integer", "description": "The folder's acl_version as last read. Required."},
				"dry_run":       boolean(), "confirm": boolean(), "review_token": str(),
			}),
			RequestRequired: true,
			Response:        map[string]any{"oneOf": []any{folderPage, folderReview}},
		},
		"POST /api/v1/page-folders/{slug}/pages:batch": {
			Request: obj(map[string]any{
				"pages": map[string]any{"type": "array", "items": obj(map[string]any{
					"page":          str(),
					"pages_version": map[string]any{"type": "integer", "description": "That page's pages_version as last read. Required."},
				}), "description": "The pages to file here. One transaction: every page is checked on its own, and one refusal moves nothing and names the page."},
				"acl_version": map[string]any{"type": "integer", "description": "The folder's acl_version as last read. Required."},
			}),
			RequestRequired: true,
			Response:        folderPages,
		},
		"GET /api/v1/page-folders/{slug}/acl": sharingRead(folderACL, "read", "write"),
		"PUT /api/v1/page-folders/{slug}/acl": {
			Parameters: aclVersion,
			Request: obj(map[string]any{
				"subject_type": map[string]any{"type": "string", "enum": []string{"user", "crew", "workspace"}, "description": "`agent` is refused with 400."},
				"subject_id":   map[string]any{"type": "string", "description": "A user by id or email, a crew by id or slug; omitted for `workspace`."},
				"can_read":     map[string]any{"type": "boolean", "description": "May be omitted or true. `false` is refused with 400: there is no can edit without can view; delete the entry instead."},
				"can_write":    map[string]any{"type": "boolean", "description": "Can edit: rename the folder, edit the pages inside, take pages out. Defaults to false (can view)."},
			}),
			RequestRequired: true,
			Response:        folderACL,
		},
		"PUT /api/v1/page-folders/{slug}/agent-access": {
			Request: obj(map[string]any{
				"level":       map[string]any{"type": "string", "enum": []string{"none", "read", "propose"}, "description": "Never write: a folder gives its agents at most read and suggest. Levels other than none need the artifact_agent_access_modes flag (409 otherwise)."},
				"acl_version": map[string]any{"type": "integer", "description": "The folder's acl_version as last read. Required; a stale one is 409."},
			}),
			RequestRequired: true,
			Response: obj(map[string]any{
				"folder": str(), "acl_version": integer(),
				"agent_access":           map[string]any{"type": "string", "enum": []string{"none", "read", "propose"}},
				"agent_access_available": map[string]any{"type": "boolean"},
			}),
		},
		"DELETE /api/v1/page-folders/{slug}/acl/{subject_type}/{subject_id}": {
			Parameters: aclVersion,
			// 204, no body. The workspace subject is `workspace/workspace`.
			Response: obj(map[string]any{}),
		},
		"GET /api/v1/pages/{slug}/access/me": {Response: accessMe},
		"DELETE /api/v1/page-folders/{slug}/pages/{page}": {
			Request: obj(map[string]any{
				"pages_version": map[string]any{"type": "integer", "description": "The page's pages_version as last read. Required."},
			}),
			RequestRequired: true,
			Response:        folderPage,
		},

		"GET /api/v1/pages/{slug}/versions": {
			Response: obj(map[string]any{
				"page": str(), "retained": integer(), "versions": arr(version),
			}),
		},
		"POST /api/v1/pages/{slug}/rollback": {
			Request: obj(map[string]any{
				"to": map[string]any{"type": "integer",
					"description": "Required. The version to restore, from the versions list."},
			}),
			Response: obj(map[string]any{
				"page": page, "rolled_back_to": integer(), "version": integer(),
				"dimmed": map[string]any{"type": "array", "items": str(),
					"description": "Panels the rollback brought back that hold no current data. A rollback never resurrects an old payload, and naming them here tells the operator who ran it rather than leaving them to find a blank panel five minutes later."},
			}),
		},

		"GET /api/v1/pages/{slug}/export": {Response: bundle},
		"POST /api/v1/pages/import": {
			Request: obj(mergeProps(bundleProps, map[string]any{
				"slug": map[string]any{"type": "string", "description": "The slug to create in this workspace."},
				"bind": map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"},
					"description": "One entry per declared reference, mapping the bundle's name to something that exists here."},
			})),
			Response: page,
		},

		"GET /api/v1/pages/{slug}/public": {
			Response: obj(map[string]any{"page": str(), "links": arr(publicToken)}),
		},
		"POST /api/v1/pages/{slug}/public": {
			Request: obj(map[string]any{
				"expires_in_days": map[string]any{"type": "integer",
					"description": "Default 30, maximum 365. OMIT the field to take the server's default; sending a number pins one that can drift from it."},
				"password": map[string]any{"type": "string",
					"description": "8–72 bytes. bcrypt silently truncates past 72, so a longer one is refused rather than quietly shortened."},
				"show_provenance": map[string]any{"type": "boolean",
					"description": "Default false. Producer and routine names are internal vocabulary; a public page that carries them describes the operator's infrastructure to whoever holds the link."},
			}),
			Response: publicToken,
		},
		"DELETE /api/v1/pages/{slug}/public/{tokenId}": {Response: revoked},

		"GET /api/v1/pages/{slug}/webhooks": {
			Response: obj(map[string]any{"page": str(), "webhooks": arr(webhook)}),
		},
		"POST /api/v1/pages/{slug}/webhooks": {
			Request:  obj(map[string]any{"panel": str(), "name": str()}),
			Response: webhook,
		},
		"DELETE /api/v1/pages/{slug}/webhooks/{webhookId}": {Response: revoked},

		// The token in the path IS the authentication, and the body is the
		// payload with no envelope — the same bytes the CLI write path takes,
		// judged by the same schema.
		"POST /api/v1/page-webhooks/{token}": {
			Request: anyObject(),
			Response: obj(map[string]any{
				"accepted": boolean(), "panel": str(), "seq": integer(),
			}),
		},

		"GET /api/v1/public/pages/{token}": {Response: publicPage},
		"POST /api/v1/public/pages/{token}/unlock": {
			Request: obj(map[string]any{"password": str()}),
			// A correct password SERVES the page; there is no separate
			// "unlocked" acknowledgement to round-trip for.
			Response: publicPage,
		},

		"GET /api/v1/pages/{slug}/panels/{panelId}/actions": {
			Response: obj(map[string]any{"page": str(), "panel": str(), "actions": arr(action),
				"can_dispatch": map[string]any{"type": "boolean",
					"description": "Whether the dispatch endpoint's caller gates admit this caller: the MANAGER+ role floor and, on a private Page, custody (its owner or the workspace OWNER). False for a MEMBER, and for a workspace ADMIN reading another member's private Page (the actions are readable, audited, but dispatch is refused). Per-action gates (call kind, active routine, valid inputs) still apply on dispatch."}}),
		},
		"POST /api/v1/pages/{slug}/panels/{panelId}/actions/{actionId}": {
			Request: obj(map[string]any{
				"inputs": map[string]any{"type": "object", "additionalProperties": true,
					"description": "The inputs the action declares. An Idempotency-Key header is bound to the RESOLVED inputs, so retrying is safe and replaying the same key with different inputs answers 409."},
			}),
			Response: obj(map[string]any{
				"status": map[string]any{"type": "string", "enum": []string{"SCHEDULED", "DEDUPED"},
					"description": "The run is QUEUED, not finished. A dispatch returns when the work is accepted; the outcome arrives on the run."},
				"pending_id": str(), "fire_at": timeString(),
				"deduped": boolean(), "coalesced": boolean(),
				"page": str(), "panel": str(), "action": str(), "routine": str(),
			}),
		},
		"GET /api/v1/pages/{slug}": {
			Response: page,
		},
		"POST /api/v1/pages": {
			Request: createBody, Response: page,
		},
		"PATCH /api/v1/pages/{slug}": {
			Request: patchBody, Response: page,
		},
		// The single write path (§11). The body IS the payload: there is no
		// field for a producer, a run id or a timestamp, because those are
		// attached server-side from the token and the server's clock (§4
		// rule 5, §7.1b). A payload over 64 KiB is refused with the rejection
		// envelope, 422 and never a 500 (§10, §10b.3); the producer's own
		// verdict rides on `?state=failed`.
		//
		// A push over the RATE limit answers 429 with a Retry-After header and
		// {error, reason, scope, retry_after_secs, page, panel} (§10b.3, the
		// pattern pipelines_exec.go already uses). `scope` is "panel" or
		// "workspace": one says this producer is too fast, the other says the
		// workspace is, and they need different fixes.
		"PUT /api/v1/pages/{slug}/panels/{panelId}/data": {
			Request: anyObject(),
			Response: obj(map[string]any{
				"accepted": boolean(), "page": str(), "panel": str(),
				"seq":        integer(),
				"state":      map[string]any{"type": "string", "enum": []string{"fresh", "stale", "failed", "never_produced"}},
				"provenance": provenance,
				"rejected": map[string]any{"type": "boolean",
					"description": "Never present on success. A refused push answers 422 with the rejection envelope instead: {rejected, kind, message, detail{bytes_attempted, bytes_limit}}."},
			}),
		},
	}
}

// pageRulesOnHoldSchema is a list of rules that wait for somebody to allow them.
func pageRulesOnHoldSchema(description string) map[string]any {
	str := func(description string) map[string]any {
		return map[string]any{"type": "string", "description": description}
	}
	return map[string]any{"type": "array", "description": description, "items": map[string]any{
		"type":     "object",
		"required": []string{"panel", "rule", "hash", "effect", "reason", "can_approve", "who_can_approve"},
		"properties": map[string]any{
			"panel": str("The panel's id."), "panel_title": str("The panel's title, when it has one."),
			"rule":            map[string]any{"type": "string", "enum": []string{"refresh", "wake", "on_failure", "public"}},
			"hash":            str("Stands for the rule's current content. Send it back to allow exactly this rule."),
			"effect":          str("What the rule does once it is allowed, in a sentence."),
			"reason":          str("Why it does nothing now."),
			"can_approve":     map[string]any{"type": "boolean", "description": "This caller holds the right the rule needs, and their token, if they use one, has its scope."},
			"who_can_approve": str("Who can allow it."),
		},
	}}
}

// pageRulesUnavailableSchema marks an answer whose list of rules is missing.
func pageRulesUnavailableSchema() map[string]any {
	return map[string]any{"type": "boolean", "description": "The list of rules on hold could not be read, so rules_on_hold is missing; absent otherwise."}
}

// pageApproveRulesSchema is the request half: rules named by what was listed.
func pageApproveRulesSchema(description string) map[string]any {
	str := map[string]any{"type": "string"}
	return map[string]any{"type": "array", "description": description, "items": map[string]any{
		"type": "object", "required": []string{"panel", "rule", "hash"},
		"properties": map[string]any{"panel": str, "rule": map[string]any{"type": "string", "enum": []string{"refresh", "wake", "on_failure", "public"}}, "hash": str},
	}}
}

// mergeProps returns a fresh map holding both property sets; the panel spec is
// shared between the read shape and the write shape and neither may mutate it.
func mergeProps(a, b map[string]any) map[string]any {
	out := make(map[string]any, len(a)+len(b))
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = v
	}
	return out
}

// withoutKey copies a property map without one entry. The panel spec is shared
// between the API shapes and the bundle, and the bundle carries one field
// fewer; mutating the shared map would silently change the others.
func withoutKey(props map[string]any, drop string) map[string]any {
	out := make(map[string]any, len(props))
	for k, v := range props {
		if k == drop {
			continue
		}
		out[k] = v
	}
	return out
}
