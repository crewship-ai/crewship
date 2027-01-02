package manifest

import (
	"context"
	"strings"
	"testing"
)

// The server leaves a crew's environment out for people who may not change it.
// A manifest that sets it can then be neither compared nor called unchanged.
func TestHiddenCrewConfigurationIsNotCalledUnchanged(t *testing.T) {
	const (
		head    = "apiVersion: crewship/v1\nkind: Crew\nmetadata: { name: T, slug: t }\nspec:\n  description: same\n"
		command = "  devcontainer:\n    raw:\n      postCreateCommand: make setup\n"
		image   = "  devcontainer: { image: debian:bookworm }\n"
		feature = "  devcontainer:\n    features: { \"ghcr.io/devcontainers/features/node:1\": {} }\n"
		env     = "  devcontainer:\n    env: { MODE: fast }\n"
		mise    = "  mise: { tools: { node: \"22\" } }\n"
		oldMise = "  devcontainer: { mise: '{\"tools\":{\"node\":\"22\"}}' }\n"
		memory  = "  devcontainer: { memory_mb: 2048 }\n"
		agents  = "  agents:\n    - { slug: a, name: A, agent_role: LEAD, prompt: x }\n"
	)
	crew := func(environment, stored string) string {
		return `[{"id":"c1","slug":"t","name":"T","description":"same","container_memory_mb":2048` + stored + environment + `}]`
	}
	const (
		hidden  = `,"environment":{"configuration_visible":false,"configured":true}`
		visible = `,"environment":{"configuration_visible":true,"configured":true}`
	)
	apply := func(t *testing.T, mode ApplyMode, spec, crews string) (*covStubAPI, *Plan, error, error) {
		t.Helper()
		b, err := Load([]byte(head + spec + agents))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		stub := newCovStub()
		stub.on("GET", "/api/v1/crews", 200, crews)
		stub.on("GET", "/api/v1/crews/c1/integrations", 200, `[]`)
		stub.on("GET", "/api/v1/agents?crew_id=c1", 200, `[]`)
		plan, planErr := BuildPlan(context.Background(), NewClient(stub), b, Options{Mode: mode})
		_, applyErr := Apply(context.Background(), NewClient(stub), b, Options{Mode: mode, Yes: true})
		return stub, plan, planErr, applyErr
	}
	crewAction := func(t *testing.T, plan *Plan) Action {
		t.Helper()
		for _, it := range plan.Items {
			if it.Kind == "crew" {
				return it.Action
			}
		}
		t.Fatalf("the plan has no crew: %+v", plan.Items)
		return 0
	}

	for name, c := range map[string]struct{ spec, field string }{
		"command": {command, "devcontainer_config"}, "image": {image, "devcontainer_config"},
		"feature": {feature, "devcontainer_config"}, "environment value": {env, "devcontainer_config"},
		"tools": {mise, "mise_config"}, "tools in the old place": {oldMise, "mise_config"},
	} {
		t.Run(name, func(t *testing.T) {
			for mode, want := range map[ApplyMode]string{
				ApplyUpsert: "the manifest sets " + c.field, ApplyReplace: "the manifest sets " + c.field, ApplyStrict: "already exists",
			} {
				stub, _, planErr, applyErr := apply(t, mode, c.spec, crew(hidden, ""))
				for _, err := range []error{planErr, applyErr} {
					if err == nil || !strings.Contains(err.Error(), want) {
						t.Errorf("mode %v accepted a value nobody could compare: %v", mode, err)
					}
				}
				for _, call := range stub.calls {
					if call.Method != "GET" {
						t.Errorf("mode %v wrote before the refusal: %s %s", mode, call.Method, call.Path)
					}
				}
			}
			// Somebody who may change the crew sees the stored value, here none.
			_, plan, err, _ := apply(t, ApplyUpsert, c.spec, crew(visible, ""))
			if err != nil {
				t.Fatalf("a manager was refused: %v", err)
			}
			if got := crewAction(t, plan); got != ActionUpdate {
				t.Errorf("a manager's change is planned as %v", got)
			}
		})
	}

	// A document without agents goes through the planner of single resources.
	t.Run("standalone", func(t *testing.T) {
		single := func(t *testing.T, mode ApplyMode, spec, crews string) (*covStubAPI, *Plan, error) {
			t.Helper()
			b, err := Load([]byte(head + "  runtime_image: debian:bookworm\n" + spec))
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if len(b.Crews) != 1 {
				t.Fatalf("not a standalone crew: %+v", b)
			}
			stub := newCovStub()
			stub.on("GET", "/api/v1/crews", 200, crews)
			plan, planErr := BuildPlan(context.Background(), NewClient(stub), b, Options{Mode: mode})
			_, applyErr := Apply(context.Background(), NewClient(stub), b, Options{Mode: mode, Yes: true})
			if planErr != nil && applyErr == nil {
				t.Errorf("the plan was refused (%v) and the apply was not", planErr)
			}
			return stub, plan, planErr
		}
		same := func(environment string) string { return crew(environment, `,"runtime_image":"debian:bookworm"`) }
		for field, spec := range map[string]string{"devcontainer_config": feature, "mise_config": mise} {
			for _, mode := range []ApplyMode{ApplyUpsert, ApplyReplace, ApplyStrict} {
				stub, _, err := single(t, mode, spec, same(hidden))
				if err == nil || !strings.Contains(err.Error(), "the manifest sets "+field) {
					t.Errorf("%s, mode %v: %v", field, mode, err)
				}
				for _, call := range stub.calls {
					if call.Method != "GET" {
						t.Errorf("%s, mode %v wrote before the refusal: %s %s", field, mode, call.Method, call.Path)
					}
				}
			}
			_, plan, err := single(t, ApplyUpsert, spec, same(visible))
			if err != nil || crewAction(t, plan) != ActionUpdate {
				t.Errorf("%s of a manager: %v", field, err)
			}
		}
		_, plan, err := single(t, ApplyUpsert, "", same(hidden))
		if err != nil || crewAction(t, plan) != ActionUnchanged {
			t.Errorf("a manifest without the fields: %v", err)
		}
	})
	t.Run("a manager replaces and a new crew is created", func(t *testing.T) {
		for name, crews := range map[string]string{"replace": crew(visible, ""), "new": `[]`} {
			_, plan, err, _ := apply(t, ApplyReplace, command, crews)
			if err != nil {
				t.Fatalf("%s was refused: %v", name, err)
			}
			deleted := false
			for _, it := range plan.Items {
				deleted = deleted || it.Kind == "crew" && it.Action == ActionDelete
			}
			if deleted != (name == "replace") {
				t.Errorf("%s: the plan deletes a crew: %v", name, deleted)
			}
		}
	})
	t.Run("the same tools for a manager", func(t *testing.T) {
		_, plan, err, _ := apply(t, ApplyUpsert, mise, crew(visible, `,"mise_config":"{\"tools\":{\"node\":\"22\"}}"`))
		if err != nil {
			t.Fatal(err)
		}
		if got := crewAction(t, plan); got != ActionUnchanged {
			t.Errorf("equal tools are planned as %v", got)
		}
	})
	t.Run("without these fields", func(t *testing.T) {
		for _, spec := range []string{"", memory} {
			_, plan, err, _ := apply(t, ApplyUpsert, spec, crew(hidden, ""))
			if err != nil {
				t.Fatalf("%q was refused: %v", spec, err)
			}
			if got := crewAction(t, plan); got != ActionUnchanged {
				t.Errorf("%q is planned as %v", spec, got)
			}
		}
	})
}
