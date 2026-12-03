package docker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/volume"

	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
)

const testCrewID = "cmx77rl4p0047fe71d9a7"

func TestCrewVolumeClassification(t *testing.T) {
	labelled := crewPersistentVolumeLabels(testCrewID, "engineering", crewHomeVolumeKind, "installation-a")
	labelled["managed-by"] = "crewship"
	for _, tc := range []struct {
		name   string
		v      volume.Volume
		want   resourcelifecycle.CrewVolume
		listed bool
	}{
		{"labelled", volume.Volume{Name: "anything", Labels: labelled},
			resourcelifecycle.CrewVolume{Name: "anything", InstanceID: "installation-a", CrewID: testCrewID, Kind: crewHomeVolumeKind, Labelled: true}, true},
		{"legacy home", volume.Volume{Name: "crewship-home-order-approvals-" + testCrewID, Labels: map[string]string{"managed-by": "crewship"}},
			resourcelifecycle.CrewVolume{Name: "crewship-home-order-approvals-" + testCrewID, CrewID: testCrewID, Kind: crewHomeVolumeKind}, true},
		{"legacy tools", volume.Volume{Name: "crewship-tools-ops-" + testCrewID, Labels: map[string]string{"managed-by": "crewship"}},
			resourcelifecycle.CrewVolume{Name: "crewship-tools-ops-" + testCrewID, CrewID: testCrewID, Kind: crewToolsVolumeKind}, true},
		{"other prefix", volume.Volume{Name: "lab-home-ops-" + testCrewID, Labels: map[string]string{"managed-by": "crewship"}}, resourcelifecycle.CrewVolume{}, false},
		{"not managed", volume.Volume{Name: "crewship-home-ops-" + testCrewID}, resourcelifecycle.CrewVolume{}, false},
		{"no slug", volume.Volume{Name: "crewship-home-" + testCrewID, Labels: map[string]string{"managed-by": "crewship"}}, resourcelifecycle.CrewVolume{}, false},
		{"short id", volume.Volume{Name: "crewship-home-ops-team", Labels: map[string]string{"managed-by": "crewship"}}, resourcelifecycle.CrewVolume{}, false},
		{"sidecar volume", volume.Volume{Name: "crewship-home-ops-" + testCrewID, Labels: map[string]string{"managed-by": "crewship", crewKindLabel: sidecarVolumeKind, crewCrewIDLabel: testCrewID}}, resourcelifecycle.CrewVolume{}, false},
		{"bind volume", volume.Volume{Name: strings.Repeat("a", 64), Labels: map[string]string{"managed-by": "crewship", crewKindLabel: noexecBindVolumeKind, crewCrewIDLabel: testCrewID}}, resourcelifecycle.CrewVolume{}, false},
		{"instance label without kind", volume.Volume{Name: "crewship-home-ops-" + testCrewID, Labels: map[string]string{"managed-by": "crewship", resourcelifecycle.InstanceLabel: "installation-a"}}, resourcelifecycle.CrewVolume{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := crewVolumeFrom(tc.v, "crewship")
			if ok != tc.listed || got != tc.want {
				t.Fatalf("got %+v %v, want %+v %v", got, ok, tc.want, tc.listed)
			}
		})
	}
}

// ListCrewVolumes marks a volume in use unless Docker lists it as dangling.
func TestListCrewVolumesFakeAPI(t *testing.T) {
	home := "crewship-home-ops-" + testCrewID
	tools := "crewship-tools-ops-" + testCrewID
	managed := map[string]string{"managed-by": "crewship"}
	p, close := newFakeDockerProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/volumes") {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			return
		}
		var filters map[string]map[string]bool
		_ = json.Unmarshal([]byte(r.URL.Query().Get("filters")), &filters)
		if !filters["label"]["managed-by=crewship"] {
			t.Errorf("unfiltered volume list %v", filters)
		}
		items := []volume.Volume{{Name: home, Labels: managed}, {Name: tools, Labels: managed}, {Name: "unrelated", Labels: managed}}
		if filters["dangling"]["true"] {
			items = []volume.Volume{{Name: tools, Labels: managed}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"Volumes": items})
	})
	defer close()
	got, err := (&cleanupRuntime{client: p.client}).ListCrewVolumes(context.Background(), "crewship")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("listed %+v", got)
	}
	for _, v := range got {
		if v.InUse != (v.Name == home) {
			t.Fatalf("%s in use = %v", v.Name, v.InUse)
		}
	}
}

// RemoveCrewVolume re-inspects, refuses a volume that changed owner or that a
// container references, and never forces.
func TestRemoveCrewVolumeFakeAPI(t *testing.T) {
	name := "crewship-home-ops-" + testCrewID
	want := resourcelifecycle.CrewVolume{Name: name, InstanceID: "installation-a", CrewID: testCrewID, Kind: crewHomeVolumeKind, Labelled: true}
	labels := crewPersistentVolumeLabels(testCrewID, "ops", crewHomeVolumeKind, "installation-a")
	labels["managed-by"] = "crewship"
	for _, tc := range []struct {
		name       string
		labels     map[string]string
		users      int
		removeCode int
		wantErr    error
		removed    bool
	}{
		{"removed", labels, 0, http.StatusNoContent, nil, true},
		{"other installation now", map[string]string{"managed-by": "crewship", crewKindLabel: crewHomeVolumeKind, crewCrewIDLabel: testCrewID, resourcelifecycle.InstanceLabel: "installation-b"}, 0, 0, errors.New("changed"), false},
		{"referenced by a stopped container", labels, 1, 0, resourcelifecycle.ErrVolumeInUse, false},
		{"daemon refuses in use", labels, 0, http.StatusConflict, resourcelifecycle.ErrVolumeInUse, false},
		{"gone", nil, 0, 0, resourcelifecycle.ErrNotFound, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			removed := false
			p, close := newFakeDockerProvider(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/volumes/"+name):
					if tc.labels == nil {
						w.WriteHeader(http.StatusNotFound)
						_, _ = w.Write([]byte(`{"message":"no such volume"}`))
						return
					}
					_ = json.NewEncoder(w).Encode(volume.Volume{Name: name, Labels: tc.labels})
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/json"):
					if !strings.Contains(r.URL.Query().Get("filters"), name) || r.URL.Query().Get("all") == "" {
						t.Errorf("container lookup not by volume across all states: %s", r.URL.RawQuery)
					}
					users := []map[string]any{}
					for i := 0; i < tc.users; i++ {
						users = append(users, map[string]any{"Id": "c", "State": "exited"})
					}
					_ = json.NewEncoder(w).Encode(users)
				case r.Method == http.MethodDelete:
					if f := r.URL.Query().Get("force"); f == "1" || f == "true" {
						t.Error("forced removal")
					}
					if tc.removeCode == http.StatusConflict {
						w.WriteHeader(http.StatusConflict)
						_, _ = w.Write([]byte(`{"message":"remove ` + name + `: volume is in use"}`))
						return
					}
					removed = true
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
				}
			})
			defer close()
			err := (&cleanupRuntime{client: p.client}).RemoveCrewVolume(context.Background(), want)
			switch {
			case tc.wantErr == nil && err != nil:
				t.Fatal(err)
			case tc.wantErr != nil && err == nil:
				t.Fatalf("removed, want %v", tc.wantErr)
			case tc.wantErr == resourcelifecycle.ErrVolumeInUse || tc.wantErr == resourcelifecycle.ErrNotFound:
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err %v, want %v", err, tc.wantErr)
				}
			}
			if removed != tc.removed {
				t.Fatalf("removed = %v, want %v", removed, tc.removed)
			}
		})
	}
}

// A legacy volume is removed by its name, and only while it still carries no
// owner labels.
func TestRemoveLegacyCrewVolumeFakeAPI(t *testing.T) {
	name := "crewship-tools-ops-" + testCrewID
	want := resourcelifecycle.CrewVolume{Name: name, CrewID: testCrewID, Kind: crewToolsVolumeKind}
	removed := false
	p, close := newFakeDockerProvider(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/volumes/"+name):
			_ = json.NewEncoder(w).Encode(volume.Volume{Name: name, Labels: map[string]string{"managed-by": "crewship"}})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/json"):
			_, _ = w.Write([]byte(`[]`))
		case r.Method == http.MethodDelete:
			removed = true
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	})
	defer close()
	if err := (&cleanupRuntime{client: p.client}).RemoveCrewVolume(context.Background(), want); err != nil || !removed {
		t.Fatalf("removed=%v err=%v", removed, err)
	}
}
