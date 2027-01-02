package server

import (
	"log/slog"
	"testing"

	"github.com/crewship-ai/crewship/internal/config"
)

// newServerForTest is New for a test: when the test is over, everything that the
// server keeps running is closed. StopBackground alone leaves the API router, the
// journal writer and the journal feed, and with them about 20 MB, until the whole
// package is done. With hundreds of servers the test process ran out of memory.
//
// A test may have called Shutdown or replaced a part itself. All of this can be
// done twice.
func newServerForTest(t testing.TB, cfg *config.Config, logger *slog.Logger, deps *Deps) *Server {
	t.Helper()
	s := New(cfg, logger, deps)
	writer := s.journalWriter
	t.Cleanup(func() {
		s.StopBackground()
		if s.apiRouter != nil {
			s.apiRouter.Shutdown()
		}
		if writer != nil {
			if err := writer.Close(); err != nil {
				t.Errorf("close the journal writer: %v", err)
			}
		}
		// The journal feed ends with the process. It knows the hub, and the hub
		// must not keep the server and the router.
		s.wsHub.SetRunStateProvider(nil)
		s.wsHub.SetDetachedChatStopper(nil)
		s.wsHub.SetDeferredChatStopper(nil)
		s.wsHub.SetEnvironmentWaits(nil)
		s.wsHub.SetStreamAuthenticator(nil)
		s.wsHub.SetChatHandler(nil)
		s.wsHub.SetChannelAuthorizer(nil)
	})
	return s
}
