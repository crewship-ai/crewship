package main

// datasetStepResult describes one scenario in the operator's seed report.
// ID identifies the resource in the workspace. Detail must be safe to log.
type datasetStepResult struct {
	Step   string
	Status string
	ID     string
	Detail string
}
