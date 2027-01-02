package docker

import (
	"errors"
	"testing"

	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/safepath"
)

// The check comes before the lookup of an existing container, so a crew whose
// container already runs is refused as well.
func TestEnsureCrewRuntimeRefusesSharedStorageFolderBeforeTheDaemon(t *testing.T) {
	for _, id := range []string{"conversations", "attachments", "Feature-Cache", ".memory-locks"} {
		f := &covRT{}
		p := f.provider(t, covRTConfig(t))
		if _, err := p.EnsureCrewRuntime(t.Context(), provider.CrewConfig{ID: id, Slug: "alpha"}); !errors.Is(err, safepath.ErrUnsafe) {
			t.Errorf("%q: err = %v, want safepath.ErrUnsafe", id, err)
		}
		if f.listCount != 0 || f.volumeCreates != 0 || len(f.creates) != 0 {
			t.Errorf("%q: the daemon was asked before the refusal", id)
		}
	}
}
