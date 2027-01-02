package database

import (
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/devcontainer"
)

// Implicit stock crews and the New crew wizard must start on the same image,
// or a catalog bump leaves one of them behind.
func TestDefaultCrewBaseImageIsTheRecommendedCatalogImage(t *testing.T) {
	var recommended []string
	for _, img := range devcontainer.BuiltinBaseImages() {
		if img.Recommended {
			recommended = append(recommended, img.Image)
		}
	}
	if len(recommended) != 1 || recommended[0] != DefaultCrewBaseImage {
		t.Fatalf("recommended catalog images %v, default crew image %q", recommended, DefaultCrewBaseImage)
	}
	if got := EffectiveCrewDevcontainerConfig("", false); !strings.Contains(got, `"image": "`+DefaultCrewBaseImage+`"`) {
		t.Fatalf("effective default does not use %q:\n%s", DefaultCrewBaseImage, got)
	}
}
