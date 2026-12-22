package api

import (
	"context"

	"github.com/crewship-ai/crewship/internal/artifacts"
)

// Metadata is derived from the same immutable code selection as the viewer:
// current owner's latest, everyone else's shared pin. It never examines a
// reader's private latest version or guesses a kind from the title/address.
func (h *PageHandler) artifactPageMetadata(ctx context.Context, workspace, page string) (string, string, int) {
	return h.artifactSelectedPageMetadata(ctx, workspace, page)
}

// artifactDeclaresData reports whether the selected version of a project
// declares data collections. It is said beside the kind because an interactive
// project stays `project` whatever data it declares. The declaration comes
// from the version the viewer may open (the owner's latest, otherwise the
// shared one) and is empty while the data backend is off.
func artifactDeclaresData(contentType string, declaration []byte) bool {
	if contentType != "artifact_project" || len(declaration) == 0 {
		return false
	}
	_, err := artifacts.ParseDashboardCollections(declaration)
	return err == nil
}

func artifactMetadataKind(contentType string, declaration []byte, dashboardEnabled bool) string {
	if contentType == "artifact_project" && dashboardEnabled {
		if _, err := artifacts.ParseDashboardCollections(declaration); err == nil {
			return "dashboard"
		}
	}
	return artifactListKind(contentType)
}
