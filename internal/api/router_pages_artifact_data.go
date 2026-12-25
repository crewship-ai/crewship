package api

import "net/http"

func (r *Router) registerArtifactDataRoutes() {
	authed := r.authMw.RequireAuth
	wsCtx := r.authMw.RequireWorkspace
	// openapi: responses 200,400,401,403,404,409,413,500,503
	r.mux.Handle("GET /api/v1/pages/{slug}/artifact/data", authed(wsCtx(http.HandlerFunc(r.pages.ListArtifactData))))
	// openapi: responses 200,400,401,403,404,409,413,500,503
	r.mux.Handle("GET /api/v1/pages/{slug}/artifact/data/{collection}", authed(wsCtx(http.HandlerFunc(r.pages.GetArtifactData))))
	// openapi: responses 200,400,401,403,404,409,413,500,503,507
	r.authedMut("POST", "/api/v1/pages/{slug}/artifact/data/{collection}", roleInline, r.pages.BatchArtifactData)
	// openapi: query version:integer! if_version:integer!; responses 200,400,401,403,404,409,500,503
	r.authedMut("DELETE", "/api/v1/pages/{slug}/artifact/data/{collection}/{document}", roleInline, r.pages.DeleteArtifactDataRow)
	// GET /api/v1/pages/{slug}/artifact/data/{collection}/{document}/photos/{sha256}?version=N — One copy of a photo of a row
	r.mux.Handle("GET /api/v1/pages/{slug}/artifact/data/{collection}/{document}/photos/{sha256}", authed(wsCtx(http.HandlerFunc(r.pages.GetArtifactEntryPhoto))))
	// POST /api/v1/pages/{slug}/artifact/data/{collection}/{document}/photos/add — Add one photo from a device to a row
	r.authedMut("POST", "/api/v1/pages/{slug}/artifact/data/{collection}/{document}/photos/add", roleInline, r.pages.AddArtifactEntryPhoto)
	// DELETE /api/v1/pages/{slug}/artifact/data/{collection}/{document}/photos/{sha256}?row_version=N — Remove one photo of a row
	// openapi: query row_version:integer!
	r.authedMut("DELETE", "/api/v1/pages/{slug}/artifact/data/{collection}/{document}/photos/{sha256}", roleInline, r.pages.RemoveArtifactEntryPhoto)
	// POST /api/v1/pages/{slug}/artifact/data/{collection}/show — Let clients see all data of a chart, or hide it
	r.authedMut("POST", "/api/v1/pages/{slug}/artifact/data/{collection}/show", roleInline, r.pages.ShowArtifactSet)
	// POST /api/v1/pages/{slug}/artifact/data/{collection}/{document}/photos/show — Let clients see a row with its photos
	r.authedMut("POST", "/api/v1/pages/{slug}/artifact/data/{collection}/{document}/photos/show", roleInline, r.pages.ShowArtifactEntry)
	// GET /api/v1/pages/{slug}/artifact/proposals?version=N — What agents propose and the owner has not decided about
	r.mux.Handle("GET /api/v1/pages/{slug}/artifact/proposals", authed(wsCtx(http.HandlerFunc(r.pages.ListArtifactProposals))))
	// GET /api/v1/pages/{slug}/artifact/proposals/{proposal}/photos/{sha256}?version=N — One copy of a proposed photo
	r.mux.Handle("GET /api/v1/pages/{slug}/artifact/proposals/{proposal}/photos/{sha256}", authed(wsCtx(http.HandlerFunc(r.pages.GetArtifactProposalPhoto))))
	// POST /api/v1/pages/{slug}/artifact/proposals/{proposal} — Accept, show or discard one proposal
	r.authedMut("POST", "/api/v1/pages/{slug}/artifact/proposals/{proposal}", roleInline, r.pages.DecideArtifactProposal)
	// openapi: responses 200,400,401,403,404,409,413,429,500,503,507
	r.authedMut("POST", "/api/v1/pages/{slug}/artifact/forms/{form}", roleInline, r.pages.SendArtifactForm)
	// openapi: responses 200,400,401,403,404,409,413,429,500,503,507
	r.authedMut("PUT", "/api/v1/pages/{slug}/artifact/tasks/{block}/{task}", roleInline, r.pages.SetArtifactTask)
	// openapi: responses 200,400,401,403,404,409,500,503
	r.mux.Handle("GET /api/v1/pages/{slug}/artifact/data-runs", authed(wsCtx(http.HandlerFunc(r.pages.ListArtifactDataRuns))))
	// openapi: responses 200,201,400,401,403,404,409,413,500,503
	r.authedMut("POST", "/api/v1/pages/{slug}/artifact/data/{collection}/runs", roleInline, r.pages.StartArtifactDataRun)
	// openapi: responses 200,400,401,403,404,409,500,503
	r.authedMut("POST", "/api/v1/pages/{slug}/artifact/data/{collection}/runs/{run}", roleInline, r.pages.FinishArtifactDataRun)
}
