package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/diskusage"
	"github.com/crewship-ai/crewship/internal/provider"
)

// auditResealPendingFor reports whether one workspace refuses audit appends
// until an OWNER reseals it.
func (r *Router) auditResealPendingFor(workspaceID string) bool {
	if r == nil || r.auditAlerts == nil {
		return false
	}
	r.auditAlerts.resealMu.Lock()
	defer r.auditAlerts.resealMu.Unlock()
	_, ok := r.auditAlerts.resealPending[workspaceID]
	return ok
}

// newDoctorHandler wires the doctor to this router's live dependencies. Every
// dependency is read when a request runs, not when the route is registered:
// the provisioner and the container provider are attached later in startup.
func (r *Router) newDoctorHandler() *DoctorHandler {
	return &DoctorHandler{
		db:      r.db,
		logger:  r.logger,
		version: func() string { return r.version },
		hasRuntime: func() bool {
			return r.activeContainer() != nil
		},
		runtimeName: func() string {
			if r.dockerClient != nil {
				return "the Docker-compatible runtime at " + redactEndpointUserinfo(r.dockerClient.DaemonHost())
			}
			return ""
		},
		pingRuntime: r.doctorPing(),
		dataDir: func() (string, error) {
			d, err := database.ResolveDefaultDataDir()
			if err != nil {
				return "", err
			}
			return d.Root, nil
		},
		diskUsage: diskusage.Usage,
		imageUsage: func(ctx context.Context) (diskusage.Stats, error) {
			if r.provisioning == nil {
				return diskusage.Stats{}, errDoctorNoProvisioner
			}
			return r.provisioning.measureImageStorage(ctx)
		},
		crewLister: func() provider.CrewContainerLister {
			l, _ := r.activeContainer().(provider.CrewContainerLister)
			return l
		},
		crewNetwork: func() provider.CrewNetworkReporter {
			n, _ := r.activeContainer().(provider.CrewNetworkReporter)
			return n
		},
		resealCount:       r.AuditResealPending,
		resealFor:         r.auditResealPendingFor,
		isInstance:        func(req *http.Request) bool { return isInstanceAdmin(req, r.db) },
		now:               time.Now,
		githubBroker:      func() bool { return r.credentialsConfig != nil && r.credentialsConfig.GitHubBroker },
		composioServerKey: func() bool { return r.composioConfig != nil && r.composioConfig.APIKey != "" },
		composioCopies: func(ctx context.Context) (found bool, err error) {
			err = r.db.QueryRowContext(ctx, `
				SELECT EXISTS (SELECT 1 FROM credentials WHERE status = 'REVOKED' AND last_error = ?)
				    OR EXISTS (SELECT 1 FROM composio_settings WHERE label IS NULL)`,
				database.ComposioKeyOriginUnknown).Scan(&found)
			return found, err
		},
	}
}

// doctorPing asks the active provider whether its runtime answers,
// reporting the runtime's own error ("lookup docker-socket-proxy: no such
// host") rather than a guess. The API does not call the Docker API itself:
// the provider owns that surface (scripts/docker-api-surface).
func (r *Router) doctorPing() func(ctx context.Context) error {
	return func(ctx context.Context) error {
		p, ok := r.activeContainer().(provider.RuntimePinger)
		if !ok {
			return errDoctorNoDocker
		}
		return p.PingRuntime(ctx)
	}
}

var (
	errDoctorNoDocker      = errors.New("no Docker client")
	errDoctorNoProvisioner = errors.New("the image provisioner is not running in this process")
)
