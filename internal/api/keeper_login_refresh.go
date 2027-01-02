package api

import (
	"strings"

	"github.com/crewship-ai/crewship/internal/codexauth"
	"github.com/crewship-ai/crewship/internal/creddelivery"
	"github.com/crewship-ai/crewship/internal/geminiauth"
	"github.com/crewship-ai/crewship/internal/providerlogin"
)

// Security review 2, finding 9: Keeper injects a value into a command in the
// agent's container, so it must never carry refresh material
// (creddelivery.ReasonRefreshMaterial). A legacy Codex or Gemini AI_CLI_TOKEN
// stores the CLI's whole login file, refresh token included, as its value.

// keeperLoginCarriesRefresh reports, from metadata alone (before decryption),
// whether the credential's value is a whole login file with its refresh token.
func keeperLoginCarriesRefresh(m credDeliveryMeta) bool {
	return codexauth.IsLogin(m.Type, m.Provider) || geminiauth.IsLogin(m.Type, m.Provider)
}

// keeperValueCarriesRefresh is the defence in depth after decryption: a
// subscription login's value that still names a refresh token is refused,
// whatever its provider column says.
func keeperValueCarriesRefresh(credType, value string) bool {
	if credType != CredTypeAICLIToken && credType != providerlogin.Type {
		return false
	}
	return strings.Contains(strings.ToLower(value), "refresh_token")
}

// keeperRefreshRefusal is the decision recorded for a refused login value.
var keeperRefreshRefusal = creddelivery.Decision{Allow: false, Mode: creddelivery.ModeRefused, Reason: creddelivery.ReasonRefreshMaterial}
