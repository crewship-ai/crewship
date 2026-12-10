package backup

// The crew file explorer keeps three tables whose text columns name a place
// in a crew's file tree by storage key:
//
//	crew_file_grants.storage_key               one person's access to an item
//	crew_file_trash.original_path, trash_path  where a trashed item came from and sits
//	crew_file_events.path, to_path             what people did with the files
//
// A storage key embeds its crew id: "<crew>/<agent>/..." for the agent trees
// and "crews/<crew>/shared/..." for the crew's shared folder. A forked restore
// (--as-workspace / --as-crew) gives the crew a new id and lands its file
// tree under that id, but left these keys spelling the bundle's crew. The
// files authorization classifies a key that names another crew as outside,
// so a restored grant never matched (the person silently lost access) and a
// trashed item could neither be listed nor restored.
//
// remapCrewFileKeys rewrites the crew prefix of each key to the restored id
// of the row's own crew. A key in a chat's attachments folder also follows the
// chat and attachment directory renames recorded by remapChatAttachmentKeys,
// so it keeps naming the place the --files-only resume moves those files to.
//
// The trash id segment of trash_path ("<crew>/.trash/<id>/<name>") is kept.
// The bytes of a trashed item sit in the restored /output tree under the
// bundle's trash id, and the server reads trash_path as stored, never
// rebuilding it from the row id. Renaming the segment would point the row at
// a folder that does not exist.
//
// A key that does not start with the row's own bundle crew is left as it
// was: it was not usable before the restore either, and the row's crew is
// the only crew it may name.

import (
	"path"
	"strings"
)

// crewFileKeyColumns lists, per table, the columns that hold a crew file
// storage key.
var crewFileKeyColumns = map[string][]string{
	"crew_file_grants": {"storage_key"},
	"crew_file_trash":  {"original_path", "trash_path"},
	"crew_file_events": {"path", "to_path"},
}

// crewFileKeyTables fixes the walk order so a run is deterministic.
var crewFileKeyTables = []string{"crew_file_grants", "crew_file_trash", "crew_file_events"}

func remapCrewFileKeys(dump *DBDump, idMap map[string]map[string]string) {
	if len(idMap["crews"]) == 0 {
		return
	}
	oldCrew := invertIDs(idMap["crews"])
	for _, table := range crewFileKeyTables {
		for _, row := range dump.Tables[table] {
			newCrew := rowString(row, "crew_id")
			bundleCrew := oldCrew[newCrew]
			if newCrew == "" || bundleCrew == "" {
				continue
			}
			isDir := table == "crew_file_trash" && rowTruthy(row["is_dir"])
			for _, column := range crewFileKeyColumns[table] {
				key, ok := row[column].(string)
				if !ok || key == "" {
					continue
				}
				if next, ok := remapCrewFileKey(key, bundleCrew, newCrew, dump.chatAttachmentPaths[newCrew], isDir && column == "original_path"); ok {
					row[column] = next
				}
			}
		}
	}
}

// remapCrewFileKey returns key with its bundle crew id replaced by newCrew,
// or false when key does not belong to bundleCrew. isDir marks a key that
// names a folder, so a chat attachment folder follows its rename.
func remapCrewFileKey(key, bundleCrew, newCrew string, paths *ChatAttachmentPaths, isDir bool) (string, bool) {
	if strings.Contains(key, "\\") || path.Clean(key) != key {
		return "", false
	}
	sharedRoot := "crews/" + bundleCrew + "/shared"
	if key == sharedRoot || strings.HasPrefix(key, sharedRoot+"/") {
		return "crews/" + newCrew + "/shared" + strings.TrimPrefix(key, sharedRoot), true
	}
	if key == bundleCrew {
		return newCrew, true
	}
	rest, ok := strings.CutPrefix(key, bundleCrew+"/")
	if !ok || rest == "" {
		return "", false
	}
	if !paths.empty() {
		// The rest of an agent-tree key has the shape of an /output entry
		// name, which is what renameOutputAttachmentPath rewrites.
		name := rest
		if isDir || namesAttachmentFolder(rest, paths) {
			name += "/"
		}
		rest = strings.TrimSuffix(renameOutputAttachmentPath(name, paths), "/")
	}
	return newCrew + "/" + rest, true
}

// namesAttachmentFolder reports whether rest is
// "<agent>/attachments/<chat>/<attachment>" with an attachment id the fork
// renamed. A grant or event row does not say whether its key is a folder; a
// file in the older shape sits directly in the chat folder under the user's
// file name, which is never a bundle attachment id.
func namesAttachmentFolder(rest string, paths *ChatAttachmentPaths) bool {
	segs := strings.Split(rest, "/")
	if len(segs) != 4 || segs[1] != "attachments" {
		return false
	}
	_, ok := paths.Attachments[segs[3]]
	return ok
}

func rowTruthy(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case int:
		return x != 0
	case int64:
		return x != 0
	case float64:
		return x != 0
	case string:
		return x == "1" || strings.EqualFold(x, "true")
	}
	return false
}
