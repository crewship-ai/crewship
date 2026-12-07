package server

// SetNetworkWaitPoker wires the chat queue's wake-up. Once a policy change
// makes requested sites available, the continuations waiting for them start
// at once instead of on the queue's next periodic sweep (up to 30 seconds
// later, while the approver watched nothing happen).
func (s *Server) SetNetworkWaitPoker(poke func()) {
	if poke == nil {
		s.networkWaitPoker.Store(nil)
		return
	}
	s.networkWaitPoker.Store(&poke)
}

func (s *Server) pokeNetworkWaits() {
	if poke := s.networkWaitPoker.Load(); poke != nil {
		(*poke)()
	}
}
