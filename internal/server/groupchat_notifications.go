package server

import (
	"context"
	"strings"

	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/groupchat"
	"github.com/crewship-ai/crewship/internal/groupchatnotify"
)

// Keep the durable projection worker on the server run context and join it
// through the existing background wait group before teardown closes resources.
//
// Conversation writes, the dispatcher's included, are already serialised by
// groupchat's write admission. They now run on one dedicated connection
// (database.OpenBackgroundWriter) instead of the request pool, so the writer
// whose turn it is never waits for a pooled connection behind HTTP reads. A
// database without a file (in-memory test servers) keeps the pool.
func (s *Server) startConversationNotifications(ctx context.Context) {
	if s.db == nil {
		return
	}
	unroute := func() {}
	var writer *database.DB
	var file string
	if err := s.db.QueryRowContext(ctx, `SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&file); err != nil {
		s.logger.Warn("conversation writes stay on the request pool", "error", err)
	} else if file = strings.TrimSpace(file); file != "" {
		w, err := database.OpenBackgroundWriter(file)
		if err != nil {
			s.logger.Warn("conversation writes stay on the request pool", "error", err)
		} else {
			writer = w
			unroute = groupchat.RouteWrites(s.db, w.DB)
		}
	}
	dispatcher := groupchatnotify.New(s.db, s.wsHub, s.logger)
	s.bgWg.Add(1)
	go func() {
		defer s.bgWg.Done()
		dispatcher.Run(ctx)
		// HTTP handlers may still send messages until the listener drains;
		// after unroute they use the pool again, and unroute returns only
		// once no writer is on the dedicated connection.
		unroute()
		if writer != nil {
			if err := writer.Close(); err != nil {
				s.logger.Warn("close conversation writer", "error", err)
			}
		}
	}()
}
