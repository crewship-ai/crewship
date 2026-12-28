package orchestrator

// RunIsExecuting reports whether this process is executing the run now, for
// every kind of run and whoever started it. A run that was asked to stop, or
// that outlived a restart of the server, is not. crewID is empty for a caller
// bound to the workspace only.
func (o *Orchestrator) RunIsExecuting(workspaceID, crewID, runID string) bool {
	v, ok := o.agentRuns.Load(runID)
	if !ok {
		return false
	}
	c, ok := v.(*agentRunControl)
	if !ok || workspaceID == "" || c.workspaceID != workspaceID || (crewID != "" && c.crewID != crewID) {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.stopped
}
