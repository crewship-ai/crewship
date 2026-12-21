package server

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sync"

	"github.com/crewship-ai/crewship/internal/orchestrator"
)

// relayPolicyStore keeps the network policy each crew's sidecar was settled
// with on the data volume (#5420). A crew sidecar outlives a server restart,
// and the relay must keep allowing exactly what that sidecar allows: the
// settled set includes per-agent hosts (credential endpoints, MCP hosts) that
// only the run that started the sidecar computed, and that the crew's stored
// policy does not hold. Only the orchestrator writes it, with the policy it
// gave the sidecar itself.
type relayPolicyStore struct {
	dir    string
	logger *slog.Logger
	mu     sync.Mutex
}

// relayCrewIDPattern bounds a crew ID used as a file name.
var relayCrewIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

func newRelayPolicyStore(dataRoot string, logger *slog.Logger) *relayPolicyStore {
	if dataRoot == "" {
		return nil
	}
	return &relayPolicyStore{dir: filepath.Join(dataRoot, "egress-relay", "sidecar-policy"), logger: logger}
}

func (s *relayPolicyStore) put(crewID string, p orchestrator.SidecarNetworkPolicy) {
	if s == nil || !relayCrewIDPattern.MatchString(crewID) {
		return
	}
	body, err := json.Marshal(p)
	if err == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		err = writeFileAtomic(s.dir, crewID+".json", body)
	}
	if err != nil && s.logger != nil {
		s.logger.Warn("egress relay: could not keep the crew sidecar policy; after a restart the relay uses the stored crew policy until the crew runs again",
			"crew_id", crewID, "error", err)
	}
}

func (s *relayPolicyStore) get(crewID string) (orchestrator.SidecarNetworkPolicy, bool) {
	var p orchestrator.SidecarNetworkPolicy
	if s == nil || !relayCrewIDPattern.MatchString(crewID) {
		return p, false
	}
	body, err := os.ReadFile(filepath.Join(s.dir, crewID+".json"))
	if err != nil || json.Unmarshal(body, &p) != nil || (p.Mode != "free" && p.Mode != "restricted") {
		return orchestrator.SidecarNetworkPolicy{}, false
	}
	return p, true
}

func writeFileAtomic(dir, name string, body []byte) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "."+name+".*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.Write(body); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, name))
}

// settledSidecarPolicy answers from this process first, then from the store.
func settledSidecarPolicy(mem sidecarPolicy, store *relayPolicyStore) sidecarPolicy {
	return func(crewID string) (orchestrator.SidecarNetworkPolicy, bool) {
		if mem != nil {
			if p, ok := mem(crewID); ok {
				return p, true
			}
		}
		return store.get(crewID)
	}
}
