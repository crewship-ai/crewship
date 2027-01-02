package main

import (
	"context"
	"database/sql"
	"log/slog"
	"time"

	"github.com/crewship-ai/crewship/internal/database"
)

// seedBuiltinCrewTemplatesAtStart brings the builtin crew template catalog
// in line with the templates embedded in this binary.
//
// The catalog used to be written only when someone listed the templates
// or went through onboarding. An installation set up any other way (the
// CLI, an API client, an upgrade) kept an empty crew_templates table, so
// GET /api/v1/crew-templates/{slug} and hiring from a template answered
// 404 for templates the binary ships. Seeding is idempotent and only
// touches builtin rows, so running it on every start is safe. A failure
// is logged, not fatal: the list endpoint still retries it.
func seedBuiltinCrewTemplatesAtStart(ctx context.Context, db *sql.DB, logger *slog.Logger) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := database.SeedBuiltinCrewTemplates(ctx, db, logger); err != nil {
		logger.Warn("failed to seed builtin crew templates", "error", err)
	}
}
