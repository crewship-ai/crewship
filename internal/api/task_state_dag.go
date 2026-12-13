package api

import (
	"encoding/json"
	"fmt"
)

// resumeDAGTask is one mission task as Resume reads it inside its
// transaction.
type resumeDAGTask struct {
	ID        string
	DependsOn string
}

// validateResumeDAG applies the mission engine's DAG rules (valid
// depends_on JSON, no dependency on a missing task, no cycle) to the tasks
// Resume read in its own transaction, so the check and the reset cannot see
// different graphs.
func validateResumeDAG(tasks []resumeDAGTask) error {
	if len(tasks) == 0 {
		return nil
	}
	ids := make(map[string]bool, len(tasks))
	for _, t := range tasks {
		ids[t.ID] = true
	}
	dependents := make(map[string][]string, len(tasks))
	inDegree := make(map[string]int, len(tasks))
	for _, t := range tasks {
		inDegree[t.ID] += 0
		var deps []string
		if t.DependsOn != "" {
			if err := json.Unmarshal([]byte(t.DependsOn), &deps); err != nil {
				return fmt.Errorf("task %s has invalid depends_on: %w", t.ID, err)
			}
		}
		for _, dep := range deps {
			if !ids[dep] {
				return fmt.Errorf("task %q depends on nonexistent task %q", t.ID, dep)
			}
			dependents[dep] = append(dependents[dep], t.ID)
			inDegree[t.ID]++
		}
	}
	queue := make([]string, 0, len(tasks))
	for id, deg := range inDegree {
		if deg == 0 {
			queue = append(queue, id)
		}
	}
	visited := 0
	for len(queue) > 0 {
		node := queue[0]
		queue = queue[1:]
		visited++
		for _, child := range dependents[node] {
			inDegree[child]--
			if inDegree[child] == 0 {
				queue = append(queue, child)
			}
		}
	}
	if visited != len(inDegree) {
		return fmt.Errorf("circular dependency detected: %d tasks involved in cycle", len(inDegree)-visited)
	}
	return nil
}
