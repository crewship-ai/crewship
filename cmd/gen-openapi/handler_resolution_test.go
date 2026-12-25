package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// TestRouteDiscoveryScansEveryRegistrarFile is the #1953 guard: which files the
// generator reads must be decided by what registers routes, not by what
// somebody named a file.
//
// Route discovery used to be `filepath.Glob(routerDir, "router_*.go")`, so a
// registrar under any other name contributed nothing to the spec — silently,
// with no error and no missing-route symptom when its routes were reads or
// lived under an excluded prefix. internal/api/pages_internal.go is exactly
// such a file (PUT /api/v1/internal/pages/{page}/data), and it is why this test
// exists rather than a one-name widening of the glob.
//
// The detector below shares no code with routeSourceFiles: it is a plain
// literal-registration match over every non-test file in the package, so a
// registration shape routeRegistrationCall stops recognising shows up here as
// a missed file instead of as silence.
//
// RED before #1953: pages_internal.go is reported missing.
func TestRouteDiscoveryScansEveryRegistrarFile(t *testing.T) {
	reset := func(dir string) {
		routerDir = dir
		cachedSourceFiles, cachedSources, cachedPackageSrc = nil, map[string]string{}, ""
	}
	t.Cleanup(func() { reset("internal/api") })
	reset(filepath.Join("..", "..", "internal", "api"))

	scannedFiles, err := routeSourceFiles()
	if err != nil {
		t.Fatalf("routeSourceFiles: %v", err)
	}
	scanned := map[string]bool{}
	for _, f := range scannedFiles {
		scanned[filepath.Base(f)] = true
	}

	literalRegistration := regexp.MustCompile(`\.(?:mux\.Handle|mux\.HandleFunc)\("[A-Z]+ /|\.authed(?:Mut|SelfMut|Admin)\("[A-Z]+"`)
	all, err := filepath.Glob(filepath.Join(routerDir, "*.go"))
	if err != nil {
		t.Fatalf("glob package files: %v", err)
	}
	if len(all) == 0 {
		t.Fatal("no .go files found — every assertion below would be vacuous")
	}

	var missed []string
	registrars := 0
	for _, f := range all {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		if !literalRegistration.Match(data) {
			continue
		}
		registrars++
		if !scanned[filepath.Base(f)] {
			missed = append(missed, "  "+filepath.Base(f))
		}
	}
	if registrars == 0 {
		t.Fatal("no route-registering files found — literalRegistration has stopped matching, which would make this test pass vacuously")
	}
	if len(missed) > 0 {
		t.Fatalf(`%d of %d route-registering files were not scanned by the generator:
%s

Their routes never reach openapi.gen.json, and nothing else reports it. Widen
routeRegistrationCall to recognise the registration shape they use; do not
rename the files.`, len(missed), registrars, strings.Join(missed, "\n"))
	}
}

// specOperations is the shape every assertion in this file reads: the
// parameters the published spec attaches to an operation.
type specOperations map[string]map[string]struct {
	Parameters []struct {
		Name     string `json:"name"`
		In       string `json:"in"`
		Required bool   `json:"required"`
	} `json:"parameters"`
	Responses map[string]json.RawMessage `json:"responses"`
}

func loadSpecOperations(t *testing.T) specOperations {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "internal", "api", "openapi.gen.json"))
	if err != nil {
		t.Fatalf("read generated spec: %v", err)
	}
	var spec struct {
		Paths specOperations `json:"paths"`
	}
	if err := json.Unmarshal(data, &spec); err != nil {
		t.Fatalf("parse generated spec: %v", err)
	}
	if len(spec.Paths) == 0 {
		t.Fatal("generated spec has no operations — every assertion below would be vacuous")
	}
	return spec.Paths
}

func specQueryParams(t *testing.T, ops specOperations, method, path string) []string {
	t.Helper()
	op, ok := ops[path][strings.ToLower(method)]
	if !ok {
		t.Fatalf("%s %s missing from the generated spec", method, path)
	}
	var names []string
	for _, p := range op.Parameters {
		if p.In == "query" {
			names = append(names, p.Name)
		}
	}
	sort.Strings(names)
	return names
}

// handlersThatReadNoQueryString are the five operations whose registration
// shape the generator could not resolve to a concrete handler:
//
//   - GET /api/health — an inline closure taking `_ *http.Request`
//   - GET /api/v1/auth/google/status — likewise
//   - GET /api/v1/system/version — a closure delegating to SystemHandler.Version
//   - GET /api/v1/admin/keeper/health — NewAdminKeeperHealthHandler(...).Get
//   - POST /api/v1/chats/{chatId}/steer — r.steerHandler.Steer
//
// Each read nothing off the query string, and each documented 95 query
// parameters: the union of every query parameter in internal/api, because an
// unresolved registration fell back to matching every same-named function in
// the package — _test.go helpers included — and merging their reads.
//
// GET /openapi.json is served so a client, usually an agent, can drive the API
// from it. An operation advertising 95 parameters it does not accept is worse
// than an undocumented one: it invites the caller to send nonsense and tells it
// nothing about what is real.
// The `statuses` column keeps the fix falsifiable in both directions: zero
// query parameters alone would also be satisfied by resolving these
// registrations to nothing at all. Each listed status is one only the real
// handler body produces — CrewFileDelete's neighbours cannot supply
// SteerHandler.Steer's 503, and AdminKeeperHealthHandler.Get's 400 comes from
// its own writeProblem, not from authedAdmin.
var handlersThatReadNoQueryString = []struct {
	method, path string
	statuses     []string
}{
	{"GET", "/api/health", []string{"200"}},
	{"GET", "/api/v1/auth/google/status", []string{"200"}},
	{"GET", "/api/v1/system/version", []string{"200", "401"}},
	{"GET", "/api/v1/admin/keeper/health", []string{"200", "400", "401", "403"}},
	{"POST", "/api/v1/chats/{chatId}/steer", []string{"202", "404", "500", "503"}},
}

// unionOnlyStatuses are statuses none of the five handlers above can produce.
// Every one of them was documented on all five before the fix, because the
// merge pulled in every status branch in internal/api along with every query
// parameter.
var unionOnlyStatuses = []string{"201", "204", "409", "429", "501", "502"}

func TestGeneratedSpecDocumentsNoQueryParametersForHandlersThatReadNone(t *testing.T) {
	ops := loadSpecOperations(t)
	for _, want := range handlersThatReadNoQueryString {
		got := specQueryParams(t, ops, want.method, want.path)
		if len(got) > 0 {
			shown := got
			if len(shown) > 12 {
				shown = append(append([]string{}, shown[:12]...), "…")
			}
			t.Errorf("%s %s documents %d query parameters, want 0 — the handler reads none: %s",
				want.method, want.path, len(got), strings.Join(shown, ", "))
		}

		op := ops[want.path][strings.ToLower(want.method)]
		for _, status := range want.statuses {
			if _, ok := op.Responses[status]; !ok {
				t.Errorf("%s %s does not document %s — its registration resolved to no handler at all, "+
					"which is quiet but not correct", want.method, want.path, status)
			}
		}
		for _, status := range unionOnlyStatuses {
			if _, ok := op.Responses[status]; ok {
				t.Errorf("%s %s documents %s, which its handler never answers — the merge is still on",
					want.method, want.path, status)
			}
		}
	}
}

// The companion property, and the guard against "fixing" this by amputation:
// an unresolved registration must stop contributing parameters without taking
// the genuine ones with it. Each entry below is read straight off the inbound
// request by a handler the generator resolves, one per registration shape in
// use. #1819's first attempt would have stripped them.
func TestGeneratedSpecKeepsParametersHandlersActuallyRead(t *testing.T) {
	ops := loadSpecOperations(t)
	mustKeep := []struct {
		method, path string
		params       []string
	}{
		// r.authedAdmin("GET", path, audit.List), plus an // openapi: annotation.
		{"GET", "/api/v1/audit", []string{"action", "date_from", "entity_type", "limit", "page", "search"}},
		// authed(wsCtx(http.HandlerFunc(h.List))) — journal Count reads these
		// off an r.Clone-derived request, so it is the first to disappear if
		// the inference is narrowed too far.
		{"GET", "/api/v1/journal/count", []string{"cursor", "limit"}},
		{"GET", "/api/v1/issues", []string{"assignee_id", "crew_id", "limit", "status"}},
		// r.authedMut("DELETE", path, role, h.CrewFileDelete).
		{"DELETE", "/api/v1/crews/{crewId}/files/delete", []string{"path"}},
		// An // openapi: annotated route keeps its declared parameters.
		{"GET", "/api/v1/skills", []string{"category", "installed", "source"}},
	}
	for _, want := range mustKeep {
		got := specQueryParams(t, ops, want.method, want.path)
		have := map[string]bool{}
		for _, name := range got {
			have[name] = true
		}
		for _, name := range want.params {
			if !have[name] {
				t.Errorf("%s %s lost query parameter %q (has %v)", want.method, want.path, name, got)
			}
		}
	}
}

// An `// openapi:` annotation documents the route directly below it, not the
// next few. The lookup used to scan a 400-byte window, so the annotation on
// /api/v1/audit also applied to the three admin routes registered under it and
// the one on /api/v1/skills to the two under that — handlers that read no
// query string at all published, respectively, the audit log's ten filters and
// the skill catalogue's eight.
func TestGeneratedSpecDoesNotBleedAnnotationsOntoNeighbouringRoutes(t *testing.T) {
	ops := loadSpecOperations(t)
	for _, op := range []struct{ method, path string }{
		{"GET", "/api/v1/admin/stats"},
		{"GET", "/api/v1/admin/users"},
		{"GET", "/api/v1/admin/workspaces"},
		{"GET", "/api/v1/skills/{skillId}"},
		{"POST", "/api/v1/workspaces/{workspaceId}/skills/import"},
	} {
		if got := specQueryParams(t, ops, op.method, op.path); len(got) > 0 {
			t.Errorf("%s %s documents %v — its handler reads no query string; these come from the "+
				"annotation on the route above it", op.method, op.path, got)
		}
	}
}

// requiredQueryParametersInSpec is the exact set the requiredness inference
// fires on, pinned deliberately.
//
// Every entry was read against its handler and answers 4xx when the parameter
// is absent — for example ProxyHandler.CrewFileDelete
// (internal/api/proxy_files.go), whose 400 TestCrewFileDelete_MissingPathParam_400
// already pins. The rule is narrow by construction (requiredQueryParams) and
// the other ~150 query parameters stay optional, some of them wrongly: under-
// claiming leaves a client where it already was, over-claiming tells it a
// request will fail when it will succeed.
//
// Pinning the whole set rather than one example is the point: it means the
// inference cannot quietly start marking parameters required. If this test
// fails after a handler change, check the new entry against its handler before
// updating the list.
// Six entries joined the list in #1844's PR. Four came from widening the read
// pattern to look through an emptiness-preserving wrapper
// (emptinessPreservingWrappers), two from the `!` annotation, which is the
// escape hatch for a handler whose emptiness check lives somewhere the scan
// cannot follow. Each names the test that already pins its 4xx:
//
//	DELETE /api/v1/feedback ?message_id, ?signal   TestFeedbackDelete_Guards/missing_params_400
//	GET /api/v1/integrations/composio/tools ?toolkit  TestComposio_ListTools_RequiresToolkit
//	GET /api/v1/models ?provider                   TestModelsList_BadRequest/missing_provider
//	GET /api/v1/metrics/timeseries ?metric   (`!`) TestMetricsTimeseries_ParamValidation/missing_metric
//	GET /api/v1/auth/pair/poll ?code         (`!`) TestCovCLIPairPoll_AbsentCode400
//
// GET /api/v1/feedback is the control and is deliberately NOT here: it reads
// the same two trimmed parameters as the DELETE fifty lines above it, joined by
// && instead of ||, so either alone satisfies it and neither is required.
var requiredQueryParametersInSpec = []string{
	// Both Dashboard data reads reject an omitted code version before loading data.
	// Pinned by TestDashboardDataReadsRequireSelectedCodeVersion.
	"GET /api/v1/pages/{slug}/artifact/data ?version",
	"GET /api/v1/pages/{slug}/artifact/data/{collection} ?version",
	// Pinned by TestArtifactEntryPhotosFromCrewToShow.
	"GET /api/v1/pages/{slug}/artifact/data/{collection}/{document}/photos/{sha256} ?version",
	// Pinned by TestArtifactEntryPhotoFromADevice.
	"DELETE /api/v1/pages/{slug}/artifact/data/{collection}/{document}/photos/{sha256} ?row_version",
	"GET /api/v1/pages/{slug}/artifact/drawing ?path",
	// Pinned by TestArtifactDataRowIsDeletedForGood.
	"DELETE /api/v1/pages/{slug}/artifact/data/{collection}/{document} ?version",
	"DELETE /api/v1/pages/{slug}/artifact/data/{collection}/{document} ?if_version",
	// Pinned by TestArtifactContentAccessIsTheOwners.
	"DELETE /api/v1/pages/{slug}/artifact/content-access ?agent_id",
	// Pinned by TestDashboardProducerRunAuthority (dataCodeVersion guard).
	"GET /api/v1/pages/{slug}/artifact/data-runs ?version",
	// Both Slides reads delegate their exact pin guard to serveArtifactSlides.
	// Pinned by TestArtifactSlidesSelectedProjectionAndPDF.
	"GET /api/v1/pages/{slug}/artifact/slides ?version",
	"GET /api/v1/pages/{slug}/artifact/export.pdf ?version",
	"DELETE /api/v1/admin/backups ?path",
	"DELETE /api/v1/crews/{crewId}/files/delete ?path",
	"DELETE /api/v1/feedback ?message_id",
	"DELETE /api/v1/feedback ?signal",
	"DELETE /api/v1/notification-templates ?category",
	// DELETE /api/v1/pages/{slug}/grants ?subject is deliberately NOT here
	// since #2533: the workspace subject (`subject_type=workspace`) has no
	// subject of its own, so the parameter is required for three subject
	// kinds and absent for the fourth, and the spec cannot say that. A
	// revoke naming nobody for a user, crew or agent still answers 400
	// rather than reporting success while withdrawing nothing — pinned by
	// TestPageGrants_RevokeWithoutASubjectIs400.
	// Verified against PageHandler.SubjectAccess (internal/api/pages_access.go):

	// the subject is the question, and a request without one is 400. Pinned by

	// TestPageSubjectAccess_AnswersAdminsAboutAnyoneAndMembersAboutThemselves.

	"GET /api/v1/pages/access ?subject",
	"GET /api/v1/admin/backups/download ?path",
	"GET /api/v1/admin/backups/inspect ?path",
	"GET /api/v1/admin/backups/verify ?path",
	"GET /api/v1/agents/{agentId}/files/download ?path",
	"GET /api/v1/auth/pair/poll ?code",
	"GET /api/v1/crews/{crewId}/files/download ?path",
	"GET /api/v1/integrations/composio/tools ?toolkit",
	"GET /api/v1/memory/versions ?path",
	"GET /api/v1/memory/versions/{sha} ?path",
	"GET /api/v1/metrics/timeseries ?metric",
	"GET /api/v1/models ?provider",
	"GET /api/v1/oauth/callback ?code",
	"GET /api/v1/oauth/callback ?state",
	// Verified against gridcraftHTTP.commits (internal/api/gridcraft_live.go):
	// a feed request without since is 400. Pinned by
	// TestGridCraftCommitsFeedUnderReadAccess.
	"GET /api/v1/pages/{slug}/workbook/commits ?since",
	// Mooring's authenticated upgrade refuses a missing original connection_ref.
	"GET /api/v1/pages/{slug}/mooring/ws ?connection_ref",
	// Document export refuses a missing, empty or repeated format before engine dispatch.
	"GET /api/v1/pages/{slug}/document/export ?format",
	// Craft agent access refuses a missing chat_id with 400. Pinned by
	// TestChatRunSheetScenarioWhoMayChangeTheSheet's access calls.
	"GET /api/v1/pages/{slug}/craft/agent-access ?chat_id",
	"GET /api/v1/pages/{slug}/craft/document/undo ?operation_id",
	"GET /api/v1/skills/proposed ?crew_id",
	// pipeline-schedules/preview used to list ?cron_expr here (B9, #2362). It takes
	// cron_expr OR phrase since ODCH-RT-15, so neither is required on its own.
	"GET /api/v1/workspaces/{workspaceId}/pipelines/{slug}/diff ?from",
	"GET /api/v1/workspaces/{workspaceId}/pipelines/{slug}/diff ?to",
	"PUT /api/v1/agents/{agentId}/files/save ?path",
	"PUT /api/v1/crews/{crewId}/files/save ?path",
}

func TestGeneratedSpecMarksExactlyTheVerifiedParametersRequired(t *testing.T) {
	ops := loadSpecOperations(t)
	var got []string
	for path, item := range ops {
		for method, op := range item {
			for _, p := range op.Parameters {
				if p.In == "query" && p.Required {
					got = append(got, strings.ToUpper(method)+" "+path+" ?"+p.Name)
				}
			}
		}
	}
	sort.Strings(got)
	want := append([]string{}, requiredQueryParametersInSpec...)
	sort.Strings(want)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("required query parameters changed.\ngot:\n  %s\nwant:\n  %s",
			strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}
