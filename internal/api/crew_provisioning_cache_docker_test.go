//go:build integration

package api

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/client"
)

// The rules of the image list against a real engine. It needs no base image
// and starts no container: four tiny images are imported under the namespace
// of an installation that exists only here, and removed again at the end.
func TestCacheImagesOfTwoWorkspacesRealDocker(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	docker, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = docker.Close() })
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	installation := hex.EncodeToString(raw)
	hash := func(digit string) string { return strings.Repeat(digit, 64) }
	tag := func(digit string) string { return "crewship-cache:" + installation + "-" + hash(digit)[:12] }
	var made []string
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 30*time.Second)
		defer stop()
		for _, ref := range made {
			_, _ = docker.ImageRemove(cleanup, ref, client.ImageRemoveOptions{})
		}
	})
	build := func(digit string) string {
		t.Helper()
		var layer bytes.Buffer
		w := tar.NewWriter(&layer)
		content := []byte(installation + digit)
		if err := w.WriteHeader(&tar.Header{Name: "origin", Mode: 0o644, Size: int64(len(content))}); err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write(content)
		_ = w.Close()
		out, err := docker.ImageImport(ctx, client.ImageImportSource{Source: &layer, SourceName: "-"}, tag(digit), client.ImageImportOptions{})
		if err != nil {
			t.Fatal(err)
		}
		made = append(made, tag(digit))
		_, err = io.Copy(io.Discard, out)
		_ = out.Close()
		if err != nil {
			t.Fatal(err)
		}
		got, err := docker.ImageInspect(ctx, tag(digit))
		if err != nil {
			t.Fatal(err)
		}
		return got.ID
	}
	own, theirs, shared := build("1"), build("2"), build("3")
	build("4") // nobody's
	stray := "crewship-cache:" + installation + "-" + hash("5")[:12]
	made = append(made, stray)
	if _, err := docker.ImageTag(ctx, client.ImageTagOptions{Source: own, Target: stray}); err != nil {
		t.Fatal(err)
	}

	h := newCacheTestHandler(t, docker)
	h.instanceID = installation
	admin := seedTestUser(t, h.db)
	first := seedTestWorkspace(t, h.db, admin)
	mustExec(t, h.db, `INSERT INTO users(id,email) VALUES('owner-b','owner-b@example.com')`)
	mustExec(t, h.db, `INSERT INTO workspaces(id,name,slug) VALUES('ws-b','B','b')`)
	mustExec(t, h.db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-b','ws-b','owner-b','OWNER')`)
	for _, crew := range []struct{ id, workspace, image, hash string }{
		{"own", "ws-b", own, hash("1")}, {"theirs", first, theirs, hash("2")}, {"shared-b", "ws-b", shared, hash("3")}, {"shared-a", first, shared, hash("3")},
	} {
		seedCrewRow(t, h.db, crew.id, crew.workspace, crew.id, crew.id)
		mustExec(t, h.db, `UPDATE crews SET cached_image=?,config_hash=? WHERE id=?`, crew.image, crew.hash, crew.id)
	}
	call := func(user, workspace, method, tag, query string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/x?"+query, nil)
		req.SetPathValue("tag", tag)
		rr := httptest.NewRecorder()
		handle := h.CacheList
		if method == http.MethodDelete {
			handle = h.CacheDelete
		}
		handle(rr, withWorkspaceUser(req, user, workspace, "OWNER"))
		return rr
	}
	list := func(user, workspace string) (tags []string) {
		t.Helper()
		var body struct{ Images []CacheImageInfo }
		rr := call(user, workspace, "GET", "", "")
		if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &body) != nil {
			t.Fatalf("list: %d %s", rr.Code, rr.Body)
		}
		for _, img := range body.Images {
			// Other images of this engine are not the test's business.
			if strings.Contains(img.Tag, installation) {
				tags = append(tags, img.Tag)
			}
		}
		slices.Sort(tags)
		return tags
	}
	if got := list("owner-b", "ws-b"); !slices.Equal(got, []string{tag("1"), tag("3")}) {
		t.Errorf("the workspace sees %v", got)
	}
	if got := list(admin, first); len(got) != 5 {
		t.Errorf("the instance administrator sees %v", got)
	}
	for _, step := range []struct {
		what, user, workspace, tag, query string
		code                              int
		gone                              bool
	}{
		{"another workspace's image", "owner-b", "ws-b", tag("2"), "force=true", 404, false},
		{"an image nobody uses", "owner-b", "ws-b", tag("4"), "force=true", 404, false},
		{"an unknown tag of the own image", "owner-b", "ws-b", stray, "force=true", 404, false},
		{"a shared image", "owner-b", "ws-b", tag("3"), "force=true", 409, false},
		{"the own image", "owner-b", "ws-b", tag("1"), "", 409, false},
		{"the own image, forced", "owner-b", "ws-b", tag("1"), "force=true", 200, true},
		{"an image nobody uses, by the instance administrator", admin, first, tag("4"), "", 200, true},
	} {
		rr := call(step.user, step.workspace, "DELETE", step.tag, step.query)
		_, err := docker.ImageInspect(ctx, step.tag)
		if rr.Code != step.code || (err != nil) != step.gone {
			t.Errorf("%s: %d %s; still there: %t", step.what, rr.Code, rr.Body, err == nil)
		}
	}
	// Force took the name, not the image under its other name.
	if got, err := docker.ImageInspect(ctx, stray); err != nil || got.ID != own {
		t.Errorf("the other tag of the image: %v %v", got.ID, err)
	}
}
