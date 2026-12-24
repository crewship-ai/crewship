package api

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	stdmaps "maps"
	"net/http"
	"path"
	"slices"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/artifacts/appkit"
)

// artifactTemplateStart is a new App made from a template by the server: its
// first version, the attached files and the rows are saved together or not at all.
type artifactTemplateStart struct {
	request  artifacts.VersionRequest
	attached map[string][]byte
}

// artifactTemplate reads what a creation request says about a template. It
// answers a request that it refuses itself; start is nil without a template.
func (h *PageHandler) artifactTemplate(w http.ResponseWriter, r *http.Request, p artifactProjectCreate, k artifacts.VersionKey) (start *artifactTemplateStart, ok bool) {
	refuse := func(status int, code, message string) (*artifactTemplateStart, bool) {
		replyCode(w, status, code, message)
		return nil, false
	}
	if p.Template == "" {
		if p.Language != "" || p.TimeZone != "" {
			return refuse(http.StatusUnprocessableEntity, "artifact_template_invalid", "language and time_zone belong to a template. Name one in template, or leave them out.")
		}
		return nil, true
	}
	if p.EntryPoint != "" || p.Files != nil {
		return refuse(http.StatusUnprocessableEntity, "artifact_template_invalid", "Send either template, or entrypoint and files. A template brings its own files.")
	}
	ctx := r.Context()
	if !artifactPerson(r) {
		return refuse(http.StatusForbidden, "artifact_template_person", "Only a person starts an App from a template. Ask them to create it, then change it.")
	}
	if !h.artifactDataEnabled(ctx) {
		next := "Ask an owner or admin of the workspace to turn it on."
		if canRole(RoleFromContext(ctx), "manage") {
			next = "Turn it on with the command: crewship feature-flag enable artifact_dashboard_data --workspace " + k.WorkspaceID
		}
		return refuse(http.StatusForbidden, "artifact_data_disabled", "Data for Apps is turned off in this workspace, and this template keeps its tasks and its diary there. Nothing was created. "+next)
	}
	if h.storagePath == "" {
		return refuse(http.StatusServiceUnavailable, "artifact_files_unavailable", "File storage is not configured on this server.")
	}
	language, message := p.Language, p.Message
	if language == "" {
		language = "en"
	}
	if message == "" {
		message = "Created from a template"
	}
	// An empty name is UTC. "Local" is the server's own zone, not the person's.
	zone, err := time.LoadLocation(p.TimeZone)
	if err != nil || p.TimeZone == "Local" {
		return refuse(http.StatusUnprocessableEntity, "artifact_template_invalid", "time_zone is not a time zone this server knows. Use a name such as Europe/Prague, or leave it out for UTC.")
	}
	made, err := appkit.NewTemplate(p.Template, language, p.Name, h.clock.Now().In(zone))
	if errors.Is(err, appkit.ErrTemplate) {
		return refuse(http.StatusUnprocessableEntity, "artifact_template_unknown", "There is no such template. Use garden, with the language en or cs.")
	}
	if err == nil {
		// The name is the only part of it that somebody wrote just now.
		err = checkAppKitSource(appkit.EntryPoint, made.Sources)
	}
	if err != nil {
		artifactProjectError(w, err)
		return nil, false
	}
	return &artifactTemplateStart{attached: made.Attached, request: artifacts.VersionRequest{
		EntryPoint: appkit.EntryPoint, Files: made.Sources, Message: message,
		Record: func(ctx context.Context, tx *sql.Tx, receipt artifacts.VersionReceipt) error {
			return artifacts.WriteFirstRows(ctx, tx, k, made.Rows, receipt.Actor)
		},
	}}, true
}

// attachTemplateFiles stores the files of a template and runs save, which must
// save the version that names them.
func (h *PageHandler) attachTemplateFiles(ctx context.Context, workspaceID, userID string, files map[string][]byte, save func([]artifacts.AttachedFile) error) error {
	stage, err := newArtifactFileStage(h.db, h.logger, h.storagePath, workspaceID)
	if err != nil {
		return err
	}
	defer stage.discard()
	for _, name := range slices.Sorted(stdmaps.Keys(files)) {
		content := files[name]
		file := artifacts.AttachedFile{Path: name, MediaType: artifactFileMediaType(name, content[:min(len(content), 512)]), SourceUserID: userID}
		if err = stage.add(ctx, file, bytes.NewReader(content)); err != nil {
			return err
		}
		if path.Ext(name) == ".glb" {
			if err = stage.checkModel(); err != nil {
				return err
			}
		}
	}
	return stage.publish(ctx, save)
}
