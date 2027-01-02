package backup

// A chat attachment that predates the blob store lives in its agent's
// /output tree, and its storage_key names that place by identity:
//
//	<crew>/<agent>/attachments/<chat>/<attachment>/<file>   (current)
//	<crew>/<agent>/attachments/<chat>/<file>                (before the id segment)
//
// A forked restore (--as-workspace / --as-crew) gives the crew, the chat and
// the attachment new ids. Left alone, the key still spelled the bundle's
// identities while the /output section landed the file under the new crew at
// the old chat and attachment segments, so every read refused it: the
// readers require the key to belong to the row's own crew and chat, and that
// check is what keeps one crew or chat from reading another's file.
//
// The restore therefore rewrites both halves to the new ids: RemapIDs
// rewrites the key, and the --files-only resume, which lands /output, moves
// each entry to the place the new key names. The renames travel in the
// restore provenance (RestoreOriginCrew.AttachmentPaths), because the resume
// is a later request that applies no database rows and could not otherwise
// pair a bundle id with the id the fork gave it.
//
// A row the administrator migration moved to the blob store still has its
// old copy in /output, named by legacy_output_key. The /output section
// carries that copy too, so its key and its place are rewritten the same way;
// otherwise deleting the attachment in the restored copy would miss the file.

import (
	"archive/tar"
	"context"
	"io"
	"path"
	"strings"
)

// ChatAttachmentPaths is one crew's renames inside its /output tree: chat
// directory ids and attachment directory ids, bundle id -> restored id.
type ChatAttachmentPaths struct {
	Chats       map[string]string `json:"chats,omitempty"`
	Attachments map[string]string `json:"attachments,omitempty"`
}

func (p *ChatAttachmentPaths) empty() bool {
	return p == nil || (len(p.Chats) == 0 && len(p.Attachments) == 0)
}

const chatAttachmentStorageOutput = "output"

// chatAttachmentOutputKeyColumn names the column that holds a chat
// attachment row's place in the /output tree: storage_key for an
// output-stored row, legacy_output_key for a row moved to the blob store.
func chatAttachmentOutputKeyColumn(row map[string]any) string {
	if storage, ok := row["storage"].(string); ok && storage != "" && storage != chatAttachmentStorageOutput {
		return "legacy_output_key"
	}
	return "storage_key"
}

// remapChatAttachmentKeys rewrites the /output key of every chat attachment
// row that has one (chatAttachmentOutputKeyColumn) to the ids RemapIDs gave its crew, chat and row, and
// records the directory renames per restored crew id. A key that does not
// have one of the two supported shapes, or does not name the row's own chat
// and attachment under the crew of that chat's agent, is left as it was: it
// was not readable before the restore
// either, and inventing a place for it would be a guess.
func remapChatAttachmentKeys(dump *DBDump, idMap map[string]map[string]string) {
	rows := dump.Tables["attachments"]
	if len(rows) == 0 {
		return
	}
	oldChat := invertIDs(idMap["chats"])
	oldAttachment := invertIDs(idMap["attachments"])
	// The crew a key may name is the crew of its own chat's agent.
	agentCrew := map[string]string{}
	for _, a := range dump.Tables["agents"] {
		agentCrew[rowString(a, "id")] = rowString(a, "crew_id")
	}
	chatCrew := map[string]string{}
	for _, c := range dump.Tables["chats"] {
		chatCrew[rowString(c, "id")] = agentCrew[rowString(c, "agent_id")]
	}
	for _, row := range rows {
		if owner, _ := row["owner_type"].(string); owner != attachmentOwnerChat {
			continue
		}
		column := chatAttachmentOutputKeyColumn(row)
		moved := column == "legacy_output_key"
		key := rowString(row, column)
		if !validChatAttachmentKey(key) {
			continue
		}
		segs := strings.Split(key, "/")
		if (len(segs) != 5 && len(segs) != 6) || segs[2] != "attachments" {
			continue
		}
		newCrew := idMap["crews"][segs[0]]
		newChat := rowString(row, "chat_id")
		newID := rowString(row, "id")
		if newCrew == "" || newChat == "" || newID == "" || oldChat[newChat] != segs[3] {
			// A moved row whose old copy belongs to a crew outside this
			// restore has no copy here.
			if moved && newCrew == "" {
				row[column] = nil
			}
			continue
		}
		// The agent may have changed crews since its attachment moved; the
		// old copy stays in the crew the migration verified it in.
		if !moved && chatCrew[newChat] != newCrew {
			continue
		}
		if len(segs) == 6 && oldAttachment[newID] != segs[4] {
			continue
		}
		paths := dump.chatAttachmentPaths[newCrew]
		if paths == nil {
			paths = &ChatAttachmentPaths{Chats: map[string]string{}, Attachments: map[string]string{}}
			if dump.chatAttachmentPaths == nil {
				dump.chatAttachmentPaths = map[string]*ChatAttachmentPaths{}
			}
			dump.chatAttachmentPaths[newCrew] = paths
		}
		paths.Chats[segs[3]] = newChat
		segs[0], segs[3] = newCrew, newChat
		if len(segs) == 6 {
			paths.Attachments[segs[4]] = newID
			segs[4] = newID
		}
		row[column] = strings.Join(segs, "/")
	}
}

func invertIDs(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for old, next := range m {
		out[next] = old
	}
	return out
}

// renameOutputAttachmentPath returns the restored name of one /output entry:
// <agent>/attachments/<chat>[/<attachment>[/...]]. Anything else, and any id
// the renames do not know, keeps its name.
func renameOutputAttachmentPath(name string, paths *ChatAttachmentPaths) string {
	lead := ""
	rest := name
	if strings.HasPrefix(rest, "./") {
		lead, rest = "./", rest[2:]
	}
	trail := ""
	if strings.HasSuffix(rest, "/") {
		trail, rest = "/", strings.TrimSuffix(rest, "/")
	}
	if rest == "" || path.Clean(rest) != rest {
		return name
	}
	segs := strings.Split(rest, "/")
	if len(segs) < 3 || segs[1] != "attachments" {
		return name
	}
	chat, ok := paths.Chats[segs[2]]
	if !ok {
		return name
	}
	segs[2] = chat
	// The attachment segment is renamed only as a directory: in the older
	// shape a file sits directly in the chat directory, and its name is
	// the user's file name, never an id.
	if len(segs) >= 4 && (len(segs) >= 5 || trail == "/") {
		if id, ok := paths.Attachments[segs[3]]; ok {
			segs[3] = id
		}
	}
	return lead + strings.Join(segs, "/") + trail
}

// renameOutputAttachments re-streams a crew's /output section with every
// chat attachment entry moved to the ids the forked restore gave it.
func renameOutputAttachments(src io.ReadCloser, paths *ChatAttachmentPaths, contexts ...context.Context) io.ReadCloser {
	if paths.empty() {
		return src
	}
	return filterTar(src, func(h *tar.Header) bool {
		h.Name = renameOutputAttachmentPath(h.Name, paths)
		if h.Typeflag == tar.TypeLink {
			h.Linkname = renameOutputAttachmentPath(h.Linkname, paths)
		}
		return true
	}, contexts...)
}
