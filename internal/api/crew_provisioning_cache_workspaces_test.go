package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/client"

	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
)

// listHook runs before each inventory the engine gives.
type listHook struct {
	*fakeGCClient
	before func(call int)
	calls  int
}

func (f *listHook) ImageList(ctx context.Context, opts client.ImageListOptions) (client.ImageListResult, error) {
	f.calls++
	if f.before != nil {
		f.before(f.calls)
	}
	return f.fakeGCClient.ImageList(ctx, opts)
}

func cacheTestID(digit string) string { return "sha256:" + strings.Repeat(digit, 64) }

// twoWorkspaceCache has the instance administrator in the first workspace and,
// in workspace b, an owner who administers nothing else. Crews hold images by
// id, as a build leaves them; the names of a and b's crews are the same.
func twoWorkspaceCache(t *testing.T) (h *ProvisioningHandler, engine *listHook, call func(who, method, tag string) *httptest.ResponseRecorder) {
	t.Helper()
	engine = &listHook{fakeGCClient: &fakeGCClient{images: []image.Summary{
		{ID: cacheTestID("1"), RepoTags: []string{"crewship-cache:" + collectionOwner + "-aaaaaaaaaaa1"}, Size: 1},
		{ID: cacheTestID("2"), RepoTags: []string{"crewship-cache:" + collectionOwner + "-bbbbbbbbbbb2"}, Size: 2},
		{ID: cacheTestID("3"), RepoTags: []string{"docker.io/library/crewship-cache:" + collectionOwner + "-aaaaaaaaaaa3", "crewship-cache:" + collectionOwner + "-bbbbbbbbbbb3", "crewship-env/a:1"}, Size: 3},
		{ID: cacheTestID("4"), RepoTags: []string{"crewship-cache:" + collectionOwner + "-ddddddddddd4"}, Size: 4},
		{ID: cacheTestID("5"), RepoTags: []string{"crewship-cache:" + collectionOwner + "-aaaaaaaaaaa5"}, RepoDigests: []string{"crewship-cache@" + cacheTestID("e")}, Size: 5},
		{ID: cacheTestID("6"), RepoTags: []string{"crewship-cache:" + collectionOwner + "-bbbbbbbbbbb6"}, Size: 6},
		// Only crew b8 runs this one, and only the first tag is its own. The
		// others: unknown, the same ending from another installation and from
		// before installations had names, and the tags of b2 and b9, two crews
		// of the same workspace that run something else.
		{ID: cacheTestID("8"), RepoTags: []string{"crewship-cache:" + collectionOwner + "-bbbbbbbbbbb8", "crewship-cache:" + collectionOwner + "-ccccccccccc8", "crewship-cache:" + strings.Repeat("9", 64) + "-bbbbbbbbbbb8",
			"crewship-cache:bbbbbbbbbbb8", "crewship-cache:" + strings.Repeat("9", 64) + "-bbbbbbbbbbb2", "crewship-cache:" + collectionOwner + "-bbbbbbbbbbb9"}, Size: 8},
		// Nobody runs this one; a crew of the first workspace can go back to it.
		{ID: cacheTestID("a"), RepoTags: []string{"crewship-cache:" + collectionOwner + "-aaaaaaaaaaaa"}, Size: 10},
	}}}
	h = newCacheTestHandler(t, engine)
	h.instanceID = collectionOwner
	admin := seedTestUser(t, h.db)
	first := seedTestWorkspace(t, h.db, admin)
	mustExec(t, h.db, `INSERT INTO users(id,email) VALUES('owner-b','owner-b@example.com')`)
	mustExec(t, h.db, `INSERT INTO workspaces(id,name,slug) VALUES('ws-b','B','b')`)
	mustExec(t, h.db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-b','ws-b','owner-b','OWNER')`)
	for _, crew := range []struct{ id, workspace, slug, image, hash string }{
		{"a1", first, "secret-a", cacheTestID("1"), "aaaaaaaaaaa1"},
		{"a3", first, "secret-shared", cacheTestID("3"), "aaaaaaaaaaa3"},
		{"a5", first, "secret-digest", "crewship-cache@" + cacheTestID("e"), "aaaaaaaaaaa5"},
		{"b2", "ws-b", "own", cacheTestID("2"), "bbbbbbbbbbb2"},
		{"b3", "ws-b", "own-shared", cacheTestID("3"), "bbbbbbbbbbb3"},
		// The first workspace can still go back to b6's image.
		{"a6", first, "secret-back", cacheTestID("6"), "aaaaaaaaaaa6"},
		{"b6", "ws-b", "own-back", cacheTestID("6"), "bbbbbbbbbbb6"},
		{"b8", "ws-b", "own-many", cacheTestID("8"), "bbbbbbbbbbb8"},
		{"b9", "ws-b", "own-gone", cacheTestID("9"), "bbbbbbbbbbb9"},
		{"aa", first, "secret-old", cacheTestID("a"), "aaaaaaaaaaaa"},
	} {
		seedCrewRow(t, h.db, crew.id, crew.workspace, crew.slug, crew.slug)
		mustExec(t, h.db, `UPDATE crews SET cached_image=?,config_hash=? WHERE id=?`, crew.image, crew.hash+strings.Repeat("0", 52), crew.id)
	}
	mustExec(t, h.db, `UPDATE crews SET cached_image=? WHERE id IN ('a6','aa')`, cacheTestID("7"))
	call = func(who, method, tag string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/x", nil)
		name, query, _ := strings.Cut(tag, "?")
		req.URL.RawQuery = query
		req.SetPathValue("tag", name)
		rr := httptest.NewRecorder()
		switch who {
		case "admin":
			req = withWorkspaceUser(req, admin, first, "OWNER")
		case "admin in b":
			req = withWorkspaceUser(req, admin, "ws-b", "OWNER")
		case "member":
			req = withWorkspaceUser(req, "owner-b", "ws-b", "MEMBER")
		default:
			req = withWorkspaceUser(req, "owner-b", "ws-b", "OWNER")
		}
		if method == http.MethodGet {
			h.CacheList(rr, req)
		} else {
			h.CacheDelete(rr, req)
		}
		if !strings.HasPrefix(who, "admin") && strings.Contains(rr.Body.String(), "secret") {
			t.Errorf("%s %s names a crew of another workspace: %s", method, tag, rr.Body)
		}
		return rr
	}
	return h, engine, call
}

func TestCacheListShowsOnlyWhatTheWorkspaceUses(t *testing.T) {
	_, _, call := twoWorkspaceCache(t)
	list := func(who string) map[string]CacheImageInfo {
		var body struct{ Images []CacheImageInfo }
		rr := call(who, "GET", "")
		if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &body) != nil {
			t.Fatalf("%s: %d %s", who, rr.Code, rr.Body)
		}
		out := map[string]CacheImageInfo{}
		for _, img := range body.Images {
			out[strings.TrimPrefix(img.Tag, "crewship-cache:"+collectionOwner+"-")] = img
		}
		return out
	}
	for _, who := range []string{"owner", "member"} {
		got := list(who)
		if len(got) != 4 || !slices.Equal(got["bbbbbbbbbbb8"].ReferencedBy, []string{"own-many"}) || !slices.Equal(got["bbbbbbbbbbb2"].ReferencedBy, []string{"own"}) ||
			!slices.Equal(got["bbbbbbbbbbb3"].ReferencedBy, []string{"own-shared"}) || !slices.Equal(got["bbbbbbbbbbb6"].ReferencedBy, []string{"own-back"}) {
			t.Errorf("%s sees %+v, want the four images of its own crews under its own tags", who, got)
		}
		for tag, img := range got {
			if img.UsedByAnotherWorkspace || img.KeptForRollback {
				t.Errorf("%s is told that %s is used elsewhere", who, tag)
			}
		}
	}
	all := list("admin")
	if len(all) != 14 || !all["aaaaaaaaaaaa"].KeptForRollback || all["bbbbbbbbbbb6"].KeptForRollback || !all["bbbbbbbbbbb2"].UsedByAnotherWorkspace || len(all["bbbbbbbbbbb2"].ReferencedBy) != 0 ||
		all["ddddddddddd4"].UsedByAnotherWorkspace || all["aaaaaaaaaaa1"].UsedByAnotherWorkspace {
		t.Errorf("the instance administrator sees %+v", all)
	}
	// What is free does not depend on the workspace the administrator is in.
	free := func(list map[string]CacheImageInfo) (tags []string) {
		for tag, img := range list {
			if len(img.ReferencedBy) == 0 && !img.UsedByAnotherWorkspace && !img.KeptForRollback {
				tags = append(tags, tag)
			}
		}
		return tags
	}
	for _, who := range []string{"admin", "admin in b"} {
		if got := free(list(who)); !slices.Equal(got, []string{"ddddddddddd4"}) {
			t.Errorf("%s would clean up %v", who, got)
		}
	}
}

func TestCacheDeleteStaysInTheWorkspace(t *testing.T) {
	h, engine, call := twoWorkspaceCache(t)
	unknown := call("owner", "DELETE", "crewship-cache:"+collectionOwner+"-000000000000")
	if unknown.Code != http.StatusNotFound {
		t.Fatalf("unknown image: %d %s", unknown.Code, unknown.Body)
	}
	// Another workspace is building one of them: that must not show either.
	release, err := resourcelifecycle.Images(h.db).UseImages(t.Context(), "crewship-cache:"+collectionOwner+"-aaaaaaaaaaa1")
	if err != nil {
		t.Fatal(err)
	}
	for name, tag := range map[string]string{
		"another workspace's": "crewship-cache:" + collectionOwner + "-aaaaaaaaaaa1", "held by digest": "crewship-cache:" + collectionOwner + "-aaaaaaaaaaa5",
		"nobody's": "crewship-cache:" + collectionOwner + "-ddddddddddd4", "the other tag of a shared one": "crewship-cache:" + collectionOwner + "-aaaaaaaaaaa3",
		"an unknown tag of its own image": "crewship-cache:" + collectionOwner + "-ccccccccccc8", "the same ending from another installation": "crewship-cache:" + strings.Repeat("9", 64) + "-bbbbbbbbbbb8",
		"the same ending without an installation": "crewship-cache:bbbbbbbbbbb8", "another own crew's ending": "crewship-cache:" + strings.Repeat("9", 64) + "-bbbbbbbbbbb2",
		"another own crew's tag": "crewship-cache:" + collectionOwner + "-bbbbbbbbbbb9", "kept for a crew elsewhere": "crewship-cache:" + collectionOwner + "-aaaaaaaaaaaa",
	} {
		for _, force := range []string{"", "?force=true"} {
			if rr := call("owner", "DELETE", tag+force); rr.Code != unknown.Code || rr.Body.String() != unknown.Body.String() {
				t.Errorf("%s%s: %d %s, an unknown one: %s", name, force, rr.Code, rr.Body, unknown.Body)
			}
		}
	}
	release()
	for tag, crew := range map[string]string{"crewship-cache:" + collectionOwner + "-bbbbbbbbbbb3": "own-shared", "crewship-cache:" + collectionOwner + "-bbbbbbbbbbb6": "own-back"} {
		for _, force := range []string{"", "?force=true"} {
			rr := call("owner", "DELETE", tag+force)
			if body := rr.Body.String(); rr.Code != http.StatusConflict || !strings.Contains(body, "used by another workspace") || !strings.Contains(body, `["`+crew+`"]`) || strings.Contains(body, "force") {
				t.Errorf("shared %s%s: %d %s", tag, force, rr.Code, body)
			}
		}
	}
	if len(engine.removedImages) != 0 {
		t.Fatalf("a refused request removed %v", engine.removedImages)
	}

	// Its own image is refused once and removed with force, by the named tag.
	if rr := call("owner", "DELETE", "crewship-cache:"+collectionOwner+"-bbbbbbbbbbb2"); rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "force=true") {
		t.Errorf("own image: %d %s", rr.Code, rr.Body)
	}
	if rr := call("owner", "DELETE", "crewship-cache:"+collectionOwner+"-bbbbbbbbbbb2?force=true"); rr.Code != http.StatusOK {
		t.Errorf("own image with force: %d %s", rr.Code, rr.Body)
	}
	for _, who := range []string{"admin", "admin in b"} {
		if rr := call(who, "DELETE", "crewship-cache:"+collectionOwner+"-aaaaaaaaaaaa"); rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "go back to it") {
			t.Errorf("%s, image kept for rollback: %d %s", who, rr.Code, rr.Body)
		}
	}
	// The instance administrator removes what nobody uses, and with force what
	// another workspace uses, still without its crews' names.
	if rr := call("admin", "DELETE", "crewship-cache:"+collectionOwner+"-ddddddddddd4"); rr.Code != http.StatusOK {
		t.Errorf("unused image: %d %s", rr.Code, rr.Body)
	}
	if rr := call("admin", "DELETE", "crewship-cache:"+collectionOwner+"-bbbbbbbbbbb3"); rr.Code != http.StatusConflict || strings.Contains(rr.Body.String(), "own-shared") || !strings.Contains(rr.Body.String(), "secret-shared") {
		t.Errorf("shared image, administrator: %d %s", rr.Code, rr.Body)
	}
	if rr := call("admin", "DELETE", "crewship-cache:"+collectionOwner+"-bbbbbbbbbbb3?force=true"); rr.Code != http.StatusOK {
		t.Errorf("shared image, administrator with force: %d %s", rr.Code, rr.Body)
	}
	want := []string{"crewship-cache:" + collectionOwner + "-bbbbbbbbbbb2", cacheTestID("4"), "crewship-cache:" + collectionOwner + "-bbbbbbbbbbb3"}
	if !slices.Equal(engine.removedImages, want) {
		t.Errorf("removed %v, want %v", engine.removedImages, want)
	}
}

// Another workspace's crew takes the image while the request is under way,
// before the last inventory it decides by. Whoever wants it later waits: the
// tag stays reserved until the engine has answered.
func TestCacheDeleteSeesAnImageTakenMeanwhile(t *testing.T) {
	for _, force := range []string{"", "?force=true"} {
		h, engine, call := twoWorkspaceCache(t)
		tag := "crewship-cache:" + collectionOwner + "-bbbbbbbbbbb2"
		engine.before = func(n int) {
			if n != 2 {
				return
			}
			mustExec(t, h.db, `UPDATE crews SET cached_image=? WHERE id='a1'`, cacheTestID("2"))
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			defer cancel()
			if release, err := resourcelifecycle.Images(h.db).UseImages(ctx, tag); err == nil {
				release()
				t.Error("a build took the tag while it was being removed")
			}
		}
		rr := call("owner", "DELETE", tag+force)
		if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "used by another workspace") || len(engine.removedImages) != 0 {
			t.Errorf("force %q: %d %s removed=%v", force, rr.Code, rr.Body, engine.removedImages)
		}
	}
}

// Without a settled identity of the installation the short tags from before
// installations had names could be anybody's: a crew then vouches only for the
// tag it names itself.
func TestCacheWithoutAnIdentityShowsOnlyNamedTags(t *testing.T) {
	named, legacy := "crewship-cache:"+collectionOwner+"-bbbbbbbbbbb2", "crewship-cache:bbbbbbbbbbb8"
	for name, identity := range map[string]string{"missing": "", "blank": "  ", "short": "aaaa", "not a digest": strings.Repeat("x", 64)} {
		t.Run(name, func(t *testing.T) {
			h, engine, call := twoWorkspaceCache(t)
			h.instanceID = identity
			mustExec(t, h.db, `UPDATE crews SET cached_image=? WHERE id='b2'`, named)
			var body struct{ Images []CacheImageInfo }
			rr := call("owner", "GET", "")
			if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &body) != nil || len(body.Images) != 1 || body.Images[0].Tag != named {
				t.Errorf("owner sees %d %s, want only %s", rr.Code, rr.Body, named)
			}
			for _, tag := range []string{legacy, legacy + "?force=true", "crewship-cache:" + collectionOwner + "-bbbbbbbbbbb8?force=true"} {
				if rr := call("owner", "DELETE", tag); rr.Code != http.StatusNotFound {
					t.Errorf("%s: %d %s", tag, rr.Code, rr.Body)
				}
			}
			if len(engine.removedImages) != 0 {
				t.Errorf("a refused request removed %v", engine.removedImages)
			}
			if rr := call("owner", "DELETE", named); rr.Code != http.StatusConflict {
				t.Errorf("the named tag: %d %s", rr.Code, rr.Body)
			}
		})
	}
}
