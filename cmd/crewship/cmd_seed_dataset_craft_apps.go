package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/craftapps"
)

const datasetCraftAppsPath = "/api/v1/admin/instance/artifacts/applications"

type datasetCraftApp struct {
	ID        string `json:"id" yaml:"id"`
	Label     string `json:"label" yaml:"label"`
	Desired   string `json:"desired" yaml:"desired"`
	State     string `json:"state" yaml:"state"`
	Reason    string `json:"reason" yaml:"reason"`
	Locked    bool   `json:"locked" yaml:"locked"`
	Component struct {
		Available bool   `json:"available" yaml:"available"`
		Reason    string `json:"reason" yaml:"reason"`
	} `json:"component" yaml:"component"`
}

func datasetCraftApps(c *cli.Client) (map[string]datasetCraftApp, error) {
	var list struct {
		Applications []datasetCraftApp `json:"applications" yaml:"applications"`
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

// seedDatasetCraftApps turns on the showcase editors for the instance as the
// instance owner, so the showcase workbooks and documents can be created on a
// freshly installed development server. Turning an application on downloads
// its verified component; the step waits until it is ready. Repeated seeds
// find ready editors and change nothing. Sheet is required for the full dataset;
// Word and file editors depend on the packages offered by the release.
//
// A build without a download address (a development candidate) installs the
// component from packagesDir instead, when it holds
// crewship-craft-<application>.craftpkg. The server accepts a package only if
// its manifest matches the pin compiled into the build.
func seedDatasetCraftApps(ctx context.Context, instance *cli.Client, wait time.Duration, packagesDir string) ([]datasetStepResult, error) {
	c := instance.WithContext(ctx)
	var results []datasetStepResult
	var failure error
	for _, app := range []string{craftapps.Sheet, craftapps.Word, craftapps.CAD, craftapps.Fig, craftapps.PDF, craftapps.Deck} {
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
		case !ok || (craftapps.IsFileApp(app) && current.Component.Reason == string(craftapps.ReasonComponentMissing)):
			r.Status, r.Detail = "PREREQ", "application not offered by this release"
		case current.State == "ready":
		case current.Locked && current.Desired != "enabled":
			r.Status, r.Detail = "PREREQ", "application setting is locked by the installation"
		default:
			if !current.Component.Available && packagesDir != "" {
				if err := datasetInstallCraftPackage(ctx, instance, app, filepath.Join(packagesDir, "crewship-craft-"+app+".craftpkg")); err != nil {
					r.Status, r.Detail = "FAILED", err.Error()
					break
				}
			}
			if current.Desired != "enabled" {
				if err := opsRequest(c, "PATCH", datasetCraftAppsPath+"/"+app, map[string]any{"desired": "enabled"}, nil); err != nil {
					r.Status, r.Detail = "FAILED", "turning the application on was refused"
					break
				}
			} else if !current.Component.Available && packagesDir == "" && datasetCraftReinstallable(current.Component.Reason) {
				// Enabled earlier but not installed, or its download failed
				// or did not verify: start the download again.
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

// datasetCraftReinstallable lists the component states the server's install
// route recovers from. Any other state is left to the server.
func datasetCraftReinstallable(reason string) bool {
	switch craftapps.Reason(reason) {
	case craftapps.ReasonNotInstalled, craftapps.ReasonInstallFailed, craftapps.ReasonComponentIntegrity:
		return true
	}
	return false
}

// datasetInstallCraftPackage uploads one verified Craft package through the
// instance administrator's "install from a file" route.
func datasetInstallCraftPackage(ctx context.Context, instance *cli.Client, app, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("package for %s not found in SEED_CRAFT_PACKAGES_DIR", app)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("package for %s is not a regular file", app)
	}
	c := instance.WithContext(ctx).WithTimeout(15 * time.Minute)
	req, err := c.NewRequest(ctx, http.MethodPost, datasetCraftAppsPath+"/"+app+"/install", f)
	if err != nil {
		return fmt.Errorf("package upload for %s could not start", app)
	}
	req.ContentLength = info.Size()
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("package upload for %s failed", app)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("package for %s refused (HTTP %d)", app, resp.StatusCode)
	}
	return nil
}
