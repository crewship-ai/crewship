package api

import "net/http"

func (r *Router) registerArtifactProjectVersionRoutes() {
	authed := r.authMw.RequireAuth
	wsCtx := r.authMw.RequireWorkspace
	// openapi: responses 200,400,401,403,404,500,503
	r.mux.Handle("GET /api/v1/pages/{slug}/artifact", authed(wsCtx(http.HandlerFunc(r.pages.GetArtifactProject))))
	// openapi: responses 200,400,401,403,404,500,503
	r.mux.Handle("GET /api/v1/pages/{slug}/artifact/versions", authed(wsCtx(http.HandlerFunc(r.pages.GetArtifactProject))))
	// openapi: responses 200,400,401,403,404,409,413,500,503,507
	r.authedMut("POST", "/api/v1/pages/{slug}/artifact/versions", roleInline, r.pages.PublishArtifactProject)
	// openapi: query version:integer since:integer; responses 200,400,401,403,404,500,503
	r.mux.Handle("GET /api/v1/pages/{slug}/artifact/files", authed(wsCtx(http.HandlerFunc(r.pages.ListArtifactFiles))))
	// openapi: query version:integer; responses 200,206,304,400,401,403,404,416,500,503
	r.mux.Handle("GET /api/v1/pages/{slug}/artifact/files/{sha256}", authed(wsCtx(http.HandlerFunc(r.pages.GetArtifactFile))))
	// openapi: query version:integer path:string pdf:string; responses 200,206,304,400,401,403,404,416,500,503
	r.mux.Handle("GET /api/v1/pages/{slug}/artifact/drawing", authed(wsCtx(http.HandlerFunc(r.pages.GetArtifactDrawing))))
	// openapi: responses 200,400,401,403,404,409,413,422,500,503,507
	r.authedMut("POST", "/api/v1/pages/{slug}/artifact/files", roleInline, r.pages.ChangeArtifactFiles)
}
