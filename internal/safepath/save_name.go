package safepath

import "strings"

// UnfinishedSavePrefix starts the name of the temporary file a save writes
// beside the file it replaces, on the host and in the crew container
// (stagedupload.WriteScript). Such a file is no content of anybody: listings,
// events and backups leave it out.
const UnfinishedSavePrefix = ".crewship-save."

// IsUnfinishedSave reports whether name, without its folder, belongs to a save
// that has not finished.
func IsUnfinishedSave(name string) bool { return strings.HasPrefix(name, UnfinishedSavePrefix) }
