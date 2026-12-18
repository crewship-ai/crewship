package craftagent

// WithConfirmForTest marks one tool of app's policy Confirm for a test and
// returns the undo.
func WithConfirmForTest(app, tool string) func() {
	policiesOnce.Do(loadPolicies)
	p := policies[app]
	saved := append([]PolicyTool(nil), p.Tools...)
	tools := append([]PolicyTool(nil), p.Tools...)
	for i := range tools {
		if tools[i].Name == tool {
			tools[i].Confirm = true
		}
	}
	p.Tools = tools
	policies[app] = p
	return func() { p.Tools = saved; policies[app] = p }
}
