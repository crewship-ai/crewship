package backup

import (
	"archive/tar"
	"path"
	"strings"

	"github.com/crewship-ai/crewship/internal/codexauth"
	"github.com/crewship-ai/crewship/internal/creddelivery"
	"github.com/crewship-ai/crewship/internal/geminiauth"
)

// These files are projected from current credential grants at run startup.
// Both the shared agent HOME and the isolated per-run HOME live under /crew.
func crewLoginFile(rel string) bool {
	layout, tail, ok := strings.Cut(path.Clean(rel), "/")
	if !ok || (layout != "agents" && layout != "runs") {
		return false
	}
	_, file, ok := strings.Cut(tail, "/")
	if layout == "runs" {
		_, file, ok = strings.Cut(file, "/")
	}
	return ok && (file == codexauth.FileRel || file == geminiauth.FileRel || file == creddelivery.OpenCodeAuthFileRel)
}

func crewLoginEntry(name string, kind byte, link string) bool {
	return (kind != tar.TypeDir && crewLoginFile(name)) || (kind == tar.TypeLink && crewLoginFile(link))
}

// The instance output store contains the host side of the same /crew binds.
func storeLoginFile(store, rel string) bool {
	if store != StoreOutput {
		return false
	}
	crews, rest, _ := strings.Cut(path.Clean(rel), "/")
	_, file, ok := strings.Cut(rest, "/")
	return crews == "crews" && ok && crewLoginFile(file)
}
