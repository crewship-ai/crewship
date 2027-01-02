package craftagent

import (
	"context"
	"errors"
	"sync"

	"github.com/crewship-ai/crewship/internal/featureflags"
)

// FlagKey is the workspace feature flag of one application's agent tools:
// craft_agent_tools_gridcraft, craft_agent_tools_wordcraft, … A missing flag
// row is off. The flag gates only these tools; the instance policy
// (craftapps: the application and "agents" must be open) still applies.
func FlagKey(app string) string { return "craft_agent_tools_" + app }

// Flags answers whether an application's agent tools are on in a workspace.
type Flags interface {
	Enabled(ctx context.Context, workspaceID, app string) bool
}

// DBFlags reads the flags from the feature flag tables.
type DBFlags struct{ DB featureflags.RowQuerier }

// Enabled is false on any read error.
func (f DBFlags) Enabled(ctx context.Context, workspaceID, app string) bool {
	on, err := f.State(ctx, workspaceID, app)
	return err == nil && on
}

// State is Enabled that tells a flag that is off from one that could not be read.
func (f DBFlags) State(ctx context.Context, workspaceID, app string) (bool, error) {
	if f.DB == nil {
		return false, errors.New("no database to read the flag from")
	}
	return featureflags.IsEnabledWith(ctx, f.DB, workspaceID, FlagKey(app))
}

// StaticFlags is a test hook: the listed applications are on everywhere.
type StaticFlags map[string]bool

func (f StaticFlags) Enabled(_ context.Context, _ string, app string) bool { return f[app] }

// Registry holds the generic adapters by application. An application whose
// host owns a hardened path (GridCraft) is bound per call by the host instead.
type Registry struct {
	mu       sync.RWMutex
	adapters map[string]Adapter
}

// Register adds or replaces the adapter of its application. It refuses an
// application without a policy.
func (r *Registry) Register(a Adapter) error {
	if _, ok := PolicyFor(a.App()); !ok {
		return Refusef(ReasonFeatureOff, "no policy for %s", a.App())
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.adapters == nil {
		r.adapters = map[string]Adapter{}
	}
	r.adapters[a.App()] = a
	return nil
}

// Lookup returns the adapter of app.
func (r *Registry) Lookup(app string) (Adapter, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	a, ok := r.adapters[app]
	return a, ok
}
