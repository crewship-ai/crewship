package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/access"
)

const (
	setupViewConfig = `{"image":"debian:bookworm-slim","privileged":true,"init":true,` +
		`"features":{"ghcr.io/devcontainers/features/node:1":{"version":"22","token":"MARK-OPTION"}},` +
		`"containerEnv":{"TOKEN":"MARK-ENV"},"postCreateCommand":"setup --key MARK-COMMAND","postStartCommand":"MARK-START"}`
	setupViewMise = `{"tools":{"go":"1.24","python":"MARK-VERSION"},"env":{"KEY":"MARK-MISE"}}`
)

// Whole answers, as the person's own client gets them. The setup of a crew goes
// only to someone who may change it; everyone else gets the summary.
func TestCrewSetupIsShownOnlyToWhoeverMayChangeIt(t *testing.T) {
	f := newCrewManageHTTPFixture(t)
	path := "/api/v1/crews/" + f.crew
	execOrFatal(t, f.db, `UPDATE crews SET devcontainer_config=?, mise_config=? WHERE id=?`, setupViewConfig, setupViewMise, f.crew)
	role := func(name string) {
		t.Helper()
		execOrFatal(t, f.db, `UPDATE workspace_members SET role=? WHERE id=?`, name, f.member)
	}
	prov := newTestProvisioningHandler(t)
	prov.db = f.db
	status := func(name string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.SetPathValue("crewId", f.crew)
		req = req.WithContext(withWorkspace(withUser(req.Context(), &AuthUser{ID: f.user}), f.workspace, name))
		rr := httptest.NewRecorder()
		prov.ProvisionStatus(rr, req)
		return rr
	}
	check := func(who string, rr *httptest.ResponseRecorder, code int, visible bool, misePart bool) {
		t.Helper()
		body := rr.Body.String()
		if rr.Code != code {
			t.Fatalf("%s: %d %s", who, rr.Code, body)
		}
		if strings.Contains(body, "MARK-") != visible {
			t.Errorf("%s: configuration shown %v, want %v: %s", who, !visible, visible, body)
		}
		if visible {
			for _, mark := range []string{"MARK-COMMAND", "MARK-ENV", "MARK-OPTION"} {
				if !strings.Contains(body, mark) {
					t.Errorf("%s: %s is missing", who, mark)
				}
			}
			if misePart && !strings.Contains(body, "MARK-MISE") {
				t.Errorf("%s: the tool configuration is missing", who)
			}
		}
		var one map[string]any
		if strings.HasPrefix(body, "[") {
			var list []map[string]any
			if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil {
				t.Fatal(err)
			}
			for _, c := range list {
				if c["id"] == f.crew {
					one = c
				}
			}
		} else if err := json.Unmarshal(rr.Body.Bytes(), &one); err != nil {
			t.Fatal(err)
		}
		for _, field := range []string{"devcontainer_config", "mise_config"} {
			if _, there := one[field]; there && !visible {
				t.Errorf("%s: %s is in the answer", who, field)
			}
		}
		want := fmt.Sprintf(`map[configuration_visible:%v configured:true features:[ghcr.io/devcontainers/features/node:1] privileged:true tools:[map[name:go version:1.24] map[name:python version:]]]`, visible)
		if got := fmt.Sprint(one["environment"]); got != want {
			t.Errorf("%s: environment\n got %s\nwant %s", who, got, want)
		}
	}
	reads := func(who, name string, visible bool) {
		t.Helper()
		check(who+" detail", f.do(f.user, "GET", path, ""), 200, visible, true)
		check(who+" list", f.do(f.user, "GET", "/api/v1/crews", ""), 200, visible, true)
		check(who+" provision status", status(name), 200, visible, false)
	}
	for name, visible := range map[string]bool{"VIEWER": false, "MEMBER": false, "MANAGER": false, "ADMIN": true, "OWNER": true} {
		role(name)
		reads(name, name, visible)
		if !visible {
			if rr := f.do(f.user, "PATCH", path, `{"name":"Denied"}`); rr.Code != 403 || strings.Contains(rr.Body.String(), "MARK-") {
				t.Errorf("%s may save: %d %s", name, rr.Code, rr.Body)
			}
		}
	}

	// The token of an API client reads as the person it belongs to.
	const token = "crewship_cli_setupview0123456789abcdef"
	execOrFatal(t, f.db, `INSERT INTO cli_tokens (id, user_id, name, token_hash, created_at) VALUES ('setup-view', ?, 'laptop', ?, datetime('now'))`, f.user, sha256Hex(token))
	for name, visible := range map[string]bool{"MEMBER": false, "ADMIN": true} {
		role(name)
		check("token of "+name, f.doToken(token, "GET", path), 200, visible, true)
	}

	// A person who was given this crew to manage may change it, so sees it.
	role("MEMBER")
	if rr := f.grant(t, []access.Right{{Kind: "crew", ID: f.crew, Operation: "manage"}}, "trusted"); rr.Code != 200 {
		t.Fatal(rr.Code, rr.Body)
	}
	reads("crew manager", "MEMBER", true)
	other := "crew-of-others"
	execOrFatal(t, f.db, `INSERT INTO crews (id, workspace_id, name, slug, devcontainer_config) VALUES (?, ?, 'Other', 'other', '{"image":"debian:bookworm-slim","postCreateCommand":"OTHER-COMMAND"}')`, other, f.workspace)
	for _, p := range []string{"/api/v1/crews/" + other, "/api/v1/crews"} {
		if rr := f.do(f.user, "GET", p, ""); rr.Code != 200 || strings.Contains(rr.Body.String(), "OTHER-COMMAND") {
			t.Errorf("a manager of one crew sees another: %d %s", rr.Code, rr.Body)
		}
	}

	// Saving something else keeps the configuration, for each of them.
	check("save by the crew manager", f.do(f.user, "PATCH", path, `{"description":"changed"}`), 200, true, true)
	check("save by the owner", f.do(f.owner, "PATCH", path, `{"description":"again"}`), 200, true, true)
	var config, mise string
	if err := f.db.QueryRow(`SELECT devcontainer_config, mise_config FROM crews WHERE id=?`, f.crew).Scan(&config, &mise); err != nil || config != setupViewConfig || mise != setupViewMise {
		t.Errorf("stored configuration changed: %s %s %v", config, mise, err)
	}
}

// A MANAGER may create a crew but not change it afterwards.
func TestCreatedCrewFollowsTheSameRule(t *testing.T) {
	f := newCrewManageHTTPFixture(t)
	execOrFatal(t, f.db, `UPDATE workspace_members SET role='MANAGER' WHERE id=?`, f.member)
	body := func(slug string) string {
		return `{"name":"New","slug":"` + slug + `","devcontainer_config":"{\"image\":\"debian:bookworm-slim\",\"postCreateCommand\":\"MARK-COMMAND\"}"}`
	}
	for _, tc := range []struct {
		actor, slug string
		visible     bool
	}{{f.user, "by-manager", false}, {f.owner, "by-owner", true}} {
		rr := f.do(tc.actor, "POST", "/api/v1/crews", body(tc.slug))
		if rr.Code != 201 || strings.Contains(rr.Body.String(), "MARK-COMMAND") != tc.visible {
			t.Errorf("%s: %d %s", tc.slug, rr.Code, rr.Body)
		}
		var stored string
		if err := f.db.QueryRow(`SELECT devcontainer_config FROM crews WHERE slug=?`, tc.slug).Scan(&stored); err != nil || !strings.Contains(stored, "MARK-COMMAND") {
			t.Errorf("%s: stored %q %v", tc.slug, stored, err)
		}
	}
}

func TestCrewSummaryNamesOnlyOrdinaryFeatures(t *testing.T) {
	for ref, want := range map[string]string{
		"ghcr.io/devcontainers/features/node:1":         "ghcr.io/devcontainers/features/node:1",
		"ghcr.io/a/b@sha256:" + strings.Repeat("a", 64): "ghcr.io/a/b@sha256:" + strings.Repeat("a", 64),
		"./local": "custom feature", "https://user:key@host/f.tgz": "custom feature", "ghcr.io/a/b:1?key=x": "custom feature",
	} {
		if got := readableFeatureRef(ref); got != want {
			t.Errorf("%s: %s", ref, got)
		}
	}
	// A configuration nobody can read says nothing about its content.
	broken, mise := "{MARK", "MARK = "
	if got := fmt.Sprint(*summarizeCrewEnvironment(&broken, &mise, false)); strings.Contains(got, "MARK") {
		t.Error(got)
	}
	if got := summarizeCrewEnvironment(nil, nil, false); got.Configured || got.Privileged || len(got.Features) == 0 {
		t.Errorf("a crew on the default: %+v", got)
	}
}
