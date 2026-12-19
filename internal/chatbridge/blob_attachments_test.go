package chatbridge

import (
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/testutil"
)

const blobTurnChat = "chat-blob"

// The turn names two files: an old one in the agent's tree and a new one in
// the blob store. The agent gets the path of the first and, for the second,
// its id and the command that prints it — never a path that would not open.
func TestAgentTurnContentWith_BlobAttachmentNamesIDAndCommand(t *testing.T) {
	original := "compare these\n\nI've attached 2 files to this message. The paths are relative to your working directory:\n\n" +
		"- attachments/" + blobTurnChat + "/att-old/old.csv\n" +
		"- attachments/" + blobTurnChat + "/att-new/new.csv"
	stored := []chatqueue.StoredAttachment{
		{ID: "att-old", RelPath: "attachments/" + blobTurnChat + "/att-old/old.csv", Storage: chatqueue.StorageOutput},
		{ID: "att-new", RelPath: "attachments/" + blobTurnChat + "/att-new/new.csv", Storage: chatqueue.StorageBlob},
	}
	got := agentTurnContentWith(original+"\n\n[Page context]", original, "scout", stored)
	want := "compare these\n\nI've attached 2 files to this message:\n\n" +
		"- /output/scout/attachments/" + blobTurnChat + "/att-old/old.csv\n" +
		"- new.csv (attachment id att-new; not in your working directory. Save the whole file with: crewship agent attachment save att-new ~/new.csv — for short text you can print it with: crewship agent attachment read att-new)" +
		"\n\n[Page context]"
	if got != want {
		t.Fatalf("got\n%q\nwant\n%q", got, want)
	}
	if strings.Contains(got, "/output/scout/attachments/"+blobTurnChat+"/att-new") {
		t.Fatalf("a blob attachment was named by a container path: %q", got)
	}

	// Without blob rows the text is the old one, byte for byte.
	if a, b := agentTurnContentWith(original, original, "scout", stored[:1]), agentTurnContent(original, original, "scout"); a != b {
		t.Fatalf("output-only turn changed:\n%q\n%q", a, b)
	}
}

// For Claude Code, a blob image is read on the host and travels as bytes; for
// Codex and OpenCode nothing is read and the attachment has no path, so the
// adapter does not pass it natively — the agent uses the attachment tool.
func TestTurnAttachments_BlobBytesOnlyForClaude(t *testing.T) {
	d := testutil.MigratedDB(t)
	root := t.TempDir()
	png := []byte("\x89PNG blob")
	sum := sha256.Sum256(png)
	sha := hex.EncodeToString(sum[:])
	dir := filepath.Join(root, "attachments", "ws", sha[:2])
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, sha), png, 0o600); err != nil {
		t.Fatal(err)
	}
	b := &Bridge{logger: slog.Default(), attachmentLookup: chatqueue.NewAttachmentLookup(d.DB).WithBlobRoot(root)}
	stored := []chatqueue.StoredAttachment{
		{ID: "att-img", Filename: "s.png", ContentType: "image/png", Size: int64(len(png)), Storage: chatqueue.StorageBlob, WorkspaceID: "ws", SHA256: sha,
			RelPath: "attachments/c/att-img/s.png"},
		{ID: "att-txt", Filename: "n.txt", ContentType: "text/plain", Size: 4, Storage: chatqueue.StorageBlob, WorkspaceID: "ws", SHA256: sha,
			RelPath: "attachments/c/att-txt/n.txt"},
		{ID: "att-out", Filename: "o.png", ContentType: "image/png", Size: 3, Storage: chatqueue.StorageOutput,
			RelPath: "attachments/c/att-out/o.png"},
	}

	claude := b.turnAttachments(&ChatInfo{CLIAdapter: "CLAUDE_CODE", AgentSlug: "scout"}, stored)
	if len(claude) != 3 {
		t.Fatalf("claude attachments = %+v", claude)
	}
	if string(claude[0].Data) != string(png) || claude[0].AgentPath != "" || claude[0].ID != "att-img" {
		t.Errorf("blob image for claude = %+v", claude[0])
	}
	if claude[1].Data != nil || claude[1].AgentPath != "" {
		t.Errorf("blob text was read for a native block: %+v", claude[1])
	}
	if claude[2].AgentPath != "/output/scout/attachments/c/att-out/o.png" || claude[2].Data != nil {
		t.Errorf("output attachment changed: %+v", claude[2])
	}

	for _, adapter := range []string{"CODEX", "OPENCODE"} {
		got := b.turnAttachments(&ChatInfo{CLIAdapter: adapter, AgentSlug: "scout"}, stored)
		for _, a := range got[:2] {
			if a.Data != nil || a.AgentPath != "" {
				t.Errorf("%s: blob attachment carries bytes or a path: %+v", adapter, a)
			}
		}
	}
}

// The line for a blob names its size and a save command the agent can paste:
// a file name with spaces or shell characters becomes one safe word.
func TestBlobAttachmentLine_SizeAndShellSafeSaveTarget(t *testing.T) {
	got := blobAttachmentLine(chatqueue.StoredAttachment{ID: "att-x", RelPath: "attachments/c/att-x/Valuation model (v2);rm.xlsx", Size: 2735965, Storage: chatqueue.StorageBlob})
	for _, want := range []string{"attachment id att-x, 2735965 bytes", "crewship agent attachment save att-x ~/Valuation_model__v2__rm.xlsx "} {
		if !strings.Contains(got, want) {
			t.Errorf("line %q lacks %q", got, want)
		}
	}
	if got := shellSafeFileName("...", "att-y"); got != "att-y" {
		t.Errorf("empty name fallback = %q", got)
	}
}

func TestWorkbookAttachmentHintOnlyForReadableExcelFiles(t *testing.T) {
	for _, ext := range []string{".xlsx", ".XLSM"} {
		file := chatqueue.StoredAttachment{RelPath: "attachments/chat/id/Příloha" + ext}
		got := workbookAttachmentHint([]chatqueue.StoredAttachment{file, file})
		if strings.Count(got, "Excel attachment alone") != 1 || !strings.Contains(got, "Before promising") ||
			!strings.Contains(got, "write access with craft_documents") || !strings.Contains(got, "exact tool name with craft_tools") {
			t.Fatalf("%s: %q", ext, got)
		}
		file.Withheld = true
		if got := workbookAttachmentHint([]chatqueue.StoredAttachment{file, {RelPath: "attachments/chat/id/file.xlsx.pdf"}}); got != "" {
			t.Fatalf("unexpected hint for withheld or unrelated files: %q", got)
		}
	}
}
