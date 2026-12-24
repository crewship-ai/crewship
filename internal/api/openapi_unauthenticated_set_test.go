package api

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
)

type unauthenticatedOperation struct {
	method string
	path   string
	reason string
}

var expectedUnauthenticatedOperations = []unauthenticatedOperation{
	{"GET", "/api/v1/pages/runtime/bootstrap", "constant public HTML on the configured runtime Host; no DB, user data, project source or artifacts; initialization requires the configured Studio parent"},
	{"GET", "/api/health", "liveness probe must work before login"},
	{"POST", "/api/v1/auth/forgot", "starts account recovery before login"},
	{"GET", "/api/v1/auth/google/status", "reports whether pre-login Google authentication is available"},
	{"POST", "/api/v1/auth/pair/redeem", "exchanges a one-time pairing code for authentication"},
	{"POST", "/api/v1/auth/reset", "completes account recovery with a reset token"},
	{"POST", "/api/v1/auth/signup", "creates the first authenticated session during signup"},
	{"POST", "/api/v1/bootstrap", "initializes an instance before any account can authenticate"},
	{"GET", "/api/v1/oauth/callback", "authenticates the provider callback with OAuth state instead of a session"},
	{"POST", "/api/v1/page-webhooks/{token}", "writes ONE panel on behalf of a producer that cannot run the CLI — a cron on someone else's box, a Zapier step, a PLC gateway — authenticated by the 256-bit token in the path, whose authority is its issuer's and is re-derived on every request (docs/specs/pages.md §10b.5c)"},
	{"POST", "/api/v1/client/{id}/open", "exchanges the 256-bit token of a client link, and its access code, for the cookie of one recipient"},
	{"POST", "/api/v1/client/{id}/close", "a client without an account signs its own device out"},
	{"GET", "/api/v1/client/{id}/app", "a client without an account: the cookie of one recipient is the sign-in, checked in the transaction"},
	{"GET", "/api/v1/client/{id}/data", "a client without an account: the cookie of one recipient is the sign-in, checked in the transaction"},
	{"GET", "/api/v1/client/{id}/files/{sha256}", "a client without an account: the cookie of one recipient is the sign-in, checked in the transaction"},
	{"GET", "/api/v1/client/{id}/forms/{form}", "a client without an account: the cookie of one recipient is the sign-in, checked in the transaction"},
	{"PUT", "/api/v1/client/{id}/forms/{form}", "a client without an account: the cookie of one recipient is the sign-in, checked in the transaction"},
	{"POST", "/api/v1/client/{id}/forms/{form}", "a client without an account: the cookie of one recipient is the sign-in, checked in the transaction"},
	{"GET", "/api/v1/client/{id}/messages", "a client without an account: the cookie of one recipient is the sign-in, checked in the transaction"},
	{"POST", "/api/v1/client/{id}/messages", "a client without an account: the cookie of one recipient is the sign-in, checked in the transaction"},
	{"POST", "/api/v1/client/links", "a client asks for a new link by e-mail; the answer is the same for every address"},
	{"GET", "/api/v1/public/pages/{token}", "serves a published page to a reader with no account, authenticated by the 256-bit token in the path (docs/specs/pages.md §7.3.1)"},
	{"POST", "/api/v1/public/pages/{token}/unlock", "verifies a public page's optional password, which §7.3.3 keeps out of the URL and therefore out of the GET"},
	{"GET", "/api/v1/system/setup-status", "lets the pre-login UI determine whether setup is required"},
	{"POST", "/api/v1/waitpoint-tokens/{token}", "authenticates a waitpoint action with the credential in the path"},
	{"POST", "/api/v1/webhooks/{crewId}/{agentId}/trigger", "authenticates webhook delivery with an HMAC signature"},
	{"POST", "/api/v1/webhooks/{token}", "authenticates webhook delivery with the credential in the path"},
	{"POST", "/api/v1/webhooks/{token}/github-pull-request", "authenticates delivery with the endpoint credential and GitHub SHA-256 HMAC using the stored GitHub ingress profile; covered by TestPipelineWebhooks_GitHubPullRequestDelivery"},
}

func TestOpenAPIUnauthenticatedOperationsAreExhaustive(t *testing.T) {
	raw, err := os.ReadFile("openapi.gen.json")
	if err != nil {
		t.Fatalf("read openapi.gen.json: %v", err)
	}
	var document struct {
		Paths map[string]map[string]struct {
			Security json.RawMessage `json:"security"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatalf("parse openapi.gen.json: %v", err)
	}

	want := make(map[string]string, len(expectedUnauthenticatedOperations))
	for _, operation := range expectedUnauthenticatedOperations {
		key := operation.method + " " + operation.path
		if strings.TrimSpace(operation.reason) == "" {
			t.Errorf("%s has no written reason", key)
		}
		if _, duplicate := want[key]; duplicate {
			t.Errorf("duplicate expected unauthenticated operation %s", key)
		}
		want[key] = operation.reason
	}

	got := make(map[string]struct{})
	for path, pathItem := range document.Paths {
		for method, operation := range pathItem {
			if string(operation.Security) == "[]" {
				got[strings.ToUpper(method)+" "+path] = struct{}{}
			}
		}
	}

	var differences []string
	for key := range want {
		if _, found := got[key]; !found {
			differences = append(differences, fmt.Sprintf("missing from generated spec: %s", key))
		}
	}
	for key := range got {
		if _, allowed := want[key]; !allowed {
			differences = append(differences, fmt.Sprintf("missing allow-list entry for generated unauthenticated operation: %s", key))
		}
	}
	sort.Strings(differences)
	if len(differences) > 0 {
		t.Fatalf("OpenAPI security: [] operation set differs:\n%s", strings.Join(differences, "\n"))
	}
}
