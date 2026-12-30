package api

import (
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// route_internal_auth_invariant_test.go — closes the exemption that
// route_authz_invariant_test.go carves out for the sidecar's X-Internal-Token
// surface ("a different trust boundary, uniformly mediated by their own
// single wrapper, and are out of scope here by design"). That exemption was
// true by inspection, not by construction: nothing stopped a new
// /api/v1/internal/* registration from landing without requireInternal.
//
// This is the same class of bug the JWT-side invariant fixes for
// authedMut/authedSelfMut, just on the other trust boundary: today all 55
// internal routes go through the `internalAuth` wrapper
// (registerInternalRoutes builds one `internalAuth := internal.requireInternal`
// and reuses it — see the comment at internal.go's requireInternal), and
// that surface is the most sensitive one in the product — it's how an
// in-container agent pulls credentials, mints issues, reports memory, and
// spawns hires. Today it holds together purely by review discipline: a
// copy-paste registration or a refactor that drops the wrapper compiles,
// passes review unless someone reads the diff character-by-character, and
// opens the sidecar token surface to the world with zero test signal. These
// two tests make "every /api/v1/internal/* registration is wrapped in
// internalAuth" a build-time property instead of a code-review hope.
//
// internalRouteLine matches a /api/v1/internal/* ServeMux registration in the
// router source (single line; multi-line registrations put the verb+pattern
// on the first line — same convention mutationVerbLine documents in
// route_authz_invariant_test.go, and for the same reason: that's the line we
// can reliably key the match on).
var internalRouteLine = regexp.MustCompile(`r\.mux\.(Handle|HandleFunc)\("((?:GET|POST|PUT|PATCH|DELETE) [^"]*/api/v1/internal/[^"]*)"`)

// internalRouteWrapperLookahead is how many lines after the registration line
// are joined before looking for the internalAuth( wrapper. The verb+pattern
// has to be on the registration's first line (see internalRouteLine), but a
// legitimate registration can still wrap its handler argument onto the next
// line or two — a long adapter chain, a comment forcing a break, whatever.
// Checking only the first line would call that shape "ungated" and fail the
// build for no reason, and a false-red build-gate gets "fixed" by weakening
// the test, which is worse than not having it. Matches the sibling read-scope
// invariant's readRouteWrapperLookahead in route_read_scope_invariant_test.go
// so the two invariants in this package behave the same way.
const internalRouteWrapperLookahead = 4

// internalRouteMatch is one /api/v1/internal/* registration found in the
// router source.
type internalRouteMatch struct {
	file    string
	line    int
	route   string // "METHOD /api/v1/internal/...", captured from the source
	gated   bool   // registration's lookahead window carries the internalAuth( wrapper
	rawLine string // single line, for the error message
}

// findInternalRoutes scans every file that registers routes, found by content
// like the mutation and read invariants do. It used to glob router_*.go, which
// missed the internal routes registered in pages_internal*.go, gridcraft.go and
// mooring.go.
func findInternalRoutes(t *testing.T) []internalRouteMatch {
	t.Helper()

	routerFiles := routeRegistrarFiles(t)

	var matches []internalRouteMatch
	checked := 0
	for _, f := range routerFiles {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		checked++
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		lines := strings.Split(string(src), "\n")
		for i, line := range lines {
			m := internalRouteLine.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			end := i + internalRouteWrapperLookahead
			if end > len(lines) {
				end = len(lines)
			}
			// Router files register routes one-per-line, densely. Don't let
			// the window cross into the START of the next registration:
			// router_internal.go is packed tightly enough that "the next
			// route is gated" would otherwise get read as "this route is
			// gated," turning a genuinely dropped wrapper into a false PASS
			// instead of the FAIL it must be.
			for j := i + 1; j < end; j++ {
				if internalRouteLine.MatchString(lines[j]) {
					end = j
					break
				}
			}
			tail := strings.Join(lines[i:end], " ")
			matches = append(matches, internalRouteMatch{
				file:    f,
				line:    i + 1,
				route:   m[2],
				gated:   strings.Contains(tail, "internalAuth("),
				rawLine: line,
			})
		}
	}
	if checked == 0 {
		t.Fatal("no route-registering files were scanned")
	}
	return matches
}

// TestEveryInternalRouteRequiresInternalAuth is the source guard: it fails
// if any /api/v1/internal/* registration is missing the internalAuth(...)
// wrapper around requireInternal. This is what turns a dropped auth wrapper
// (copy-paste, refactor) into a BUILD FAILURE instead of a silent hole in
// the sidecar's trust boundary that a reviewer has to notice by eye.
//
// RED check performed by hand while writing this test: removing internalAuth(
// from a single registration in router_internal.go turned this test red with
// the offending file:line and route name, then green again once reverted —
// see the PR description for which route and what the failure looked like.
func TestEveryInternalRouteRequiresInternalAuth(t *testing.T) {
	routes := findInternalRoutes(t)

	var offenders []string
	for _, m := range routes {
		if !m.gated {
			offenders = append(offenders, formatInternalOffender(m))
		}
	}
	if len(offenders) > 0 {
		t.Fatalf("%d /api/v1/internal/* route(s) registered without the internalAuth(...) wrapper — every internal route must run through requireInternal (the sidecar's X-Internal-Token gate) at registration:\n%s",
			len(offenders), strings.Join(offenders, "\n"))
	}
}

// internalAuthDefinition finds a local internalAuth wrapper. A file may build
// its own (gridcraft.go and mooring.go do), and the route check above trusts the
// name, so each definition has to reach requireInternal.
var internalAuthDefinition = regexp.MustCompile(`internalAuth\s*(?::=|=)`)

func TestEveryInternalAuthWrapperUsesRequireInternal(t *testing.T) {
	found := 0
	for _, f := range routeRegistrarFiles(t) {
		lines := strings.Split(readPackageFile(t, f), "\n")
		for i, line := range lines {
			if !internalAuthDefinition.MatchString(line) || strings.HasPrefix(strings.TrimSpace(line), "//") {
				continue
			}
			found++
			if !strings.Contains(strings.Join(lines[i:min(i+3, len(lines))], " "), ".requireInternal(") {
				t.Errorf("%s:%d: internalAuth is defined without requireInternal: %s", f, i+1, strings.TrimSpace(line))
			}
		}
	}
	if found < 3 {
		t.Fatalf("found %d internalAuth definitions, expected at least 3; the pattern has stopped matching", found)
	}
}

// The files outside router_*.go that register internal routes. If one of them
// drops out of the scan, a route in it could lose its wrapper unnoticed.
func TestInternalRouteScanCoversEveryRegistrar(t *testing.T) {
	seen := map[string]bool{}
	for _, m := range findInternalRoutes(t) {
		seen[m.file] = true
	}
	for _, f := range []string{"router_internal.go", "pages_internal.go", "pages_internal_save.go", "gridcraft.go", "mooring.go"} {
		if !seen[f] {
			t.Errorf("no internal route found in %s", f)
		}
	}
}

func formatInternalOffender(m internalRouteMatch) string {
	return "  " + m.file + ":" + strconv.Itoa(m.line) + ": " + m.route + ": " + strings.TrimSpace(m.rawLine)
}

// TestInternalRouteTableIsNotEmpty guards the guard: if a future refactor
// changes how internal routes are registered (e.g. moves off r.mux.Handle,
// or reshapes the pattern string) such that internalRouteLine stops matching
// anything, TestEveryInternalRouteRequiresInternalAuth would pass vacuously
// and silently stop meaning anything. Without this, the invariant above is
// worthless — you can't tell "no ungated routes" from "found no routes at
// all". The product currently registers 55 internal routes; 40 leaves
// headroom for incidental drift while still catching the file-goes-missing
// or regex-stops-matching case.
func TestInternalRouteTableIsNotEmpty(t *testing.T) {
	routes := findInternalRoutes(t)
	if len(routes) < 40 {
		t.Fatalf("only %d /api/v1/internal/* route(s) found; expected the full surface (~55) — internalRouteLine may no longer match the current registration style, which would make TestEveryInternalRouteRequiresInternalAuth pass vacuously", len(routes))
	}
}
