package pipeline

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// A step that hands a vault credential to anything is for a person to approve,
// wherever in the routine it stands. The reason names the credential.
func TestStaticRiskReasons_SecretReferences(t *testing.T) {
	script := func(s ScriptStep) Step { s.Path = "scripts/x.sh"; return Step{ID: "s", Type: StepScript, Script: &s} }
	inEnv := script(ScriptStep{Env: map[string]string{"V": "{{ secrets.name.DEPLOY_KEY }}"}})
	safe := Step{ID: "a", Type: StepAgentRun, AgentSlug: "x"}
	hooked := safe
	hooked.Hooks = &StepHooks{After: &inEnv}
	const byName = RiskSecretReference + ":name.DEPLOY_KEY"
	for name, tc := range map[string]struct {
		dsl  DSL
		want []string
	}{
		"script env":       {DSL{Steps: []Step{inEnv}}, []string{byName}},
		"script args":      {DSL{Steps: []Step{script(ScriptStep{Args: []string{"--key={{secrets.Stripe}}"}})}}, []string{RiskSecretReference + ":stripe"}},
		"notice":           {DSL{Steps: []Step{{ID: "n", Type: StepNotify, Notify: &NotifyStep{Body: "{{ secrets.stripe }}"}}}}, []string{RiskSecretReference + ":stripe"}},
		"step hook":        {DSL{Steps: []Step{hooked}}, []string{byName}},
		"routine hook":     {DSL{Steps: []Step{safe}, Hooks: &RoutineHooks{OnFailure: &inEnv}}, []string{byName}},
		"foreach body":     {DSL{Steps: []Step{nestForeach(inEnv, 1)}}, []string{byName}},
		"each one once":    {DSL{Steps: []Step{inEnv, inEnv, script(ScriptStep{Env: map[string]string{"V": "{{ secrets.stripe }}"}})}}, []string{byName, RiskSecretReference + ":stripe"}},
		"plain script":     {DSL{Steps: []Step{script(ScriptStep{Env: map[string]string{"V": "{{ inputs.x }}"}})}}, nil},
		"words, no lookup": {DSL{Steps: []Step{script(ScriptStep{Args: []string{"secrets.stripe"}})}}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			if got := tc.dsl.StaticRiskReasons(); !slices.Equal(got, tc.want) {
				t.Errorf("reasons = %q, want %q", got, tc.want)
			}
		})
	}
}

// The approval names what a run really puts in, however the reference is
// spelled.
func TestSecretReasonsCoverEverySpellingThatRenders(t *testing.T) {
	e := &Executor{credentialByType: func(_ context.Context, _ RunScope, ref string) (string, error) { return "VALUE<" + ref + ">", nil }}
	rendered := 0
	for _, text := range []string{
		"{{secrets.stripe}}", "{{ secrets.stripe }}", "{{\tsecrets.stripe\n}}", "{{ secrets.STRIPE }}", "{{ secrets. stripe }}",
		"{{ secrets.name.KEY }}", "{{ secrets.NAME.KEY }}", "{{ secrets.name. KEY }}", "{{ secrets.name.a.b }}", "{{ secrets.stripe.extra }}",
		"{{{ secrets.stripe }}}", "a{{ secrets.stripe }}b{{ secrets.name.KEY }}",
		"{{ Secrets.stripe }}", "{{ secrets .stripe }}", "{{ secrets.name }}", "{{ secrets.name. }}", "{{ secrets }}", "{ { secrets.stripe } }", "secrets.stripe",
	} {
		step := Step{ID: "s", Type: StepScript, Script: &ScriptStep{Path: "scripts/x.sh", Args: []string{text}}}
		rc, _ := e.resolveStepSecrets(t.Context(), step, RenderContext{}, RunInput{})
		out := Render(text, rc)
		reasons := (&DSL{Steps: []Step{step}}).StaticRiskReasons()
		if n := strings.Count(out, "VALUE<"); n != len(reasons) {
			t.Errorf("%q renders %q with reasons %q", text, out, reasons)
		} else if n > 0 {
			rendered++
		}
	}
	if rendered < 10 {
		t.Errorf("only %d spellings rendered a value; the table proves nothing", rendered)
	}
}

// Every place that can hold another step is walked. A new one fails here.
func TestWalkAllStepsReachesEveryPlaceForAStep(t *testing.T) {
	stepType := reflect.TypeOf(Step{})
	var fill func(v reflect.Value, depth int) int
	fill = func(v reflect.Value, depth int) (placed int) {
		for i := range v.NumField() {
			f := v.Field(i)
			if !f.CanSet() {
				continue
			}
			switch {
			case f.Kind() == reflect.Slice && f.Type().Elem() == stepType:
				f.Set(reflect.MakeSlice(f.Type(), 1, 1))
				placed += 1 + fill2(fill, f.Index(0), depth)
			case f.Kind() == reflect.Pointer && f.Type().Elem() == stepType:
				f.Set(reflect.New(stepType))
				placed += 1 + fill2(fill, f.Elem(), depth)
			case f.Kind() == reflect.Pointer && f.Type().Elem().Kind() == reflect.Struct && depth > 0:
				n := reflect.New(f.Type().Elem())
				if inner := fill(n.Elem(), depth-1); inner > 0 {
					f.Set(n)
					placed += inner
				}
			}
		}
		return placed
	}
	var d DSL
	placed, visited := fill(reflect.ValueOf(&d).Elem(), 3), 0
	walkAllSteps(&d, func(*Step) { visited++ })
	if placed < 10 || visited != placed {
		t.Errorf("walked %d of %d steps", visited, placed)
	}
}

func fill2(fill func(reflect.Value, int) int, v reflect.Value, depth int) int {
	if depth == 0 {
		return 0
	}
	return fill(v, depth-1)
}
