package orchestrator

import (
	"errors"
	"strings"

	"github.com/crewship-ai/crewship/internal/providerlogin"
)

// ExpiredLogin is a provider login the server left out of a run: its access
// token expired and could not be renewed before the run. It names the login,
// never a value.
type ExpiredLogin struct {
	CredentialID string
	Name         string
	Provider     string
	// NeedsRelogin: only a new login fixes it (the refresh token no longer
	// works). False when the token endpoint was unavailable and a later
	// refresh may still succeed.
	NeedsRelogin bool
}

// ErrProviderLoginExpired matches a ProviderLoginExpiredError.
var ErrProviderLoginExpired = errors.New("provider login expired")

// ProviderLoginExpiredError refuses a run that has no model credential left
// because its provider login expired. Its text is for a person and names
// no internal ID.
type ProviderLoginExpiredError struct {
	Logins []ExpiredLogin
}

func (e *ProviderLoginExpiredError) Error() string { return ExpiredLoginMessage(e.Logins) }

func (e *ProviderLoginExpiredError) Is(target error) bool { return target == ErrProviderLoginExpired }

// ExpiredLoginMessage says which provider login expired and what fixes it.
// It names logins by their name and provider only.
func ExpiredLoginMessage(logins []ExpiredLogin) string {
	if len(logins) == 0 {
		return ""
	}
	names := make([]string, 0, len(logins))
	relogin := false
	for _, l := range logins {
		p := providerLabel(l.Provider)
		var n string
		switch {
		case strings.TrimSpace(l.Name) == "" && p != "":
			n = "for " + p
		case strings.TrimSpace(l.Name) == "":
			n = "of this agent"
		default:
			n = "\"" + l.Name + "\""
			if p != "" {
				n += " (" + p + ")"
			}
		}
		names = append(names, n)
		relogin = relogin || l.NeedsRelogin
	}
	subject := "The provider login " + names[0] + " has"
	if len(names) > 1 {
		subject = "The provider logins " + strings.Join(names, ", ") + " have"
	}
	if relogin {
		return subject + " expired and can no longer be renewed. Log in to the provider again under Credentials → Providers."
	}
	return subject + " expired and could not be renewed right now. Crewship tries again; if this keeps happening, log in to the provider again under Credentials → Providers."
}

// ExpiredLoginRefusal returns the refusal for a run that lost its payer to
// an expired provider login, or nil when no login was left out or the run is
// still paid the way it was meant to be.
func ExpiredLoginRefusal(adapter, llmProvider, llmModel string, creds []Credential, expired []ExpiredLogin) error {
	if !ExpiredLoginBlocksRun(adapter, llmProvider, llmModel, creds, expired) {
		return nil
	}
	return &ProviderLoginExpiredError{Logins: expired}
}

// ExpiredLoginBlocksRun reports whether a run must wait for, or be refused
// over, an expired provider login: either nothing else pays for its model, or
// the expired login is the kind of login this adapter is paid with. In the
// second case another credential (an API key on the same agent) would take
// over silently and bill a different account, so the run is not started.
func ExpiredLoginBlocksRun(adapter, llmProvider, llmModel string, creds []Credential, expired []ExpiredLogin) bool {
	if len(expired) == 0 {
		return false
	}
	if kind := getAdapter(adapter).AuthDelivery().Kind; kind != oauthNone {
		for _, l := range expired {
			if subscriptionLoginKind(l.Provider) == kind {
				return true
			}
		}
	}
	return ModelCredentialReadiness(adapter, llmProvider, llmModel, creds).State == ModelCredentialMissing
}

// subscriptionLoginKind is the login kind of a subscription PROVIDER_LOGIN of
// provider, as credentialOAuthKind decides it.
func subscriptionLoginKind(provider string) oauthKind {
	return credentialOAuthKind(Credential{Type: providerlogin.Type, Provider: provider})
}

func providerLabel(provider string) string {
	switch strings.ToUpper(provider) {
	case "OPENAI":
		return "OpenAI"
	case "ANTHROPIC":
		return "Anthropic"
	case "GOOGLE":
		return "Google"
	case "":
		return ""
	default:
		return provider
	}
}

// ProviderLabel is the name a person reads for a model provider ("Anthropic"
// for ANTHROPIC); an unknown provider is returned as it is.
func ProviderLabel(provider string) string { return providerLabel(provider) }
