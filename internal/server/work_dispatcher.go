package server

import (
	"sync"
	"time"
)

// workStopTimeout covers the three steps a dispatcher takes at most to stop an
// agent, to take its result and to write it down. It runs beside the steps of
// the shutdown that come first, which take longer at worst, so it adds nothing
// to the time a stop may take (see docs/guides/install.mdx).
const workStopTimeout = 30 * time.Second

// workDispatcher ends the dispatcher of agent work once, for every caller.
type workDispatcher struct {
	stop  func() // cancels it and waits for it
	limit time.Duration
	once  sync.Once
	until time.Time
	ended chan struct{}
}

func (w *workDispatcher) begin() {
	w.once.Do(func() {
		w.until = time.Now().Add(w.limit)
		go func() {
			defer close(w.ended)
			w.stop()
		}()
	})
}

// OwnWorkDispatcher makes the shutdown end the dispatcher of agent work, while
// the conversations, the history and the run records are still open: it stops
// the running agents and has to write down how they ended.
func (s *Server) OwnWorkDispatcher(stop func()) {
	s.workDispatcher = &workDispatcher{stop: stop, limit: workStopTimeout, ended: make(chan struct{})}
}

// StopWorkDispatcher ends the dispatcher and waits for it within its limit. What
// it has not settled by then is left to the next server. Calling it again only
// waits for what is left of that limit.
func (s *Server) StopWorkDispatcher() {
	w := s.workDispatcher
	if w == nil {
		return
	}
	w.begin()
	select {
	case <-w.ended:
		return
	default:
	}
	select {
	case <-w.ended:
	case <-time.After(time.Until(w.until)):
		s.logger.Warn("agent work did not stop before the server; the next start settles it")
	}
}
