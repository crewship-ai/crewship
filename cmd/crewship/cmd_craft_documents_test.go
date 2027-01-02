package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftapps"
)

func TestCraftCLINativeDocumentActionsUseBoundSessionAndAllRoutes(t *testing.T) {
	stub := pageStub(t)
	base := "/api/v1/pages/health/craft"
	secret := strings.Repeat("a", 64)
	stub.OnPost(base+"/sessions", func(*http.Request, []byte) (int, []byte, string) {
		return 201, []byte(`{"session_token":"` + secret + `","session_id":"public-native-session","application_id":"wordcraft"}`), "application/json"
	})
	stub.OnGet(base+"/document", func(r *http.Request, _ []byte) (int, []byte, string) {
		if r.Header.Get("X-Craft-Session") != secret {
			t.Error("unbound document read")
		}
		return 200, []byte(`{"version":"1","bytes":"e30="}`), "application/json"
	})
	for _, operation := range []string{"save", "import", "restore", "reconcile"} {
		stub.OnPost(base+"/document/"+operation, func(r *http.Request, body []byte) (int, []byte, string) {
			if r.Header.Get("X-Craft-Session") != secret {
				t.Error("unbound document mutation")
			}
			if !strings.Contains(string(body), `"generation":"9007199254740993"`) {
				t.Errorf("lost canonical generation: %s", body)
			}
			return 200, []byte(`{"version":"2","durability":"node"}`), "application/json"
		})
	}
	snapshot := `{"workspaceId":"` + covWSCli3 + `","pageId":"p","applicationId":"wordcraft","enginePin":"` + strings.Repeat("b", 64) + `","sessionId":"public-native-session","generation":"9007199254740993","baseVersion":"1","editorRevision":"opaque:1:2","contentHash":"sha256:` + strings.Repeat("c", 64) + `","bytes":"e30=","targetVersion":"1"}`
	input := `{"action":"read"}` + "\n"
	for _, action := range []string{"save", "import", "restore", "reconcile"} {
		input += `{"action":"` + action + `","snapshot":` + snapshot + `}` + "\n"
	}
	out, err := runPageCLI(t, input, "craft", "connect", "health")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, secret) || strings.Contains(out, "session_token") {
		t.Fatal("private admission leaked")
	}
	for _, operation := range []string{"save", "import", "restore", "reconcile"} {
		if len(stub.CallsFor("POST", base+"/document/"+operation)) != 1 {
			t.Errorf("missing document operation %s", operation)
		}
	}
	if len(stub.CallsFor("GET", base+"/document")) != 1 {
		t.Error("missing document read")
	}
}

// attemptId travels on save and reconcile exactly as given; a malformed one, or
// one on an action without attempts, is refused before any request.
func TestCraftCLIAttemptIDTravelsOnSaveAndReconcile(t *testing.T) {
	stub := pageStub(t)
	base := "/api/v1/pages/health/craft"
	stub.OnPost(base+"/sessions", func(*http.Request, []byte) (int, []byte, string) {
		return 201, []byte(`{"session_token":"` + strings.Repeat("a", 64) + `","session_id":"attempt-session"}`), "application/json"
	})
	seen := map[string]string{}
	for _, operation := range []string{"save", "import", "reconcile"} {
		stub.OnPost(base+"/document/"+operation, func(_ *http.Request, raw []byte) (int, []byte, string) {
			var got craftDocumentSnapshot
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatal(err)
			}
			seen[operation] = got.AttemptID
			return 200, []byte(`{"version":"2"}`), "application/json"
		})
	}
	snapshot := craftDocumentSnapshot{WorkspaceID: covWSCli3, PageID: "p", ApplicationID: "wordcraft", EnginePin: strings.Repeat("b", 64), SessionID: "attempt-session", Generation: "7", BaseVersion: "1", EditorRevision: "r", ContentHash: "sha256:" + strings.Repeat("c", 64), Bytes: []byte("{}"), AttemptID: "attempt_id-01"}
	input := ""
	for _, action := range []string{"save", "import", "reconcile"} {
		raw, err := json.Marshal(craftAction{Action: action, Snapshot: &snapshot})
		if err != nil {
			t.Fatal(err)
		}
		input += string(raw) + "\n"
	}
	if _, err := runPageCLI(t, input, "craft", "connect", "health"); err != nil {
		t.Fatal(err)
	}
	for _, operation := range []string{"save", "import", "reconcile"} {
		if seen[operation] != snapshot.AttemptID {
			t.Errorf("%s carried attemptId %q", operation, seen[operation])
		}
	}
	for _, bad := range []string{"short", strings.Repeat("a", 65), "not valid!"} {
		invalid := snapshot
		invalid.AttemptID = bad
		if err := craftValidateDocumentAction(craftAction{Action: "save", Snapshot: &invalid}, invalid.SessionID); err == nil {
			t.Errorf("accepted attemptId %q", bad)
		}
	}
	for _, action := range []string{"share", "restore"} {
		other := snapshot
		other.Bytes, other.EditorRevision, other.ContentHash, other.TargetVersion = nil, "", "", "1"
		if err := craftValidateDocumentAction(craftAction{Action: action, Snapshot: &other}, other.SessionID); err == nil {
			t.Errorf("%s accepted an attemptId", action)
		}
	}
}

func TestCraftCLINativeDocumentPreservesFiveMiBAndRejectsForeignSession(t *testing.T) {
	stub := pageStub(t)
	base := "/api/v1/pages/health/craft"
	secret := strings.Repeat("a", 64)
	stub.OnPost(base+"/sessions", func(*http.Request, []byte) (int, []byte, string) {
		return 201, []byte(`{"session_token":"` + secret + `","session_id":"large-native-session"}`), "application/json"
	})
	native := bytes.Repeat([]byte{7}, 5<<20)
	snapshot := craftDocumentSnapshot{WorkspaceID: covWSCli3, PageID: "p", ApplicationID: "wordcraft", EnginePin: strings.Repeat("b", 64), SessionID: "large-native-session", Generation: "9007199254740993", BaseVersion: "1", EditorRevision: "opaque:large", ContentHash: "sha256:" + strings.Repeat("c", 64), Bytes: native}
	stub.OnPost(base+"/document/save", func(r *http.Request, raw []byte) (int, []byte, string) {
		var got craftDocumentSnapshot
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got.Bytes, native) || got.Generation != snapshot.Generation {
			t.Error("large native bytes or canonical generation changed")
		}
		return 200, []byte(`{"version":"2"}`), "application/json"
	})
	raw, err := json.Marshal(craftAction{Action: "save", Snapshot: &snapshot})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = runPageCLI(t, string(raw)+"\n", "craft", "connect", "health"); err != nil {
		t.Fatal(err)
	}
	snapshot.SessionID = "foreign-public-session"
	raw, err = json.Marshal(craftAction{Action: "save", Snapshot: &snapshot})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = runPageCLI(t, string(raw)+"\n", "craft", "connect", "health"); err == nil {
		t.Fatal("accepted foreign public session binding")
	}
	if len(stub.CallsFor("POST", base+"/document/save")) != 1 {
		t.Fatal("foreign session reached transport")
	}
	snapshot.SessionID = "large-native-session"
	snapshot.Bytes = make([]byte, (32<<20)+1)
	if err = craftValidateDocumentAction(craftAction{Action: "import", Snapshot: &snapshot}, snapshot.SessionID); err == nil {
		t.Fatal("accepted native bytes above32MiB")
	}
}

func TestCraftCLIVersionsUsesBoundSessionAndNeverPrintsIt(t *testing.T) {
	stub := pageStub(t)
	base := "/api/v1/pages/health/craft"
	secret := strings.Repeat("d", 64)
	stub.OnPost(base+"/sessions", func(*http.Request, []byte) (int, []byte, string) {
		return 201, []byte(`{"session_token":"` + secret + `","session_id":"public-history-session","application_id":"wordcraft"}`), "application/json"
	})
	stub.OnGet(base+"/document/versions", func(r *http.Request, _ []byte) (int, []byte, string) {
		if r.Header.Get("X-Craft-Session") != secret {
			t.Error("unbound version listing")
		}
		return 200, []byte(`{"currentVersion":"2","truncated":false,"versions":[{"version":"2","createdAt":"2026-10-31T10:00:00Z","author":{"actorId":"agent:a","kind":"agent","displayName":"Agent"},"current":true},{"version":"1","createdAt":"2026-10-30T10:00:00Z","author":{"actorId":"user:u","kind":"human","displayName":"Pavel"},"current":false}]}`), "application/json"
	})
	out, err := runPageCLI(t, "", "craft", "versions", "health")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, secret) || strings.Contains(out, "session_token") || !strings.Contains(out, "currentVersion") {
		t.Fatalf("versions output: %s", out)
	}
	if _, err = runPageCLI(t, `{"action":"versions"}`+"\n", "craft", "connect", "health"); err != nil {
		t.Fatal(err)
	}
	if got := len(stub.CallsFor("GET", base+"/document/versions")); got != 2 {
		t.Fatalf("version listings %d, want 2", got)
	}
	if len(stub.CallsFor("POST", base+"/document/restore")) != 0 {
		t.Fatal("listing wrote")
	}
}

// #5599: the CLI prints proposal provenance unchanged: a version saved by
// accepting an agent proposal names the proposal and its agent author, and a
// decided proposal names who decided it.
func TestCraftCLIPrintsAcceptedProposalProvenance(t *testing.T) {
	stub := pageStub(t)
	base := "/api/v1/pages/health/craft"
	secret := strings.Repeat("e", 64)
	id := "ncp_0123456789abcdef01234567"
	stub.OnPost(base+"/sessions", func(*http.Request, []byte) (int, []byte, string) {
		return 201, []byte(`{"session_token":"` + secret + `","session_id":"public-history-session","application_id":"wordcraft"}`), "application/json"
	})
	stub.OnGet(base+"/document/versions", func(*http.Request, []byte) (int, []byte, string) {
		return 200, []byte(`{"currentVersion":"2","truncated":false,"versions":[{"version":"2","createdAt":"2026-10-31T10:00:00Z","author":{"actorId":"user:u","kind":"human","displayName":"Pavel"},"proposal":{"id":"` + id + `","author":{"actorId":"agent:a","kind":"agent","displayName":"Drafting Agent"}},"current":true}]}`), "application/json"
	})
	stub.OnGet(base+"/proposals", func(*http.Request, []byte) (int, []byte, string) {
		return 200, []byte(`{"proposals":[{"id":"` + id + `","author":{"actor_id":"agent:a","display_name":"Drafting Agent","kind":"agent","agent_id":"a"},"base_version":1,"summary":"s","created_at":"2026-10-31T09:00:00Z","state":"accepted","result_version":2,"decided_by":{"actor_id":"user:u","display_name":"Pavel","kind":"human"},"decided_at":"2026-10-31T10:00:00Z"}]}`), "application/json"
	})
	out, err := runPageCLI(t, "", "craft", "versions", "health", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var listing struct {
		Versions []struct {
			Author   struct{ Kind string } `json:"author"`
			Proposal *struct {
				ID     string `json:"id"`
				Author struct {
					ActorID string `json:"actorId"`
					Kind    string `json:"kind"`
				} `json:"author"`
			} `json:"proposal"`
		} `json:"versions"`
	}
	if err = json.Unmarshal([]byte(out), &listing); err != nil || len(listing.Versions) != 1 {
		t.Fatalf("versions output %q: %v", out, err)
	}
	v := listing.Versions[0]
	if v.Author.Kind != "human" || v.Proposal == nil || v.Proposal.ID != id || v.Proposal.Author.Kind != "agent" || v.Proposal.Author.ActorID != "agent:a" {
		t.Fatalf("version provenance lost: %s", out)
	}
	out, err = runPageCLI(t, `{"action":"proposals"}`+"\n", "craft", "connect", "health")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `"decided_by"`) || !strings.Contains(out, `"decided_at"`) || !strings.Contains(out, "user:u") || strings.Contains(out, secret) {
		t.Fatalf("proposal decision lost: %s", out)
	}
}

// Every document application shares through connect, with the page_id its first
// row gives; after a refusal the lease goes back once and the token stays private.
func TestCraftCLISharesEveryApplicationAndGivesTheLeaseBack(t *testing.T) {
	base, secret := "/api/v1/pages/health/craft", strings.Repeat("a", 64)
	for _, app := range craftapps.Apps() {
		for _, refused := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s refused=%v", app.ID, refused), func(t *testing.T) {
				stub := pageStub(t)
				stub.OnPost(base+"/sessions", func(*http.Request, []byte) (int, []byte, string) {
					return 201, []byte(`{"session_token":"` + secret + `","session_id":"public-tab","application_id":"` + app.ID + `","page_id":"page-1"}`), "application/json"
				})
				stub.OnPost(base+"/lease", func(*http.Request, []byte) (int, []byte, string) {
					return 200, []byte(`{"mine":true,"generation":"7"}`), "application/json"
				})
				stub.OnPost(base+"/document/share", func(_ *http.Request, body []byte) (int, []byte, string) {
					if !strings.Contains(string(body), `"applicationId":"`+app.ID+`"`) || !strings.Contains(string(body), `"pageId":"page-1"`) {
						t.Errorf("share body %s", body)
					}
					if refused {
						return 409, []byte(`{"error":"moved on ` + secret + `"}`), "application/json"
					}
					return 200, []byte(`{"phase":"shared"}`), "application/json"
				})
				stub.OnPost(base+"/lease/release", func(r *http.Request, body []byte) (int, []byte, string) {
					if r.Header.Get("X-Craft-Session") != secret || !strings.Contains(string(body), `"generation":"7"`) {
						t.Errorf("release %s", body)
					}
					return 200, []byte(`{"mine":false}`), "application/json"
				})
				input := `{"action":"acquire"}` + "\n" + `{"action":"share","snapshot":{"workspaceId":"` + covWSCli3 + `","pageId":"page-1","applicationId":"` + app.ID + `","enginePin":"` + strings.Repeat("b", 64) + `","sessionId":"public-tab","generation":"7","baseVersion":"1","targetVersion":"1"}}` + "\n"
				if !refused {
					input += `{"action":"release","generation":"7"}` + "\n"
				}
				out, err := runPageCLI(t, input, "craft", "connect", "health")
				if (err != nil) != refused {
					t.Fatalf("%v: %s", err, out)
				}
				if strings.Contains(out, secret) || err != nil && strings.Contains(err.Error(), secret) {
					t.Fatal("the session token was printed")
				}
				if !strings.Contains(out, "page-1") {
					t.Errorf("no page_id: %s", out)
				}
				if n := len(stub.CallsFor("POST", base+"/lease/release")); n != 1 {
					t.Errorf("%d releases", n)
				}
			})
		}
	}
}

// A line the CLI refuses itself, and an application it does not know, give the
// lease back too. Without a lease nothing is released.
func TestCraftCLIGivesTheLeaseBackAfterAnInvalidLine(t *testing.T) {
	base := "/api/v1/pages/health/craft"
	unknown := `{"action":"share","snapshot":{"workspaceId":"w","pageId":"p","applicationId":"othercraft","enginePin":"` + strings.Repeat("b", 64) + `","sessionId":"public-tab","generation":"7","baseVersion":"1","targetVersion":"1"}}`
	for input, want := range map[string]int{
		`{"action":"acquire"}` + "\n" + unknown + "\n": 1,
		`{"action":"acquire"}` + "\n" + "not json\n":   1,
		"not json\n": 0,
		`{"action":"acquire"}` + "\n" + `{"action":"release","generation":"7"}` + "\n" + "not json\n": 1,
	} {
		stub := pageStub(t)
		stub.OnPost(base+"/sessions", func(*http.Request, []byte) (int, []byte, string) {
			return 201, []byte(`{"session_token":"` + strings.Repeat("a", 64) + `","session_id":"public-tab"}`), "application/json"
		})
		stub.OnPost(base+"/lease", func(*http.Request, []byte) (int, []byte, string) {
			return 200, []byte(`{"mine":true,"generation":"7"}`), "application/json"
		})
		stub.OnPost(base+"/lease/release", func(*http.Request, []byte) (int, []byte, string) {
			return 200, []byte(`{"mine":false}`), "application/json"
		})
		if _, err := runPageCLI(t, input, "craft", "connect", "health"); err == nil {
			t.Errorf("accepted %s", input)
		}
		if n := len(stub.CallsFor("POST", base+"/lease/release")); n != want {
			t.Errorf("%d releases, want %d after %s", n, want, input)
		}
	}
}
