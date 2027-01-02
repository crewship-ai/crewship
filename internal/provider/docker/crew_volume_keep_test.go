package docker

import (
	"encoding/json"
	"net/http"
	"path"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/volume"
	"github.com/stretchr/testify/require"
)

// Only a container that Crewship never removes keeps a volume.
func TestCrewVolumeKeep(t *testing.T) {
	const other = "cmx77rl4p0047fe71d9a8"
	labels := func(crew, kind string) map[string]string {
		l := crewPersistentVolumeLabels(crew, "ops", kind, "installation-a")
		l["managed-by"] = "crewship"
		return l
	}
	volumes := []volume.Volume{{Name: "home", Labels: labels(testCrewID, crewHomeVolumeKind)}, {Name: "tools", Labels: labels(testCrewID, crewToolsVolumeKind)}, {Name: "other", Labels: labels(other, crewHomeVolumeKind)}}
	type box struct {
		name       string
		labels     map[string]string
		mounts     []string
		autoRemove bool
	}
	for _, tc := range []struct {
		name       string
		boxes      []box
		all        []string
		known      bool
		home, tool string
		fail       string // part of a path that answers with an error
	}{
		{name: "nothing keeps them", all: []string{testCrewID}, known: true},
		{name: "a stopped container of the administrator keeps both", all: []string{testCrewID}, known: true, home: "keep-home", tool: "keep-tools",
			boxes: []box{{name: "keep-home", mounts: []string{"home"}}, {name: "keep-tools", mounts: []string{"tools"}}}},
		{name: "one is not enough for both", all: []string{testCrewID}, known: true, home: "keep-home", boxes: []box{{name: "keep-home", mounts: []string{"home"}}}},
		{name: "the crew's own container does not count", all: []string{testCrewID}, known: true,
			boxes: []box{{name: "team", labels: map[string]string{crewCrewIDLabel: testCrewID}, mounts: []string{"home", "tools"}}}},
		{name: "nor a managed one", all: []string{testCrewID}, known: true, boxes: []box{{name: "x", labels: map[string]string{"managed-by": "crewship"}, mounts: []string{"home"}}}},
		{name: "nor one with a name of Crewship", all: []string{testCrewID}, known: true, boxes: []box{{name: "crewship-keep", mounts: []string{"home"}}}},
		{name: "nor one that removes itself", all: []string{testCrewID}, known: true, boxes: []box{{name: "keep", mounts: []string{"home"}, autoRemove: true}}},
		{name: "another installation", all: []string{"somebody-else"}},
		{name: "the volumes cannot be listed", fail: "/volumes"},
		{name: "the containers cannot be listed", fail: "/containers/json"},
		{name: "a container cannot be read", fail: "/keep/json", boxes: []box{{name: "keep", mounts: []string{"home"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, closeAPI := newFakeDockerProvider(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Errorf("the check must not change anything: %s %s", r.Method, r.URL.Path)
				}
				if tc.fail != "" && strings.HasSuffix(r.URL.Path, tc.fail) {
					w.WriteHeader(http.StatusInternalServerError)
					_, _ = w.Write([]byte(`{"message":"no answer"}`))
					return
				}
				switch {
				case strings.HasSuffix(r.URL.Path, "/volumes"):
					_ = json.NewEncoder(w).Encode(map[string]any{"Volumes": volumes})
				case strings.HasSuffix(r.URL.Path, "/containers/json"):
					if r.URL.Query().Get("all") != "1" {
						t.Error("stopped containers must be listed too")
					}
					items := []map[string]any{}
					for _, b := range tc.boxes {
						mounts := []map[string]any{}
						for _, m := range b.mounts {
							mounts = append(mounts, map[string]any{"Type": "volume", "Name": m})
						}
						items = append(items, map[string]any{"Id": b.name, "Names": []string{"/" + b.name}, "Labels": b.labels, "Mounts": mounts, "State": "created"})
					}
					_ = json.NewEncoder(w).Encode(items)
				case strings.HasSuffix(r.URL.Path, "/images/json"):
					_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": "1", "RepoTags": []string{"big:1"}, "Size": 900}, {"Id": "2", "RepoTags": []string{"alpine:3"}, "Size": 8},
						{"Id": "3", "RepoTags": []string{"crewship-cache:1"}, "Size": 1}, {"Id": "4", "RepoTags": []string{"<none>:<none>"}, "Size": 1}})
				default:
					id := path.Base(path.Dir(r.URL.Path))
					for _, b := range tc.boxes {
						if b.name == id {
							_ = json.NewEncoder(w).Encode(map[string]any{"Id": id, "HostConfig": map[string]any{"AutoRemove": b.autoRemove}})
						}
					}
				}
			})
			defer closeAPI()
			got, err := (&cleanupRuntime{client: p.client}).crewVolumeKeep(t.Context(), tc.all, []string{testCrewID})
			if tc.fail != "" {
				require.Error(t, err, "an incomplete answer is not an empty one")
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.known, got.Known)
			require.Equal(t, []KeptCrewVolume{{"home", testCrewID, crewHomeVolumeKind, tc.home}, {"tools", testCrewID, crewToolsVolumeKind, tc.tool}}, got.Volumes)
			if tc.home == "" || tc.tool == "" {
				require.Equal(t, "alpine:3", got.Image)
			}
		})
	}
}
