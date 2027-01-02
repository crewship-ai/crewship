package chatbridge

import (
	"log/slog"
	"time"
)

// chatLaunch emits milestones as they happen, even if a later phase fails.
// Do not carry prompts, responses, executable arguments or provider errors.
type chatLaunch struct {
	logger            *slog.Logger
	receivedAt        time.Time
	crewID, messageID string
}

func (l chatLaunch) mark(phase, field, value string) {
	l.logger.Info("chat launch timing", "phase", phase, "elapsed_ms", time.Since(l.receivedAt).Milliseconds(),
		"received_at", l.receivedAt.UTC().Format(time.RFC3339Nano),
		"crew_id", l.crewID, "trigger_message_id", l.messageID, field, value)
}
