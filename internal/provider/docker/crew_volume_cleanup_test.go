package docker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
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
	const createdAt = "2026-12-03T08:00:00Z"
	want := resourcelifecycle.CrewVolume{Name: name, CreatedAt: createdAt, InstanceID: "installation-a", CrewID: testCrewID, Kind: crewHomeVolumeKind, Labelled: true}
	labels := crewPersistentVolumeLabels(testCrewID, "ops", crewHomeVolumeKind, "installation-a")
	labels["managed-by"] = "crewship"
	for _, tc := range []struct {
		name                         string
		labels                       map[string]string
		createdAt                    string
		recreatedAfterReferenceCheck bool
		users                        int
		removeCode                   int
		wantErr                      error
		removed                      bool
	}{
		{"removed", labels, createdAt, false, 0, http.StatusNoContent, nil, true},
		{"other installation now", map[string]string{"managed-by": "crewship", crewKindLabel: crewHomeVolumeKind, crewCrewIDLabel: testCrewID, resourcelifecycle.InstanceLabel: "installation-b"}, createdAt, false, 0, 0, errors.New("changed"), false},
		{"referenced by a stopped container", labels, createdAt, false, 1, 0, resourcelifecycle.ErrVolumeInUse, false},
		{"daemon refuses in use", labels, createdAt, false, 0, http.StatusConflict, resourcelifecycle.ErrVolumeInUse, false},
		{"created time missing from inspect", labels, "", false, 0, 0, errors.New("changed"), false},
		{"recreated with the same name", labels, "2026-12-03T08:15:00Z", true, 0, 0, errors.New("changed"), false},
		{"gone", nil, "", false, 0, 0, resourcelifecycle.ErrNotFound, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var removed, checkedReferences atomic.Bool
			p, close := newFakeDockerProvider(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/volumes/"+name):
					if tc.labels == nil {
						w.WriteHeader(http.StatusNotFound)
						_, _ = w.Write([]byte(`{"message":"no such volume"}`))
						return
					}
					freshCreatedAt := tc.createdAt
					if tc.recreatedAfterReferenceCheck && !checkedReferences.Load() {
						freshCreatedAt = createdAt
					}
					_ = json.NewEncoder(w).Encode(volume.Volume{Name: name, CreatedAt: freshCreatedAt, Labels: tc.labels})
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/json"):
					checkedReferences.Store(true)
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
					removed.Store(true)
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
			if got := removed.Load(); got != tc.removed {
				t.Fatalf("removed = %v, want %v", got, tc.removed)
			}
		})
	}
}

// The runtime rejects unverified volumes even if a caller requests removal.
func TestRemoveUnverifiedCrewVolumeFakeAPI(t *testing.T) {
	name := "crewship-tools-ops-" + testCrewID
	p, close := newFakeDockerProvider(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
	})
	defer close()
	for _, want := range []resourcelifecycle.CrewVolume{
		{Name: name, CreatedAt: "2026-12-03T08:00:00Z", CrewID: testCrewID, Kind: crewToolsVolumeKind},
		{Name: name, InstanceID: "installation-a", CrewID: testCrewID, Kind: crewToolsVolumeKind, Labelled: true},
	} {
		if err := (&cleanupRuntime{client: p.client}).RemoveCrewVolume(context.Background(), want); err == nil {
			t.Fatalf("removed volume without verified identity: %+v", want)
		}
	}
}
