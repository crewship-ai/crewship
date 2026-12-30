package api

import (
	"context"

	"github.com/crewship-ai/crewship/internal/craftapps"
)

// Why a document's editor cannot open now. A reader learns only which of the
// three it is; Admin has the error itself.
const (
	// The server is installing the editor, as it does after an upgrade.
	craftEditorPreparing = "preparing"
	// The installation failed or needs a file: an administrator has to act.
	craftEditorFailed = "failed"
	// An administrator turned the application off, so nothing installs it.
	craftEditorOff = "off"
)

// craftEditorState is "" while this server has the editor of a document with
// this pin. Once an installation failed the answer stays "failed" through the
// automatic retries, until the editor is there.
func (r *Router) craftEditorState(ctx context.Context, apps *craftAppsGate, app string, pin craftNativeDocumentPin) string {
	if app == "" || r.craftNativeDocuments == nil {
		return ""
	}
	if _, ok := r.craftNativeDocuments.resolveDocument(app, pin); ok {
		return ""
	}
	if apps.mode(ctx, app) != craftapps.ModeOpen {
		return craftEditorOff
	}
	r.craftComponentsMu.Lock()
	defer r.craftComponentsMu.Unlock()
	cfg := &r.craftNativeHTTPConfig
	if app == craftapps.Word && cfg.InstallEarlierWord != nil {
		want := CraftWordIdentity{EngineRevision: pin.revision, EngineSHA256: pin.sha256, EditorBundle: pin.bundle}
		// An earlier release has its own download and failure history.
		if cfg.EarlierWordDownloads[want] {
			if r.craftEarlierWordFailed[pin] != "" {
				return craftEditorFailed
			}
			return craftEditorPreparing
		}
		if cfg.Components[app].Available && r.craftEarlierWordFailed[pin] == "" {
			return craftEditorPreparing
		}
	}
	if r.craftInstallFailed[app] {
		return craftEditorFailed
	}
	switch r.craftNativeHTTPConfig.Components[app].Reason {
	case craftapps.ReasonInstalling:
		return craftEditorPreparing
	case craftapps.ReasonNotInstalled:
		if r.craftNativeHTTPConfig.AutoInstall && r.craftNativeHTTPConfig.Install != nil {
			return craftEditorPreparing
		}
	}
	return craftEditorFailed
}
