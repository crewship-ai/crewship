package api

import (
	"context"
	"net/http"
	"net/url"
	"os"

	"github.com/crewship-ai/crewship/internal/mailer"
)

func (r *Router) registerArtifactClientRoutes() {
	p := r.pages
	authed := r.authMw.RequireAuth
	wsCtx := r.authMw.RequireWorkspace
	var base *url.URL
	if parsed, err := parsePublicBase(os.Getenv("CREWSHIP_PUBLIC_URL")); err == nil {
		base = parsed
	}
	p.SetClientMail(mailer.NewFromEnv(), base, func(ctx context.Context, work func(context.Context)) {
		// The mail of password recovery and this one end together at shutdown.
		if r.recoveryHandler == nil {
			work(context.WithoutCancel(ctx))
			return
		}
		r.recoveryHandler.runInBackground(ctx, work)
	})

	// What a client without an account reaches. No member sign-in stands in
	// front: the handlers check the link or its cookie and the right of the
	// member who sent it, and look at nothing else.
	// openapi: responses 200,400,401,403,404,409,413,429,500,503
	r.mux.Handle("POST /api/v1/client/{id}/open", http.HandlerFunc(p.OpenClientLink))
	// openapi: responses 200,403,500
	r.mux.Handle("POST /api/v1/client/{id}/close", http.HandlerFunc(p.CloseClientLink))
	// openapi: responses 200,404,429,500,503
	r.mux.Handle("GET /api/v1/client/{id}/app", http.HandlerFunc(p.GetClientApp))
	// openapi: responses 200,404,429,500
	r.mux.Handle("GET /api/v1/client/{id}/data", http.HandlerFunc(p.GetClientData))
	// openapi: responses 200,404,429,500
	r.mux.Handle("GET /api/v1/client/{id}/files/{sha256}", http.HandlerFunc(p.GetClientFile))
	// openapi: responses 200,404,429,500
	r.mux.Handle("GET /api/v1/client/{id}/forms/{form}", http.HandlerFunc(p.GetClientForm))
	// openapi: responses 200,400,403,404,409,413,429,500,503
	r.mux.Handle("PUT /api/v1/client/{id}/forms/{form}", http.HandlerFunc(p.SaveClientDraft))
	// openapi: responses 200,400,403,404,409,413,429,500,503
	r.mux.Handle("POST /api/v1/client/{id}/forms/{form}", http.HandlerFunc(p.SendClientForm))
	// openapi: responses 200,404,429,500
	r.mux.Handle("GET /api/v1/client/{id}/messages", http.HandlerFunc(p.ListClientMessages))
	// openapi: responses 200,400,403,404,409,413,429,500,503
	r.mux.Handle("POST /api/v1/client/{id}/messages", http.HandlerFunc(p.SendClientMessage))
	// openapi: responses 202,400,403,413,429,503
	r.mux.Handle("POST /api/v1/client/links", http.HandlerFunc(p.AskClientLink))

	// The members' side.
	// openapi: responses 200,400,401,403,404,500,503
	r.mux.Handle("GET /api/v1/pages/{slug}/artifact/client-release", authed(wsCtx(http.HandlerFunc(p.GetClientRelease))))
	// openapi: responses 200,400,401,403,404,409,413,500,503,504
	r.authedMut("PUT", "/api/v1/pages/{slug}/artifact/client-release", roleInline, p.PutClientRelease)
	// openapi: responses 200,400,401,403,404,409,413,500,503
	r.authedMut("POST", "/api/v1/pages/{slug}/artifact/client-preview", roleInline, p.PreviewClientApp)
	// openapi: query version:integer; responses 200,400,401,403,404,500,503
	r.mux.Handle("GET /api/v1/pages/{slug}/artifact/client-preview/files/{sha256}", authed(wsCtx(http.HandlerFunc(p.GetClientPreviewFile))))
	// openapi: responses 200,400,401,403,404,500,503
	r.mux.Handle("GET /api/v1/pages/{slug}/artifact/public-link", authed(wsCtx(http.HandlerFunc(p.GetPublicLink))))
	// openapi: responses 200,400,401,403,404,409,413,500,503,504
	r.authedMut("PUT", "/api/v1/pages/{slug}/artifact/public-link", roleInline, p.TurnOnPublicLink)
	// openapi: responses 200,400,401,403,404,500,503
	r.authedMut("DELETE", "/api/v1/pages/{slug}/artifact/public-link", roleInline, p.TurnOffPublicLink)
	// openapi: responses 200,400,401,403,404,500,503
	r.mux.Handle("GET /api/v1/pages/{slug}/artifact/client-links", authed(wsCtx(http.HandlerFunc(p.ListClientLinks))))
	// openapi: responses 201,400,401,403,404,409,413,429,500,503
	r.authedMut("POST", "/api/v1/pages/{slug}/artifact/client-links", roleInline, p.CreateClientLinks)
	// openapi: responses 200,400,401,403,404,409,413,500,503
	r.authedMut("PATCH", "/api/v1/pages/{slug}/artifact/client-links/{client}", roleInline, p.PatchClientLink)
	// openapi: responses 200,400,401,403,404,500,503
	r.authedMut("DELETE", "/api/v1/pages/{slug}/artifact/client-links/{client}", roleInline, p.RevokeClientLink)
	// openapi: responses 200,400,401,403,404,409,413,429,500,503
	r.authedMut("POST", "/api/v1/pages/{slug}/artifact/client-links/{client}/renew", roleInline, p.RenewClientLink)
	// openapi: responses 200,400,401,403,404,500,503
	r.authedMut("DELETE", "/api/v1/pages/{slug}/artifact/client-links/{client}/data", roleInline, p.EraseClient)
	// openapi: responses 200,400,401,403,404,500,503
	r.mux.Handle("GET /api/v1/pages/{slug}/artifact/client-links/{client}/messages", authed(wsCtx(http.HandlerFunc(p.ListClientThread))))
	// openapi: responses 200,400,401,403,404,409,413,500,503
	r.authedMut("POST", "/api/v1/pages/{slug}/artifact/client-links/{client}/messages", roleInline, p.SendTeamMessage)
	// openapi: query client:string; responses 200,400,401,403,404,500,503
	r.mux.Handle("GET /api/v1/pages/{slug}/artifact/answers", authed(wsCtx(http.HandlerFunc(p.ListClientAnswers))))
	// openapi: responses 200,400,401,403,404,500,503
	r.mux.Handle("GET /api/v1/pages/{slug}/artifact/answers/{form}", authed(wsCtx(http.HandlerFunc(p.GetOwnAnswers))))
	// openapi: responses 200,400,401,403,404,409,413,429,500,503
	r.authedMut("PUT", "/api/v1/pages/{slug}/artifact/answers/{form}", roleInline, p.SaveOwnDraft)
	// openapi: responses 200,400,401,403,404,409,413,429,500,503
	r.authedMut("POST", "/api/v1/pages/{slug}/artifact/answers/{form}", roleInline, p.SendOwnAnswers)
}
