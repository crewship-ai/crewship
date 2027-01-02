package pipeline

import "testing"

// A script is stopped when it would get anything of the run, and otherwise only
// in a routine that starts over.
func TestScriptOfAClosedEvent(t *testing.T) {
	note := map[string]any{"note": "x"}
	fixed := ScriptStep{Path: "a.sh", Args: []string{"all"}, Env: map[string]string{"KEY": "{{ secrets.crm }}"}}
	for name, c := range map[string]struct {
		event  *closedEvent
		script ScriptStep
		inputs map[string]any
		stops  bool
	}{
		"any other run":     {nil, fixed, note, false},
		"nothing of it":     {&closedEvent{}, fixed, nil, false},
		"inputs":            {&closedEvent{}, fixed, note, true},
		"argument":          {&closedEvent{}, ScriptStep{Path: "a.sh", Args: []string{"{{ steps.one.output }}"}}, nil, true},
		"environment":       {&closedEvent{}, ScriptStep{Path: "a.sh", Env: map[string]string{"A": "{{ steps.one.output }}"}}, nil, true},
		"one that restarts": {&closedEvent{repeats: true}, fixed, nil, true},
	} {
		if err := c.event.refuseScript(Step{ID: "s", Type: StepScript, Script: &c.script}, c.inputs); (err != nil) != c.stops {
			t.Errorf("%s: %v", name, err)
		}
	}
}
