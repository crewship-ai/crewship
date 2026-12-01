package main

import (
	"errors"
	"fmt"

	"github.com/crewship-ai/crewship/internal/cli"
)

// datasetMinFreeDisk is the free space the full seed needs on the server's
// data volume. Below it, writes fail part way through: sessions cannot be
// renewed and the run leaves a half-written dataset.
const datasetMinFreeDisk = 5 << 30

// datasetCheckDisk reads the instance health before any change. A server
// that does not show its health to this caller is not blocked.
func datasetCheckDisk(client *cli.Client) (datasetStepResult, error) {
	r := datasetStepResult{Step: "server-disk", Status: "EXISTING"}
	var health struct {
		Disk *struct {
			Free  int64  `json:"free_bytes" yaml:"free_bytes"`
			Total int64  `json:"total_bytes" yaml:"total_bytes"`
			Path  string `json:"path" yaml:"path"`
		} `json:"disk" yaml:"disk"`
	}
	err := opsRequest(client, "GET", "/api/v1/admin/health", nil, &health)
	var status opsHTTPError
	switch {
	case errors.As(err, &status) && (status == 401 || status == 403 || status == 404):
		r.Status, r.Detail = "SKIP", "instance health not readable by this account"
		return r, nil
	case err != nil:
		return r, err
	case health.Disk == nil || health.Disk.Total <= 0:
		r.Status, r.Detail = "SKIP", "instance health reports no disk"
		return r, nil
	}
	free := float64(health.Disk.Free) / (1 << 30)
	r.Detail = fmt.Sprintf("%.1f GB free", free)
	if health.Disk.Free < datasetMinFreeDisk {
		r.Status = "PREREQ"
		return r, fmt.Errorf("the server's data volume has %.1f GB free; full needs at least 5 GB before it changes anything", free)
	}
	return r, nil
}
