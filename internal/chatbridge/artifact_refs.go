package chatbridge

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/crewship-ai/crewship/internal/chataudience"
)

// ErrArtifactRefUnavailable is the one answer for a reference the sender may
// not attach: missing, unreadable, elsewhere and malformed read the same.
var ErrArtifactRefUnavailable = errors.New("an attached artifact is not available")

// ErrArtifactConsentStale refuses a message whose attached Sheet is no longer
// at the revision the person saw when they allowed the agent to change it.
var ErrArtifactConsentStale = errors.New("the Sheet changed after you allowed the agent to change it")

// ArtifactConsentStaleText is what the person is told; the UI keys on the reason.
const ArtifactConsentStaleText = "The Sheet changed after you allowed the agent to change it. Allow it again."

// ErrArtifactAgentsOff refuses a message that attaches a Craft document (Word,
// Sheet and the others) while the instance has agents turned off for them.
var ErrArtifactAgentsOff = errors.New("agents are turned off for Craft documents")

// ArtifactAgentsOffText is what the person is told.
const ArtifactAgentsOffText = "Agents are turned off for Word, Sheet and other Craft documents on this server, so the agent cannot open the attached document. Remove it and send again, or ask an administrator to turn agents on."

// ArtifactRefsMetadataKey is the message metadata the composer sends for its
// attachment chips. Only these structured ids are references; text in the
// message, names and links never are.
const ArtifactRefsMetadataKey = "artifact_refs"

// maxArtifactRefs and artifactRefID mirror the server's bound and id shape.
const maxArtifactRefs = 10

var artifactRefID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// ArtifactRefRecorder checks references before the human message is stored and
// records them after, both against the sending human (#5317).
type ArtifactRefRecorder interface {
	// ArtifactRefsEnabled is the workspace flag. Off, the metadata key is
	// ignored as it was before the flag existed.
	ArtifactRefsEnabled(context.Context, string) (bool, error)
	// The versions map is the revision the person saw for each Sheet they let
	// the agent change (metadata version); it may be nil or partial.
	CheckArtifactRefVersions(context.Context, *chataudience.Receipt, []string, map[string]int64) error
	RecordArtifactRefVersions(context.Context, *chataudience.Receipt, string, []string, map[string]int64) error
}

// ArtifactSheetRefRecorder is optional. With the workspace flag off it says
// whether these references are all Sheets that the instance administrator's
// agents switch opens; only then are they used. Anything else is ignored as
// with the flag off.
type ArtifactSheetRefRecorder interface {
	ArtifactSheetRefsEnabled(ctx context.Context, workspace string, pageIDs []string) (bool, error)
}

func (b *Bridge) SetArtifactRefRecorder(recorder ArtifactRefRecorder) {
	b.artifactRefRecorder = recorder
}

// artifactRefVersion reads a reference's version: a positive decimal string.
func artifactRefVersion(raw any) (int64, bool) {
	text, ok := raw.(string)
	if !ok || !artifactRefVersionText.MatchString(text) {
		return 0, false
	}
	v, err := strconv.ParseInt(text, 10, 64)
	return v, err == nil && v > 0
}

var artifactRefVersionText = regexp.MustCompile(`^[1-9][0-9]{0,17}$`)

// requestedArtifactRefVersions is the revision each reference names, for the
// references requestedArtifactRefs accepted.
func requestedArtifactRefVersions(metadata map[string]any) map[string]int64 {
	list, _ := metadata[ArtifactRefsMetadataKey].([]any)
	out := map[string]int64{}
	for _, item := range list {
		obj, _ := item.(map[string]any)
		id, _ := obj["page_id"].(string)
		if v, ok := artifactRefVersion(obj["version"]); ok && id != "" {
			out[id] = v
		}
	}
	return out
}

// requestedArtifactRefs reads `artifact_refs: [{"page_id": "<id>", "version": "<n>"}, ...]`;
// version is optional and names the revision the person saw.
// Any other shape is refused, never partly used.
func requestedArtifactRefs(metadata map[string]any) ([]string, bool, error) {
	raw, exists := metadata[ArtifactRefsMetadataKey]
	if !exists {
		return nil, false, nil
	}
	list, ok := raw.([]any)
	// An explicit empty list is the person's choice of no Sheet: the message goes without one.
	if ok && len(list) == 0 {
		return nil, false, nil
	}
	if !ok || len(list) > maxArtifactRefs {
		return nil, false, ErrArtifactRefUnavailable
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(list))
	for _, item := range list {
		obj, ok := item.(map[string]any)
		if !ok || len(obj) < 1 || len(obj) > 2 {
			return nil, false, ErrArtifactRefUnavailable
		}
		if _, hasVersion := obj["version"]; len(obj) == 2 && !hasVersion {
			return nil, false, ErrArtifactRefUnavailable
		}
		if raw, hasVersion := obj["version"]; hasVersion {
			if _, valid := artifactRefVersion(raw); !valid {
				return nil, false, ErrArtifactRefUnavailable
			}
		}
		id, ok := obj["page_id"].(string)
		if !ok || !artifactRefID.MatchString(id) || seen[id] {
			return nil, false, ErrArtifactRefUnavailable
		}
		seen[id] = true
		out = append(out, id)
	}
	return out, true, nil
}

// AttachedSheetRun applies the host's choice for a message that attaches
// Sheets. With exactly one Sheet and a run the GridCraft read pilot admits,
// the run reads through the GridCraft tools; otherwise it uses the
// craft_sheet tools. It returns the run's message, which names the attached
// Sheet and explains that path, and whether the run reads through GridCraft.
func AttachedSheetRun(message string, pageIDs []string, gridCraftAdmitted bool) (string, bool) {
	if len(pageIDs) == 1 && gridCraftAdmitted {
		return attachedGridCraftRunPrompt(message, pageIDs[0]), true
	}
	return attachedSheetRunPrompt(message, pageIDs), false
}

// AttachedCraftRun is AttachedSheetRun for attachments whose Craft
// application is known (apps[i] for pageIDs[i], "" when unknown). A message
// whose attachments are all native documents of another Craft application
// (FigCraft, CadCraft, WordCraft, PdfCraft) is described as what it is and
// worked on with the craft_* tools: never as a Sheet, and the GridCraft
// tools are not offered for it (QA D19). Anything else keeps the Sheet path.
// toolless are the applications agents have no tools for in this workspace:
// the run is told so instead of being sent to tools it does not have.
func AttachedCraftRun(message string, pageIDs, apps, toolless []string, gridCraftAdmitted bool) (string, bool) {
	other := len(pageIDs) != 0 && len(apps) == len(pageIDs)
	for _, app := range apps {
		if app == "" || app == "gridcraft" {
			other = false
		}
	}
	var without []string // attached documents agents can't work on here
	if len(apps) == len(pageIDs) {
		for i, id := range pageIDs {
			if apps[i] != "gridcraft" && slices.Contains(toolless, apps[i]) {
				without = append(without, "@"+id+" ("+craftAppNoun(apps[i])+")")
			}
		}
	}
	none := ""
	if len(without) != 0 {
		none = "Agents have no tools for " + strings.Join(without, ", ") + " in this workspace: you cannot read or change it. Say so if the request needs it, and never say you read or changed it."
	}
	if !other {
		prompt, grid := AttachedSheetRun(message, pageIDs, gridCraftAdmitted)
		if grid {
			// Structural edits use the shared Craft interface, outside the
			// GridCraft MCP server's cell-only tools/list.
			prompt += "\n\nWhen asked what you can do, or for charts or dimensions, if craft_documents is offered, start with craft_documents before any gridcraft call. Check craft_tools for this workbook before describing capabilities. Only advertise operations that are available. Look up insert_chart, insert_sheet, set_column_width or set_row_height with craft_tools, then use craft_call with the current base_version and a unique request_id. The cell command list omits these operations." +
				" For a chart on a new sheet, treat the name after the dash as the destination. Check both insert_sheet and insert_chart before writing. Use insert_sheet only for a requested new sheet. Verify its saved version with inspect_workbook before filling it. Keep source labels and units. Never invent missing data. For an existing destination, verify it and insert_chart before writing any cells. If either is missing, stop and explain which prerequisite is missing. A new sheet visible only in the editor may not have been saved yet. Do not resume a previous edit or clean up unrelated data unless asked."
		}
		if none != "" {
			prompt += "\n\n" + none
		}
		return prompt, grid
	}
	refs := make([]string, len(pageIDs))
	for i, id := range pageIDs {
		refs[i] = "@" + id + " (" + craftAppNoun(apps[i]) + ")"
	}
	attached := message + "\n\nThe person attached " + strings.Join(refs, ", ") + " to this message; it is open beside the chat, where they see it. "
	if len(without) == len(pageIDs) {
		return attached + none, false
	}
	hint := ""
	if none != "" {
		hint = none + " For the rest: "
	}
	if len(apps) == 1 && apps[0] == "pdfcraft" {
		hint = "For a PDF highlight, use text_extract to read the whole target sentence. Pass its exact text including punctuation as find to comment_add with the page and type highlight. Never use a keyword match's quads for an entire sentence. "
	}
	return attached + hint +
		"It is not a spreadsheet. Find it with craft_documents, look up its tools with craft_tools and edit it with craft_call. Use craft_undo when asked to undo your last edit. The same operations are available through crewship agent craft documents|create|tools|call|undo. " +
		"Do not open or change a copy of the file in your working directory with any other tool. If a tool refuses, do what its hint says; if it still refuses, tell the person what it said and stop." + attachedFocus, false
}

// attachedFocus: the Sheet attached in the composer stays attached for the
// next messages, which may be about something else.
const attachedFocus = " When the request is about another file or a new one, work on that one and do not mention what is attached, not even to say that you left it unchanged."

func craftAppNoun(app string) string {
	switch app {
	case "figcraft":
		return "a FigCraft design"
	case "cadcraft":
		return "a CadCraft drawing"
	case "wordcraft":
		return "a WordCraft document"
	case "pdfcraft":
		return "a PdfCraft PDF"
	case "deckcraft":
		return "a presentation"
	}
	return "a Craft document"
}

// attachedSheetRunPrompt tells the run which attached pages are open beside the chat.
// The person sees the Sheet next to the conversation; the uploaded file in the working directory
// is only the copy it was opened from, and changing that copy changes nothing they see.
func attachedSheetRunPrompt(content string, pageIDs []string) string {
	if len(pageIDs) == 0 {
		return content
	}
	refs := make([]string, len(pageIDs))
	for i, id := range pageIDs {
		refs[i] = "@" + id
	}
	return content + "\n\nThe person attached " + strings.Join(refs, ", ") + " to this message; a Sheet among them is open beside the chat, where they see it. " +
		"Work on that Sheet, not the attached file in your working directory: read it with craft_sheet_read (document.inspect for the sheets, sheet.read for values) and change it with craft_sheet_acquire, then craft_sheet_apply, then craft_sheet_release. " +
		"Name the sheet in every write with params.sheet (sheet L, cell B8 is 'L'!B8); a write without its sheet is refused. " +
		"Each saved change is a new version the person can undo. If craft_sheet_apply returns proposal_required, use craft_sheet_propose over the same base_version and report the proposal. " +
		"Never change a copy of the workbook with Python or any other tool: the Sheet changes only through craft_sheet_*. " +
		"A separate new Sheet is made with craft_create. " +
		"For any other refusal, tell the person at once what the tool said and stop; do not work around it." + attachedFocus
}

// The run flag selects the native tools. The current catalogue and server
// checks determine whether this run may write to the attached Sheet.
func attachedGridCraftRunPrompt(content, pageID string) string {
	return content + "\n\nThe person attached the Sheet @" + pageID + " to this message. Work on that Sheet through the gridcraft MCP tools offered in this run. " +
		"Use inspect_workbook for sheet names and read_range with formulas:true to read formulas. " +
		"If the person requested an edit and write_range or set_cell is offered, use the appropriate tool with the read_receipt from the target read and check the save result. " +
		"If replace_in_range is offered and the edit changes a text prefix in many cells or formula literals, send one replace_in_range call with the read_receipt instead of rewriting each cell. " +
		"Never issue parallel writes to the same workbook. A save changes the version and invalidates earlier read receipts. " +
		"The server checks consent and permissions. If no write tool is offered or the server refuses the edit, tell the person why. " +
		"Keep the work on the attached Sheet and do not open or edit a copy." + attachedFocus
}
