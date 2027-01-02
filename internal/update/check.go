// Package update implements a non-blocking "is there a newer release?" check
// against the project's GitHub Releases API. The result is cached on disk so
// repeated invocations within the TTL hit the local file system instead of
// the network.
//
// The check is intentionally best-effort: any error (offline, rate-limited,
// schema change in the GitHub API) returns nil + a logged warning. A failed
// update check must never break the user's CLI session.
package update

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/database"
	"golang.org/x/mod/semver"
)

const (
	// LatestReleaseURL is the GitHub API endpoint for the most recent
	// non-prerelease release. A pre-release build looks at every version tag
	// instead, see fetchNewestVersion.
	LatestReleaseURL = "https://api.github.com/repos/crewship-ai/crewship/releases/latest"

	// versionTagsURL lists the tags that start with "v". Nightly tags do not,
	// so however many of them were published since the last release candidate,
	// they are not in the answer. The releases list has them all, at about
	// 230 KB each.
	versionTagsURL = "https://api.github.com/repos/crewship-ai/crewship/git/matching-refs/tags/v"

	// releaseByTagURL answers 404 for a tag without a published release.
	releaseByTagURL = "https://api.github.com/repos/crewship-ai/crewship/releases/tags/"

	// maxReleaseLookups bounds the requests for tags that turn out to have no
	// published release: an aborted release leaves such a tag behind.
	maxReleaseLookups = 5

	// CacheTTL is how long a successful check is reused before we hit the
	// network again. 24h matches Homebrew's auto-update cadence and keeps
	// the rate-limit footprint at <1 request/user/day for unauthenticated
	// GitHub API calls (60/hour limit).
	CacheTTL = 24 * time.Hour

	// nightlyCacheTTL is the cache reuse window for the nightly channel.
	// Nightly builds can land many times a day, so the 24h stable TTL would
	// advertise a stale target for most of a day; one hour keeps the banner
	// reasonably fresh while capping the GitHub API footprint at ~1
	// unauthenticated request/hour. Before the nightly path used the cache
	// at all, a nightly server polled by the dashboard burned the whole
	// 60 req/h unauthenticated quota and silently degraded to latest:null
	// (#1291).
	nightlyCacheTTL = time.Hour

	// requestTimeout caps the network call. Slow boots are worse than missed
	// notifications; 5s is generous for an HTTPS GET to api.github.com.
	requestTimeout = 5 * time.Second
)

// maxReleaseResponseBytes bounds a GitHub Releases API response. It is an
// absurdity guard (a hijacked endpoint, a proxy streaming garbage forever),
// NOT a statement about how big a legitimate response is, and it is enforced
// by *failing* — never by handing the parser a truncated document.
//
// That distinction is the whole of B-01. The previous bound was 1 MiB applied
// as io.ReadAll(io.LimitReader(body, 1<<20)), and io.LimitReader reports a
// clean EOF at the cap rather than an error: the body was silently cut off
// mid-array and every nightly check failed with "unexpected end of JSON
// input", a parse error that points nowhere near the actual cause. GitHub
// inlines every asset object and the full release notes into every list
// entry, so `releases?per_page=30` is ~7.9 MB for this repo (~44 assets per
// release) — even per_page=5 was over the old cap. Only the stable channel's
// single-object /releases/latest response stayed under it, which is why the
// bug survived to production. 32 MiB is several times the largest plausible
// list response; exceeding it now yields errResponseTooLarge, which names the
// limit and is actionable.
//
// A var, not a const, so tests can shrink it — the same trick
// latestNightlyListURL uses, and cheaper than generating 32 MB per test.
var maxReleaseResponseBytes int64 = 32 << 20

// errResponseTooLarge reports a releases response that ran past
// maxReleaseResponseBytes. It is deliberately distinct from a JSON parse
// failure: conflating the two is what made B-01 cost a production upgrade to
// diagnose.
var errResponseTooLarge = errors.New("release API response too large")

// latestNightlyListURL lists enough recent releases to reliably contain the
// newest nightly-<date>-r<n> pre-release even when a stable cut lands in
// between: nightlies are pruned after 7 days (nightly.yml) but can land many
// times a day, so 30 is comfortably more than a single day's worth. A var
// (not const) so tests can point it at a local httptest server.
var latestNightlyListURL = "https://api.github.com/repos/crewship-ai/crewship/releases?per_page=30"

// nightlyVersionPattern matches the nightly release/version format cut by
// nightly.yml: nightly-<UTC-date>-r<workflow-run-number>, e.g.
// "nightly-20260714-r552". The date is fixed-width (YYYYMMDD) and the run
// number strictly increases per push to main, so lexical date comparison
// followed by numeric run comparison sorts builds correctly.
var nightlyVersionPattern = regexp.MustCompile(`^nightly-(\d{8})-r(\d+)$`)

// nightlyVersion is a parsed nightly-<date>-r<n> version, orderable by date
// then run number.
type nightlyVersion struct {
	date string
	run  int
}

// parseNightlyVersion parses the nightly-<date>-r<n> format. Anything else
// (a semver tag, "dev", a hand-built version string) reports ok=false — the
// caller falls back to semver handling or the incomparable-version path.
func parseNightlyVersion(v string) (nightlyVersion, bool) {
	m := nightlyVersionPattern.FindStringSubmatch(strings.TrimSpace(v))
	if m == nil {
		return nightlyVersion{}, false
	}
	run, err := strconv.Atoi(m[2])
	if err != nil {
		return nightlyVersion{}, false
	}
	return nightlyVersion{date: m[1], run: run}, true
}

// compareNightlyVersion orders two nightly versions by date then run number,
// returning -1/0/1 like strings.Compare.
func compareNightlyVersion(a, b nightlyVersion) int {
	if a.date != b.date {
		if a.date < b.date {
			return -1
		}
		return 1
	}
	switch {
	case a.run < b.run:
		return -1
	case a.run > b.run:
		return 1
	default:
		return 0
	}
}

// IncomparableVersionError reports an installed version string that is
// neither a recognized semver release nor a nightly-<date>-r<n> build — most
// likely a local build (`go run`, a hand-rolled `make build`) that embedded
// no version at all. It is never a "the check is broken" condition: callers
// should tell the operator plainly rather than surface a raw parse error
// (#1291 — the previous "invalid current version" message was mistaken for
// nightly builds specifically, since those ARE comparable and simply weren't
// recognized).
type IncomparableVersionError struct {
	Version string
}

func (e *IncomparableVersionError) Error() string {
	return fmt.Sprintf(
		"installed version %q cannot be compared against a release — it looks like a local build, not a crewship release or nightly build",
		e.Version,
	)
}

// checkNightly fetches the most recently published nightly-* release and
// compares it against a nightly current version. It is the network half of
// the nightly channel: Check layers the shared on-disk cache on top of it
// (nightlyCacheTTL — short enough that the advertised target is fresh, long
// enough that a dashboard-polled server stays within GitHub's
// unauthenticated API quota), while CheckExplicit calls it directly so an
// explicit `crewship self-update` always sees a fresh answer.
func checkNightly(ctx context.Context, currentVersion string, current nightlyVersion) (*Result, error) {
	tag, notes, htmlURL, err := fetchLatestNightly(ctx, latestNightlyListURL)
	if err != nil {
		return nil, err
	}
	latest, ok := parseNightlyVersion(tag)
	if !ok {
		return nil, fmt.Errorf("latest nightly tag %q does not match the nightly-<date>-r<n> format", tag)
	}
	return &Result{
		Current:   currentVersion,
		Latest:    tag,
		Newer:     compareNightlyVersion(latest, current) > 0,
		URL:       htmlURL,
		Notes:     notes,
		CheckedAt: time.Now().UTC(),
	}, nil
}

// Result captures everything the caller needs to render an update banner.
// Newer is the only field a UI consumer needs to gate the banner on; the
// rest power the message body.
type Result struct {
	Current   string    `json:"current"`
	Latest    string    `json:"latest"`
	Newer     bool      `json:"newer"`
	URL       string    `json:"url,omitempty"`
	Notes     string    `json:"notes,omitempty"`
	CheckedAt time.Time `json:"checked_at"`
}

// cacheFile belongs to the selected installation. Resolving it is read-only;
// an unavailable root disables caching rather than writing shared temp state.
func cacheFile() (string, error) {
	root, err := database.ResolveDataDirRoot("")
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "cache", "latest_release.json"), nil
}

// Check returns the latest-release information for the given current version,
// or nil if the check was skipped. Errors are returned for unrecoverable
// problems (cache write failure with no fallback); transient network/parse
// failures yield a nil result and a non-nil error that callers can log and
// drop.
func Check(ctx context.Context, currentVersion string) (*Result, error) {
	// Skip in development builds — `go run` and unreleased binaries report
	// "dev" via ldflags. There's no meaningful comparison and a banner
	// telling a developer "you're behind" on their own working tree is just
	// noise.
	if currentVersion == "" || currentVersion == "dev" {
		return nil, nil
	}
	if os.Getenv("CREWSHIP_SKIP_UPDATE_CHECK") == "1" {
		return nil, nil
	}

	nightly, isNightly := parseNightlyVersion(currentVersion)

	// normalizeVersion adds the leading "v" that golang.org/x/mod/semver
	// requires. Tags ship as v0.1.0 already, but package.json carries 0.1.0
	// and we want the same code path to work for both.
	current := normalizeVersion(currentVersion)
	if !isNightly && !semver.IsValid(current) {
		return nil, &IncomparableVersionError{Version: currentVersion}
	}

	// Both channels share the on-disk cache; the nightly channel reuses it
	// on a shorter TTL (nightlies land many times a day). adaptCachedResult
	// refuses a cross-channel entry, so a nightly binary never compares
	// itself against a cached stable tag (or vice versa) — it falls through
	// to a fresh fetch instead.
	ttl := CacheTTL
	if isNightly {
		ttl = nightlyCacheTTL
	}
	if cached := readCache(); cached != nil && time.Since(cached.CheckedAt) < ttl {
		if adapted := adaptCachedResult(cached, currentVersion); adapted != nil {
			return adapted, nil
		}
	}

	if isNightly {
		result, err := checkNightly(ctx, currentVersion, nightly)
		if err != nil {
			return nil, err
		}
		writeCache(result)
		return result, nil
	}

	latest, notes, htmlURL, err := fetchNewest(ctx, current)
	if err != nil {
		return nil, err
	}

	result := &Result{
		Current:   currentVersion,
		Latest:    latest,
		Newer:     offers(current, normalizeVersion(latest)),
		URL:       htmlURL,
		Notes:     notes,
		CheckedAt: time.Now().UTC(),
	}
	writeCache(result)
	return result, nil
}

// CheckExplicit is the update check behind an EXPLICIT `crewship self-update`
// (or `--check`): it always hits the network — no 24h disk cache — and
// ignores CREWSHIP_SKIP_UPDATE_CHECK (that env mutes the passive boot banner,
// not a command the user typed on purpose). Dev builds still short-circuit:
// there's no released version to compare against. Compare with Check, which
// powers the cached, opt-out-able background banner.
func CheckExplicit(ctx context.Context, currentVersion string) (*Result, error) {
	if currentVersion == "" || currentVersion == "dev" {
		return nil, nil
	}
	if nv, ok := parseNightlyVersion(currentVersion); ok {
		return checkNightly(ctx, currentVersion, nv)
	}
	current := normalizeVersion(currentVersion)
	if !semver.IsValid(current) {
		return nil, &IncomparableVersionError{Version: currentVersion}
	}
	latest, notes, htmlURL, err := fetchNewest(ctx, current)
	if err != nil {
		return nil, err
	}
	// Guard the fetched tag: semver.Compare treats an invalid version as
	// less than any valid one, so a non-semver tag must NOT be reported as
	// a newer release to upgrade to. Refuse rather than offer a bogus target.
	normLatest := normalizeVersion(latest)
	if !semver.IsValid(normLatest) {
		return nil, fmt.Errorf("latest release tag %q is not valid semver", latest)
	}
	return &Result{
		Current:   currentVersion,
		Latest:    latest,
		Newer:     offers(current, normLatest),
		URL:       htmlURL,
		Notes:     notes,
		CheckedAt: time.Now().UTC(),
	}, nil
}

// countingReader tallies the bytes read through it. Paired with an
// io.LimitReader it is how we tell "the response fit" from "the response was
// cut off at the bound" — a distinction io.LimitReader alone cannot express,
// since it signals both with a plain io.EOF.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// decodeReleaseResponse validates the status of a GitHub Releases API
// response and decodes its body into v. `what` names the shape being parsed
// and appears in the parse-failure message ("release JSON", "release list
// JSON").
//
// Decoding off the stream rather than io.ReadAll-into-a-fixed-buffer is the
// point: response size is a function of how many assets the release workflow
// uploads, which is not something this package gets to have an opinion about.
// The decoder grows its buffer to fit whatever arrived.
//
// The status check is shared because both callers must agree on it: 404 on
// the /releases/latest endpoint just means no non-prerelease has been
// published yet, which is a soft no-op (first-beta deployments shouldn't log
// scary messages), while any other non-200 is a real failure.
func decodeReleaseResponse(resp *http.Response, v any, what string) error {
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusNotFound {
			return errNoPublishedRelease
		}
		return fmt.Errorf("github API status %d", resp.StatusCode)
	}

	// Allow exactly one byte past the cap. That byte is the probe: if it was
	// reachable, the body is over the limit — whether or not the JSON
	// happened to end there.
	counter := &countingReader{r: io.LimitReader(resp.Body, maxReleaseResponseBytes+1)}
	dec := json.NewDecoder(counter)
	decErr := dec.Decode(v)

	// json.Decoder.Decode returns as soon as it has read ONE complete value:
	// it does not require EOF and does not consume what follows. So a body of
	// "<valid releases array><10 MB of anything>" decodes successfully while
	// counter.n reflects only the few hundred bytes the decoder happened to
	// buffer — the cap would not be enforced at all, which is precisely the
	// property this function exists to establish. Requiring io.EOF from a
	// second Decode closes that hole, and is safe for a body that ends in a
	// newline or other whitespace: the decoder skips whitespace before
	// reporting EOF (checked for "\n", "\t", "\r" and combinations).
	var trailingData bool
	if decErr == nil {
		var trailing json.RawMessage
		trailingData = !errors.Is(dec.Decode(&trailing), io.EOF)
	}

	// Neither Decode is obliged to reach the probe byte before it stops: the
	// first stops at the end of the value, the second at the first byte that
	// cannot begin one. counter.n is only a truthful size signal once the
	// limited reader is exhausted, so drain it first. The drain is bounded by
	// the LimitReader, so it can never read more than the cap + 1 bytes.
	_, _ = io.Copy(io.Discard, counter)

	// Precedence is the whole point of B-01: an over-cap body must report
	// errResponseTooLarge and NEVER a parse or trailing-data error. Reporting
	// "unexpected end of JSON input" for a response that was merely too big is
	// what made B-01 cost a production upgrade to diagnose, so the size verdict
	// is decided before either message below can be reached.
	if counter.n > maxReleaseResponseBytes {
		return fmt.Errorf("%w: read past the %d-byte limit", errResponseTooLarge, maxReleaseResponseBytes)
	}
	if decErr != nil {
		return fmt.Errorf("parse %s: %w", what, decErr)
	}
	// Trailing garbage that fits *under* the cap is reported as a parse
	// failure, not a size failure: the size guard has nothing true to say
	// about a small body, and a response that is not one single JSON document
	// is malformed in exactly the way a syntax error is malformed. It is
	// refused rather than ignored because the GitHub API returns exactly one
	// document — anything appended means we are not reading what we think we
	// are (an injecting proxy, a spliced or concatenated response), and
	// silently keeping the prefix is the same "quietly accept a mangled body"
	// behaviour B-01 existed to remove.
	if trailingData {
		return fmt.Errorf("parse %s: unexpected data after the JSON document", what)
	}
	return nil
}

// errNoPublishedRelease is a 404 from the releases API.
var errNoPublishedRelease = errors.New("no published release")

// offers reports whether latest is an update for current. Both are normalized
// versions. A stable installation is never offered a pre-release.
func offers(current, latest string) bool {
	if semver.Prerelease(latest) != "" && semver.Prerelease(current) == "" {
		return false
	}
	return semver.Compare(latest, current) > 0
}

// fetchNewest returns the release that a build of the normalized version
// current compares itself with: the latest stable one, or for a pre-release
// build the highest version published, stable or not.
func fetchNewest(ctx context.Context, current string) (tag, notes, htmlURL string, err error) {
	if semver.Prerelease(current) == "" {
		return fetchLatest(ctx, LatestReleaseURL)
	}
	return fetchNewestVersion(ctx)
}

// fetchNewestVersion returns the published release with the highest version.
// The order of the releases list says nothing about versions, so the tags are
// compared as versions. A tag alone does not prove a release: it may still be a
// draft, or its release may never have been finished.
func fetchNewestVersion(ctx context.Context) (tag, notes, htmlURL string, err error) {
	var refs []struct {
		Ref string `json:"ref"`
	}
	if err := getReleaseJSON(ctx, versionTagsURL, &refs, "version tag JSON"); err != nil && !errors.Is(err, errNoPublishedRelease) {
		return "", "", "", err
	}
	var tags []string
	for _, r := range refs {
		// Canonical leaves out short forms such as v1 and build metadata,
		// which no release has.
		if t := strings.TrimPrefix(r.Ref, "refs/tags/"); semver.IsValid(t) && semver.Canonical(t) == t {
			tags = append(tags, t)
		}
	}
	slices.SortFunc(tags, func(a, b string) int { return semver.Compare(b, a) })
	for _, t := range tags[:min(len(tags), maxReleaseLookups)] {
		tag, notes, htmlURL, err = fetchLatest(ctx, releaseByTagURL+t)
		if errors.Is(err, errNoPublishedRelease) {
			continue
		}
		return tag, notes, htmlURL, err
	}
	return "", "", "", errors.New("no published Crewship release was found on GitHub; look at https://github.com/crewship-ai/crewship/releases")
}

// getReleaseJSON reads one GitHub API answer into v.
func getReleaseJSON(ctx context.Context, url string, v any, what string) error {
	reqCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "crewship-update-check")
	// GitHub's unauthenticated API quota is 60 req/h *per IP*. Multiple
	// Crewship instances behind a corporate NAT collectively exhaust that
	// budget on simultaneous cold boots. Setting GITHUB_TOKEN (any PAT or
	// fine-grained token with public-repo read scope) bumps the quota to
	// 5000/h per token. Empty value preserves the unauthenticated path.
	if tok := os.Getenv("GITHUB_TOKEN"); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return decodeReleaseResponse(resp, v, what)
}

// fetchLatest reads one release from the GitHub Releases API. A draft, which
// only a token with write access gets to see, counts as not published.
func fetchLatest(ctx context.Context, url string) (tag, notes, htmlURL string, err error) {
	var r struct {
		TagName string `json:"tag_name"`
		HTMLURL string `json:"html_url"`
		Body    string `json:"body"`
		Draft   bool   `json:"draft"`
	}
	if err := getReleaseJSON(ctx, url, &r, "release JSON"); err != nil {
		return "", "", "", err
	}
	if r.Draft {
		return "", "", "", errNoPublishedRelease
	}
	if r.TagName == "" {
		return "", "", "", errors.New("release has empty tag_name")
	}
	return r.TagName, truncateNotes(r.Body), r.HTMLURL, nil
}

// fetchLatestNightly hits a GitHub releases-list endpoint and returns the
// most recent nightly-<date>-r<n> entry. The list is newest-first, but a
// stable release can land between nightly cuts, so this scans past non-
// nightly (and draft) entries rather than trusting index 0.
func fetchLatestNightly(ctx context.Context, url string) (tag, notes, htmlURL string, err error) {
	reqCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url, nil)
	if err != nil {
		return "", "", "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "crewship-update-check")
	if tok := os.Getenv("GITHUB_TOKEN"); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", "", "", err
	}
	defer resp.Body.Close()

	type release struct {
		TagName string `json:"tag_name"`
		HTMLURL string `json:"html_url"`
		Body    string `json:"body"`
		Draft   bool   `json:"draft"`
	}
	// This is the endpoint that actually broke under the old 1 MiB read cap
	// (B-01): per_page=30 against this repo is ~7.9 MB, so every nightly
	// check failed here with "unexpected end of JSON input". Decoding off the
	// stream removes response size from the correctness equation.
	var list []release
	if err := decodeReleaseResponse(resp, &list, "release list JSON"); err != nil {
		return "", "", "", err
	}
	for _, r := range list {
		if r.Draft {
			continue
		}
		if _, ok := parseNightlyVersion(r.TagName); ok {
			return r.TagName, truncateNotes(r.Body), r.HTMLURL, nil
		}
	}
	return "", "", "", errors.New("no nightly-<date>-r<n> release found")
}

// truncateNotes keeps release notes short for the CLI banner. Full notes
// are always one click away via the release URL.
func truncateNotes(body string) string {
	if len(body) > 500 {
		return body[:500] + "..."
	}
	return body
}

// normalizeVersion ensures a leading "v" so semver.Compare doesn't reject
// values that came from package.json or a goreleaser ldflag without the
// prefix.
func normalizeVersion(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return ""
	}
	if v[0] != 'v' {
		return "v" + v
	}
	return v
}

// adaptCachedResult recomputes a cached check against the CURRENT binary's
// version, returning nil when the entry is unusable for this caller. Two
// rules:
//   - Newer is always recomputed — the cached flag goes stale the moment the
//     operator upgrades (the cached "latest" may now BE the current version).
//   - the cached Latest must belong to the caller's release channel: nightly
//     and stable share one cache file, and a cross-channel comparison is
//     meaningless (semver.Compare treats a nightly tag as less than any valid
//     version, which would silently suppress real updates).
func adaptCachedResult(cached *Result, currentVersion string) *Result {
	if nv, ok := parseNightlyVersion(currentVersion); ok {
		latest, ok := parseNightlyVersion(cached.Latest)
		if !ok {
			return nil // cached latest is not a nightly build
		}
		cached.Current = currentVersion
		cached.Newer = compareNightlyVersion(latest, nv) > 0
		return cached
	}
	latest := normalizeVersion(cached.Latest)
	if !semver.IsValid(latest) {
		return nil // cached latest is not a release tag (e.g. a nightly)
	}
	current := normalizeVersion(currentVersion)
	if semver.Prerelease(latest) != "" && semver.Prerelease(current) == "" {
		return nil // cached by a pre-release build; a stable one asks again
	}
	cached.Current = currentVersion
	cached.Newer = offers(current, latest)
	return cached
}

// readCache returns the cached Result if present and well-formed, nil
// otherwise. A corrupted cache file is treated as no-cache rather than an
// error — the next Check will overwrite it.
func readCache() *Result {
	path, err := cacheFile()
	if err != nil {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var r Result
	if err := json.Unmarshal(data, &r); err != nil {
		return nil
	}
	if r.Latest == "" || r.CheckedAt.IsZero() {
		return nil
	}
	return &r
}

func writeCache(r *Result) {
	path, err := cacheFile()
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return
	}
	data, err := json.Marshal(r)
	if err != nil {
		return
	}
	_ = os.WriteFile(path, data, 0o600)
}

// FormatBanner returns the multi-line CLI banner to print when Newer is true.
// Empty string when Newer is false so callers can unconditionally call it.
// The hint chooses between `brew upgrade` and `docker pull` based on how the
// binary was installed, which we can't perfectly detect — we show both.
func FormatBanner(r *Result) string {
	if r == nil || !r.Newer {
		return ""
	}
	return fmt.Sprintf(
		"\n  ┌─ Update available ─────────────────────────────────────────┐\n"+
			"  │  Crewship %s → %s\n"+
			"  │  brew upgrade crewship\n"+
			"  │  docker pull ghcr.io/crewship-ai/crewship:latest\n"+
			"  │  %s\n"+
			"  └────────────────────────────────────────────────────────────┘\n",
		r.Current, r.Latest, r.URL,
	)
}
