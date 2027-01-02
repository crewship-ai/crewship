package creddelivery

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// TestEveryCredentialDecryptIsDecided is the credentials v2 delivery
// invariant: every function that opens a credential envelope either decides
// the delivery first (creddelivery.Decide, directly or through the API's
// delivery gate) or is listed here with the reason it does not deliver to an
// agent-side consumer.
//
// The scan (go/ast over every non-test .go file under internal/ and cmd/)
// finds each function that references a decrypt primitive:
//
//   - encryption.Decrypt, encryption.DecryptIfEncrypted, encryption.DecryptWithKeys
//   - the API's credential openers: decryptCredential, decryptDeliveredFields,
//     deliveredGraceToken (also when passed as a function value)
//
// and keys it "<path from repo root>#<func>" ("#Recv.Method" for methods; a
// closure counts as its enclosing function).
//
// HOW TO REGISTER A NEW PATH. When this test fails on your new function:
//
//  1. If it hands a credential value to anything an agent, a person, routine
//     code or a crew service can read: call the gate before decrypting
//     (creddelivery.Decide, or in internal/api credDeliveryGate.allowDelivery /
//     gateDeliveredForHandover; in internal/pipeline decidePipelineDelivery),
//     then add the key below with a "gated:" note saying which consumer.
//     The test checks that a "gated:" function really calls one of them.
//  2. If the value never leaves the server (an outbound call made by the
//     server, a server-side refresh, a webhook signature, a backup), add an
//     "exempt:" entry saying where the value goes. Reviewers read these.
//
// A key that no longer matches a decrypting function fails the test too, so
// the list cannot rot: delete the entry when you delete or rename the path.
func TestEveryCredentialDecryptIsDecided(t *testing.T) {
	root := filepath.Join("..", "..")
	found := map[string]bool{} // key → function also calls a gate
	for _, dir := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			rel, _ := filepath.Rel(root, path)
			rel = filepath.ToSlash(rel)
			if strings.HasPrefix(rel, "internal/encryption/") {
				return nil // the primitives themselves
			}
			fset := token.NewFileSet()
			f, perr := parser.ParseFile(fset, path, nil, 0)
			if perr != nil {
				t.Fatalf("parse %s: %v", rel, perr)
			}
			for _, decl := range f.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				decrypts, gated := scanFunc(fn)
				if decrypts {
					found[rel+"#"+funcKey(fn)] = gated
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	var unlisted, ungated, stale []string
	for key, gated := range found {
		note, ok := decryptAllowlist[key]
		switch {
		case !ok:
			unlisted = append(unlisted, key)
		case strings.HasPrefix(note, "gated:") && !gated:
			ungated = append(ungated, key)
		case !strings.HasPrefix(note, "gated:") && !strings.HasPrefix(note, "exempt:"):
			t.Errorf("%s: note %q must start with \"gated:\" or \"exempt:\"", key, note)
		}
	}
	for key := range decryptAllowlist {
		if _, ok := found[key]; !ok {
			stale = append(stale, key)
		}
	}
	sort.Strings(unlisted)
	sort.Strings(ungated)
	sort.Strings(stale)
	for _, k := range unlisted {
		t.Errorf("unregistered credential decrypt in %s: call creddelivery.Decide before it, then register it (see the test comment)", k)
	}
	for _, k := range ungated {
		t.Errorf("%s is registered as gated but no longer calls the delivery gate", k)
	}
	for _, k := range stale {
		t.Errorf("stale allowlist entry %s: no decrypting function by that key", k)
	}
}

var decryptPrimitives = map[string]bool{"Decrypt": true, "DecryptIfEncrypted": true, "DecryptWithKeys": true}

var openers = map[string]bool{"decryptCredential": true, "decryptDeliveredFields": true, "deliveredGraceToken": true}

var gateCalls = map[string]bool{"Decide": true, "allowDelivery": true, "gateDeliveredForHandover": true, "decidePipelineDelivery": true}

func scanFunc(fn *ast.FuncDecl) (decrypts, gated bool) {
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.SelectorExpr:
			if id, ok := x.X.(*ast.Ident); ok && id.Name == "encryption" && decryptPrimitives[x.Sel.Name] {
				decrypts = true
			}
			if gateCalls[x.Sel.Name] {
				gated = true
			}
		case *ast.Ident:
			if openers[x.Name] {
				decrypts = true
			}
			if gateCalls[x.Name] {
				gated = true
			}
		}
		return true
	})
	return decrypts, gated
}

func funcKey(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}
	t := fn.Recv.List[0].Type
	if s, ok := t.(*ast.StarExpr); ok {
		t = s.X
	}
	if ix, ok := t.(*ast.IndexExpr); ok {
		t = ix.X
	}
	if id, ok := t.(*ast.Ident); ok {
		return id.Name + "." + fn.Name.Name
	}
	return fn.Name.Name
}

// decryptAllowlist: every function that opens a credential envelope, with
// "gated: <consumer>" or "exempt: <where the value goes>".
var decryptAllowlist = map[string]string{
	"internal/api/admin_reencrypt.go#ReencryptHandler.reencryptColumn":                                "exempt: master-key rotation re-encrypts every envelope in place; nothing leaves the server",
	"internal/api/agent_config.go#InternalHandler.buildDefaultComposioEntryGated":                     "gated: default Composio key → AGENT_FILE (.mcp.json), or not decrypted at all under the MCP gateway",
	"internal/api/agent_config.go#InternalHandler.resolveAgentMCPServersGated":                        "gated: MCP binding credentials → STDIO_MCP / AGENT_FILE; MCP_GATEWAY servers are not decrypted",
	"internal/api/agent_config.go#InternalHandler.resolveOAuthAccessTokensGated":                      "gated: OAuth access tokens → AGENT_FILE",
	"internal/api/agent_config.go#resolvedDeliveredCredentialEntries":                                 "gated: run boot set (A1) → agentRunConsumer (SIDECAR_PROXY / AGENT_ENV / AGENT_FILE)",
	"internal/api/agent_credential_readiness.go#resolveAgentCredentialReadiness":                      "exempt: readiness report classifies the value server-side (Bedrock policy, subscription token stored as a key) and returns verdicts, never the value",
	"internal/api/bedrock_model_validation.go#validateBedrockAgent":                                   "exempt: server-side Bedrock model validation call",
	"internal/api/composio_handler.go#ComposioHandler.workspaceKey":                                   "exempt: reads the workspace key for the server's own Composio client and for its encrypted managed copy; delivering that copy is decided separately, where it is read",
	"internal/api/credential_delivery_crew.go#loadCrewDeliveredEnv":                                   "gated: crew service env → CREW_SERVICE (withhold only)",
	"internal/api/credential_redaction.go#CredentialsForRedaction":                                    "exempt: values to mask in the output of a run recovered after a restart; used in server memory only, never handed to a run or returned",
	"internal/api/credential_redaction.go#appendWorkspaceEndpointSecrets":                             "exempt: workspace endpoint keys and headers for the same masking; used in server memory only, never handed to a run or returned",
	"internal/api/credential_rotation.go#mergeEndpointRotateValue":                                    "exempt: server merges a rotated endpoint value and re-encrypts it; not returned",
	"internal/api/credential_value_shape.go#ensureCredentialValueShapes":                              "exempt: off the delivery path (mode view, server-start classification): classifies a sidecar-held value's shape (Claude setup-token) into the cleartext credentials.value_shape marker Decide reads; the value never leaves the function",
	"internal/api/credentials.go#decryptEndpointURLForRead":                                           "exempt: ENDPOINT_URL base URL only (a destination, not a secret); every other type returns nil",
	"internal/api/credentials_reveal.go#CredentialRevealHandler.Reveal":                               "exempt: HUMAN_REVEAL ceremony with its own SEALED refusal, policy, reason and audit; wiring Decide(HumanReveal) there belongs to the modes stream",
	"internal/api/credentials_test_endpoint.go#CredentialHandler.TestStored":                          "exempt: server-side probe call to the provider; the value is not returned",
	"internal/api/crew_ai.go#CrewAIHandler.getLLMProvider":                                            "exempt: server-side LLM call (crew AI assist)",
	"internal/api/gov_model_credential_lookup.go#govModelCredentialLookup.LookupCredential":           "exempt: server-side governance model call",
	"internal/api/internal_bedrock.go#InternalHandler.ResolveBedrock":                                 "exempt: SIDECAR_PROXY — Bedrock material is fetched by the sidecar proxy, Decide is always Protected there",
	"internal/api/internal_credentials.go#InternalHandler.ListCredentials":                            "exempt: SIDECAR_PROXY TokenSyncer (include_values opt-in); matrix X1 — the agent can reach this endpoint through the sidecar, tracked as an open item",
	"internal/api/internal_handler.go#decryptCredential":                                              "exempt: the opener itself; every caller is listed",
	"internal/api/internal_mcp_gateway.go#InternalHandler.mcpGatewayCredential":                       "gated: HTTP MCP upstream credential → MCP_GATEWAY snapshot for the sidecar, plaintext http refused before decrypt",
	"internal/api/internal_mcp.go#ensureFreshOAuthToken":                                              "gated: refresh material → OAUTH_REFRESH (server-side refresh)",
	"internal/api/internal_mcp.go#resolveOneEnvVar":                                                   "gated: ${VAR} references in MCP configs → AGENT_ENV, granted ACTIVE credentials only",
	"internal/api/issue_code_links.go#resolveCodeLinkCredential":                                      "exempt: server-side git host API call for issue code links",
	"internal/api/keeper_aux_credential.go#NewAuxCredentialLookup":                                    "exempt: server-side Keeper evaluator model key",
	"internal/api/keeper_execute.go#KeeperHandler.HandleExecute":                                      "gated: /keeper/execute → KEEPER",
	"internal/api/local_model_endpoint.go#resolveLocalModelEndpoint":                                  "gated: workspace ENDPOINT_URL default → SIDECAR_PROXY for a run (an inlined key is decided again by the orchestrator's write gate as AGENT_ENV), AGENT_ENV for a peer query of a local-model agent (endpointConsumer; not opened for any other peer query) / SERVER for server-side use, decided before decrypt",
	"internal/api/models.go#ModelsHandler.activeCredential":                                           "exempt: server-side provider model listing",
	"internal/api/oauth_creds.go#OAuthHandler.loadOAuthCredential":                                    "exempt: server-side OAuth client credentials for the authorization flow",
	"internal/api/oauth_flow.go#OAuthHandler.Callback":                                                "exempt: server-side OAuth code exchange",
	"internal/api/oauth_flow.go#OAuthHandler.Exchange":                                                "exempt: server-side OAuth code exchange",
	"internal/api/oauth_token.go#refreshExpiringTokens":                                               "exempt: OAUTH_REFRESH background refresh worker",
	"internal/api/oauth_token.go#sameOAuthSecret":                                                     "exempt: compares two stored tokens inside the OAuth refresh, returns only a bool",
	"internal/api/pages_draft_key.go#PageHandler.LocalDraftKey":                                       "exempt: wraps a browser draft data key, not a credential",
	"internal/api/provider_login_bedrock.go#CredentialHandler.AssignBedrock":                          "exempt: server-side Bedrock assignment validation",
	"internal/api/provider_login_refresh.go#ProviderLoginRefresher.Refresh":                           "exempt: OAUTH_REFRESH — provider login refresh on the server",
	"internal/api/provider_login_refresh.go#rerenderLoginCredential":                                  "gated: refreshed login re-rendered into the agent's file → AGENT_FILE (withhold only)",
	"internal/api/provider_login_view.go#buildLoginView":                                              "exempt: derives login metadata (plan, expiry) for the operator view; the value is not returned",
	"internal/api/skills_generate.go#SkillGenerateHandler.resolveAnthropicProvider":                   "exempt: server-side LLM call (skill generation)",
	"internal/api/webhook.go#WebhookHandler.lookupPreviousSecret":                                     "exempt: webhook HMAC verification, not a credential",
	"internal/api/webhook.go#WebhookHandler.lookupSecret":                                             "exempt: webhook HMAC verification, not a credential",
	"internal/backup/environment_crypto.go#EnvironmentStore.generationKey":                            "exempt: backup environment key, not a credential",
	"internal/backup/instance_drill.go#drillCredentials":                                              "exempt: backup drill proves envelopes open; values are discarded",
	"internal/backup/instance_recover.go#recoveryEnvelopeInventoryByColumn":                           "exempt: recovery kit inventory; values are discarded",
	"internal/backup/keyring.go#Keyring.GetPassphrase":                                                "exempt: backup keyring passphrase, not a credential",
	"internal/backupplan/destinations.go#DBDestinations":                                              "exempt: off-site backup secret used by the server",
	"internal/database/migrate_composio_own_keys.go#composioPlain":                                    "exempt: the upgrade compares stored Composio keys in memory; the value is not returned or sent",
	"internal/database/migrate_consts_v140_encrypt_webhook_secrets.go#migrationEncryptWebhookSecrets": "exempt: migration that encrypts webhook secrets",
	"internal/journal/signing_keys_at_rest.go#openSigningKeysWith":                                    "exempt: journal signing keys, not a credential",
	"internal/keeper/secrets/store.go#Store.Reload":                                                   "exempt: Keeper boot cache; every release goes through /keeper/execute, which is gated",
	"internal/notify/channels.go#ChannelStore.query":                                                  "exempt: notification channel webhook secret, not a credential",
	"internal/pipeline/credential_resolver.go#NewVaultCredentialResolver":                             "gated: routine credentials → SERVER (http step) / PIPELINE (secret templates)",
	"internal/pipeline/runner_llm.go#LLMRunner.providerForWorkspace":                                  "exempt: server-side LLM call for routine llm steps",
	"internal/pipeline/webhooks.go#scanWebhook":                                                       "exempt: pipeline webhook signing secret, not a credential",
	"internal/providerlogin/codex_proof.go#CodexProofStore.CommitRotation":                            "exempt: server-side provider login rotation proof",
	"internal/providerlogin/codex_proof.go#verifyMaterial":                                            "exempt: server-side provider login rotation proof",
	"internal/restricteddispatch/provider_linux.go#Authority.BrokerSecret":                            "exempt: restricted dispatch host relay (pinned credential, never agent-visible)",
	"internal/restricteddispatch/run_proof.go#OpenRunProof":                                           "exempt: restricted run proof, not a credential",
	"internal/restrictedworkflow/dispatch.go#Service.commitFailure":                                   "exempt: restricted workflow job handle, not a credential",
	"internal/restrictedworkflow/dispatch.go#Service.executeAssignment":                               "exempt: restricted workflow job handle, not a credential",
	"internal/restrictedworkflow/dispatch.go#Service.failOwned":                                       "exempt: restricted workflow job handle, not a credential",
	"internal/restrictedworkflow/dispatch.go#Service.Result":                                          "exempt: restricted workflow job handle, not a credential",
	"internal/restrictedworkflow/prepared.go#Service.ReceiptForActor":                                 "exempt: restricted workflow job handle, not a credential",
	"internal/restrictedworkflow/service.go#Service.admit":                                            "exempt: restricted workflow job handle, not a credential",
	"internal/restrictedworkflow/work_dispatch.go#workflowRuntime.Authorize":                          "exempt: restricted workflow job handle, not a credential",
	"internal/serviceconfig/encryption.go#Open":                                                       "exempt: private crew service documents (crewsvc envelope), resolved through loadCrewDeliveredEnv",
	"internal/serviceconfig/encryption.go#OpenWithKeys":                                               "exempt: private crew service documents (crewsvc envelope)",
}
