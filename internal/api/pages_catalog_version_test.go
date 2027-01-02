package api

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"reflect"
	"testing"
)

// The library filters a loaded list itself and asks the server for a long one.
// library-filter.test.ts reads the same list, so both keep the same artifacts.
func TestPageCatalogVersionMatchesTheLibrary(t *testing.T) {
	raw, err := os.ReadFile("../../components/features/artifacts-library/__tests__/version-filter-cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases struct {
		Items []struct {
			Slug, Version string
			ContentType   string `json:"content_type"`
			SharedVersion int    `json:"shared_version"`
			Private       bool
		}
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases.Items) == 0 {
		t.Fatal("no cases")
	}
	index := &pageIndex{}
	want := map[string][]string{}
	for _, item := range cases.Items {
		index.rows = append(index.rows, pageIndexRow{rec: pageRecord{Slug: item.Slug, Name: item.Slug, OwnerUserID: "u", ArtifactContentType: item.ContentType, ArtifactSharedVersion: item.SharedVersion, PrivateAudience: item.Private}})
		want[item.Version] = append(want[item.Version], item.Slug)
	}
	for _, version := range []string{"shared", "unshared", "unversioned"} {
		rows, _, err := pageCatalogRows(httptest.NewRequest("GET", "/?version="+version, nil), index, "u")
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, row := range rows {
			got = append(got, row.rec.Slug)
		}
		if !reflect.DeepEqual(got, want[version]) {
			t.Errorf("version=%s got %v want %v", version, got, want[version])
		}
	}
}
