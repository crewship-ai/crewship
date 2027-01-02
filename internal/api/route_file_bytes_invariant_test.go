package api

import (
	"go/scanner"
	"go/token"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// route_file_bytes_invariant_test.go — the enumerating test #2142 asks for.
//
// #2069 taught AgentFileDownload to refuse the six generated per-agent files
// that hold resolved MCP credentials. CrewFileDownload read the identical
// storage over a second HTTP door and never got the same check (#2142) — a
// hand-written list of "the download routes" would not have caught that,
// because the second door was never ON anyone's hand-written list; it just
// existed.
//
// So this discovers the surface instead of naming it: every handler in this
// package that answers a request with a Content-Disposition header — the
// marker every byte-streaming download here sets (AgentFileDownload,
// CrewFileDownload, AttachmentHandler.Download, MemoryPortabilityHandler.Export,
// BackupHandler.Download all do, and nothing else in the package does) — is a
// route that can return file bytes. Each one found must be classified,
// exactly like route_read_scope_invariant_test.go classifies every read
// route's workspace scoping:
//
//   - fileBytesFunnelHandlers: proxies to crewshipd's ONE files/download IPC
//     endpoint (internal/server/routes_files.go handleFileDownload), which
//     itself refuses the six protected files (TestHandleFileDownload_Refuses-
//     ProtectedAgentConfig_AnySlug in that package) — so any handler landing
//     here is covered by construction, present or future, without needing to
//     replicate the check by hand on every new door.
//   - fileBytesExemptHandlers: reads bytes from somewhere else entirely, with
//     a reason a reviewer can check.
//
// A new byte-streaming handler lands in neither bucket automatically — it
// fails here until someone puts it in one, on purpose, the same way a new
// mutation route with no role or a new read route with no workspace scope
// fails its own invariant instead of shipping silently open.

// handlerFuncSig matches an HTTP handler method definition: the shape every
// handler in this package uses; see TestFileBytesScanFindsKnownHandlers for
// the check that this is still true.
var handlerFuncSig = regexp.MustCompile(`^func \(\w+ \*(\w+)\) (\w+)\(w http\.ResponseWriter, r \*http\.Request\) \{`)

// fileBytesFunnelHandlers proxy to crewshipd's single files/download IPC
// endpoint, which is where the guard lives (internal/server/routes_files.go).
// Both also carry their OWN pre-IPC check, pinned separately by
// proxy_files_scope_test.go and proxy_files_crew_door_sec_test.go — the
// funnel is the backstop, not the only place the guarantee holds.
var fileBytesFunnelHandlers = map[string]string{
	"ProxyHandler.AgentFileDownload": "proxies to crewshipd's /crews/{id}/files/download funnel; also runs " +
		"its own pre-IPC isProtectedAgentConfigPath check (#2069)",
	"ProxyHandler.CrewFileDownload": "proxies to the same funnel; also runs its own pre-IPC " +
		"IsProtectedCrewConfigPath check (#2142)",
	"ProxyHandler.DownloadAgentChatAttachment": "proxies to the same funnel with the storage_key of a stored " +
		"attachment row of a chat the caller can read; also runs its own pre-IPC chatAttachmentKeyInChat check " +
		"(key under <crew>/.../attachments/<chatId>/, never a protected config path). A file saved as a newer version of the chat's " +
		"document is sent from artifact_version_blobs instead (chat_attachment_current.go), looked up by that same row, chat and workspace",
	"ProxyHandler.DownloadCrewSharedFile": "proxies to the same funnel with the storage_key of a stored chat " +
		"attachment row shared with this crew; loadCrewSharedFile (crew_shared_files.go) first requires the key " +
		"under <crew>/ and inside a chat attachments folder (chatAttachmentFolderChat), never a protected " +
		"config path, and the bytes are served only when they match the upload's sha256",
}

// fileBytesExemptHandlers answer with file bytes from somewhere other than
// the crew/agent output tree the six protected files live in. Adding an
// entry here is a claim that has to be checked against the handler's actual
// source, not assumed from its name.
var fileBytesExemptHandlers = map[string]string{
	"PipelineHandler.RoutineCalendarICS": "renders the calendar events from the database (schedules, pending starts, run rows) as text/calendar; it reads no file from crew or agent storage",
	"PipelineHandler.RunArtifacts": "reads an immutable workspace-scoped content-addressed blob after requireCrewReach on the row's " +
		"crew_id (the crew whose storage was read; unknown = OWNER/ADMIN only); snapshots are confined to that crew's " +
		"shared storage using os.Root and declaredSharedPath, which refuses the memory folder",
	"AttachmentHandler.Download": "reads a content-addressed blob keyed by workspace_id+sha256 " +
		"(readAttachmentBlob, attachments.go) — never touches the crew/agent output tree at all",
	"PageHandler.GetArtifactFile": "through serveArtifactFile: a content-addressed blob of the artifact version the caller may read; the digest must be in " +
		"that version's file list, and the bytes were copied through the guarded funnel when the file was added",
	"PageHandler.GetArtifactEntryPhoto": "through serveArtifactFile: one of the two cleaned copies of a photo of the row in the address, in an artifact the " +
		"caller may read; the server encoded the copy itself, so it holds pixels and no byte of the crew's file",
	"PageHandler.GetArtifactProposalPhoto": "through serveArtifactFile: one of the two cleaned copies of a photo an agent proposed. Only a person signed in " +
		"who may read the artifact now (artifactProposalReader refuses tokens and runs), and then only the owner, or whoever the proposal came from " +
		"(proposalsTx); ProposalPhotoFile checks both and that the digest is of this proposal in one transaction, on every request",
	"PageHandler.GetArtifactDrawing": "a PDF the server plotted from a DXF attached to the artifact version the caller may read, kept in artifact_drawings; " +
		"the path must be in that version's file list and the digest must be of its drawing",
	"PageHandler.GetClientPreviewFile": "through serveArtifactFile: the owner's preview of a client release; only the App's owner, and the digest must be in " +
		"the file list of the version they preview, of the PDF of a drawing it shows, or of a photo of a row clients may see",
	"PageHandler.GetClientFile": "through serveArtifactFile: a client link with a live session; the digest must be of a file of the released version " +
		"whose path the owner approved for clients, of the release's PDF of a drawing, or of a photo of a row the client sees",
	"MemoryPortabilityHandler.Export": "reads through memport.ReadSource(FormatCrewship); readCrewship " +
		"(memport/read.go) skips every source file whose extension isn't \".md\" — none of the six " +
		"protected files (.json / .toml) can ever match, regardless of which directory is read",
	"BackupHandler.Download": "requires the manage/admin role and streams a whole backup archive from an " +
		"admin-configured path (validateBackupPath) — a different subsystem entirely, not a per-file read " +
		"of the crew/agent output tree",
	"InstanceBackupsHandler.DownloadBundle": "instance admins only (authedInstance); streams a whole backup archive " +
		"whose path must be a backup_catalog row (catalogued) — the catalog, not the request, names the file, and it " +
		"is never a per-file read of the crew/agent output tree",
	"craftNativeDocumentsHTTP.view": "through serveDrawingPDF: the version of a PDF document its reader sees, from artifact_version_blobs, or the PDF the " +
		"server plotted from that version of a drawing (artifact_drawings); previewReader checks the page on every request and the digest only confirms the version",
	"craftNativeDocumentsHTTP.exportXLSX": "through sendNativeExport: the stored workbook of a Sheet version, or the Sheet engine's export of it, read from " +
		"the artifact's own versions under a Craft session (bind). sendNativeExport authorizes the private read again after the conversion; " +
		"nothing is sent unless the read audit, where one is due, and the artifact.sheet_exported audit were written",
	"craftNativeDocumentsHTTP.exportDOCX": "through sendNativeExport: the .docx the Word engine makes of a Word document's version, read from the artifact's " +
		"own versions under a Craft session (bind). sendNativeExport authorizes the private read again after the conversion; nothing is sent unless " +
		"the read audit, where one is due, and the artifact.word_exported audit were written",
	"craftNativeDocumentsHTTP.downloadLegacyWorkbook": "loads the exact native Sheet JSON blob from artifact_version_blobs " +
		"using the authorized Page and workspace, verifies its digest, and applies the private read audit before writing the attachment",
	"PageHandler.ExportDesign": "renders one immutable Design version as HTML in memory (design.RenderHTML) from the " +
		"version's design.yjs blob in artifact_version_blobs, behind the same read check as GetDesign; it reads no " +
		"file from crew or agent storage",
	"InstanceBackupPlansHandler.RecoverySheet": "instance admins only (authedInstance); writes a Markdown page it " +
		"composes in memory from backup settings, plans and recipient names (no secret, no private key) — it " +
		"reads no file at all, let alone the crew/agent output tree",
}

// fileBytesHandler is one handler method found to answer with
// Content-Disposition, plus enough of its source to classify it.
type fileBytesHandler struct {
	file, receiver, method string
	line                   int
}

func (h fileBytesHandler) key() string { return h.receiver + "." + h.method }

// scanFileBytesHandlers finds every handler method in this package (by
// CONTENT — filepath.Glob("*.go") over the whole package directory, not a
// naming convention) whose body sets a Content-Disposition header, itself or
// through one of the shared writers (serveArtifactFile, serveDrawingPDF, sendNativeExport).
func scanFileBytesHandlers(t *testing.T) []fileBytesHandler {
	t.Helper()

	all, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("glob package files: %v", err)
	}

	var found []fileBytesHandler
	for _, f := range all {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src := readPackageFile(t, f)
		lines := strings.Split(src, "\n")
		for i, line := range lines {
			m := handlerFuncSig.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			body, ok := extractBraceBody(lines, i)
			if !ok {
				t.Fatalf("%s:%d: could not find a matching closing brace for %s", f, i+1, line)
			}
			// These three set the header for their callers.
			if strings.Contains(body, "Content-Disposition") || strings.Contains(body, "h.serveArtifactFile(") || strings.Contains(body, "serveDrawingPDF(") || strings.Contains(body, ".sendNativeExport(") {
				found = append(found, fileBytesHandler{file: f, receiver: m[1], method: m[2], line: i + 1})
			}
		}
	}
	return found
}

// extractBraceBody returns source through the matching body brace. Go lexical
// tokens distinguish real braces from strings, rune literals and comments, so
// an unmatched brace in DATA cannot truncate a handler or absorb the next one.
// Malformed source fails closed; handler discovery/classification is unchanged.
func extractBraceBody(lines []string, start int) (string, bool) {
	if start < 0 || start >= len(lines) {
		return "", false
	}
	source := strings.Join(lines[start:], "\n")
	file := token.NewFileSet().AddFile("handler.go", -1, len(source))
	var scan scanner.Scanner
	scan.Init(file, []byte(source), func(token.Position, string) {}, 0)
	depth := 0
	for {
		pos, kind, _ := scan.Scan()
		if scan.ErrorCount != 0 || kind == token.EOF {
			return "", false
		}
		switch kind {
		case token.LBRACE:
			depth++
		case token.RBRACE:
			depth--
			if depth < 0 {
				return "", false
			}
			if depth == 0 {
				return source[:file.Offset(pos)+1], true
			}
		}
	}
}

func TestExtractBraceBodyIgnoresLiteralAndCommentBraces(t *testing.T) {
	for _, tc := range []struct {
		name, statements string
		fileBytes        bool
	}{
		{"quoted opening", `_ = "{"`, false},
		{"raw opening", "_ = `{" + "`", false},
		{"rune opening", `_ = '{'`, false},
		{"line comment", "// {", false},
		{"block comment", "/* { */", false},
		{"escaped quote", `_ = "\\\"{"`, false},
		{"quoted closing before header", "_ = \"}\"\n w.Header().Set(\"Content-Disposition\", \"attachment\")", true},
		{"known header control", `w.Header().Set("Content-Disposition", "attachment")`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := "// preamble {\nfunc (h *Fixture) Download(w http.ResponseWriter, r *http.Request) {\n" + tc.statements + "\n}\nfunc next() { panic(\"next-handler-sentinel\") }"
			body, ok := extractBraceBody(strings.Split(source, "\n"), 1)
			if !ok || !strings.HasSuffix(body, "}\n") && !strings.HasSuffix(body, "}") {
				t.Fatalf("handler boundary not found: ok=%v body=%q", ok, body)
			}
			if strings.Contains(body, "next-handler-sentinel") || strings.Contains(body, "Content-Disposition") != tc.fileBytes {
				t.Fatalf("handler classification crossed lexical boundary: %q", body)
			}
		})
	}
}

func TestExtractBraceBodyRejectsIncompleteSource(t *testing.T) {
	for _, body := range []string{"", "func x() {", "func x() { _ = \"unterminated", "func x() { /* unterminated }"} {
		if _, ok := extractBraceBody(strings.Split(body, "\n"), 0); ok {
			t.Errorf("accepted incomplete source %q", body)
		}
	}
}

// TestEveryFileBytesHandlerIsClassified is the invariant: a handler that
// streams file bytes either proxies to the guarded crewshipd funnel or is
// explicitly excused above. A new one that is neither fails here.
func TestEveryFileBytesHandlerIsClassified(t *testing.T) {
	handlers := scanFileBytesHandlers(t)

	var unclassified []string
	for _, h := range handlers {
		key := h.key()
		_, funnel := fileBytesFunnelHandlers[key]
		_, exempt := fileBytesExemptHandlers[key]
		if !funnel && !exempt {
			unclassified = append(unclassified, formatOffender(h.file, h.line, key))
		}
	}

	if len(unclassified) > 0 {
		t.Fatalf(`%d handler(s) answer with Content-Disposition (they can return file bytes) but are neither
known to proxy through crewshipd's guarded files/download funnel nor explicitly excused:
%s

Fix one of these ways:
  - if it proxies to /crews/{id}/files/download, add it to fileBytesFunnelHandlers
    in this file, or
  - if it reads bytes from somewhere else, add it to fileBytesExemptHandlers WITH
    a reason a reviewer can check against its actual source.
Do not add it to either map to make this test pass without reading the handler —
the maps are a review record, and #2142 was exactly a route nobody's list named.`,
			len(unclassified), strings.Join(unclassified, "\n"))
	}
}

// TestFileBytesScanFindsKnownHandlers guards the guard: if handlerFuncSig (or
// the Content-Disposition marker convention) stops matching, the test above
// passes vacuously. Pins the five handlers known to answer with file bytes on
// the tree this landed against, and that every classified entry still
// corresponds to a real, still-Content-Disposition-setting handler.
func TestFileBytesScanFindsKnownHandlers(t *testing.T) {
	handlers := scanFileBytesHandlers(t)

	const minHandlers = 5
	if len(handlers) < minHandlers {
		t.Fatalf("scanned only %d Content-Disposition handler(s), expected at least %d — "+
			"handlerFuncSig or the Content-Disposition convention has likely stopped matching, "+
			"which would make TestEveryFileBytesHandlerIsClassified pass vacuously", len(handlers), minHandlers)
	}

	// A call of a shared writer from anywhere but a handler would hide a route.
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, writer := range []string{"serveArtifactFile", "sendNativeExport"} {
		calls, inHandlers := 0, 0
		for _, f := range files {
			if !strings.HasSuffix(f, "_test.go") {
				calls += strings.Count(readPackageFile(t, f), "."+writer+"(")
			}
		}
		for _, h := range handlers {
			if strings.Contains(fileBytesExemptHandlers[h.key()], "through "+writer) {
				inHandlers++
			}
		}
		if calls == 0 || calls != inHandlers {
			t.Errorf("%d calls of %s, %d handlers say that they serve through it", calls, writer, inHandlers)
		}
	}

	live := make(map[string]bool, len(handlers))
	for _, h := range handlers {
		live[h.key()] = true
	}

	for _, want := range []string{
		"ProxyHandler.AgentFileDownload",
		"ProxyHandler.CrewFileDownload",
		"AttachmentHandler.Download",
		"MemoryPortabilityHandler.Export",
		"BackupHandler.Download",
		"PageHandler.GetArtifactFile",
		"PageHandler.GetArtifactEntryPhoto",
		"PageHandler.GetArtifactProposalPhoto",
		"PageHandler.GetArtifactDrawing",
		"PageHandler.GetClientPreviewFile",
		"PageHandler.GetClientFile",
		"craftNativeDocumentsHTTP.exportXLSX",
		"craftNativeDocumentsHTTP.exportDOCX",
	} {
		if !live[want] {
			t.Errorf("expected the scan to find %s (a known Content-Disposition handler) but it did not", want)
		}
	}

	for key := range fileBytesFunnelHandlers {
		if !live[key] {
			t.Errorf("fileBytesFunnelHandlers has a stale entry %q — no such handler sets Content-Disposition; remove it", key)
		}
	}
	for key := range fileBytesExemptHandlers {
		if !live[key] {
			t.Errorf("fileBytesExemptHandlers has a stale entry %q — no such handler sets Content-Disposition; remove it", key)
		}
	}
	for key, reason := range fileBytesFunnelHandlers {
		if strings.TrimSpace(reason) == "" {
			t.Errorf("fileBytesFunnelHandlers[%q] has no reason", key)
		}
	}
	for key, reason := range fileBytesExemptHandlers {
		if strings.TrimSpace(reason) == "" {
			t.Errorf("fileBytesExemptHandlers[%q] has no reason", key)
		}
	}
}
