package api

import "net/http"

func (r *Router) registerArtifactProjectFeedbackRoutes() {
	p := r.pages
	authed := r.authMw.RequireAuth
	wsCtx := r.authMw.RequireWorkspace
	// Reads keep the same pinned snapshot authority as the project view.
	// openapi: responses 200,400,401,403,404,500
	r.mux.Handle("GET /api/v1/pages/{slug}/artifact/comments", authed(wsCtx(http.HandlerFunc(p.GetArtifactProjectComments))))
	// Each mutation rechecks live credentials and Page ownership inside the
	// existing writer fence; workspace membership alone grants no write.
	// openapi: responses 200,400,401,403,404,409,413,500,507
	r.authedMut("POST", "/api/v1/pages/{slug}/artifact/restore", roleInline, p.RestoreArtifactProject)
	// openapi: responses 200,400,401,403,404,409,413,500
	r.authedMut("POST", "/api/v1/pages/{slug}/artifact/share", roleInline, p.ShareArtifactProject)
	// A short address opens the shared version; only who may share changes it.
	// openapi: responses 200,400,401,403,404,500
	r.mux.Handle("GET /api/v1/pages/{slug}/artifact/address", authed(wsCtx(http.HandlerFunc(p.GetArtifactAddress))))
	// openapi: responses 200,400,401,403,404,409,429,500
	r.authedMut("PUT", "/api/v1/pages/{slug}/artifact/address", roleInline, p.PutArtifactAddress)
	// openapi: responses 200,400,401,403,404,500
	r.authedMut("DELETE", "/api/v1/pages/{slug}/artifact/address", roleInline, p.DeleteArtifactAddress)
	// Who can add content to an App: its owner allows an agent, the owner and
	// workspace administrators see and end it.
	// openapi: responses 200,400,401,403,404,500
	r.mux.Handle("GET /api/v1/pages/{slug}/artifact/content-access", authed(wsCtx(http.HandlerFunc(p.GetArtifactContentAccess))))
	// openapi: responses 200,400,401,403,404,409,413,500
	r.authedMut("PUT", "/api/v1/pages/{slug}/artifact/content-access", roleInline, p.PutArtifactContentAccess)
	// openapi: responses 200,400,401,403,404,500
	r.authedMut("DELETE", "/api/v1/pages/{slug}/artifact/content-access", roleInline, p.DeleteArtifactContentAccess)
	// The card in the chat that asks for it.
	// openapi: responses 200,401,403,404,500
	r.mux.Handle("GET /api/v1/agents/{agentId}/chats/{chatId}/content-requests/{requestId}", authed(wsCtx(http.HandlerFunc(p.ArtifactContentRequest))))
	// openapi: responses 200,400,401,403,404,409,413,500
	r.authedMut("POST", "/api/v1/agents/{agentId}/chats/{chatId}/content-requests/{requestId}", roleSelf, p.ArtifactContentRequest)
	// The address alone names its workspace; the handler checks the caller there.
	// openapi: responses 200,401,404,500
	r.mux.Handle("GET /api/v1/artifact-addresses/{name}", authed(http.HandlerFunc(p.ResolveArtifactAddress)))
	// Library publication is owner only and separate from edit; a consumer's
	// pin is a self-contained copy that its readers read without the library.
	// openapi: responses 200,400,401,403,404,500
	r.mux.Handle("GET /api/v1/pages/{slug}/artifact/library", authed(wsCtx(http.HandlerFunc(p.GetArtifactLibrary))))
	// openapi: responses 200,400,401,403,404,413,500
	r.authedMut("POST", "/api/v1/pages/{slug}/artifact/library/publish", roleInline, p.PublishArtifactLibrary)
	// openapi: responses 200,400,401,403,404,500
	r.mux.Handle("GET /api/v1/pages/{slug}/artifact/library-pin", authed(wsCtx(http.HandlerFunc(p.GetArtifactLibraryPin))))
	// openapi: responses 200,400,401,403,404,409,413,500
	r.authedMut("PUT", "/api/v1/pages/{slug}/artifact/library-pin", roleInline, p.PutArtifactLibraryPin)
	// openapi: responses 200,400,401,403,404,500
	r.mux.Handle("GET /api/v1/pages/{slug}/artifact/library-pin/update", authed(wsCtx(http.HandlerFunc(p.GetArtifactLibraryPinUpdate))))
	r.mux.Handle("GET /api/v1/pages/{slug}/artifact/library-pin/files", authed(wsCtx(http.HandlerFunc(p.GetArtifactLibraryPinFiles))))
	// openapi: responses 201,400,401,403,404,409,413,500
	r.authedMut("POST", "/api/v1/pages/{slug}/artifact/comments", roleInline, p.CreateArtifactProjectComment)
	// openapi: responses 200,400,401,403,404,409,500
	r.authedMut("POST", "/api/v1/pages/{slug}/artifact/comments/{commentId}/reply", roleInline, p.ReplyArtifactProjectComment)
}
