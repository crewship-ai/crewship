// Command docs-inventory builds the release-1.0 API/CLI documentation truth
// inventory. It compares the generated public OpenAPI route catalog and the
// CLI's own machine-readable command manifest with the documentation tree.
//
// Run from the repository root:
//
//	go run ./cmd/gen-openapi
//	go run ./scripts/docs-inventory
//
// The report is deliberately evidence-oriented. A documentation page existing
// is not treated as proof that every operation is described: an exact route
// mention is stronger evidence than a resource-level page fallback.
//
// Two checks were added after the 2026-09-15 audit showed the gates measuring
// less than they claimed, and both are described where they live:
//
//   - CLI parity (cliparity.go): every public operation — method and path —
//     in the OpenAPI document must be sent somewhere in the CLI's Go source,
//     or be excused with a reason in cli-parity-exemptions.txt.
//   - Section-scoped flags (flagsections.go): a flag is documented for a
//     command only in that command's own heading section or on a line that
//     invokes it; the misses that existed on the day the check landed are in
//     flag-section-baseline.txt, and -strict fails on any miss not listed
//     there.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const (
	openAPIPath = "internal/api/openapi.gen.json"
	docsRoot    = "docs"
	// docs/docs.json was declared here and never read, which is a large part of
	// why three published pages could sit outside the navigation while this
	// report said "0 missing": the inventory matches operations against page
	// *files*, so a page nothing links to counts as documented. Navigation
	// reachability is checked in scripts/docs-surface-check, in both
	// directions — see orphanedPages there (#2086).
	reportDir      = "docs/prd/reports"
	jsonReport     = reportDir + "/release-1-0-api-cli-inventory.json"
	markdownReport = reportDir + "/release-1-0-api-cli-inventory.md"
)

type openAPIDocument struct {
	Paths map[string]map[string]json.RawMessage `json:"paths"`
}

type openAPIOperation struct {
	OperationID string                     `json:"operationId"`
	Tags        []string                   `json:"tags"`
	Parameters  []json.RawMessage          `json:"parameters"`
	RequestBody *openAPIRequestBody        `json:"requestBody,omitempty"`
	Responses   map[string]openAPIResponse `json:"responses"`
}

type openAPIRequestBody struct {
	Content map[string]openAPIMediaType `json:"content"`
}

type openAPIResponse struct {
	Content map[string]openAPIMediaType `json:"content"`
}

type openAPIMediaType struct {
	Schema map[string]json.RawMessage `json:"schema"`
}

type contractChecks struct {
	Structural      structuralChecks `json:"structural"`
	SemanticRuntime semanticChecks   `json:"semantic_runtime"`
}

// structuralChecks describe evidence present in MDX. They deliberately do
// not claim that the documented behavior is correct at runtime.
type structuralChecks struct {
	CanonicalMethodPath bool     `json:"canonical_method_path"`
	Auth                bool     `json:"auth"`
	Request             bool     `json:"request"`
	Response            bool     `json:"response"`
	Statuses            bool     `json:"statuses"`
	Missing             []string `json:"missing,omitempty"`
}

// semanticChecks are evidence from generated/runtime-facing sources. A test
// signal is not a substitute for documentation and is reported separately.
type semanticChecks struct {
	OpenAPIOperation bool     `json:"openapi_operation"`
	SourceFile       string   `json:"source_file,omitempty"`
	TestSignals      []string `json:"test_signals,omitempty"`
}

type commandManifest struct {
	Commands    []commandNode  `json:"commands"`
	GlobalFlags []flagManifest `json:"global_flags"`
}

type commandNode struct {
	Path     string         `json:"path"`
	Use      string         `json:"use"`
	Short    string         `json:"short"`
	Aliases  []string       `json:"aliases"`
	Flags    []flagManifest `json:"flags"`
	Commands []commandNode  `json:"commands"`
}

type flagManifest struct {
	Name string `json:"name"`
}

type docFile struct {
	Path string `json:"path"`
	Text string `json:"-"`
}

type apiRecord struct {
	Method       string   `json:"method"`
	Path         string   `json:"path"`
	OperationID  string   `json:"operation_id"`
	Tag          string   `json:"tag"`
	SourceFile   string   `json:"source_file,omitempty"`
	ExactDocs    []string `json:"exact_docs,omitempty"`
	ResourceDocs []string `json:"resource_docs,omitempty"`
	Status       string   `json:"status"`
	TestSignals  []string `json:"test_signals,omitempty"`
	// CLIParity is "cli" when cmd/crewship sends this method to this path,
	// "exempt" when scripts/docs-inventory/cli-parity-exemptions.txt says why
	// it does not, and "missing" otherwise — see cliparity.go.
	CLIParity  string   `json:"cli_parity"`
	CLICallers []string `json:"cli_callers,omitempty"`
	// CLIMethodUnknown is set when the operation is covered only by calls
	// whose method could not be read: they reach the path, so it counts,
	// but nothing proves this method is the one they send.
	CLIMethodUnknown       bool           `json:"cli_method_unknown,omitempty"`
	ConcreteResponseSchema bool           `json:"concrete_response_schema"`
	GenericResponseSchema  bool           `json:"generic_response_schema"`
	RequestBodyPresent     bool           `json:"request_body_present"`
	ConcreteJSONRequest    bool           `json:"concrete_json_request"`
	GenericJSONRequest     bool           `json:"generic_json_request"`
	NonJSONRequestMedia    []string       `json:"non_json_request_media,omitempty"`
	Contract               contractChecks `json:"contract"`
}

type cliRecord struct {
	Path            string   `json:"path"`
	Use             string   `json:"use"`
	Short           string   `json:"short"`
	Aliases         []string `json:"aliases,omitempty"`
	Root            string   `json:"root"`
	ExactDocs       []string `json:"exact_docs,omitempty"`
	RootDocs        []string `json:"root_docs,omitempty"`
	Status          string   `json:"status"`
	TestSignals     []string `json:"test_signals,omitempty"`
	Flags           []string `json:"flags,omitempty"`
	DocumentedFlags []string `json:"documented_flags,omitempty"`
	MissingFlags    []string `json:"missing_flags,omitempty"`
	// FlagsOutsideSection are flags the page mentions, but not in a section
	// about this command nor on a line that invokes it — see flagsections.go.
	FlagsOutsideSection []string `json:"flags_outside_section,omitempty"`
}

type report struct {
	Summary  summary         `json:"summary"`
	API      []apiRecord     `json:"api"`
	CLI      []cliRecord     `json:"cli"`
	Env      []surfaceRecord `json:"environment_variables,omitempty"`
	Manifest []surfaceRecord `json:"manifest_kinds,omitempty"`
	Reverse  reverseChecks   `json:"docs_to_code"`
	// flagSectionMissesNew are the section-scoped flag misses the baseline
	// does not list, as `<command> --<flag>`; derived, not published.
	flagSectionMissesNew []string
	// cliMethodUnknownSites are the CLI request calls (file:line) whose
	// method the parity reader could not determine; derived, the count is
	// published in the summary and -strict fails on any.
	cliMethodUnknownSites []string
}

type surfaceRecord struct {
	Name   string   `json:"name"`
	Docs   []string `json:"docs,omitempty"`
	Status string   `json:"status"`
}

var endpointPattern = regexp.MustCompile(`(?i)\b(GET|POST|PUT|PATCH|DELETE|HEAD|OPTIONS|TRACE)\s+(/[[:alnum:]_./{}~:-]+(?:\?[[:alnum:]_./{}=&%,~:+-]+)?)`)
var endpointHeadingPattern = regexp.MustCompile(`(?i)^#{1,6}\s+.*\b(GET|POST|PUT|PATCH|DELETE|HEAD|OPTIONS|TRACE)\s+(/[[:alnum:]_./{}~:-]+(?:\?[[:alnum:]_./{}=&%,~:+-]+)?)`)
var pathPattern = regexp.MustCompile(`/[[:alnum:]_./{}~:-]+(?:\?[[:alnum:]_./{}=&%,~:+-]+)?`)
var statusPattern = regexp.MustCompile(`(?i)\bstatus(?:es)?\s*:`)
var envNamePattern = regexp.MustCompile(`\bCREWSHIP_[A-Z][A-Z0-9]*(?:_[A-Z0-9]+)*\b`)

// The manifest kind roster, read from where it is DECLARED.
//
// It used to be scraped out of the parser's error message — `expected one of:
// Crew, Agent, …` — which worked only for as long as that message contained a
// hand-typed literal. #1935 replaced two such literals with a single const
// built from the Kind* constants, which is the right change and which this
// tool experienced as the roster vanishing: 225 correct documentation
// references were reported as "missing from the source inventory" because the
// set they were being checked against was empty.
//
// A declaration cannot be reworded the way prose can, so that is what is read
// now. The path is pinned because a broad `Kind… = "…"` sweep over every Go
// file in the tree would collect journal entry kinds, panel kinds and a dozen
// other unrelated enums.
const manifestKindSourcePath = "internal/manifest/schema.go"

var manifestKindsPattern = regexp.MustCompile(`(?m)^\s*Kind[A-Za-z0-9_]*\s*=\s*"([A-Za-z0-9_]+)"\s*$`)
var httpStatusPattern = regexp.MustCompile(`(?i)(?:` + "`" + `)?[1-5][0-9]{2}(?:` + "`" + `)?(?:\s+[a-z][a-z -]+)?`)

type endpointEvidence struct {
	Path, Method string
	DocPath      string
	Text         string
}

// inventoryEndpointEvidence parses only documentation structure. It accepts
// the common forms used in the docs: endpoint headings, fenced request lines,
// and Markdown table rows. Query strings are removed because OpenAPI paths do
// not include them.
func inventoryEndpointEvidence(docs []docFile) map[string][]endpointEvidence {
	result := make(map[string][]endpointEvidence)
	for _, doc := range docs {
		lines := strings.Split(strings.ReplaceAll(doc.Text, "\r\n", "\n"), "\n")
		shared := sharedContractSections(lines)
		for i, line := range lines {
			matches := endpointPattern.FindAllStringSubmatch(line, -1)
			if tableMethod, tablePath, ok := endpointTableRow(line); ok {
				matches = append(matches, []string{"", tableMethod, tablePath})
			}
			if len(matches) == 0 {
				continue
			}
			section := endpointSection(lines, i) + "\n" + shared
			for _, match := range matches {
				method, path := strings.ToUpper(match[1]), canonicalDocPath(match[2])
				if path == "" {
					continue
				}
				key := method + " " + path
				result[key] = append(result[key], endpointEvidence{Method: method, Path: path, DocPath: doc.Path, Text: section})
			}
		}
	}
	return result
}

func sharedContractSections(lines []string) string {
	var sections []string
	// Frontmatter, Notes, and introductory paragraphs often define the
	// authentication scope for every operation on a page. They are valid
	// shared evidence, but only before the first Markdown heading so an
	// unrelated later operation cannot satisfy this endpoint's contract.
	for i, line := range lines {
		if markdownHeadingLevel(line) > 0 {
			if i > 0 {
				sections = append(sections, strings.Join(lines[:i], "\n"))
			}
			break
		}
	}
	for i, line := range lines {
		level := markdownHeadingLevel(line)
		if level == 0 {
			continue
		}
		title := strings.ToLower(strings.TrimSpace(strings.TrimLeft(line, "#")))
		if !strings.Contains(title, "contract") && !strings.Contains(title, "authentication") && title != "auth" {
			continue
		}
		end := len(lines)
		for j := i + 1; j < len(lines); j++ {
			if next := markdownHeadingLevel(lines[j]); next > 0 && next <= level {
				end = j
				break
			}
		}
		sections = append(sections, strings.Join(lines[i:end], "\n"))
	}
	return strings.Join(sections, "\n")
}

func endpointTableRow(line string) (string, string, bool) {
	if !strings.Contains(line, "|") {
		return "", "", false
	}
	cells := strings.Split(line, "|")
	if len(cells) < 3 {
		return "", "", false
	}
	method := strings.ToUpper(strings.TrimSpace(cells[1]))
	if !isHTTPMethod(method) {
		return "", "", false
	}
	match := pathPattern.FindString(cells[2])
	if match == "" {
		return "", "", false
	}
	return method, canonicalDocPath(match), true
}

func isHTTPMethod(method string) bool {
	switch method {
	case "GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS", "TRACE":
		return true
	default:
		return false
	}
}

func endpointSection(lines []string, endpointLine int) string {
	start, level := endpointLine, 0
	if match := endpointHeadingPattern.FindStringSubmatch(lines[endpointLine]); match != nil {
		level = markdownHeadingLevel(lines[endpointLine])
		start = endpointLine
	} else {
		// Table rows and fenced request lines usually sit below a resource or
		// operation heading. Restrict their evidence to that heading's section;
		// using the rest of the document would let an unrelated endpoint satisfy
		// auth/request/response/status checks by accident.
		for i := endpointLine - 1; i >= 0; i-- {
			if heading := markdownHeadingLevel(lines[i]); heading > 0 {
				start, level = i, heading
				break
			}
		}
	}
	end := len(lines)
	if level > 0 {
		for i := endpointLine + 1; i < len(lines); i++ {
			if hashLevel := markdownHeadingLevel(lines[i]); hashLevel > 0 && hashLevel <= level {
				end = i
				break
			}
		}
	}
	return strings.Join(lines[start:end], "\n")
}

func markdownHeadingLevel(line string) int {
	trimmed := strings.TrimLeft(line, "#")
	level := len(line) - len(trimmed)
	if level == 0 || level > 6 || len(trimmed) == 0 || trimmed[0] != ' ' {
		return 0
	}
	return level
}

func canonicalDocPath(path string) string {
	if i := strings.IndexByte(path, '?'); i >= 0 {
		path = path[:i]
	}
	return strings.TrimRight(path, ".,;:")
}

func contractFor(method, path string, evidence map[string][]endpointEvidence, source string, tests []string, requestRequired bool) contractChecks {
	key := strings.ToUpper(method) + " " + path
	checks := contractChecks{SemanticRuntime: semanticChecks{OpenAPIOperation: true, SourceFile: source, TestSignals: tests}}
	for _, item := range evidence[key] {
		checks.Structural.CanonicalMethodPath = true
		text := strings.ToLower(item.Text)
		checks.Structural.Auth = checks.Structural.Auth || markerPresent(text, "auth", "authentication", "authorization")
		checks.Structural.Request = checks.Structural.Request || markerPresent(text, "request", "request body", "request headers", "query parameters", "path parameters")
		checks.Structural.Response = checks.Structural.Response || markerPresent(text, "response")
		checks.Structural.Statuses = checks.Structural.Statuses || statusMarkerPresent(item.Text)
	}
	if !checks.Structural.CanonicalMethodPath {
		checks.Structural.Missing = append(checks.Structural.Missing, "canonical_method_path")
	}
	if !checks.Structural.Auth {
		checks.Structural.Missing = append(checks.Structural.Missing, "auth")
	}
	if requestRequired && !checks.Structural.Request {
		checks.Structural.Missing = append(checks.Structural.Missing, "request")
	}
	if !checks.Structural.Response {
		checks.Structural.Missing = append(checks.Structural.Missing, "response")
	}
	if !checks.Structural.Statuses {
		checks.Structural.Missing = append(checks.Structural.Missing, "statuses")
	}
	return checks
}

func markerPresent(text string, markers ...string) bool {
	for _, marker := range markers {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

func statusMarkerPresent(text string) bool {
	lower := strings.ToLower(text)
	return strings.Contains(lower, "| status |") || strings.Contains(lower, "**status") || statusPattern.MatchString(lower) || httpStatusPattern.MatchString(lower)
}

type summary struct {
	APIOperations      int `json:"api_operations"`
	APIExactDocs       int `json:"api_exact_docs"`
	APIResourceDocs    int `json:"api_resource_docs"`
	APIMissingDocs     int `json:"api_missing_docs"`
	CLIOperations      int `json:"cli_operations"`
	CLIOnlyRootDocs    int `json:"cli_only_root_docs"`
	CLIExactDocs       int `json:"cli_exact_docs"`
	CLIRootDocsPresent int `json:"cli_root_docs_present"`
	CLIRootDocsMissing int `json:"cli_root_docs_missing"`
	APIWithTestSignals int `json:"api_with_test_signals"`
	// APIWithoutCLI counts public paths no cmd/crewship source builds and no
	// exemption excuses. "Every API endpoint gets a CLI command" was a rule
	// with no counter until 2026-09-15; five September routes had none.
	APIWithoutCLI    int `json:"api_without_cli"`
	APIExemptFromCLI int `json:"api_exempt_from_cli"`
	// APIOperationsWithoutCLI is what -strict enforces: operations no CLI
	// request sends with their method, and no exemption excuses. Until
	// 2026-10-29 only paths were compared, and fifteen operations on paths
	// the CLI reached with another method had no command.
	APIOperationsWithoutCLI    int `json:"api_operations_without_cli"`
	APIOperationsExemptFromCLI int `json:"api_operations_exempt_from_cli"`
	// APIOperationsCLIPathOnly are covered only by calls whose method could
	// not be read (path-level coverage); CLIMethodUnknownSites counts those
	// calls in the CLI source.
	APIOperationsCLIPathOnly       int `json:"api_operations_cli_path_only"`
	CLIMethodUnknownSites          int `json:"cli_method_unknown_sites"`
	APIWithConcreteResponseSchemas int `json:"api_with_concrete_response_schemas"`
	APIGenericResponseSchemas      int `json:"api_generic_response_schemas"`
	APIWithRequestBodies           int `json:"api_with_request_bodies"`
	APIWithConcreteJSONRequests    int `json:"api_with_concrete_json_requests"`
	APIGenericJSONRequests         int `json:"api_generic_json_requests"`
	APINonJSONRequestBodies        int `json:"api_non_json_request_bodies"`
	CLIWithTestSignals             int `json:"cli_with_test_signals"`
	CLIWithFlags                   int `json:"cli_with_flags"`
	CLIWithAllFlagsDocumented      int `json:"cli_with_all_flags_documented"`
	CLIMissingFlagDocs             int `json:"cli_missing_flag_docs"`
	// CLIFlagsOutsideSection counts flags documented only under another
	// command's heading; CLIFlagsOutsideSectionNew is the subset the baseline
	// file does not tolerate, and is what -strict enforces.
	CLIFlagsOutsideSection    int `json:"cli_flags_outside_section"`
	CLIFlagsOutsideSectionNew int `json:"cli_flags_outside_section_new"`
	// APIContractGaps counts operations whose docs are missing at least one
	// of the four structural markers (auth, request, response, statuses).
	// The release audit CLAIMED this was zero; without a counter the claim
	// could not be checked by anything but a human reading 532 rows.
	APIContractGaps             int `json:"api_contract_gaps"`
	EnvironmentVariables        int `json:"environment_variables"`
	EnvironmentVariablesMissing int `json:"environment_variables_missing"`
	ManifestKinds               int `json:"manifest_kinds"`
	ManifestKindsMissing        int `json:"manifest_kinds_missing"`
	DocsCommandsMissing         int `json:"docs_commands_missing"`
	DocsAPIPathsMissing         int `json:"docs_api_paths_missing"`
	DocsEnvMissing              int `json:"docs_environment_variables_missing"`
	DocsKindsMissing            int `json:"docs_manifest_kinds_missing"`
	DocsFlagsMissing            int `json:"docs_flags_missing"`
}

func main() {
	var openAPIFile string
	var commandsFile string
	var strict bool
	flag.StringVar(&openAPIFile, "openapi", openAPIPath, "generated OpenAPI document")
	flag.StringVar(&commandsFile, "commands", "", "CLI command manifest JSON; empty runs crewship commands --builtins-only --format json")
	flag.BoolVar(&strict, "strict", false, "exit non-zero when any documentation gap is present (CI gate)")
	flag.Parse()

	if err := run(openAPIFile, commandsFile, strict); err != nil {
		fmt.Fprintln(os.Stderr, "docs-inventory:", err)
		os.Exit(1)
	}
}

// gate is one invariant -strict enforces: a summary counter that must be
// zero, and the name a reader would recognise it by.
//
// The audit that produced this tool reported 100% coverage as a point-in-time
// snapshot with nothing holding it there, which is the same shape of defect
// as a green check that never ran: the next PR could add an undocumented
// route and no signal would fire. -strict turns each published number into a
// ratchet.
type gate struct {
	name  string
	count func(summary) int
	// detail lists the offending rows, so CI says which operation to fix
	// rather than only how many are wrong.
	detail func(report) []string
}

func strictGates() []gate {
	return []gate{
		{"API operations with no documentation", func(s summary) int { return s.APIMissingDocs },
			func(r report) []string {
				return apiRowsWhere(r, func(rec apiRecord) bool { return rec.Status == "missing_docs" })
			}},
		{"API operations missing structural contract evidence", func(s summary) int { return s.APIContractGaps },
			func(r report) []string {
				return apiRowsWhere(r, func(rec apiRecord) bool { return len(rec.Contract.Structural.Missing) > 0 })
			}},
		{"API operations with no CLI command for their method (add one under cmd/crewship, or a reasoned `[METHOD ]/api/...` line to " + cliParityExemptionsPath + ")", func(s summary) int { return s.APIOperationsWithoutCLI },
			func(r report) []string {
				return apiRowsWhere(r, func(rec apiRecord) bool { return rec.CLIParity == cliParityMissing })
			}},
		// A method-unknown call covers every method on its path — the
		// fallback that keeps the gate from reporting gaps it cannot prove.
		// It is free at zero and must not grow back silently.
		{"CLI request calls whose HTTP method the parity reader cannot determine (pass a literal or http.MethodX, or teach scripts/docs-inventory/cliparity.go the pattern)", func(s summary) int { return s.CLIMethodUnknownSites },
			func(r report) []string { return r.cliMethodUnknownSites }},
		{"API operations with a generic response schema", func(s summary) int { return s.APIGenericResponseSchemas },
			func(r report) []string {
				return apiRowsWhere(r, func(rec apiRecord) bool { return rec.GenericResponseSchema })
			}},
		{"API operations with a generic JSON request schema", func(s summary) int { return s.APIGenericJSONRequests },
			func(r report) []string {
				return apiRowsWhere(r, func(rec apiRecord) bool { return rec.GenericJSONRequest })
			}},
		{"CLI commands with no documentation page", func(s summary) int { return s.CLIRootDocsMissing },
			func(r report) []string {
				return cliRowsWhere(r, func(rec cliRecord) bool {
					return rec.Status != "documented_root" && rec.Status != "documented_exact"
				})
			}},
		{"CLI commands without an exact invocation in docs/cli", func(s summary) int { return s.CLIOnlyRootDocs },
			func(r report) []string {
				return cliRowsWhere(r, func(rec cliRecord) bool { return rec.Status == "documented_root" })
			}},
		{"CLI commands with undocumented flags", func(s summary) int { return s.CLIMissingFlagDocs },
			func(r report) []string {
				return cliRowsWhere(r, func(rec cliRecord) bool { return len(rec.MissingFlags) > 0 })
			}},
		{"CLI flags documented only under another command's heading (move the flag into the command's section of docs/cli/<root>.mdx)", func(s summary) int { return s.CLIFlagsOutsideSectionNew },
			func(r report) []string { return r.flagSectionMissesNew }},
		{"environment variables with no documentation", func(s summary) int { return s.EnvironmentVariablesMissing },
			func(r report) []string {
				return surfaceRowsWhere(r.Env, func(rec surfaceRecord) bool { return rec.Status == "missing_docs" })
			}},
		{"manifest kinds with no documentation", func(s summary) int { return s.ManifestKindsMissing },
			func(r report) []string {
				return surfaceRowsWhere(r.Manifest, func(rec surfaceRecord) bool { return rec.Status == "missing_docs" })
			}},
		{"docs command references missing from the CLI manifest", func(s summary) int { return s.DocsCommandsMissing },
			func(r report) []string { return r.Reverse.missingRows("command") }},
		{"docs API paths missing from the OpenAPI inventory", func(s summary) int { return s.DocsAPIPathsMissing },
			func(r report) []string { return r.Reverse.missingRows("API path") }},
		{"docs environment variables missing from the source inventory", func(s summary) int { return s.DocsEnvMissing },
			func(r report) []string { return r.Reverse.missingRows("environment variable") }},
		{"docs manifest kinds missing from the source inventory", func(s summary) int { return s.DocsKindsMissing },
			func(r report) []string { return r.Reverse.missingRows("manifest kind") }},
		{"docs flags missing from the CLI manifest", func(s summary) int { return s.DocsFlagsMissing },
			func(r report) []string { return r.Reverse.missingRows("flag") }},
	}
}

func surfaceRowsWhere(records []surfaceRecord, match func(surfaceRecord) bool) []string {
	var out []string
	for _, rec := range records {
		if match(rec) {
			out = append(out, rec.Name)
		}
	}
	return out
}

func apiRowsWhere(r report, match func(apiRecord) bool) []string {
	var out []string
	for _, rec := range r.API {
		if match(rec) {
			out = append(out, rec.Method+" "+rec.Path)
		}
	}
	return out
}

func countPaths(records []apiRecord) int {
	seen := map[string]bool{}
	for _, rec := range records {
		seen[rec.Path] = true
	}
	return len(seen)
}

func cliRowsWhere(r report, match func(cliRecord) bool) []string {
	var out []string
	for _, rec := range r.CLI {
		if match(rec) {
			row := rec.Path
			if len(rec.MissingFlags) > 0 {
				row += " (--" + strings.Join(rec.MissingFlags, ", --") + ")"
			}
			out = append(out, row)
		}
	}
	return out
}

// enforce renders every violated gate, naming up to maxStrictRows offenders
// each. It reports how many were elided rather than truncating silently — a
// gate that hides its own scope is the thing this whole file is against.
const maxStrictRows = 20

func enforce(r report) error {
	var b strings.Builder
	violations := 0
	for _, g := range strictGates() {
		n := g.count(r.Summary)
		if n == 0 {
			continue
		}
		violations++
		fmt.Fprintf(&b, "\n  %s: %d\n", g.name, n)
		rows := g.detail(r)
		for i, row := range rows {
			if i == maxStrictRows {
				fmt.Fprintf(&b, "    … and %d more\n", len(rows)-maxStrictRows)
				break
			}
			fmt.Fprintf(&b, "    %s\n", row)
		}
	}
	if violations == 0 {
		return nil
	}
	return fmt.Errorf("strict mode: %d documentation gate(s) failed.%s\nDocument the rows above, then re-run 'make docs-inventory'", violations, b.String())
}

func run(openAPIFile, commandsFile string, strict bool) error {
	openAPI, err := readOpenAPI(openAPIFile)
	if err != nil {
		return err
	}
	manifest, err := readCommands(commandsFile)
	if err != nil {
		return err
	}
	docs, err := readDocs()
	if err != nil {
		return err
	}
	sources, tests, err := readSourceSignals()
	if err != nil {
		return err
	}

	shapes, err := cliPathShapes(sources)
	if err != nil {
		return err
	}
	exemptions, err := readCLIParityExemptions(cliParityExemptionsPath)
	if err != nil {
		return err
	}
	routes := specRoutes(openAPI)
	flagBaseline, err := readCLIFlagSectionBaseline(cliFlagSectionBaselinePath)
	if err != nil {
		return err
	}
	knownCommands, _ := commandInventory(manifest)
	docIndex := newCLIDocIndex(docs, knownCommands)
	variants := commandVariants(manifest)

	evidence := inventoryEndpointEvidence(docs)
	r := report{}
	for path, methods := range openAPI.Paths {
		for method, raw := range methods {
			if method == "parameters" {
				continue
			}
			var op openAPIOperation
			if err := json.Unmarshal(raw, &op); err != nil {
				return fmt.Errorf("decode OpenAPI operation %s %s: %w", method, path, err)
			}
			tag := first(op.Tags)
			if tag == "" {
				tag = apiResource(path)
			}
			rec := apiRecord{Method: strings.ToUpper(method), Path: path, OperationID: op.OperationID, Tag: tag}
			rec.SourceFile = sourceFor(path, sources)
			rec.ExactDocs = docsContaining(path, docs)
			resourcePage := filepath.ToSlash(filepath.Join("docs/api-reference", tag+".mdx"))
			if hasDoc(resourcePage, docs) {
				rec.ResourceDocs = []string{resourcePage}
			}
			switch {
			case len(rec.ExactDocs) > 0:
				rec.Status = "documented_exact"
			case len(rec.ResourceDocs) > 0:
				rec.Status = "documented_resource"
			default:
				rec.Status = "missing_docs"
			}
			rec.TestSignals = testContaining(path, tests)
			rec.CLICallers, rec.CLIMethodUnknown = cliCallers(rec.Method, path, shapes, routes)
			rec.CLIParity = cliParityFor(rec.Method, path, rec.CLICallers, exemptions)
			rec.Contract = contractFor(rec.Method, path, evidence, rec.SourceFile, rec.TestSignals, op.RequestBody != nil || len(op.Parameters) > 0)
			r.API = append(r.API, rec)
			// Same classifier the published figures are derived through, so the
			// report rows and the sentence in openapi.mdx cannot disagree.
			schema := classifySchemas(op)
			rec.ConcreteResponseSchema = schema.ConcreteResponseSchema
			rec.GenericResponseSchema = schema.GenericResponseSchema
			rec.RequestBodyPresent = schema.RequestBodyPresent
			rec.ConcreteJSONRequest = schema.ConcreteJSONRequest
			rec.GenericJSONRequest = schema.GenericJSONRequest
			rec.NonJSONRequestMedia = schema.NonJSONRequestMedia
			r.API[len(r.API)-1] = rec
		}
	}
	sort.Slice(r.API, func(i, j int) bool {
		if r.API[i].Path != r.API[j].Path {
			return r.API[i].Path < r.API[j].Path
		}
		return r.API[i].Method < r.API[j].Method
	})

	var walk func([]commandNode)
	walk = func(nodes []commandNode) {
		for _, node := range nodes {
			root := strings.Fields(node.Path)
			if len(root) == 0 {
				continue
			}
			rootPage := filepath.ToSlash(filepath.Join("docs/cli", root[0]+".mdx"))
			rec := cliRecord{Path: node.Path, Use: node.Use, Short: node.Short, Aliases: node.Aliases, Root: root[0]}
			for _, flag := range node.Flags {
				rec.Flags = append(rec.Flags, flag.Name)
			}
			rec.ExactDocs = cliDocsContainingCommand(node, docs)
			if hasDoc(rootPage, docs) {
				rec.RootDocs = []string{rootPage}
				switch {
				case len(rec.ExactDocs) > 0:
					rec.Status = "documented_exact"
				default:
					rec.Status = "documented_root"
				}
			} else {
				switch {
				case len(rec.ExactDocs) > 0:
					rec.Status = "documented_exact_no_root"
				default:
					rec.Status = "missing_root_docs"
				}
			}
			rec.TestSignals = cliTestSignals(node, tests)
			rec.DocumentedFlags, rec.MissingFlags = cliFlagEvidence(node, rec.ExactDocs, rec.RootDocs, docs)
			rec.FlagsOutsideSection = cliFlagSectionEvidence(node, variants[node.Path], rec.MissingFlags, docIndex)
			r.CLI = append(r.CLI, rec)
			walk(node.Commands)
		}
	}
	walk(manifest.Commands)
	sort.Slice(r.CLI, func(i, j int) bool { return r.CLI[i].Path < r.CLI[j].Path })
	r.Env = inventoryEnvironmentVariables(sources, docs)
	r.Manifest, err = inventoryManifestKinds(sources, docs)
	if err != nil {
		return err
	}
	r.Reverse = inventoryDocsToCode(openAPI, manifest, docs, r.Env, r.Manifest)
	r.flagSectionMissesNew = newFlagSectionMisses(r.CLI, flagBaseline)
	r.cliMethodUnknownSites = cliMethodUnknownSites(shapes)
	r.Summary = summarize(r)

	if err := os.MkdirAll(reportDir, 0o755); err != nil {
		return fmt.Errorf("create report directory: %w", err)
	}
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := os.WriteFile(jsonReport, data, 0o644); err != nil {
		return fmt.Errorf("write %s: %w", jsonReport, err)
	}
	if err := os.WriteFile(markdownReport, []byte(markdown(r)), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", markdownReport, err)
	}
	fmt.Printf("docs-inventory: %d API operations, %d CLI commands\n", len(r.API), len(r.CLI))
	fmt.Printf("docs-inventory: %s\n", cliParitySummaryLine(r))
	for _, stale := range staleCLIParityExemptions(exemptions, r.API) {
		fmt.Printf("docs-inventory: notice: %s\n", stale)
	}
	fmt.Printf("docs-inventory: flag sections %d flags documented only under another command's heading, %d of them not in the baseline\n", r.Summary.CLIFlagsOutsideSection, r.Summary.CLIFlagsOutsideSectionNew)
	for _, stale := range staleFlagSectionBaseline(r.CLI, flagBaseline) {
		fmt.Printf("docs-inventory: notice: %s\n", stale)
	}
	fmt.Printf("docs-inventory: wrote %s and %s\n", jsonReport, markdownReport)
	// Reports are written before the gate runs: a failing CI job should still
	// leave the regenerated inventory on disk for the operator to read.
	if strict {
		if err := enforce(r); err != nil {
			return err
		}
		fmt.Println("docs-inventory: strict mode — every documentation gate is clean.")
	}
	return nil
}

func inventoryEnvironmentVariables(sources, docs []docFile) []surfaceRecord {
	seen := map[string]bool{}
	for _, source := range sources {
		for _, name := range envNamePattern.FindAllString(source.Text, -1) {
			if !strings.HasSuffix(name, "_") {
				seen[name] = true
			}
		}
	}
	var names []string
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	result := make([]surfaceRecord, 0, len(names))
	for _, name := range names {
		rec := surfaceRecord{Name: name, Docs: docsContainingToken(name, docs), Status: "missing_docs"}
		if len(rec.Docs) > 0 {
			rec.Status = "documented"
		}
		result = append(result, rec)
	}
	return result
}

func inventoryManifestKinds(sources, docs []docFile) ([]surfaceRecord, error) {
	seen := map[string]bool{}
	for _, source := range sources {
		if source.Path != manifestKindSourcePath {
			continue
		}
		for _, match := range manifestKindsPattern.FindAllStringSubmatch(source.Text, -1) {
			if name := strings.TrimSpace(match[1]); name != "" {
				seen[name] = true
			}
		}
	}
	// An empty roster is this tool being broken, not the documentation being
	// wrong. Reported as a docs gap it accuses every page that correctly names
	// a kind; reported here it names the one file to go and look at.
	if len(seen) == 0 {
		return nil, fmt.Errorf(
			"no manifest kinds found in %s — the Kind* declarations moved or were reshaped, "+
				"so this gate has nothing to check documentation against", manifestKindSourcePath)
	}

	var names []string
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	result := make([]surfaceRecord, 0, len(names))
	for _, name := range names {
		rec := surfaceRecord{Name: name, Docs: docsContainingToken(name, docs), Status: "missing_docs"}
		if len(rec.Docs) > 0 {
			rec.Status = "documented"
		}
		result = append(result, rec)
	}
	return result, nil
}

func docsContainingToken(needle string, docs []docFile) []string {
	var result []string
	for _, doc := range docs {
		if tokenMentioned(doc.Text, needle) {
			result = append(result, doc.Path)
		}
	}
	return result
}

func tokenMentioned(text, needle string) bool {
	if needle == "" {
		return false
	}
	for offset := 0; offset < len(text); {
		idx := strings.Index(text[offset:], needle)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(needle)
		if (start == 0 || !isTokenByte(text[start-1])) && (end == len(text) || !isTokenByte(text[end])) {
			return true
		}
		offset = start + 1
	}
	return false
}

func isTokenByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '_' || b == '-'
}

// classifySchemas is the single place an operation's schema quality is decided.
//
// It exists because the same six judgements were about to be made twice — once
// while building the per-operation rows of the report, once while deriving the
// figures docs/api-reference/openapi.mdx quotes — and "these two agree" would
// then have been a comment rather than a fact. That is precisely the defect
// #2086 is about, one level up: the MDX claimed "513 of 536 operations … 184
// request bodies" long after the spec reached 588, while the generated report
// beside it carried the right numbers, and nothing compared them.
//
// So run() and schemaStats both call this. A change to any predicate moves both
// readings together, and cannot silently move only the published one.
func classifySchemas(op openAPIOperation) (rec apiRecord) {
	rec.ConcreteResponseSchema = hasConcreteSuccessSchema(op.Responses)
	rec.GenericResponseSchema = !rec.ConcreteResponseSchema && hasSuccessSchema(op.Responses)
	rec.RequestBodyPresent = op.RequestBody != nil
	if op.RequestBody == nil {
		return rec
	}
	if jsonBody, ok := op.RequestBody.Content["application/json"]; ok {
		rec.ConcreteJSONRequest = isConcreteSchema(jsonBody.Schema)
		rec.GenericJSONRequest = !rec.ConcreteJSONRequest
	}
	for media := range op.RequestBody.Content {
		if media != "application/json" {
			rec.NonJSONRequestMedia = append(rec.NonJSONRequestMedia, media)
		}
	}
	sort.Strings(rec.NonJSONRequestMedia)
	return rec
}

// specSchemaStats are the schema-quality figures the generated report prints
// and docs/api-reference/openapi.mdx quotes in prose.
type specSchemaStats struct {
	Operations           int
	NamedResponses       int
	GenericResponses     int
	NoSuccessBody        int
	RequestBodies        int
	ConcreteJSONRequests int
	NonJSONRequestBodies int
	GenericJSONRequests  int
}

// schemaStats derives the figures straight from the generated spec, through the
// same classifySchemas the report rows go through and the same `parameters`
// skip run() applies, so the counted population is identical too.
//
// NoSuccessBody is the one figure the report does not itself print. It is the
// residual — neither a concrete nor a generic 2xx schema — and it is derived
// here rather than subtracted in prose, so it cannot be a stale hand-computed
// difference of two numbers that have since moved.
func schemaStats(doc openAPIDocument) (specSchemaStats, error) {
	var s specSchemaStats
	for path, methods := range doc.Paths {
		for method, raw := range methods {
			if method == "parameters" {
				continue
			}
			var op openAPIOperation
			if err := json.Unmarshal(raw, &op); err != nil {
				return s, fmt.Errorf("decode OpenAPI operation %s %s: %w", method, path, err)
			}
			rec := classifySchemas(op)
			s.Operations++
			switch {
			case rec.ConcreteResponseSchema:
				s.NamedResponses++
			case rec.GenericResponseSchema:
				s.GenericResponses++
			default:
				s.NoSuccessBody++
			}
			if !rec.RequestBodyPresent {
				continue
			}
			s.RequestBodies++
			if rec.ConcreteJSONRequest {
				s.ConcreteJSONRequests++
			}
			if rec.GenericJSONRequest {
				s.GenericJSONRequests++
			}
			if len(rec.NonJSONRequestMedia) > 0 {
				s.NonJSONRequestBodies++
			}
		}
	}
	return s, nil
}

func hasSuccessSchema(responses map[string]openAPIResponse) bool {
	for status, response := range responses {
		if !strings.HasPrefix(status, "2") {
			continue
		}
		for _, media := range response.Content {
			if len(media.Schema) > 0 {
				return true
			}
		}
	}
	return false
}

func hasConcreteSuccessSchema(responses map[string]openAPIResponse) bool {
	for status, response := range responses {
		if !strings.HasPrefix(status, "2") {
			continue
		}
		for _, media := range response.Content {
			if isConcreteSchema(media.Schema) {
				return true
			}
		}
	}
	return false
}

func isConcreteSchema(schema map[string]json.RawMessage) bool {
	if len(schema) == 0 {
		return false
	}
	if _, refSchema := schema["$ref"]; refSchema {
		return true
	}
	if typ, ok := rawString(schema["type"]); ok && typ != "object" {
		return true
	}
	for _, key := range []string{"properties", "items", "additionalProperties", "oneOf", "anyOf", "allOf", "enum", "format"} {
		if _, ok := schema[key]; ok {
			return true
		}
	}
	return false
}

func rawString(raw json.RawMessage) (string, bool) {
	var value string
	if len(raw) == 0 || json.Unmarshal(raw, &value) != nil {
		return "", false
	}
	return value, true
}

func readOpenAPI(name string) (openAPIDocument, error) {
	data, err := os.ReadFile(name)
	if err != nil {
		return openAPIDocument{}, fmt.Errorf("read %s: %w", name, err)
	}
	var doc openAPIDocument
	if err := json.Unmarshal(data, &doc); err != nil {
		return doc, fmt.Errorf("decode %s: %w", name, err)
	}
	return doc, nil
}

func readCommands(name string) (commandManifest, error) {
	var data []byte
	var err error
	if name != "" {
		data, err = os.ReadFile(name)
	} else {
		cmd := exec.Command("go", "run", "./cmd/crewship", "commands", "--builtins-only", "--format", "json")
		data, err = cmd.Output()
		if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				return commandManifest{}, fmt.Errorf("run CLI command manifest: %w: %s", err, exitErr.Stderr)
			}
			return commandManifest{}, fmt.Errorf("run CLI command manifest: %w", err)
		}
	}
	if err != nil {
		return commandManifest{}, fmt.Errorf("read command manifest: %w", err)
	}
	var manifest commandManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return manifest, fmt.Errorf("decode command manifest: %w", err)
	}
	return manifest, nil
}

func readDocs() ([]docFile, error) {
	var docs []docFile
	err := filepath.Walk(docsRoot, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() || !strings.HasSuffix(path, ".md") && !strings.HasSuffix(path, ".mdx") {
			return nil
		}
		slashPath := filepath.ToSlash(path)
		if slashPath == reportDir || strings.HasPrefix(slashPath, reportDir+"/") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		docs = append(docs, docFile{Path: filepath.ToSlash(path), Text: string(data)})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read docs: %w", err)
	}
	sort.Slice(docs, func(i, j int) bool { return docs[i].Path < docs[j].Path })
	return docs, nil
}

func readSourceSignals() ([]docFile, []docFile, error) {
	var sources, tests []docFile
	// Do not walk the repository root: node_modules and generated assets make
	// that needlessly expensive. These are the source roots that can contain
	// API or CLI registrations/tests, plus installer/service source that owns
	// documented environment variables.
	for _, root := range []string{"internal", "cmd", "scripts", "tools", "web", "packaging", "docker"} {
		err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if info.IsDir() || !isInventorySourceFile(filepath.ToSlash(path)) {
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			file := docFile{Path: filepath.ToSlash(path), Text: string(data)}
			if strings.HasSuffix(path, "_test.go") {
				tests = append(tests, file)
			}
			// Keep every non-test source here: API source lookup is a consumer of
			// this list, and the inventory derives environment variables and
			// manifest kinds from it.
			if !strings.HasSuffix(path, "_test.go") {
				sources = append(sources, file)
			}
			return nil
		})
		if err != nil {
			return nil, nil, fmt.Errorf("read Go source root %s: %w", root, err)
		}
	}
	sort.Slice(sources, func(i, j int) bool { return sources[i].Path < sources[j].Path })
	sort.Slice(tests, func(i, j int) bool { return tests[i].Path < tests[j].Path })
	return sources, tests, nil
}

func isInventorySourceFile(name string) bool {
	if strings.HasSuffix(name, ".go") {
		return true
	}
	return name == "scripts/install.sh" || name == "packaging/crewship.env.example" || name == "docker/docker-compose.managed.yml"
}

func sourceFor(path string, sources []docFile) string {
	for _, source := range sources {
		if strings.Contains(source.Text, `"`+path+`"`) || strings.Contains(source.Text, `"`+path+`",`) {
			return source.Path
		}
	}
	return ""
}

func docsContaining(needle string, docs []docFile) []string {
	return docsContainingWithin(needle, "", docs)
}

func docsContainingWithin(needle, prefix string, docs []docFile) []string {
	if needle == "" {
		return nil
	}
	var result []string
	for _, doc := range docs {
		if prefix != "" && !strings.HasPrefix(doc.Path, prefix) {
			continue
		}
		if strings.Contains(doc.Text, needle) {
			result = appendUnique(result, doc.Path)
		}
	}
	return result
}

func cliDocsContainingCommand(node commandNode, docs []docFile) []string {
	if node.Path == "" {
		return nil
	}
	// Bare words such as "get" or "status" occur on many pages. Count only
	// executable-looking references that include the CLI name and full path.
	return docsContainingWithin("crewship "+node.Path, "docs/cli/", docs)
}

func cliFlagEvidence(node commandNode, exactDocs, rootDocs []string, docs []docFile) (documented, missing []string) {
	if len(node.Flags) == 0 {
		return nil, nil
	}
	paths := append(append([]string{}, exactDocs...), rootDocs...)
	for _, flag := range node.Flags {
		found := false
		for _, path := range paths {
			for _, doc := range docs {
				if doc.Path == path && flagMentioned(doc.Text, flag.Name) {
					found = true
					break
				}
			}
			if found {
				break
			}
		}
		if found {
			documented = append(documented, flag.Name)
		} else {
			missing = append(missing, flag.Name)
		}
	}
	return documented, missing
}

// flagMentioned reports whether text documents the flag `--name` itself,
// rather than merely containing it as the prefix of a longer flag.
//
// A plain strings.Contains inflates the coverage number in exactly the case
// this repo has: `--server` and `--server-allow-mismatch` are both global
// flags on every command, so a page that documents only the latter satisfied
// the former too, and "343/343 commands document all flags" could be true
// while `--server` appeared on no page at all. The boundary is checked on
// both sides — a longer flag name must not match a shorter one, and a match
// inside a word (or after another dash) is not a mention.
func flagMentioned(text, name string) bool {
	needle := "--" + name
	for offset := 0; offset < len(text); {
		idx := strings.Index(text[offset:], needle)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(needle)
		leftOK := start == 0 || !isFlagNameByte(text[start-1])
		rightOK := end == len(text) || !isFlagNameByte(text[end])
		if leftOK && rightOK {
			return true
		}
		offset = start + 1
	}
	return false
}

// isFlagNameByte reports whether b can appear inside a long-flag name (or is
// the dash that would make the surrounding token a different flag).
func isFlagNameByte(b byte) bool {
	switch {
	case b >= 'a' && b <= 'z', b >= 'A' && b <= 'Z', b >= '0' && b <= '9':
		return true
	case b == '-', b == '_':
		return true
	}
	return false
}

func appendUnique(values []string, additions ...string) []string {
	seen := make(map[string]bool, len(values)+len(additions))
	for _, value := range values {
		seen[value] = true
	}
	for _, value := range additions {
		if !seen[value] {
			values = append(values, value)
			seen[value] = true
		}
	}
	return values
}

func testContaining(needle string, tests []docFile) []string {
	var result []string
	for _, test := range tests {
		if strings.Contains(test.Text, needle) || strings.Contains(test.Text, strings.ReplaceAll(needle, "/api/v1", "")) {
			result = append(result, test.Path)
		}
	}
	return limitSignals(result)
}

func cliTestSignals(node commandNode, tests []docFile) []string {
	root := first(strings.Fields(node.Path))
	var result []string
	for _, test := range tests {
		if !strings.HasPrefix(test.Path, "cmd/crewship/") {
			continue
		}
		base := filepath.Base(test.Path)
		rootFileSignal := strings.Contains(base, "cmd_"+strings.ReplaceAll(root, "-", "_"))
		exactSignal := strings.Contains(test.Text, `"`+node.Path+`"`) ||
			strings.Contains(test.Text, "`"+node.Path+"`") ||
			(node.Use != "" && strings.Contains(test.Text, `"`+node.Use+`"`))
		if rootFileSignal || exactSignal {
			result = append(result, test.Path)
		}
	}
	return limitSignals(result)
}

func limitSignals(values []string) []string {
	if len(values) <= 8 {
		return values
	}
	return append(values[:8:8], "…")
}

func hasDoc(path string, docs []docFile) bool {
	for _, doc := range docs {
		if doc.Path == path {
			return true
		}
	}
	return false
}

func apiResource(path string) string {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	for i, part := range parts {
		if part == "v1" && i+1 < len(parts) {
			if parts[i+1] == "internal" && i+2 < len(parts) {
				return parts[i+2]
			}
			return parts[i+1]
		}
	}
	if len(parts) >= 2 && parts[0] == "api" {
		return parts[1]
	}
	return first(parts)
}

func summarize(r report) summary {
	s := summary{APIOperations: len(r.API), CLIOperations: len(r.CLI)}
	s.EnvironmentVariables = len(r.Env)
	s.ManifestKinds = len(r.Manifest)
	s.DocsCommandsMissing = r.Reverse.MissingCommands
	s.DocsAPIPathsMissing = r.Reverse.MissingAPIPaths
	s.DocsEnvMissing = r.Reverse.MissingEnv
	s.DocsKindsMissing = r.Reverse.MissingKinds
	s.DocsFlagsMissing = r.Reverse.MissingFlags
	s.CLIFlagsOutsideSectionNew = len(r.flagSectionMissesNew)
	for _, rec := range r.Env {
		if rec.Status == "missing_docs" {
			s.EnvironmentVariablesMissing++
		}
	}
	for _, rec := range r.Manifest {
		if rec.Status == "missing_docs" {
			s.ManifestKindsMissing++
		}
	}
	// parityCounted is each path's status: covered when any operation is,
	// otherwise missing when any operation is, otherwise exempt.
	parityCounted := map[string]string{}
	for _, rec := range r.API {
		switch rec.Status {
		case "documented_exact":
			s.APIExactDocs++
		case "documented_resource":
			s.APIResourceDocs++
		case "missing_docs":
			s.APIMissingDocs++
		}
		if len(rec.TestSignals) > 0 {
			s.APIWithTestSignals++
		}
		// Operations are what -strict enforces; the per-path figures below
		// keep the older, coarser count of paths no command reaches at all.
		switch rec.CLIParity {
		case cliParityMissing:
			s.APIOperationsWithoutCLI++
		case cliParityExempt:
			s.APIOperationsExemptFromCLI++
		case cliParityCovered:
			if rec.CLIMethodUnknown {
				s.APIOperationsCLIPathOnly++
			}
		}
		if parityCounted[rec.Path] == "" || rec.CLIParity == cliParityCovered || (rec.CLIParity == cliParityMissing && parityCounted[rec.Path] == cliParityExempt) {
			parityCounted[rec.Path] = rec.CLIParity
		}
		if rec.ConcreteResponseSchema {
			s.APIWithConcreteResponseSchemas++
		}
		if rec.GenericResponseSchema {
			s.APIGenericResponseSchemas++
		}
		if rec.RequestBodyPresent {
			s.APIWithRequestBodies++
		}
		if rec.ConcreteJSONRequest {
			s.APIWithConcreteJSONRequests++
		}
		if rec.GenericJSONRequest {
			s.APIGenericJSONRequests++
		}
		if len(rec.NonJSONRequestMedia) > 0 {
			s.APINonJSONRequestBodies++
		}
		if len(rec.Contract.Structural.Missing) > 0 {
			s.APIContractGaps++
		}
	}
	for _, status := range parityCounted {
		switch status {
		case cliParityMissing:
			s.APIWithoutCLI++
		case cliParityExempt:
			s.APIExemptFromCLI++
		}
	}
	s.CLIMethodUnknownSites = len(r.cliMethodUnknownSites)
	for _, rec := range r.CLI {
		if rec.Status == "documented_root" {
			s.CLIOnlyRootDocs++
		}
		if rec.Status == "documented_exact" || rec.Status == "documented_root" || rec.Status == "documented_exact_no_root" {
			if len(rec.ExactDocs) > 0 {
				s.CLIExactDocs++
			}
		}
		if rec.Status == "documented_root" || rec.Status == "documented_exact" {
			s.CLIRootDocsPresent++
		} else {
			s.CLIRootDocsMissing++
		}
		if len(rec.TestSignals) > 0 {
			s.CLIWithTestSignals++
		}
		if len(rec.Flags) > 0 {
			s.CLIWithFlags++
			if len(rec.MissingFlags) == 0 {
				s.CLIWithAllFlagsDocumented++
			} else {
				s.CLIMissingFlagDocs++
			}
			s.CLIFlagsOutsideSection += len(rec.FlagsOutsideSection)
		}
	}
	return s
}

func markdown(r report) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Release 1.0 API/CLI documentation inventory\n\n")
	fmt.Fprintf(&b, "This report is generated by `go run ./scripts/docs-inventory`; identical inputs produce identical output. The machine-readable full inventory is next to this file as `release-1-0-api-cli-inventory.json`.\n\n")
	fmt.Fprintf(&b, "## Summary\n\n")
	fmt.Fprintf(&b, "| Surface | Count | Documentation signal | Test signal |\n|---|---:|---|---|\n")
	fmt.Fprintf(&b, "| API operations | %d | %d exact, %d resource-level, %d missing | %d with a test signal |\n", r.Summary.APIOperations, r.Summary.APIExactDocs, r.Summary.APIResourceDocs, r.Summary.APIMissingDocs, r.Summary.APIWithTestSignals)
	fmt.Fprintf(&b, "| CLI commands | %d | %d exact mentions, %d root pages present, %d root pages missing | %d with a test signal |\n\n", r.Summary.CLIOperations, r.Summary.CLIExactDocs, r.Summary.CLIRootDocsPresent, r.Summary.CLIRootDocsMissing, r.Summary.CLIWithTestSignals)
	fmt.Fprintf(&b, "Response schema quality: %d API operations have a concrete 2xx schema; %d still use the generic object fallback.\n\n", r.Summary.APIWithConcreteResponseSchemas, r.Summary.APIGenericResponseSchemas)
	fmt.Fprintf(&b, "Request schema quality: %d operations have request bodies; %d have concrete JSON schemas, %d use non-JSON media types, and %d still use a generic JSON fallback.\n\n", r.Summary.APIWithRequestBodies, r.Summary.APIWithConcreteJSONRequests, r.Summary.APINonJSONRequestBodies, r.Summary.APIGenericJSONRequests)
	fmt.Fprintf(&b, "CLI flag quality: %d commands define flags; %d document all of their flags and %d still have undocumented flag(s).\n\n", r.Summary.CLIWithFlags, r.Summary.CLIWithAllFlagsDocumented, r.Summary.CLIMissingFlagDocs)
	fmt.Fprintf(&b, "CLI flag placement: %d flags are mentioned on their page but not in their command's own section or invocation; %d of those are not in `%s`.\n\n", r.Summary.CLIFlagsOutsideSection, r.Summary.CLIFlagsOutsideSectionNew, cliFlagSectionBaselinePath)
	fmt.Fprintf(&b, "CLI parity: %d API paths; %d have no `crewship` command and %d are exempt with a reason in `%s`. Of %d operations, %d have no command for their method and %d are exempt; %d are reached by path only, through %d request calls whose method could not be read.\n\n", countPaths(r.API), r.Summary.APIWithoutCLI, r.Summary.APIExemptFromCLI, cliParityExemptionsPath, len(r.API), r.Summary.APIOperationsWithoutCLI, r.Summary.APIOperationsExemptFromCLI, r.Summary.APIOperationsCLIPathOnly, r.Summary.CLIMethodUnknownSites)
	fmt.Fprintf(&b, "Environment variables: %d discovered, %d missing documentation. Manifest kinds: %d discovered, %d missing documentation.\n\n", r.Summary.EnvironmentVariables, r.Summary.EnvironmentVariablesMissing, r.Summary.ManifestKinds, r.Summary.ManifestKindsMissing)
	fmt.Fprintf(&b, "Docs → code references: %d commands, %d API paths, %d environment variables, %d manifest kinds, and %d flags; missing symbols: %d, %d, %d, %d, and %d respectively.\n\n", r.Reverse.CommandReferences, r.Reverse.APIPathReferences, r.Reverse.EnvReferences, r.Reverse.KindReferences, r.Reverse.FlagReferences, r.Reverse.MissingCommands, r.Reverse.MissingAPIPaths, r.Reverse.MissingEnv, r.Reverse.MissingKinds, r.Reverse.MissingFlags)

	fmt.Fprintf(&b, "## API operations needing attention\n\n")
	fmt.Fprintf(&b, "These are missing a resource-level API reference page, have no exact route mention, or have no `crewship` command (CLI column: cli, exempt, missing). Exactness is a review signal, not a final correctness verdict.\n\n")
	fmt.Fprintf(&b, "| Method | Path | Operation | Status | Missing structural fields | Source | Runtime/test signals | CLI |\n|---|---|---|---|---|---|---|---|\n")
	for _, rec := range r.API {
		if len(rec.Contract.Structural.Missing) == 0 && rec.Status == "documented_exact" && rec.CLIParity == cliParityCovered {
			continue
		}
		fmt.Fprintf(&b, "| `%s` | `%s` | `%s` | `%s` | %s | `%s` | %s | %s |\n", rec.Method, rec.Path, rec.OperationID, rec.Status, joinOrDash(rec.Contract.Structural.Missing), rec.SourceFile, joinOrDash(rec.Contract.SemanticRuntime.TestSignals), rec.CLIParity)
	}
	fmt.Fprintf(&b, "\n## CLI commands needing attention\n\n")
	fmt.Fprintf(&b, "| Command | Use | Status | Documentation | Tests | Flag gaps |\n|---|---|---|---|---|---|\n")
	for _, rec := range r.CLI {
		if (rec.Status == "documented_root" || rec.Status == "documented_exact") && len(rec.TestSignals) > 0 && len(rec.MissingFlags) == 0 && len(rec.FlagsOutsideSection) == 0 {
			continue
		}
		docs := appendUnique(append([]string{}, rec.ExactDocs...), rec.RootDocs...)
		missing := joinOrDash(rec.MissingFlags)
		fmt.Fprintf(&b, "| `%s` | `%s` | `%s` | %s | %s | missing flags: %s; outside section: %s |\n", rec.Path, rec.Use, rec.Status, joinOrDash(docs), joinOrDash(rec.TestSignals), missing, joinOrDash(rec.FlagsOutsideSection))
	}
	return b.String()
}

func joinOrDash(values []string) string {
	if len(values) == 0 {
		return "—"
	}
	return strings.Join(values, ", ")
}

func first(values []string) string {
	if len(values) == 0 {
		return ""
	}
	return values[0]
}
