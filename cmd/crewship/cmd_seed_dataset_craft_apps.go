package main

import (
	"context"
	"errors"
	"time"

	"github.com/crewship-ai/crewship/internal/cli"
)

const datasetCraftAppsPath = "/api/v1/admin/instance/artifacts/applications"

type datasetCraftApp struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	Desired   string `json:"desired"`
	State     string `json:"state"`
	Reason    string `json:"reason"`
	Locked    bool   `json:"locked"`
	Component struct {
		Available bool   `json:"available"`
		Reason    string `json:"reason"`
	} `json:"component"`
}

func datasetCraftApps(c *cli.Client) (map[string]datasetCraftApp, error) {
	var list struct {
		Applications []datasetCraftApp `json:"applications"`
	}
	if err := opsRequest(c, "GET", datasetCraftAppsPath, nil, &list); err != nil {
		return nil, err
	}
	apps := map[string]datasetCraftApp{}
	for _, a := range list.Applications {
		apps[a.ID] = a
	}
	return apps, nil
}

// seedDatasetCraftApps turns on Sheet and Word for the instance as the
// instance owner, so the showcase workbooks and documents can be created on a
// freshly installed development server. Turning an application on downloads
// its verified component; the step waits until it is ready. Repeated seeds
// find both ready and change nothing. Sheet is required for the full dataset;
// Word stays a prerequisite when this release cannot run it.
func seedDatasetCraftApps(ctx context.Context, instance *cli.Client, wait time.Duration) ([]datasetStepResult, error) {
	c := instance.WithContext(ctx)
	var results []datasetStepResult
	var failure error
	for _, app := range []string{"gridcraft", "wordcraft"} {
		r := datasetStepResult{Step: "craft-app." + app, Status: "EXISTING"}
		apps, err := datasetCraftApps(c)
		if err != nil {
			r.Status, r.Detail = "FAILED", "instance applications unavailable"
			results = append(results, r)
			failure = errors.Join(failure, errors.New(r.Step+": "+r.Detail))
			continue
		}
		current, ok := apps[app]
		switch {
		case !ok:
			r.Status, r.Detail = "PREREQ", "application not offered by this release"
		case current.State == "ready":
		case current.Locked && current.Desired != "enabled":
			r.Status, r.Detail = "PREREQ", "application setting is locked by the installation"
		default:
			if current.Desired != "enabled" {
				if err := opsRequest(c, "PATCH", datasetCraftAppsPath+"/"+app, map[string]any{"desired": "enabled"}, nil); err != nil {
					r.Status, r.Detail = "FAILED", "turning the application on was refused"
					break
				}
			} else if !current.Component.Available && current.Component.Reason == "component_not_installed" {
				// Enabled earlier but never installed: start the download again.
				_ = opsRequest(c, "POST", datasetCraftAppsPath+"/"+app+"/install", nil, nil)
			}
			r.Status = "CREATED"
			deadline := time.Now().Add(wait)
			for {
				apps, err = datasetCraftApps(c)
				if err == nil && apps[app].State == "ready" {
					break
				}
				if time.Now().After(deadline) || ctx.Err() != nil {
					reason := apps[app].Reason
					if reason == "" {
						reason = "not ready"
					}
					r.Status, r.Detail = "MISSING", "application did not become ready: "+reason
					break
				}
				select {
				case <-ctx.Done():
				case <-time.After(3 * time.Second):
				}
			}
		}
		if app == "wordcraft" && (r.Status == "MISSING" || r.Status == "FAILED") {
			r.Status = "PREREQ"
		}
		if r.Status == "MISSING" || r.Status == "FAILED" {
			failure = errors.Join(failure, errors.New(r.Step+": "+r.Detail))
		}
		results = append(results, r)
	}
	return results, failure
}
