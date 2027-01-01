package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/inbox"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/pipeline"
)

// List returns workspace-visible, non-ephemeral pipelines for the
// caller's workspace. Sorted by invocation_count DESC by default —
// the natural "what are my crews actually using" view.
//
// GET /api/v1/workspaces/{workspaceId}/pipelines
//
// Query parameters:
//
//	include_ephemeral=1      include auto-generated delegation wraps
//	include_hidden=1         include workspace_visible=0 entries
//	author_crew_id=crew_xyz  filter to one author crew
//	limit=50                 defaults to 500; cap at 500
//	offset=0                 row offset, capped at 1000000
//	order=popularity|recent|name
//	q=pricing page           words that must all appear in the name, slug,
//	                         description or the text of a step (ODCH-RT-03);
//	                         limit/offset then page the matches
func (h *PipelineHandler) List(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	q := r.URL.Query()
	limit, offset, ok := routineListPage(w, q.Get("limit"), q.Get("offset"), 500)
	if !ok {
		return
	}
	f := pipeline.ListFilters{
		WorkspaceID:      workspaceID,
		IncludeEphemeral: q.Get("include_ephemeral") == "1",
		IncludeHidden:    q.Get("include_hidden") == "1",
		AuthorCrewID:     q.Get("author_crew_id"),
		Status:           q.Get("status"),
		Limit:            limit,
		Offset:           offset,
	}
	switch q.Get("order") {
	case "recent":
		f.OrderBy = pipeline.OrderByRecent
	case "name":
		f.OrderBy = pipeline.OrderByName
	default:
		f.OrderBy = pipeline.OrderByPopularity
	}

	terms := routineSearchTerms(q.Get("q"))
	if len(terms) > 0 {
		// The match needs the definition, which SQL cannot read, so take the
		// whole (capped) set and page the matches below.
		f.Limit, f.Offset = 0, 0
	}
	rows, err := h.store.List(r.Context(), f)
	if err != nil {
		h.logger.Error("pipeline list", "error", err)
		replyError(w, http.StatusInternalServerError, "list pipelines")
		return
	}
	if len(terms) > 0 {
		matched := rows[:0:0]
		for _, p := range rows {
			if routineMatchesTerms(p, terms) {
				matched = append(matched, p)
			}
		}
		if offset >= len(matched) {
			matched = nil
		} else {
			matched = matched[offset:]
		}
		if len(matched) > limit {
			matched = matched[:limit]
		}
		rows = matched
	}
	setRoutineListNextOffset(w, offset, limit, len(rows))
	// Routine-definition tag filter (v123): browse routines by tag for
	// cross-crew discovery. Best-effort — a tag-store error degrades to
	// the unfiltered list rather than failing.
	var tagSet map[string]struct{}
	if tag := q.Get("tag"); tag != "" && h.db != nil {
		if ids, terr := pipeline.NewPipelineTagStore(h.db).PipelineIDsByTag(r.Context(), workspaceID, tag); terr == nil {
			tagSet = ids
		}
	}
	out := make([]pipelineResponse, 0, len(rows))
	for _, p := range rows {
		if tagSet != nil {
			if _, ok := tagSet[p.ID]; !ok {
				continue
			}
		}
		out = append(out, toPipelineResponse(p, false))
	}
	// Enrich the list with two cross-cutting bits:
	//   - author_agent_name: lets the UI render "Authored by Eva"
	//     instead of a UUID. Single batch query keyed on author_agent_id.
	//   - linked_issue_count + linked_issues: how many issues bind
	//     this routine via missions.routine_id. Single GROUP BY scan;
	//     identifiers truncated to 3 per routine to bound payload.
	// Both are best-effort — if the lookup fails we log and keep the
	// list minus the enrichment rather than failing the whole call.
	h.enrichRecordedRoutineState(r.Context(), workspaceID, out)
	enrichPipelineListAuthorNames(r.Context(), h.db, h.logger, out)
	enrichPipelineListLinkedIssues(r.Context(), h.db, h.logger, workspaceID, out)
	enrichPipelineDrafts(r.Context(), h.db, h.logger, workspaceID, out)
	enrichPipelineFolders(r.Context(), h.db, workspaceID, out)
	writeJSON(w, http.StatusOK, out)
}

// Get returns a single pipeline by slug, including its definition.
// GET /api/v1/workspaces/{workspaceId}/pipelines/{slug}
func (h *PipelineHandler) Get(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	slug := r.PathValue("slug")
	p, err := h.store.GetBySlug(r.Context(), workspaceID, slug)
	if errors.Is(err, pipeline.ErrNotFound) {
		replyError(w, http.StatusNotFound, "pipeline not found")
		return
	}
	if err != nil {
		h.logger.Error("pipeline get", "error", err, "slug", slug)
		replyError(w, http.StatusInternalServerError, "load pipeline")
		return
	}
	out := toPipelineResponse(p, true)
	batch := []pipelineResponse{out}
	h.enrichRecordedRoutineState(r.Context(), workspaceID, batch)
	enrichPipelineDrafts(r.Context(), h.db, h.logger, workspaceID, batch)
	out = batch[0]
	// Files this routine runs (#2560): the pure projection from the
	// definition, then presence/size/header from the author crew's share.
	// Always an array on the detail — `[]` when nothing is declared.
	files := []pipeline.FileRef{}
	if dsl, perr := pipeline.Parse([]byte(p.DefinitionJSON)); perr == nil {
		files = pipeline.DescribeFiles(dsl)
		if h.mayReadAuthorCrewFiles(r, workspaceID, p) {
			files = h.enrichPipelineFiles(r.Context(), p.AuthorCrewID, files)
		}
	}
	out.Files = &files
	// Only for a routine actually awaiting review — the lookup is a
	// wasted query otherwise, and a stale reason on an active routine
	// would be worse than none.
	if p.Status == "proposed" {
		out.RiskReasons = h.riskReasonsForRoutine(r.Context(), workspaceID, p.Slug)
		out.InboxItemID = h.inboxItemForRoutine(r.Context(), workspaceID, p.Slug)
	}
	// What approving or enabling would approve (security review 5, finding
	// 4): every http credential step's destination and the credential it
	// would send. Shown to the OWNER/ADMIN who approves them; they send the
	// credential ids back, and the approval binds exactly those.
	if mcpBindingCallerApproves(r) {
		if _, dests, derr := routineCredentialDestinations(r.Context(), h.db, workspaceID, p); derr != nil {
			h.logger.Warn("pipeline get: credential destinations", "error", derr, "slug", slug)
		} else if len(dests) > 0 {
			out.CredentialDestinations = dests
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// mayReadAuthorCrewFiles answers whether the caller may see what the author
// crew's share says about the files a routine runs. Those are the crew's
// files, so only people who reach the crew get them, and author_crew_id is a
// plain column value: a crew of another workspace is refused for everyone,
// OWNER and ADMIN included. The paths belong to the definition and need no
// check. A failed check refuses.
func (h *PipelineHandler) mayReadAuthorCrewFiles(r *http.Request, workspaceID string, p *pipeline.Pipeline) bool {
	if p.AuthorCrewID == "" {
		return false
	}
	ok, err := crewBelongsToWorkspace(r.Context(), h.db, p.AuthorCrewID, workspaceID)
	if err == nil && ok {
		ok, err = callerReachesCrew(r, h.db, p.AuthorCrewID)
	}
	if err != nil {
		h.logger.Warn("pipeline get: crew access", "error", err, "slug", p.Slug)
		return false
	}
	return ok
}

// Delete soft-deletes a pipeline by slug.
// DELETE /api/v1/workspaces/{workspaceId}/pipelines/{slug}
func (h *PipelineHandler) Delete(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	// Audit M2-promoted (HIGH): MEMBER must NOT delete pipelines.
	// Sibling handlers (Save / Rollback / ImportPipeline) already
	// gate on canRole(role, "delete"|"manage"|"create"); Delete was
	// the gap LIVE-verified by A13.2 (MEMBER did MANAGER+ actions
	// on 8/8 endpoints).
	role := RoleFromContext(r.Context())
	if !canRole(role, "delete") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}
	slug := r.PathValue("slug")
	p, err := h.store.GetBySlug(r.Context(), workspaceID, slug)
	if errors.Is(err, pipeline.ErrNotFound) {
		replyError(w, http.StatusNotFound, "pipeline not found")
		return
	}
	if err != nil {
		h.logger.Error("pipeline delete: lookup", "error", err)
		replyError(w, http.StatusInternalServerError, "load pipeline")
		return
	}
	if err := h.store.SoftDelete(r.Context(), p.ID); err != nil {
		h.logger.Error("pipeline delete", "error", err)
		replyError(w, http.StatusInternalServerError, "delete pipeline")
		return
	}

	// Clear the routine's dangling inbox escalations. A deleted routine used
	// to leave its "proposed for review" escalation (and any failed-run /
	// waitpoint items it raised) unresolved in the inbox forever — 38 deleted
	// routines still showed escalations. Resolve them in the same operation:
	// the precise proposal source_id, plus a payload sweep that catches
	// failed-run alerts ($.pipeline_id) and pending waitpoints
	// ($.pipeline_run_id). Best-effort — the soft-delete above is authoritative.
	actorID := ""
	if u := UserFromContext(r.Context()); u != nil {
		actorID = u.ID
	}
	inbox.ResolveByThreadOrSource(r.Context(), h.db, h.logger, workspaceID,
		inbox.KindEscalation, routineProposalInboxSource(workspaceID, slug), routineThreadKey(workspaceID, slug), "dismissed", actorID)
	inbox.ResolveByPipeline(r.Context(), h.db, h.logger, workspaceID, p.ID, "dismissed", actorID)
	h.broadcastInboxUpdated(workspaceID, "routine_deleted")
	h.broadcastRoutinesChanged(workspaceID, "deleted")

	w.WriteHeader(http.StatusNoContent)
}

// ExportPipeline returns a portable bundle for a pipeline. The
// bundle is a self-contained JSON document a downstream workspace
// (or marketplace consumer) can import via POST .../import.
//
// Bundle shape (format = "crewship-pipeline-bundle/v1"):
//
//	{
//	  "format": "crewship-pipeline-bundle/v1",
//	  "pipeline": { name, description, definition, dsl_version,
//	                authored_via, change_summary },
//	  "history":  [{version, definition_hash, change_summary, ...}],
//	  "metadata": { exported_at, source_workspace_id, ... }
//	}
//
// We deliberately exclude author_crew_id, author_agent_id, runtime
// stats (invocation_count, last_invoked_at), and any
// installation-specific data — the receiving workspace will fill
// those in at import time. This keeps marketplace bundles
// installation-independent.
//
// GET /api/v1/workspaces/{ws}/pipelines/{slug}/export
func (h *PipelineHandler) ExportPipeline(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	slug := r.PathValue("slug")
	p, err := h.store.GetBySlug(r.Context(), workspaceID, slug)
	if errors.Is(err, pipeline.ErrNotFound) {
		replyError(w, http.StatusNotFound, "pipeline not found")
		return
	}
	if err != nil {
		replyError(w, http.StatusInternalServerError, "load pipeline")
		return
	}
	includeHistory := r.URL.Query().Get("include_history") == "1"
	type historyItem struct {
		Version       int             `json:"version"`
		Hash          string          `json:"definition_hash"`
		Definition    json.RawMessage `json:"definition,omitempty"`
		ChangeSummary string          `json:"change_summary,omitempty"`
		ParentVersion *int            `json:"parent_version,omitempty"`
		CreatedAt     string          `json:"created_at"`
	}
	var history []historyItem
	if includeHistory {
		versions, _ := h.store.ListVersions(r.Context(), p.ID, 500)
		for _, v := range versions {
			history = append(history, historyItem{
				Version:       v.Version,
				Hash:          v.DefinitionHash,
				Definition:    json.RawMessage(v.DefinitionJSON),
				ChangeSummary: v.ChangeSummary,
				ParentVersion: v.ParentVersion,
				CreatedAt:     v.CreatedAt.Format(time.RFC3339Nano),
			})
		}
	}
	bundle := map[string]any{
		"format": "crewship-pipeline-bundle/v1",
		"pipeline": map[string]any{
			"name":        p.Name,
			"description": p.Description,
			"slug":        p.Slug,
			"dsl_version": p.DSLVersion,
			"definition":  json.RawMessage(p.DefinitionJSON),
		},
		"metadata": map[string]any{
			"exported_at":         time.Now().UTC().Format(time.RFC3339Nano),
			"source_workspace_id": workspaceID,
			"definition_hash":     p.DefinitionHash,
			"head_version":        p.InvocationCount, // misnamed — leave for caller transparency
		},
	}
	if includeHistory {
		bundle["history"] = history
	}
	writeJSON(w, http.StatusOK, bundle)
}

// ImportPipeline creates a pipeline from a portable bundle. Used by
// marketplace install flows + cross-workspace transfer. The
// receiving workspace becomes the author crew context (via
// X-Author-Crew header or body field), and the bundle's source
// metadata is preserved on the pipeline row for audit.
//
// POST /api/v1/workspaces/{ws}/pipelines/import
// Body: <pipeline-bundle>  + { "author_crew_id": "..." }
func (h *PipelineHandler) ImportPipeline(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	// Audit M2-promoted: importing a pipeline is the same effective
	// privilege as Save (creates a new pipeline row). Same gate.
	role := RoleFromContext(r.Context())
	if !canRole(role, "create") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}
	var bundle struct {
		Format   string `json:"format"`
		Pipeline struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Slug        string          `json:"slug"`
			DSLVersion  string          `json:"dsl_version"`
			Definition  json.RawMessage `json:"definition"`
		} `json:"pipeline"`
		Metadata map[string]any `json:"metadata"`
		// Caller-supplied author_crew_id; required since the
		// bundle deliberately doesn't carry one.
		AuthorCrewID string `json:"author_crew_id"`
	}
	// #1416 item 4: cap the request body like every exec route already
	// does (maxExecBodyBytes) -- unlike those routes, ImportPipeline had
	// no MaxBytesReader at all, so a create-role member could pin server
	// memory with an oversized/deeply-nested bundle.
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxExecBodyBytes)).Decode(&bundle); err != nil {
		replyError(w, http.StatusBadRequest, "invalid bundle")
		return
	}
	if bundle.Format != "crewship-pipeline-bundle/v1" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":  "unsupported bundle format",
			"format": bundle.Format,
		})
		return
	}
	if bundle.Pipeline.Name == "" || len(bundle.Pipeline.Definition) == 0 {
		replyError(w, http.StatusBadRequest, "bundle missing pipeline.name or pipeline.definition")
		return
	}
	if bundle.AuthorCrewID == "" {
		replyError(w, http.StatusBadRequest, "author_crew_id required (the crew that will own this imported pipeline)")
		return
	}
	// Run validation at import — we don't want a malformed bundle
	// to land in the workspace registry. Cross-references against
	// the receiving workspace's agents are checked too.
	dsl, err := pipeline.Parse(bundle.Pipeline.Definition)
	if err != nil {
		replyError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	agentSlugs, _ := h.lookupAgentSlugs(r, bundle.AuthorCrewID)
	pipelineSlugs, _ := h.lookupPipelineSlugs(r, workspaceID)
	if err := pipeline.Validate(dsl, agentSlugs, pipelineSlugs); err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{
			"error": "imported pipeline failed validation: " + err.Error(),
			"hint":  "the receiving workspace must have all referenced agent slugs",
		})
		return
	}
	// An import goes live without a review, so whoever imports is the approver.
	reasons := dsl.StaticRiskReasons()
	if !h.requireSecretApprover(w, r, bundle.AuthorCrewID, reasons) {
		return
	}
	importSlug := bundle.Pipeline.Slug
	if importSlug == "" {
		importSlug = bundle.Pipeline.Name
	}
	live, prior, ok := h.loadRiskProfile(w, r, workspaceID, importSlug)
	if !ok || !h.requireLiveSecretApprover(w, r, live, bundle.AuthorCrewID, reasons, prior) {
		return
	}
	// Slug: prefer bundle's slug, fall back to slugifyName(name).
	slug := bundle.Pipeline.Slug
	if slug == "" {
		// Reuse the runtime helper — same shape as sidecar/CLI.
		slug = bundle.Pipeline.Name // best-effort; Save will reject
		// invalid shapes, which prompts the importer to rename.
	}
	importedFromURL := ""
	if bundle.Metadata != nil {
		if v, ok := bundle.Metadata["source_workspace_id"].(string); ok {
			importedFromURL = "workspace:" + v
		}
	}
	now := time.Now().UTC()
	in := pipeline.SaveInput{
		Reviewed:       pipeline.ReviewedAs(live),
		ApprovedBy:     governanceActor(r),
		WorkspaceID:    workspaceID,
		Slug:           slug,
		Name:           bundle.Pipeline.Name,
		Description:    bundle.Pipeline.Description,
		DSLVersion:     bundle.Pipeline.DSLVersion,
		DefinitionJSON: string(bundle.Pipeline.Definition),
		Author: pipeline.AuthorMeta{
			CrewID:      bundle.AuthorCrewID,
			Via:         pipeline.AuthoredViaImported,
			ImportedURL: importedFromURL,
		},
		// Imports skip the test_run gate by design — a marketplace
		// bundle is presumed to have passed test_run in its source
		// workspace. The receiving operator can run a manual
		// test_run from the UI before invoking.
		LastTestRunAt:     &now,
		LastTestRunPassed: true,
	}
	if h.rejectGitHubTokenRoutine(w, r, in.WorkspaceID, in.Author.CrewID, in.DefinitionJSON) {
		return
	}
	saved, err := h.store.Save(r.Context(), in)
	if errors.Is(err, pipeline.ErrAuthorCrewUnknown) {
		replyError(w, http.StatusForbidden, "crew does not belong to this workspace")
		return
	}
	if replyRoutineChanged(w, err) {
		return
	}
	if errors.Is(err, pipeline.ErrSlugConflict) {
		replyError(w, http.StatusConflict, "slug already exists in workspace")
		return
	}
	if replyScheduleConflict(w, err) {
		return
	}
	if err != nil {
		h.logger.Error("pipeline import save", "error", err)
		replyError(w, http.StatusInternalServerError, "Failed to import pipeline")
		return
	}
	h.auditRoutineRepair(r, live, saved)
	recordRoutineHTTPCredentialApprovals(r, h.db, h.logger, workspaceID, saved, "import")
	writeJSON(w, http.StatusCreated, toPipelineResponse(saved, true))
}

// replyScheduleConflict answers the schedule-preset gate (#2495) the way the
// user save door already does: 409 plus the structured conflict, so a client
// can open the named plan and repair its preset instead of parsing prose.
// Every door that changes an active recipe needs it — the gate moved out of
// the publication branch and now fires for imports and agent saves too, and
// without this those two would report a 500 for a refusal that is entirely
// actionable.
func replyScheduleConflict(w http.ResponseWriter, err error) bool {
	if errors.Is(err, pipeline.ErrInvalidTrigger) {
		replyError(w, http.StatusUnprocessableEntity, err.Error())
		return true
	}
	var conflict *pipeline.ScheduleDraftConflict
	if !errors.As(err, &conflict) {
		return false
	}
	writeJSON(w, http.StatusConflict, map[string]any{
		"error": err.Error(),
		// The way out, in the envelope rather than in `reason`, which clients
		// parse. Renaming a required input means the recipe and the plan have
		// to move together: neither satisfies the other on its own, so the
		// escape is one save that carries both, or switching the plan off
		// first.
		"hint":              "Update this plan's inputs in the same save (send a `trigger` block), repair the plan first if the new inputs already fit, or disable the plan, publish, then repair its inputs before re-enabling it.",
		"schedule_conflict": conflict,
	})
	return true
}

// ListVersions returns the version history for a pipeline.
// GET /api/v1/workspaces/{ws}/pipelines/{slug}/versions
func (h *PipelineHandler) ListVersions(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	slug := r.PathValue("slug")
	p, err := h.store.GetBySlug(r.Context(), workspaceID, slug)
	if errors.Is(err, pipeline.ErrNotFound) {
		replyError(w, http.StatusNotFound, "pipeline not found")
		return
	}
	if err != nil {
		h.logger.Error("pipeline list versions: load", "error", err)
		replyError(w, http.StatusInternalServerError, "load pipeline")
		return
	}
	limit := 100
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := parseSmallInt(v); err == nil {
			limit = n
		}
	}
	versions, err := h.store.ListVersions(r.Context(), p.ID, limit)
	if err != nil {
		h.logger.Error("pipeline list versions: query", "error", err)
		replyError(w, http.StatusInternalServerError, "list versions")
		return
	}
	// HEAD comes from pipelines.head_version — after a rollback it points
	// at an older row, so clients must not infer it from MAX(version) (#996).
	head, err := h.store.HeadVersion(r.Context(), p.ID)
	if err != nil {
		h.logger.Error("pipeline list versions: head", "error", err)
		replyError(w, http.StatusInternalServerError, "list versions")
		return
	}
	type versionRow struct {
		Version       int    `json:"version"`
		IsHead        bool   `json:"is_head"`
		Hash          string `json:"definition_hash"`
		AuthorType    string `json:"author_type"`
		AuthorID      string `json:"author_id"`
		ParentVersion *int   `json:"parent_version,omitempty"`
		ChangeSummary string `json:"change_summary,omitempty"`
		CreatedAt     string `json:"created_at"`
		// TestResult is the latest Test run of this exact definition (ODCH-RT-13).
		TestResult *pipeline.TestResult `json:"test_result,omitempty"`
	}
	hashes := make([]string, 0, len(versions))
	for _, v := range versions {
		hashes = append(hashes, v.DefinitionHash)
	}
	tested, terr := h.store.TestResults(r.Context(), workspaceID, hashes)
	if terr != nil {
		h.logger.Warn("pipeline list versions: test results", "error", terr)
	}
	out := make([]versionRow, 0, len(versions))
	for _, v := range versions {
		out = append(out, versionRow{
			TestResult:    tested[v.DefinitionHash],
			Version:       v.Version,
			IsHead:        v.Version == head,
			Hash:          v.DefinitionHash,
			AuthorType:    v.AuthorType,
			AuthorID:      v.AuthorID,
			ParentVersion: v.ParentVersion,
			ChangeSummary: v.ChangeSummary,
			CreatedAt:     v.CreatedAt.Format(time.RFC3339Nano),
		})
	}
	writeJSON(w, http.StatusOK, out)
}

// GetVersion returns one specific version including the full DSL.
// GET /api/v1/workspaces/{ws}/pipelines/{slug}/versions/{n}
func (h *PipelineHandler) GetVersion(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	slug := r.PathValue("slug")
	versionStr := r.PathValue("n")
	versionNum, perr := parseSmallInt(versionStr)
	if perr != nil {
		replyError(w, http.StatusBadRequest, "version must be a positive integer")
		return
	}
	p, err := h.store.GetBySlug(r.Context(), workspaceID, slug)
	if errors.Is(err, pipeline.ErrNotFound) {
		replyError(w, http.StatusNotFound, "pipeline not found")
		return
	}
	if err != nil {
		replyError(w, http.StatusInternalServerError, "load pipeline")
		return
	}
	v, err := h.store.GetVersion(r.Context(), p.ID, versionNum)
	if errors.Is(err, pipeline.ErrNotFound) {
		replyError(w, http.StatusNotFound, "version not found")
		return
	}
	if err != nil {
		h.logger.Error("pipeline get version", "pipeline_id", p.ID, "version", versionNum, "error", err)
		replyError(w, http.StatusInternalServerError, "Failed to load pipeline version")
		return
	}
	body := map[string]any{
		"version":         v.Version,
		"definition_hash": v.DefinitionHash,
		"definition":      json.RawMessage(v.DefinitionJSON),
		"author_type":     v.AuthorType,
		"author_id":       v.AuthorID,
		"parent_version":  v.ParentVersion,
		"change_summary":  v.ChangeSummary,
		"created_at":      v.CreatedAt.Format(time.RFC3339Nano),
	}
	if tested, terr := h.store.TestResults(r.Context(), workspaceID, []string{v.DefinitionHash}); terr == nil && tested[v.DefinitionHash] != nil {
		body["test_result"] = tested[v.DefinitionHash]
	}
	writeJSON(w, http.StatusOK, body)
}

// Rollback rolls the head pointer + definition_json back to a
// previous version. History is preserved (rollback doesn't delete).
// POST /api/v1/workspaces/{ws}/pipelines/{slug}/rollback
// Body: { "version": N }
func (h *PipelineHandler) Rollback(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	// Audit M2-promoted: rollback rewrites the active definition --
	// destructive equivalent of an update. Manage tier matches Save's
	// gating once promoted (see Save below for create-vs-update split).
	role := RoleFromContext(r.Context())
	if !canRole(role, "manage") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}
	slug := r.PathValue("slug")
	// Both real clients (CLI `routine rollback --to N` and the versions UI)
	// send {"target_version": N}; the handler historically decoded only
	// {"version": N}, 400-ing every client rollback. Accept both, canonical
	// name first.
	var body struct {
		TargetVersion int `json:"target_version"`
		Version       int `json:"version"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		replyError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if body.Version == 0 {
		body.Version = body.TargetVersion
	}
	if body.Version < 1 {
		replyError(w, http.StatusBadRequest, "version must be >= 1")
		return
	}
	p, err := h.store.GetBySlug(r.Context(), workspaceID, slug)
	if errors.Is(err, pipeline.ErrNotFound) {
		replyError(w, http.StatusNotFound, "pipeline not found")
		return
	}
	if err != nil {
		replyError(w, http.StatusInternalServerError, "load pipeline")
		return
	}
	var notify func()
	rolled, err := h.store.RollbackAudited(r.Context(), p.ID, body.Version, governanceActor(r), func(tx *sql.Tx, origin string) (err error) {
		notify, err = appendSettingsAudit(r, tx, h.policyJournal, "routine.origin_binding.restore", "pipeline", p.ID, map[string]any{"version": body.Version, "previous": map[string]any{"chat_origin_id": nil}, "current": map[string]any{"chat_origin_id": origin}})
		return err
	})
	if replyScheduleConflict(w, err) {
		return
	}
	if errors.Is(err, pipeline.ErrNotFound) {
		replyError(w, http.StatusNotFound, "version not found")
		return
	}
	if err != nil {
		h.logger.Error("pipeline rollback", "error", err)
		replyError(w, http.StatusInternalServerError, "Failed to roll back pipeline")
		return
	}
	if notify != nil {
		notify()
	}
	recordRoutineHTTPCredentialApprovals(r, h.db, h.logger, workspaceID, rolled, "rollback")
	writeJSON(w, http.StatusOK, toPipelineResponse(rolled, true))
}

// internalSaveRequest carries the IPC body sidecar→main forwards
// for an agent emitting a new pipeline definition. Test-run gate
// is enforced by the handler — the sidecar must call test_run
// first and pass the resulting timestamp through.
type internalSaveRequest struct {
	WorkspaceID string `json:"workspace_id"`
	Slug        string `json:"slug"`
	Name        string `json:"name"`
	// Pointer, as on userSaveRequest (#2373): an omitted field preserves the
	// stored description on re-save, an explicit "" clears it. An agent
	// re-emitting a definition without a description must not erase the one
	// a human wrote (#2405).
	Description   *string         `json:"description,omitempty"`
	Definition    json.RawMessage `json:"definition"`
	AuthorCrewID  string          `json:"author_crew_id"`
	AuthorAgentID string          `json:"author_agent_id"`
	AuthorChatID  string          `json:"author_chat_id"`
	AuthorRunID   string          `json:"author_run_id"`
	SourceRunID   string          `json:"source_run_id"`
	// TargetCrewSlug re-points ownership at the crew this routine is being
	// built FOR. Accepted only from the onboarding setup crew, which in
	// exchange may own nothing itself — see internal_delegated_crew.go.
	TargetCrewSlug string `json:"target_crew_slug,omitempty"`
	// SaveToken is the HMAC-signed proof minted by the internal
	// /pipelines/test_run that THIS authoring crew just dry-run-validated
	// THIS definition_hash. It is the ONLY thing that clears the store
	// test-gate on the agent-authored path (#1371). The previously-accepted
	// last_test_run_at / last_test_run_passed body fields were forgeable and
	// are no longer read — an agent claiming "it passed" is not proof it did.
	SaveToken string `json:"save_token,omitempty"`
	// ChangeSummary is an optional one-line provenance note recorded on the
	// pipeline_versions row (surfaced in the versions UI and CLI).
	ChangeSummary string `json:"change_summary,omitempty"`
	// Trigger + Activation are B8's atomic authoring extension (#2359):
	// when Trigger is set, the routine, its version and this trigger are
	// created in ONE transaction (pipeline.Store.SaveWithTrigger). See
	// pipeline_trigger.go.
	Trigger    *triggerRequestBody `json:"trigger,omitempty"`
	Activation string              `json:"activation,omitempty"`
}

// userSaveRequest is the body shape for the workspace-scoped save
// endpoint. Workspace_id comes from the path (wsCtx middleware), not
// the body. Author identity is inferred from the JWT — user_id +
// authored_via = "user_api". The optional author_crew_id lets UI
// authors pin a specific crew context for runtime; without it, runs
// fall back to the first crew the saving user belongs to.
type userSaveRequest struct {
	Slug string `json:"slug"`
	Name string `json:"name"`
	// Pointer distinguishes an omitted field (preserve on re-save) from an
	// explicit empty string (clear it).
	Description  *string         `json:"description,omitempty"`
	Definition   json.RawMessage `json:"definition"`
	AuthorCrewID string          `json:"author_crew_id,omitempty"`
	// AuthorAgentID names the agent the routine ACTS AS at run time. It is not
	// a credit line: crewship_actions.go injects it as the dispatched verb's
	// agent_id, and issue.comment has no other source for one, so a routine
	// saved without it cannot comment on an issue at all. Until this field
	// existed the CLI's --author-agent was read and discarded, which made that
	// verb unreachable from every CLI-authored routine.
	//
	// Must name an agent of AuthorCrewID — the same crew the DSL's agent_slug
	// references resolve against — and it is proved here rather than trusted,
	// because on the user door the body is written by whoever is calling.
	//
	// authored_via stays "user_api" when it is set. A human saved this; naming
	// an acting agent does not make the routine agent-authored, and the audit
	// trail must not claim it does.
	AuthorAgentID     string `json:"author_agent_id,omitempty"`
	LastTestRunAt     string `json:"last_test_run_at,omitempty"` // RFC3339
	LastTestRunPassed bool   `json:"last_test_run_passed,omitempty"`
	// SkipTestGate is honored only when the caller's role is
	// OWNER or ADMIN; lower roles get a 403 if they try. Used by
	// UI flows that have already test-run'd the definition through
	// the /test_run endpoint and pass last_test_run_at + true here.
	SkipTestGate bool `json:"skip_test_gate,omitempty"`
	// SkipGovernanceGate forces a risky definition live as 'active'
	// instead of landing it in the maker-checker 'proposed' queue.
	// OWNER/ADMIN-only (403 for lower roles), symmetric with
	// SkipTestGate. Used by the seeder — which runs as OWNER and ships
	// hand-curated, trusted definitions — so a fresh workspace's
	// starter routines are immediately runnable rather than 36 rows
	// stuck "awaiting approval". Agent-authored routines (InternalSave)
	// deliberately have no such escape hatch: their risky saves must
	// still be reviewed.
	SkipGovernanceGate bool `json:"skip_governance_gate,omitempty"`
	// SaveToken is the HMAC-signed proof returned by /test_run that
	// THIS user just successfully ran THIS definition_hash. When
	// present and valid, supersedes the body-trust on
	// last_test_run_at — that field can be omitted entirely. See
	// pipelines_save_token.go for the threat model rationale.
	SaveToken string `json:"save_token,omitempty"`
	// ChangeSummary is an optional one-line provenance note recorded on the
	// pipeline_versions row (surfaced in the versions UI and `routine
	// versions`). `routine iterate` writes its round/score here.
	ChangeSummary string `json:"change_summary,omitempty"`
	// Trigger + Activation are B8's atomic authoring extension (#2359):
	// when Trigger is set, the routine, its version and this trigger are
	// created in ONE transaction (pipeline.Store.SaveWithTrigger). See
	// pipeline_trigger.go.
	Trigger    *triggerRequestBody `json:"trigger,omitempty"`
	Activation string              `json:"activation,omitempty"`
	// Expected is what the editor started from: name, description and
	// definition_hash, each optional. See expectedRoutineState.
	Expected json.RawMessage `json:"expected,omitempty"`
}

// expectedRoutineState decodes the optional "expected" object. An unknown field
// is refused: ignoring it would promise a comparison that never happens.
func expectedRoutineState(raw json.RawMessage) (*pipeline.ExpectedState, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var expected pipeline.ExpectedState
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&expected); err != nil {
		return nil, errors.New("expected takes name, description and definition_hash, each a string")
	}
	return &expected, nil
}

// assertAuthorAgentInCrew proves author_agent_id names a live agent of the
// routine's author crew, and writes the refusal if it does not.
//
// Both halves matter. The WORKSPACE check is the tenancy fence: an agent id is
// injected into every crewship verb this routine dispatches, and the internal
// routes read it as the actor, so an unchecked value is a way to act as another
// tenant's agent. The CREW check is the one the runtime needs: the acting agent
// is resolved in the routine's author-crew context (the same context agent_slug
// references resolve in), and a sibling crew's agent would be an actor the
// routine's own autonomy bound was never computed for.
//
// An agent in another workspace and an agent that does not exist get the SAME
// message, so this is not an existence oracle for ids the caller cannot read.
//
// Returns false when it has already written a response.
func (h *PipelineHandler) assertAuthorAgentInCrew(w http.ResponseWriter, r *http.Request, workspaceID, crewID, agentID string) bool {
	if strings.TrimSpace(agentID) == "" {
		return true
	}
	if strings.TrimSpace(crewID) == "" {
		replyError(w, http.StatusBadRequest,
			"author_agent_id requires author_crew_id — the acting agent is resolved in the routine's author crew")
		return false
	}
	var found string
	err := h.db.QueryRowContext(r.Context(),
		`SELECT id FROM agents WHERE id = ? AND crew_id = ? AND workspace_id = ? AND deleted_at IS NULL`,
		agentID, crewID, workspaceID).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		replyError(w, http.StatusBadRequest,
			"author_agent_id does not name an agent in this routine's author crew")
		return false
	}
	if err != nil {
		h.logger.Error("pipeline save: resolve author agent", "error", err, "crew", crewID)
		replyError(w, http.StatusInternalServerError, "Failed to resolve author agent")
		return false
	}
	return true
}

// keepsActingAgent reports whether the routine already saved under slug has an
// author agent that assertAuthorAgentInCrew would accept if it were named now:
// a live agent of the crew this save names.
func (h *PipelineHandler) keepsActingAgent(ctx context.Context, workspaceID, slug, crewID string) (bool, error) {
	var keeps bool
	err := h.db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM pipelines p
		JOIN agents a ON a.id = p.author_agent_id AND a.workspace_id = p.workspace_id
		WHERE p.workspace_id = ? AND p.slug = ? AND p.deleted_at IS NULL
		  AND a.crew_id = ? AND a.deleted_at IS NULL)`,
		workspaceID, slug, crewID).Scan(&keeps)
	return keeps, err
}

// denyNonPrivilegedFlag writes a 403 and returns true when a save escape-hatch
// flag was set by a caller below OWNER/ADMIN. skip_test_gate and
// skip_governance_gate both funnel through here so the OWNER/ADMIN allow-list
// is defined once and can't drift between the two gates.
func denyNonPrivilegedFlag(w http.ResponseWriter, role, flagName string, set bool) bool {
	if set && role != "OWNER" && role != "ADMIN" {
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error": flagName + " requires OWNER or ADMIN role",
		})
		return true
	}
	return false
}

// Save is the workspace-scoped save endpoint that backs the UI's
// "New routine" flow. JWT auth + MANAGER+ role required. The
// distinction from InternalSave: author identity is extracted from
// the user context (not trusted from the body), and authored_via is
// always "user_api" so audit logs show real human authorship.
//
// POST /api/v1/workspaces/{wsId}/pipelines/save
func (h *PipelineHandler) Save(w http.ResponseWriter, r *http.Request) {
	h.saveWithPublication(w, r, nil)
}

func (h *PipelineHandler) saveWithPublication(w http.ResponseWriter, r *http.Request, publication *pipeline.DraftPublication) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	user := UserFromContext(r.Context())
	role := RoleFromContext(r.Context())
	if user == nil {
		replyError(w, http.StatusUnauthorized, "auth required")
		return
	}
	if !canRole(role, "create") {
		replyError(w, http.StatusForbidden, "MANAGER+ role required to save routines")
		return
	}

	// #1416 item 4: cap the request body like every exec route already
	// does (maxExecBodyBytes) -- Save had no MaxBytesReader at all, so a
	// MANAGER+ member could pin server memory with an oversized/deeply-
	// nested definition.
	var body userSaveRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxExecBodyBytes)).Decode(&body); err != nil {
		replyError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if body.Slug == "" || len(body.Definition) == 0 {
		replyError(w, http.StatusBadRequest, "slug + definition required")
		return
	}
	// Publishing a draft has its own revision check.
	var expected *pipeline.ExpectedState
	if publication == nil {
		var expectedErr error
		if expected, expectedErr = expectedRoutineState(body.Expected); expectedErr != nil {
			replyError(w, http.StatusBadRequest, expectedErr.Error())
			return
		}
	}
	// Both save escape hatches are OWNER/ADMIN-only. One guard per flag, but the
	// role allow-list lives in a single helper so a policy change (e.g. add a
	// role, or tighten to OWNER-only) can't drift between the two gates.
	if denyNonPrivilegedFlag(w, role, "skip_test_gate", body.SkipTestGate) {
		return
	}
	if denyNonPrivilegedFlag(w, role, "skip_governance_gate", body.SkipGovernanceGate) {
		return
	}
	// B8 (#2359) atomic authoring: an optional trigger + activation, created
	// in the SAME transaction as the routine + version below.
	trigger, triggerErr := triggerInputFromBody(body.Trigger, body.Activation)
	if triggerErr != nil {
		replyError(w, http.StatusUnprocessableEntity, triggerErr.Error())
		return
	}
	if trigger != nil {
		trigger.CreatorKind, trigger.CreatorUserID = scheduleCreatorFromRequest(r)
	}

	dsl, err := pipeline.Parse(body.Definition)
	if err != nil {
		replyError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	// An edit of a deleted routine says so before the checks below judge what
	// is stored: a deleted routine has no acting agent left to keep, and that
	// refusal would send the person after the wrong problem. The store checks
	// again inside the save's transaction.
	if expected != nil {
		if _, err := h.store.GetBySlug(r.Context(), workspaceID, body.Slug); errors.Is(err, pipeline.ErrNotFound) {
			replyError(w, http.StatusNotFound, "This routine was deleted.")
			return
		} else if err != nil {
			h.logger.Error("pipeline save: read the edited routine", "error", err, "slug", body.Slug)
			replyError(w, http.StatusInternalServerError, "Failed to load pipeline")
			return
		}
	}

	// If author_crew_id is provided, validate the user's agent slugs
	// against THAT crew (cross-crew validation). If absent, skip
	// agent-slug validation so the routine saves with whatever the
	// DSL declares — runtime resolution at first invocation surfaces
	// any mismatch with a clear error.
	var agentSlugs map[string]struct{}
	if body.AuthorCrewID != "" {
		var lookupErr error
		agentSlugs, lookupErr = h.lookupAgentSlugs(r, body.AuthorCrewID)
		if lookupErr != nil {
			h.logger.Warn("pipeline user save: lookup agent slugs", "error", lookupErr, "crew", body.AuthorCrewID)
			agentSlugs = nil
		}
	}
	pipelineSlugs, err := h.lookupPipelineSlugs(r, workspaceID)
	if err != nil {
		h.logger.Warn("pipeline user save: lookup pipeline slugs", "error", err, "workspace", workspaceID)
		pipelineSlugs = nil
	}
	if err := pipeline.Validate(dsl, agentSlugs, pipelineSlugs); err != nil {
		replyError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	// Who this routine ACTS AS. Proved before the acting-agent gate below, so
	// that gate reads "a real agent of this crew was named" rather than "the
	// field was non-empty" — otherwise any string would satisfy it and the
	// run-time 400 would come back with an extra step in front of it.
	if !h.assertAuthorAgentInCrew(w, r, workspaceID, body.AuthorCrewID, body.AuthorAgentID) {
		return
	}
	// …and refuse now what would otherwise fail at 03:00. A crewship step whose
	// verb requires an acting agent (issue.comment) cannot run on a routine
	// that names none — the dispatcher has nothing to inject and the internal
	// route answers "agent_id is required". Knowable here; refused here.
	// A re-save that does not mention the agent keeps the stored one
	// (store.Save), so a rename is judged by that agent.
	if err := pipeline.ValidateCrewshipActingAgent(dsl, body.AuthorAgentID != ""); err != nil {
		keeps := false
		if body.AuthorAgentID == "" {
			var lookupErr error
			if keeps, lookupErr = h.keepsActingAgent(r.Context(), workspaceID, body.Slug, body.AuthorCrewID); lookupErr != nil {
				h.logger.Error("pipeline save: read stored author agent", "error", lookupErr, "slug", body.Slug)
				replyError(w, http.StatusInternalServerError, "Failed to resolve author agent")
				return
			}
		}
		if !keeps {
			replyError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
	}
	// Draft-aware resolver so a B→A / A→B cycle authored in the wrong order
	// is caught: the being-saved draft is fed back for its own slug rather
	// than its stale persisted definition (#1427, 2.3a).
	if err := pipeline.CycleDetect(dsl, pipeline.DraftAwareResolver(body.Slug, dsl, h.cycleResolver(r.Context(), workspaceID))); err != nil {
		replyError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	// Governance maker-checker: classify the save. Risky routines (http/egress
	// or code steps, declared credentials, or an integrations_required the
	// author crew can't satisfy) land as 'proposed' and need MANAGER+ approval
	// before they can run; safe ones go live as 'active'.
	_, riskReasons := h.classifyRoutineRisk(r.Context(), workspaceID, body.AuthorCrewID, dsl)

	// What was already accepted. Classifying the STORED definition costs
	// one parse and turns the question from "is this risky" — which a
	// routine declaring credentials answers yes to forever — into "is
	// there anything new to review", which is the question a reviewer is
	// actually being asked.
	live, priorReasons, ok := h.loadRiskProfile(w, r, workspaceID, body.Slug)
	if !ok {
		return
	}
	current := ""
	if live != nil {
		current = live.Status
	}

	decision := gateDecision(gateInput{
		currentStatus: current,
		priorReasons:  priorReasons,
		newReasons:    riskReasons,
	})
	saveStatus := decision.status
	if decision.why != "" && len(riskReasons) > 0 {
		h.logger.Info("pipeline save: review not required",
			"user_id", user.ID, "role", role, "slug", body.Slug,
			"risk_reasons", riskReasons, "reason", decision.why)
	}

	// A live routine that uses secrets is edited only by someone who could have
	// approved them. The save is refused, not proposed: a proposal would stop
	// the live routine.
	if !h.requireLiveSecretApprover(w, r, live, body.AuthorCrewID, riskReasons, priorReasons) {
		return
	}

	// skip_governance_gate (OWNER/ADMIN, checked above) forces the save live
	// even when risky — the trusted-operator / seeder escape hatch.
	if body.SkipGovernanceGate {
		saveStatus = "active"
		if len(riskReasons) > 0 {
			h.logger.Info("pipeline save: governance gate skipped",
				"user_id", user.ID, "role", role, "slug", body.Slug, "risk_reasons", riskReasons)
		}
	}
	if publication != nil && saveStatus == "proposed" {
		if !publication.ApproveRisk {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "Review the capability changes before publishing. The draft and live recipe are unchanged.", "risk_reasons": riskReasons})
			return
		}
		if !h.requireSecretApprover(w, r, body.AuthorCrewID, riskReasons) {
			return
		}
		// Same MANAGER+ reviewer authority as Approve, requested explicitly for
		// this exact draft revision; ordinary draft saves never grant approval.
		saveStatus = "active"
	}
	risky := saveStatus == "proposed"

	description := ""
	if body.Description != nil {
		description = *body.Description
	}
	in := pipeline.SaveInput{
		Publication:         publication,
		Reviewed:            pipeline.ReviewedAs(live),
		WorkspaceID:         workspaceID,
		Slug:                body.Slug,
		Name:                body.Name,
		Description:         description,
		PreserveDescription: body.Description == nil,
		Expected:            expected,
		DefinitionJSON:      string(body.Definition),
		Author: pipeline.AuthorMeta{
			CrewID: body.AuthorCrewID,
			// The agent the routine acts as (validated above). Via stays
			// "user_api": a human authored this, and naming an acting agent
			// must not let the audit trail claim otherwise.
			AgentID: body.AuthorAgentID,
			UserID:  user.ID,
			Via:     pipeline.AuthoredViaUser,
		},
		// Default the gate to UNMET. The user save path does NOT trust the
		// body's last_test_run_passed claim (it's forgeable — that's the whole
		// reason the save_token exists). Only the two proof paths below flip it.
		LastTestRunPassed: body.SkipTestGate,
		Status:            saveStatus,
		ChangeSummary:     body.ChangeSummary,
	}

	// Two — and ONLY two — paths clear the test-gate for a user save:
	// 1. SaveToken: the HMAC proof minted by /test_run that THIS user just
	//    dry-run-validated THIS definition_hash. Verified server-side, no
	//    body trust. This is the path the UI takes.
	// 2. SkipTestGate: an OWNER/ADMIN-only escape hatch (role-gated above).
	// There is deliberately NO body-trust fallback: a missing/invalid token
	// without skip leaves the gate UNMET and the store returns
	// ErrTestRunGateFailed → 422. (The forgeable body fields used to be a
	// silent bypass for any MANAGER+ caller.)
	switch {
	case body.SaveToken != "":
		defHash := definitionHashHex(body.Definition)
		if err := verifySaveToken(h.saveTokenSecret, body.SaveToken, workspaceID, defHash, user.ID); err != nil {
			h.logger.Warn("pipeline save: save_token rejected", "user_id", user.ID, "slug", body.Slug, "err", err)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{
				"error": "save_token invalid (expired, malformed, or signed for a different definition/user)",
			})
			return
		}
		// Token verified — synthesize a passing-now timestamp so the
		// store gate doesn't fire on the body's missing fields.
		now := time.Now().UTC()
		in.LastTestRunAt = &now
		in.LastTestRunPassed = true
		h.logger.Info("pipeline save: cleared via save_token", "user_id", user.ID, "slug", body.Slug)
	case body.SkipTestGate:
		now := time.Now().UTC()
		in.LastTestRunAt = &now
		h.logger.Info("pipeline save: test gate skipped", "user_id", user.ID, "role", role, "slug", body.Slug)
	}

	if h.rejectGitHubTokenRoutine(w, r, in.WorkspaceID, in.Author.CrewID, in.DefinitionJSON) {
		return
	}
	saved, sched, err := h.store.SaveWithTrigger(r.Context(), in, trigger)
	if writeRoutineOriginError(w, err) || replyRoutineChanged(w, err) {
		return
	}
	if replyScheduleConflict(w, err) {
		return
	}
	var changed *pipeline.ChangedElsewhereError
	if errors.As(err, &changed) {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":   "This routine was changed elsewhere. Nothing was saved.",
			"code":    "changed_elsewhere",
			"current": changed.Current,
		})
		return
	}
	if expected != nil && errors.Is(err, pipeline.ErrNotFound) {
		replyError(w, http.StatusNotFound, "This routine was deleted.")
		return
	}
	if errors.Is(err, pipeline.ErrDraftConflict) {
		replyError(w, http.StatusConflict, err.Error())
		return
	}
	if errors.Is(err, pipeline.ErrTestRunGateFailed) {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{
			"error": "save requires a fresh, passing test_run within 5 minutes (or skip_test_gate for OWNER/ADMIN)",
		})
		return
	}
	if errors.Is(err, pipeline.ErrAuthorCrewUnknown) {
		replyError(w, http.StatusForbidden, "crew does not belong to this workspace")
		return
	}
	if errors.Is(err, pipeline.ErrSlugConflict) {
		replyError(w, http.StatusConflict, "slug already exists in workspace")
		return
	}
	if isTriggerValidationError(err) {
		// A bad cron/timezone rolled back the ENTIRE save (B8's atomicity
		// accept line) — the routine and its version were never persisted
		// either, so this is a 422, not a partial success.
		replyError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if err != nil {
		h.logger.Error("pipeline user save", "error", err)
		replyError(w, http.StatusInternalServerError, "Failed to save pipeline")
		return
	}
	h.auditRoutineRepair(r, live, saved)
	recordRoutineHTTPCredentialApprovals(r, h.db, h.logger, workspaceID, saved, "save")
	// Only raise the maker-checker review item when the save actually landed
	// as 'proposed'. A re-save of a routine the store kept 'disabled' (the
	// airbag invariant) must not spawn a misleading "awaiting approval" item.
	if risky && saved.Status == "proposed" {
		h.proposeRoutineInbox(r.Context(), workspaceID, saved, riskReasons, "Routine author ("+user.Email+")")
	} else if (body.SkipGovernanceGate || (publication != nil && publication.ApproveRisk)) && saved.Status == "active" {
		// The trusted OWNER/ADMIN override supersedes maker-checker review. If
		// this slug had a pending "awaiting approval" escalation from an earlier
		// risky save, resolve it now — otherwise a stale approval card lingers
		// for a routine that is already live, and a later reject could re-disable
		// a running routine. Mirrors the Approve path's inbox resolution.
		inbox.ResolveByThreadOrSource(r.Context(), h.db, h.logger, workspaceID,
			inbox.KindEscalation, routineProposalInboxSource(workspaceID, saved.Slug), routineThreadKey(workspaceID, saved.Slug), "approved", user.ID)
		h.broadcastInboxUpdated(workspaceID, "routine_governance_skipped")
	}
	// B8 (#2359): a draft trigger raises exactly one approval item, its
	// receipt pinning the version the trigger was created against.
	if sched != nil && sched.Activation == pipeline.TriggerActivationDraft {
		h.proposeTriggerActivationInbox(r.Context(), workspaceID, saved, sched, "Routine author ("+user.Email+")")
	}
	if publication != nil && h.emitter != nil {
		payload := map[string]any{"slug": saved.Slug, "definition_hash": saved.DefinitionHash, "draft_id": publication.ID, "draft_revision": publication.Revision, "capabilities_approved": publication.ApproveRisk}
		refs := map[string]any{"pipeline_id": saved.ID, "pipeline_slug": saved.Slug}
		if _, err := h.emitter.Emit(r.Context(), journal.Entry{WorkspaceID: workspaceID, Type: journal.EntryPipelinePublished, Severity: journal.SeverityNotice, ActorType: journal.ActorUser, ActorID: user.ID, Summary: "Published routine " + saved.Slug, Payload: payload, Refs: refs}); err != nil {
			h.logger.Error("journal routine publication", "pipeline_id", saved.ID, "error", err)
		}
	}
	h.broadcastRoutinesChanged(workspaceID, "saved")
	writeJSON(w, http.StatusCreated, pipelineSaveResponse{
		pipelineResponse: toPipelineResponse(saved, true),
		Trigger:          toTriggerResponse(trigger, sched),
	})
}

// InternalSave is the trusted endpoint the sidecar forwards to.
// X-Internal-Token authentication runs upstream of this handler;
// here we just trust the caller's claim about author identity.
//
// POST /api/v1/internal/pipelines/save
func (h *PipelineHandler) InternalSave(w http.ResponseWriter, r *http.Request) {
	var body internalSaveRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		replyError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if body.WorkspaceID == "" || body.Slug == "" || len(body.Definition) == 0 {
		replyError(w, http.StatusBadRequest, "workspace_id, slug, definition required")
		return
	}
	// PR-F24: a sidecar's token is workspace-bound — refuse pipeline
	// saves aimed at a foreign tenant.
	if !assertInternalTokenWorkspace(w, r, body.WorkspaceID) {
		return
	}
	// PR-F24 foreign-ID closure: author_crew_id is independent of the
	// workspace_id checked above. A bound ws-A token must not attribute a
	// pipeline to a ws-B crew (and the validator below would otherwise read
	// that foreign crew's agent slugs), so prove it belongs to the bound
	// workspace first. For a crew-bound (crwv1) token this also FILLS IN an
	// omitted author_crew_id with the token's own crew (#1222), so the
	// saved pipeline is never left author-less.
	if !h.provenAgentCrew(w, r, body.WorkspaceID, &body.AuthorCrewID) {
		return
	}
	sourceAgentID, callerCrew := body.AuthorAgentID, body.AuthorCrewID
	// Delegated authorship, for the onboarding Guide only: re-point the write
	// from the crew that CALLED to the crew it is building for. Runs after the
	// assert above, which is what proves AuthorCrewID is the caller's own crew
	// — this is allowed to move that value, and nothing else is. See
	// internal_delegated_crew.go for why the Guide owning its own output was
	// not a cosmetic problem.
	if !resolveDelegatedAuthorCrew(w, r, h.db, h.logger, body.WorkspaceID, body.TargetCrewSlug, &body.AuthorCrewID) {
		return
	}
	// The acting agent belongs to the CALLER's crew, not the target's, so it
	// cannot survive delegation: assertAuthorAgentInCrew below would refuse
	// it, and rightly — a routine owned by the new crew must not dispatch
	// crewship verbs under the Guide's identity long after onboarding ended.
	// A DSL that needs an acting agent gets a clean 422 from
	// ValidateCrewshipActingAgent instead.
	if body.TargetCrewSlug != "" {
		body.AuthorAgentID = ""
	}
	// The slug may already name a routine another crew owns. Same rule as the
	// draft route: an agent changes only its own crew's routines, and moving one
	// between crews takes a person. An agent without a crew has only the routines
	// without one.
	existing, err := h.store.GetBySlug(r.Context(), body.WorkspaceID, body.Slug)
	if err != nil && !errors.Is(err, pipeline.ErrNotFound) {
		h.logger.Error("pipeline internal save: load existing routine", "error", err, "slug", body.Slug)
		replyError(w, http.StatusInternalServerError, "Could not check published recipe")
		return
	}
	if err == nil && existing.AuthorCrewID != body.AuthorCrewID {
		replyError(w, http.StatusForbidden, "published recipe belongs to another crew")
		return
	}

	// Parse + validate before save so the agent gets a clean error
	// message at this layer rather than at the next /run.
	//
	// Semantic checks: pass real agent + pipeline slug sets so the
	// validator catches cross-crew references (agent_slug not in the
	// author crew, call_pipeline target not in the workspace) at
	// save time rather than letting them blow up at first run.
	// Cycle detection runs in a separate pass with a workspace-
	// scoped resolver since CycleDetect needs to walk the call
	// graph beyond `dsl` itself.
	dsl, err := pipeline.Parse(body.Definition)
	if err != nil {
		replyError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	agentSlugs, err := h.lookupAgentSlugs(r, body.AuthorCrewID)
	if err != nil {
		h.logger.Warn("pipeline internal save: lookup agent slugs", "error", err, "crew", body.AuthorCrewID)
		// Non-fatal: fall back to nil-set validation (the original
		// schema-only path) rather than blocking the save on a
		// crew lookup hiccup. The runtime still surfaces unknown
		// agent_slug at first invocation.
		agentSlugs = nil
	}
	pipelineSlugs, err := h.lookupPipelineSlugs(r, body.WorkspaceID)
	if err != nil {
		h.logger.Warn("pipeline internal save: lookup pipeline slugs", "error", err, "workspace", body.WorkspaceID)
		pipelineSlugs = nil
	}
	if err := pipeline.Validate(dsl, agentSlugs, pipelineSlugs); err != nil {
		replyError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	// The author agent is the identity every crewship verb this routine
	// dispatches will act under, so it gets the same crew+workspace proof the
	// user door applies. This path is master-token trusted for its OWN
	// identity, not for an arbitrary agent id it puts in the body — that is the
	// distinction assertBoundCrewWorkspaceDB draws for author_crew_id just
	// above, and the acting agent is the same kind of claim.
	if !h.assertAuthorAgentInCrew(w, r, body.WorkspaceID, body.AuthorCrewID, body.AuthorAgentID) {
		return
	}
	if err := pipeline.ValidateCrewshipActingAgent(dsl, body.AuthorAgentID != ""); err != nil {
		replyError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	// Cycle detection over the workspace's saved pipelines plus this
	// candidate. The resolver loads target DSLs lazily; nodes that
	// aren't in the workspace yet stop the walk on that branch (no
	// false positives — see pipeline.CycleDetect docstring).
	if err := pipeline.CycleDetect(dsl, pipeline.DraftAwareResolver(body.Slug, dsl, h.cycleResolver(r.Context(), body.WorkspaceID))); err != nil {
		replyError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	// B8 (#2359) atomic authoring: an optional trigger + activation, created
	// in the SAME transaction as the routine + version below — this is the
	// sidecar's save_routine path, so it is also THE agent-authoring entry
	// point for a trigger.
	trigger, triggerErr := triggerInputFromBody(body.Trigger, body.Activation)
	if triggerErr != nil {
		replyError(w, http.StatusUnprocessableEntity, triggerErr.Error())
		return
	}
	agent := &pipeline.ScheduleAgent{Crew: body.AuthorCrewID, Caller: callerCrew}
	if trigger != nil {
		// The internal save path is an agent's, whatever caller header it
		// carries: its schedule never gives a routine artifact access.
		trigger.CreatorKind = pipeline.ScheduleCreatorAgent
		trigger.Agent = agent
	}

	// Governance maker-checker (mirrors the user save path): classify the
	// agent-authored save. Risky → 'proposed' (MANAGER+ approval before it can
	// run) + an inbox review item; safe → 'active' as before.
	risky, riskReasons := h.classifyRoutineRisk(r.Context(), body.WorkspaceID, body.AuthorCrewID, dsl)
	live, ok := h.agentMayReplace(w, r, body.WorkspaceID, body.Slug, riskReasons)
	if !ok {
		return
	}

	description := ""
	if body.Description != nil {
		description = *body.Description
	}
	in := pipeline.SaveInput{
		Reviewed:            pipeline.ReviewedAs(live),
		OwnerCrewID:         &body.AuthorCrewID,
		Agent:               agent,
		SourceRunID:         body.SourceRunID,
		SourceAgentID:       sourceAgentID,
		WorkspaceID:         body.WorkspaceID,
		Slug:                body.Slug,
		Name:                body.Name,
		Description:         description,
		PreserveDescription: body.Description == nil,
		DefinitionJSON:      string(body.Definition),
		Author: pipeline.AuthorMeta{
			CrewID:  body.AuthorCrewID,
			AgentID: body.AuthorAgentID,
			ChatID:  body.AuthorChatID,
			RunID:   body.AuthorRunID,
			Via:     pipeline.AuthoredViaAgent,
		},
		// #1371: default the gate UNMET. The autonomous authoring path is held
		// to the SAME bar as the interactive one — it does NOT trust the
		// forgeable last_test_run_passed / last_test_run_at body fields (the
		// whole reason the user path uses a save_token). The ONLY thing that
		// clears the gate is a valid internal save_token minted by
		// /internal/pipelines/test_run for THIS definition_hash + authoring
		// crew. No token → gate stays UNMET → store returns
		// ErrTestRunGateFailed → 422. There is deliberately no OWNER/ADMIN
		// skip escape on this path: an agent has no such role.
		LastTestRunPassed: false,
		Status:            statusForRisk(risky),
		ChangeSummary:     body.ChangeSummary,
	}
	if body.SaveToken != "" {
		defHash := definitionHashHex(body.Definition)
		if err := verifySaveToken(h.saveTokenSecret, body.SaveToken, body.WorkspaceID, defHash, internalSaveTokenSubject(body.AuthorCrewID)); err != nil {
			h.logger.Warn("pipeline internal save: save_token rejected",
				"crew", body.AuthorCrewID, "slug", body.Slug, "err", err)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{
				"error": "save_token invalid (expired, malformed, or signed for a different definition/crew)",
			})
			return
		}
		// Token verified — synthesize a passing-now timestamp so the store
		// gate clears without trusting any body-supplied claim.
		now := time.Now().UTC()
		in.LastTestRunAt = &now
		in.LastTestRunPassed = true
		h.logger.Info("pipeline internal save: cleared via save_token", "crew", body.AuthorCrewID, "slug", body.Slug)
	}

	if h.rejectGitHubTokenRoutine(w, r, in.WorkspaceID, in.Author.CrewID, in.DefinitionJSON) {
		return
	}
	saved, sched, err := h.store.SaveWithTrigger(r.Context(), in, trigger)
	if writeRoutineOriginError(w, err) || replyRoutineChanged(w, err) {
		return
	}
	if errors.Is(err, pipeline.ErrOwnerCrewMismatch) {
		replyError(w, http.StatusForbidden, "published recipe belongs to another crew")
		return
	}
	if errors.Is(err, pipeline.ErrRoutinePlanned) {
		replyCode(w, http.StatusConflict, "routine_needs_review", "A schedule or a waiting automation in a strict crew depends on this routine, so it needs a person to change. It was not changed. Use get_routine_draft and save_routine_draft, then ask someone to publish the draft.")
		return
	}
	if errors.Is(err, pipeline.ErrTestRunGateFailed) {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{
			"error": "save requires a fresh, passing test_run (within 5 minutes)",
		})
		return
	}
	if errors.Is(err, pipeline.ErrAuthorCrewUnknown) {
		replyError(w, http.StatusForbidden, "crew does not belong to this workspace")
		return
	}
	if errors.Is(err, pipeline.ErrSlugConflict) {
		replyError(w, http.StatusConflict, "slug already exists in workspace")
		return
	}
	if replyScheduleConflict(w, err) {
		return
	}
	if isTriggerValidationError(err) {
		// A bad cron/timezone rolled back the ENTIRE save (B8's atomicity
		// accept line) — the routine and its version were never persisted
		// either, so this is a 422, not a partial success.
		replyError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if err != nil {
		h.logger.Error("pipeline internal save", "error", err)
		replyError(w, http.StatusInternalServerError, "Failed to save pipeline")
		return
	}
	if risky && saved.Status == "proposed" {
		h.proposeRoutineInbox(r.Context(), body.WorkspaceID, saved, riskReasons, "Agent routine author")
	}
	// B8 (#2359): a draft trigger raises exactly one approval item, its
	// receipt pinning the version the trigger was created against. This is
	// what the routine-author skill's final message and the CLI's saved
	// output name as the first fire time / awaiting-approval state.
	if sched != nil && trigger.Kept == nil && sched.Activation == pipeline.TriggerActivationDraft {
		h.proposeTriggerActivationInbox(r.Context(), body.WorkspaceID, saved, sched, "Agent routine author")
	}
	h.broadcastRoutinesChanged(body.WorkspaceID, "saved")
	out := pipelineSaveResponse{
		pipelineResponse: toPipelineResponse(saved, true),
		Trigger:          toTriggerResponse(trigger, sched),
	}
	if agent.Pinned != nil {
		h.noticePinnedSchedules(r.Context(), body.WorkspaceID, saved, agent.Pinned)
		out.PinnedSchedules = &pinnedSchedulesResponse{Count: agent.Pinned.Schedules, Version: agent.Pinned.Version,
			Message: "The routine is saved. Its schedules keep running the earlier version until a person moves them to the new one."}
	}
	writeJSON(w, http.StatusCreated, out)
}
