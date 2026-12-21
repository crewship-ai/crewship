package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	dockerclient "github.com/moby/moby/client"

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
		resealCount: r.AuditResealPending,
		resealFor:   r.auditResealPendingFor,
		isInstance:  func(req *http.Request) bool { return isInstanceAdmin(req, r.db) },
		now:         time.Now,
	}
}

// doctorPing pings the Docker API this server dials, reporting the runtime's
// own error ("lookup docker-socket-proxy: no such host") rather than a guess.
// nil when the server holds no Docker client (Apple Containers, --no-docker).
func (r *Router) doctorPing() func(ctx context.Context) error {
	return func(ctx context.Context) error {
		if r.dockerClient == nil {
			return errDoctorNoDocker
		}
		_, err := r.dockerClient.Ping(ctx, dockerclient.PingOptions{})
		return err
	}
}

var (
	errDoctorNoDocker      = errors.New("no Docker client")
	errDoctorNoProvisioner = errors.New("the image provisioner is not running in this process")
)
