package backup

import (
	"fmt"
	"sort"
	"strings"
)

// ErrPayloadWorkspaceMismatch is the refusal for a bundle whose payload does
// not belong to the workspace its manifest names. It wraps ErrInvalidManifest,
// so the HTTP layer answers it like any other bundle that is not what it
// claims to be.
var ErrPayloadWorkspaceMismatch = fmt.Errorf("%w: the payload belongs to a different workspace than the manifest names", ErrInvalidManifest)

// checkPayloadWorkspaceAnchor requires the decrypted payload to belong to the
// workspace the manifest names (#15): the dump's scope anchor, its workspace
// row (id and name), and every row's workspace_id.
//
// Who may restore a bundle is decided from the manifest, but --replace and
// the inserts act on the payload. The manifest is plain JSON beside the
// payload, covered by neither the payload checksum nor the encryption, so a
// bundle whose manifest names workspace A can carry workspace B's rows: an
// admin of A could then wipe or overwrite B. Every release writes the anchor
// from the same transaction as the dump (DumpWorkspace and DumpCrew scope
// every row to it), so an intact bundle always passes.
//
// A manifest with no workspace anchor (a hand-built or pre-anchor bundle) is
// not checked here: there is nothing to compare against, and the restore's
// authorization is what refuses such a bundle to anyone but an instance
// administrator.
func checkPayloadWorkspaceAnchor(m *Manifest, dump *DBDump) error {
	if m == nil || dump == nil || m.Contents.Workspace == nil || m.Contents.Workspace.ID == "" {
		return nil
	}
	anchor := m.Contents.Workspace
	fail := func(detail string) error {
		name := anchor.Slug
		if name == "" {
			name = "(no name)"
		}
		return fmt.Errorf("%w: the manifest names workspace %s (id %s), but %s. "+
			"The manifest is not covered by the payload checksum or the encryption, so this bundle was put together from two sources or changed after it was written. "+
			"Nothing was restored. Restore an unmodified copy of the bundle",
			ErrPayloadWorkspaceMismatch, name, anchor.ID, detail)
	}
	if dump.WorkspaceID != "" && dump.WorkspaceID != anchor.ID {
		return fail(fmt.Sprintf("its payload was taken from workspace id %s", dump.WorkspaceID))
	}
	workspaces := dump.Tables["workspaces"]
	if len(workspaces) > 1 {
		ids := make([]string, 0, len(workspaces))
		for _, r := range workspaces {
			ids = append(ids, rowString(r, "id"))
		}
		return fail(fmt.Sprintf("its payload carries %d workspaces (%s)", len(workspaces), strings.Join(ids, ", ")))
	}
	for _, r := range workspaces {
		if id := rowString(r, "id"); id != anchor.ID {
			return fail(fmt.Sprintf("its payload carries workspace id %s", id))
		}
		if slug := rowString(r, "slug"); anchor.Slug != "" && slug != anchor.Slug {
			return fail(fmt.Sprintf("its payload carries the workspace under the name %s", slug))
		}
	}
	tables := make([]string, 0, len(dump.Tables))
	for table := range dump.Tables {
		if table != "workspaces" {
			tables = append(tables, table)
		}
	}
	sort.Strings(tables)
	var foreign []string
	for _, table := range tables {
		n, example := 0, ""
		for _, r := range dump.Tables[table] {
			v, ok := r["workspace_id"]
			if !ok || v == nil {
				continue
			}
			s, isString := v.(string)
			if isString && (s == "" || s == anchor.ID) {
				continue
			}
			if !isString {
				s = fmt.Sprint(v)
			}
			if n == 0 {
				example = s
			}
			n++
		}
		if n > 0 {
			foreign = append(foreign, fmt.Sprintf("%s: %d row(s), e.g. workspace id %s", table, n, example))
		}
	}
	if len(foreign) > 0 {
		const shown = 5
		more := ""
		if len(foreign) > shown {
			more = fmt.Sprintf("; +%d more table(s)", len(foreign)-shown)
			foreign = foreign[:shown]
		}
		return fail("its payload holds rows of another workspace (" + strings.Join(foreign, "; ") + more + ")")
	}
	return nil
}
