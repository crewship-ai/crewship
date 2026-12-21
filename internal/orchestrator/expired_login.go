package orchestrator

import (
	"errors"
	"strings"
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
		n := "\"" + l.Name + "\""
		if p := providerLabel(l.Provider); p != "" {
			n += " (" + p + ")"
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

// ExpiredLoginRefusal returns the refusal for a run whose model has no
// credential left because a provider login expired, or nil when the run
// still has a model credential or no login was left out.
func ExpiredLoginRefusal(adapter, llmProvider, llmModel string, creds []Credential, expired []ExpiredLogin) error {
	if len(expired) == 0 {
		return nil
	}
	if ModelCredentialReadiness(adapter, llmProvider, llmModel, creds).State != ModelCredentialMissing {
		return nil
	}
	return &ProviderLoginExpiredError{Logins: expired}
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
