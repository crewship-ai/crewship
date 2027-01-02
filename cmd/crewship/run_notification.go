package main

import (
	"context"
	"log/slog"
	"net/url"
	"os"
	"strings"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/notify"
	"github.com/crewship-ai/crewship/internal/pipeline"
)

// runNotificationPreview is what a message to an outside channel says about the
// output of a finished run. Nobody can check who reads that channel, so output
// goes out only when the run provably belongs to the workspace. Otherwise the
// message says where to read it.
func runNotificationPreview(ctx context.Context, db chataudience.Queryer, logger *slog.Logger, rec *pipeline.RunRecord) string {
	if rec.Output == "" {
		return ""
	}
	shared, err := chataudience.RoutineRunIsShared(ctx, db, rec.WorkspaceID, rec.ID)
	if err != nil {
		logger.Warn("run notification audience", "error", err, "run_id", rec.ID)
	}
	if err == nil && shared {
		return rec.Output
	}
	text := notify.PrivateOutputNote
	if base := strings.TrimRight(strings.TrimSpace(os.Getenv("CREWSHIP_PUBLIC_URL")), "/"); base != "" {
		text += "\n" + base + "/activity?run=" + url.QueryEscape(rec.ID)
	}
	return text
}
