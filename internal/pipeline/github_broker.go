package pipeline

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/crewship-ai/crewship/internal/orchestrator"
)

// githubBroker is credentials.github_broker, set once at startup like
// credentialDeliveryV2.
var githubBroker atomic.Bool

// SetGitHubBroker makes routines refuse the GitHub tokens the broker keeps out
// of agents.
func SetGitHubBroker(on bool) { githubBroker.Store(on) }

// GitHubBroker reports the current setting.
func GitHubBroker() bool { return githubBroker.Load() }

// reasonGitHubBroker is refused whatever delivery_v2 says: a routine runs in
// the crew's container, where agents could read what it was given.
const reasonGitHubBroker = "github_broker"

const githubBrokerHint = "this server keeps GitHub tokens out of routines (credentials.github_broker); let an agent step use gh or git instead"

func refusedByGitHubBroker(m vaultCredentialMeta) bool {
	return githubBroker.Load() && orchestrator.GitHubBrokerServes(m.credType, m.provider, m.name)
}

// GitHubBrokerRefusal names the credential reference of a routine that would
// be given a GitHub token when it runs, or "".
func GitHubBrokerRefusal(ctx context.Context, db *sql.DB, scope RunScope, d *DSL) (string, error) {
	if !githubBroker.Load() || db == nil {
		return "", nil
	}
	name, ref, err := GitHubTokenOfRoutine(ctx, db, scope, d)
	if err != nil || name == "" {
		return "", err
	}
	return fmt.Sprintf("the routine uses the GitHub token %q (%s): %s", name, ref, githubBrokerHint), nil
}

// GitHubTokenOfRoutine finds the GitHub token a routine would be given and the
// reference that names it, whether or not the broker is on; "" when none.
func GitHubTokenOfRoutine(ctx context.Context, db *sql.DB, scope RunScope, d *DSL) (name, reference string, err error) {
	for _, ref := range ReferencedCredentialTypes(d) {
		var value, hosts string
		var m vaultCredentialMeta
		err := selectedVaultCredential(db, ctx, scope, ref, true).Scan(&m.id, &value, &hosts,
			&m.name, &m.credType, &m.provider, &m.sensitivity, &m.handleOnly, &m.agentDelivery)
		if errors.Is(err, sql.ErrNoRows) {
			continue // A routine may name a credential that is not there yet.
		}
		if err != nil {
			return "", "", fmt.Errorf("check credential %q: %w", ref, err)
		}
		if orchestrator.GitHubBrokerServes(m.credType, m.provider, m.name) {
			return m.name, ref, nil
		}
	}
	return "", "", nil
}
