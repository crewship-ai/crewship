package main

import (
	"slices"
	"testing"
)

func TestNetworkRequestMutationOpenAPIContracts(t *testing.T) {
	doc := loadNullableOAS30(t)
	const feedbackPath = "/api/v1/chats/{chatId}/network-requests/{request}/feedback"
	const approvePath = "/api/v1/crews/{crewId}/network-requests/{request}/approve"
	for _, path := range []string{feedbackPath, approvePath} {
		t.Run(path, func(t *testing.T) {
			op := doc.Paths.Value(path).Post
			query := op.Parameters.GetByInAndName("query", "workspace_id")
			header := op.Parameters.GetByInAndName("header", "X-Workspace-ID")
			if query == nil || query.Required || header == nil || header.Required {
				t.Fatal("workspace selection must accept either the query parameter or the header")
			}
			if op.Responses.Value("400") == nil {
				t.Fatal("missing response for an absent workspace selector")
			}
		})
	}

	result := doc.Paths.Value(approvePath).Post.Responses.Value("200").Value.Content["application/json"].Schema.Value
	if len(result.AllOf) != 2 || result.AllOf[0].Ref != "#/components/schemas/RemainingCrewUpdatedV1" {
		t.Fatal("approval must return an updated crew with optional advisories")
	}
	advisories := result.AllOf[1].Value
	if advisories.Properties["warnings"] == nil {
		t.Fatal("missing warnings property")
	}
	checkNullableData(t, advisories, `{}`, true)
	checkNullableData(t, advisories, `{"warnings":["advisory"]}`, true)
	checkNullableData(t, advisories, `{"warnings":[123]}`, false)
}

func TestCrewHomeFoldersOpenAPIStatuses(t *testing.T) {
	doc := loadNullableOAS30(t)
	responses := doc.Paths.Value("/api/v1/crews/{crewId}/home-folders").Get.Responses
	var got []string
	for status := range responses.Map() {
		got = append(got, status)
	}
	slices.Sort(got)
	want := []string{"200", "400", "401", "403", "404", "500", "503"}
	if !slices.Equal(got, want) {
		t.Fatalf("Home folder statuses = %v, want %v", got, want)
	}
}
