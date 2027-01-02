package api

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/mooring"
)

// craftFillField gives one field, at any depth, a value other than its zero.
func craftFillField(t *testing.T, name string, v reflect.Value) {
	t.Helper()
	switch v.Kind() {
	case reflect.String:
		v.SetString("changed")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int64, reflect.Int:
		v.SetInt(7)
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
	default:
		t.Fatalf("%s: teach this test about %s", name, v.Kind())
	}
}

// Every field of the metadata counts, one added later too: the test walks the
// structs instead of naming the fields.
func TestCraftReadTagNamesEverythingTheAnswerHolds(t *testing.T) {
	scope := mooring.EditLeaseScope{WorkspaceID: "w", ArtifactID: "p"}
	content := []byte("PK document")
	seen := map[string]string{}
	add := func(name, kind string, scope mooring.EditLeaseScope, binary bool, metadata any, content []byte) {
		t.Helper()
		tag, err := craftReadTag(kind, scope, binary, metadata, content)
		if err != nil || len(tag) != 66 {
			t.Fatalf("%s: %q %v", name, tag, err)
		}
		if other, ok := seen[tag]; ok {
			t.Errorf("%s has the tag of %s", name, other)
		}
		seen[tag] = name
	}
	document := craftNativeDocumentMetadata{}
	add("document", craftReadDocument, scope, false, document, content)
	again, _ := craftReadTag(craftReadDocument, scope, false, craftNativeDocumentMetadata{}, []byte("PK document"))
	if seen[again] != "document" {
		t.Fatal("the same answer has another tag")
	}
	add("another workspace", craftReadDocument, mooring.EditLeaseScope{WorkspaceID: "w2", ArtifactID: "p"}, false, document, content)
	add("another page", craftReadDocument, mooring.EditLeaseScope{WorkspaceID: "w", ArtifactID: "p2"}, false, document, content)
	add("another kind of read", craftReadPreview, scope, false, document, content)
	add("the binary form", craftReadDocument, scope, true, document, content)
	add("another content", craftReadDocument, scope, false, document, []byte("PK documenT"))
	var walk func(prefix string, v reflect.Value, whole func() any)
	walk = func(prefix string, v reflect.Value, whole func() any) {
		for i := range v.NumField() {
			name, field := prefix+"."+v.Type().Field(i).Name, v.Field(i)
			if field.Kind() == reflect.Struct {
				walk(name, field, whole)
				continue
			}
			was := reflect.ValueOf(field.Interface())
			craftFillField(t, name, field)
			add(name, prefix, scope, false, whole(), content)
			field.Set(was)
		}
	}
	var d craftNativeDocumentMetadata
	walk("document", reflect.ValueOf(&d).Elem(), func() any { return d })
	var p craftNativePreviewMetadata
	walk("preview", reflect.ValueOf(&p).Elem(), func() any { return p })
	if len(seen) < 20 {
		t.Fatalf("only %d answers compared", len(seen))
	}
}

func craftHeldRead(d *craftNativeDocumentsHTTP, ctx context.Context, token, tag string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, "/api/v1/pages/native-page/craft/document", nil).WithContext(ctx)
	r.SetPathValue("slug", "native-page")
	r.Header.Set("X-Craft-Session", token)
	if tag != "" {
		r.Header.Set("If-None-Match", tag)
	}
	w := httptest.NewRecorder()
	d.readSnapshot(w, r)
	return w
}

func craftHeldPreview(d *craftNativeDocumentsHTTP, ctx context.Context, tag string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, "/api/v1/pages/native-page/craft/preview", nil).WithContext(ctx)
	r.SetPathValue("slug", "native-page")
	if tag != "" {
		r.Header.Set("If-None-Match", tag)
	}
	w := httptest.NewRecorder()
	d.preview(w, r)
	return w
}

// craftWholeAnswer is a 200 with content and a tag; craftConfirmed a 304 without.
func craftWholeAnswer(t *testing.T, what string, w *httptest.ResponseRecorder) string {
	t.Helper()
	tag := w.Header().Get("ETag")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"bytes"`) || tag == "" || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Vary") != "Accept" {
		t.Fatalf("%s: %d, tag %q, headers %v: %.200s", what, w.Code, tag, w.Header(), w.Body)
	}
	return tag
}

func craftConfirmed(t *testing.T, what string, w *httptest.ResponseRecorder, tag string) {
	t.Helper()
	if w.Code != http.StatusNotModified || w.Body.Len() != 0 || w.Header().Get("ETag") != tag || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Vary") != "Accept" {
		t.Fatalf("%s: %d, %d bytes, headers %v", what, w.Code, w.Body.Len(), w.Header())
	}
}

func craftRefused(t *testing.T, what string, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Code < 400 || w.Header().Get("ETag") != "" || strings.Contains(w.Body.String(), `"bytes"`) {
		t.Fatalf("%s: %d, headers %v: %.200s", what, w.Code, w.Header(), w.Body)
	}
}

func TestCraftDocumentReadConfirmsOnlyWhatIsShown(t *testing.T) {
	s := craftNativeSharedOnlyFixture(t)
	editor := craftNativeVersionsUser(t, s.f, "held-editor", "Editor", true, "write")
	token, _ := craftNativeIssued(t, s.h, editor)
	tag := craftWholeAnswer(t, "first read", craftHeldRead(s.d, editor, token, ""))
	craftConfirmed(t, "nothing changed", craftHeldRead(s.d, editor, token, tag), tag)
	for _, wrong := range []string{"*", `"x"`, "garbage", `""`, `"` + strings.Repeat("0", 64) + `"`, tag[:20], strings.ToUpper(tag)} {
		if got := craftWholeAnswer(t, "tag "+wrong, craftHeldRead(s.d, editor, token, wrong)); got != tag {
			t.Fatalf("tag %s: another answer %s", wrong, got)
		}
	}
	// The preview of the same page never takes the document's tag.
	if w := craftHeldPreview(s.d, editor, tag); w.Code == http.StatusNotModified {
		t.Fatal("a document tag confirmed the preview")
	}
	profile := s.d.applications["wordcraft"]
	moved := profile
	moved.EditorURL = "https://editor.example" + profile.EditorURL
	s.d.applications["wordcraft"] = moved
	next := craftWholeAnswer(t, "the editor moved", craftHeldRead(s.d, editor, token, tag))
	if next == tag {
		t.Fatal("other metadata has the same tag")
	}
	s.d.applications["wordcraft"] = profile
	mustExec(t, s.f.db, `UPDATE page_grants SET level='read' WHERE page_id='native-page' AND subject_id='held-editor'`)
	craftRefused(t, "after losing Edit", craftHeldRead(s.d, editor, token, tag))
	mustExec(t, s.f.db, `DELETE FROM workspace_members WHERE user_id='held-editor'`)
	craftRefused(t, "after leaving the workspace", craftHeldRead(s.d, editor, token, tag))
	craftRefused(t, "without a session", craftHeldRead(s.d, editor, strings.Repeat("0", 64), tag))
}

func TestCraftPreviewConfirmsOnlyWhatIsShown(t *testing.T) {
	f, _, d, _, _, _, _ := craftNativeDocumentsFixture(t)
	reader := craftNativePreviewPeer(t, f, "read")
	store := artifacts.NewVersionStore(f.db, artifacts.VersionOptions{Enabled: true, ContentType: "wordcraft"})
	k := artifacts.VersionKey{WorkspaceID: f.wsID, PageID: "native-page"}
	allow := func(context.Context, *sql.Tx) (string, error) { return "fixture-owner", nil }
	if err := store.Share(t.Context(), k, 1, 1, allow); err != nil {
		t.Fatal(err)
	}
	tag := craftWholeAnswer(t, "first preview", craftHeldPreview(d, reader, ""))
	craftConfirmed(t, "nothing changed", craftHeldPreview(d, reader, tag), tag)
	// A version saved but not shared is nothing this reader would get.
	if _, err := store.Apply(t.Context(), k, artifacts.VersionRequest{BaseVersion: 1, EntryPoint: "document.json", Files: map[string]artifacts.VersionFile{"document.json": {Content: []byte(`{"v":2}`), MediaType: "application/json"}}}, allow); err != nil {
		t.Fatal(err)
	}
	craftConfirmed(t, "an unshared version", craftHeldPreview(d, reader, tag), tag)
	craftWholeAnswer(t, "an invalid tag", craftHeldPreview(d, reader, `"no"`))
	if err := store.Share(t.Context(), k, 2, 2, allow); err != nil {
		t.Fatal(err)
	}
	next := craftWholeAnswer(t, "another shared version", craftHeldPreview(d, reader, tag))
	if next == tag {
		t.Fatal("another version has the same tag")
	}
	// The grant goes between the proof and the read: the read decides.
	craftNativePreviewAfterProof = func() { mustExec(t, f.db, `DELETE FROM page_grants WHERE page_id='native-page'`) }
	t.Cleanup(func() { craftNativePreviewAfterProof = nil })
	craftRefused(t, "revoked during the read", craftHeldPreview(d, reader, next))
	craftNativePreviewAfterProof = nil
	craftRefused(t, "revoked before the read", craftHeldPreview(d, reader, next))
}

// A confirmation is a read: it is audited like one, and without its audit row
// nothing is confirmed.
func TestCraftReadConfirmationIsAudited(t *testing.T) {
	s := craftNativeSharedOnlyFixture(t)
	admin := craftNativeVersionsMember(t, s.f, "held-admin", "Admin", "ADMIN", "")
	mustExec(t, s.f.db, `UPDATE pages SET private_audience=1 WHERE id='native-page'`)
	token, _ := craftNativeIssued(t, s.h, admin)
	audits := func() (n int) {
		t.Helper()
		if err := s.f.db.QueryRow(`SELECT count(*) FROM audit_logs WHERE user_id='held-admin'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for _, read := range []struct {
		name string
		ask  func(tag string) *httptest.ResponseRecorder
	}{
		{"document", func(tag string) *httptest.ResponseRecorder { return craftHeldRead(s.d, admin, token, tag) }},
		{"preview", func(tag string) *httptest.ResponseRecorder { return craftHeldPreview(s.d, admin, tag) }},
	} {
		t.Run(read.name, func(t *testing.T) {
			tag := craftWholeAnswer(t, "first", read.ask(""))
			before := audits()
			craftConfirmed(t, "same", read.ask(tag), tag)
			if n := audits(); n != before+1 {
				t.Fatalf("audit rows %d -> %d", before, n)
			}
			mustExec(t, s.f.db, rbacDenyAudit)
			defer mustExec(t, s.f.db, `DROP TRIGGER rbac_deny_admin_read_audit`)
			w := read.ask(tag)
			craftRefused(t, "without an audit row", w)
			if w.Code < 500 {
				t.Fatalf("without an audit row: %d", w.Code)
			}
		})
	}
}
