package api

import (
	"database/sql"
	"log/slog"
	"net/http"
)

// SetupStatusHandler answers a single question: does this Crewship
// install need to be bootstrapped, or is there already an admin?
// Unauthenticated by design — the answer is what tells the browser
// whether to render /login or /bootstrap, so it must be reachable
// before any session exists.
//
// The endpoint also surfaces whether public signup is enabled so the
// frontend can hide or show the "Don't have an account? Sign up" link
// without a second round-trip.
type SetupStatusHandler struct {
	db          *sql.DB
	logger      *slog.Logger
	allowSignup bool
}

// NewSetupStatusHandler builds a handler. allowSignup mirrors the
// flag the AuthHandler is constructed with so a single env-var
// (CREWSHIP_ALLOW_SIGNUP) is the source of truth.
func NewSetupStatusHandler(db *sql.DB, logger *slog.Logger, allowSignup bool) *SetupStatusHandler {
	return &SetupStatusHandler{db: db, logger: logger, allowSignup: allowSignup}
}

type setupStatusResponse struct {
	// NeedsBootstrap is true when the users table is empty. The
	// frontend routes the visitor to /bootstrap in that state
	// instead of /login.
	NeedsBootstrap bool `json:"needs_bootstrap"`
	// AllowSignup reports whether public signup is available after setup — when false, /login
	// hides the "Sign up" link because /api/v1/auth/signup would
	// reject the call anyway.
	AllowSignup bool `json:"allow_signup"`
}

// Status — GET /api/v1/system/setup-status (no auth)
//
// A failed lookup leaves both forms unavailable until a successful retry.
func (h *SetupStatusHandler) Status(w http.ResponseWriter, r *http.Request) {
	var count int
	if err := h.db.QueryRowContext(r.Context(), "SELECT COUNT(*) FROM users").Scan(&count); err != nil {
		h.logger.Error("setup-status: count users", "error", err)
		replyError(w, http.StatusServiceUnavailable, "Setup status unavailable")
		return
	}
	writeJSON(w, http.StatusOK, setupStatusResponse{
		NeedsBootstrap: count == 0,
		AllowSignup:    count > 0 && h.allowSignup,
	})
}
