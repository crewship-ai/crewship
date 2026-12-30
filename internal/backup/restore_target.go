package backup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/crewship-ai/crewship/internal/slug"
)

// SlugState is what the server holds under one workspace slug.
type SlugState int

const (
	SlugFree SlugState = iota
	SlugLive
	SlugDeleted
)

// SlugLookup reports the state of a workspace slug on this server.
type SlugLookup func(ctx context.Context, slug string) (SlugState, error)

// DBSlugLookup answers SlugLookup from the workspaces table.
func DBSlugLookup(db queryRower) SlugLookup {
	return func(ctx context.Context, slug string) (SlugState, error) {
		var deleted sql.NullString
		err := db.QueryRowContext(ctx, `SELECT deleted_at FROM workspaces WHERE slug = ?`, slug).Scan(&deleted)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return SlugFree, nil
		case err != nil:
			return SlugFree, err
		case deleted.Valid:
			return SlugDeleted, nil
		}
		return SlugLive, nil
	}
}

// WorkspaceIDLookup reports the slug and state of the workspace with the
// given id on this server: SlugFree (and no slug) when there is none.
type WorkspaceIDLookup func(ctx context.Context, id string) (string, SlugState, error)

// DBWorkspaceByID answers WorkspaceIDLookup from the workspaces table.
func DBWorkspaceByID(db queryRower) WorkspaceIDLookup {
	return func(ctx context.Context, id string) (string, SlugState, error) {
		var slugAtID string
		var deleted sql.NullString
		err := db.QueryRowContext(ctx, `SELECT slug, deleted_at FROM workspaces WHERE id = ?`, id).Scan(&slugAtID, &deleted)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return "", SlugFree, nil
		case err != nil:
			return "", SlugFree, err
		case deleted.Valid:
			return slugAtID, SlugDeleted, nil
		}
		return slugAtID, SlugLive, nil
	}
}

// replaceMatch is one workspace a --replace would wipe: the one holding the
// backup's id, or the one holding the backup's name.
type replaceMatch struct {
	ID      string
	Slug    string
	Deleted bool
}

func (w replaceMatch) label() string {
	var notes []string
	if w.ID != "" {
		notes = append(notes, "id "+w.ID)
	}
	if w.Deleted {
		notes = append(notes, "deleted")
	}
	if len(notes) == 0 {
		return w.Slug
	}
	return w.Slug + " (" + strings.Join(notes, ", ") + ")"
}

// refuseAmbiguousReplace is the refusal for a --replace whose two matching
// rules land on two different live workspaces: the backup's id belongs to one,
// its name to another. That happens after a rename followed by a new
// workspace taking the old name. Wiping both would delete a workspace the
// operator never named, so neither is touched. A deleted workspace on either
// side is not ambiguous: it is what the replace brings back.
func refuseAmbiguousReplace(backupSlug string, byID, bySlug *replaceMatch) error {
	if byID == nil || bySlug == nil || byID.ID == bySlug.ID || byID.Deleted || bySlug.Deleted {
		return nil
	}
	return refuse(ErrRestoreNameTaken,
		"--replace matches two different workspaces on this server: %s holds the backup's workspace id, and %s holds its name %q. "+
			"Replacing would delete both, so nothing was changed. Rename or delete the workspace you do not want replaced, "+
			"or restore the backup next to them with --as-workspace <new-name>",
		byID.label(), bySlug.label(), backupSlug)
}

type queryRower interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// RestoreTargetSpec names where a restore lands: one of the Target*
// constants, or "" for an in-place restore under the bundle's own identity
// (the CLI's plain `backup restore`). NewName is the slug a new_workspace or
// crew target lands under.
type RestoreTargetSpec struct {
	Target  string
	NewName string
	// WorkspaceByID, when set, lets a replace target resolve the backup's
	// workspace id as well as its name, so the answer names every workspace
	// the replace would wipe and refuses one that matches two different live
	// workspaces. Nil keeps the name-only answer (offline restore checks).
	WorkspaceByID WorkspaceIDLookup
	// postponed lets tests use the ways that this version refuses.
	postponed bool
}

// RestoreTargetError is a refused target. Detail is the sentence the Recovery
// page shows; Err is the sentinel the HTTP status follows.
type RestoreTargetError struct {
	Err    error
	Detail string
}

func (e *RestoreTargetError) Error() string { return e.Err.Error() + ": " + e.Detail }
func (e *RestoreTargetError) Unwrap() error { return e.Err }

func refuse(err error, format string, args ...any) error {
	return &RestoreTargetError{Err: err, Detail: fmt.Sprintf(format, args...)}
}

// TargetFromOptions maps the restore flags onto a target, refusing the
// combinations that mean nothing: both --as flags, or --replace (keep the
// bundle's identity) with an --as flag (take a new one).
func TargetFromOptions(o RestoreOptions) (RestoreTargetSpec, error) {
	switch {
	case o.AsWorkspace != "" && o.AsCrew != "":
		return RestoreTargetSpec{}, refuse(ErrInvalidScope, "supply only one of --as-workspace or --as-crew")
	case o.Replace && (o.AsWorkspace != "" || o.AsCrew != ""):
		return RestoreTargetSpec{}, refuse(ErrInvalidScope, "--replace is incompatible with --as-workspace / --as-crew: replace keeps the backup's identity, --as gives it a new one")
	case o.Replace:
		return RestoreTargetSpec{Target: TargetReplace}, nil
	case o.AsWorkspace != "":
		return RestoreTargetSpec{Target: TargetNewWorkspace, NewName: o.AsWorkspace}, nil
	case o.AsCrew != "":
		return RestoreTargetSpec{Target: TargetCrew, NewName: o.AsCrew}, nil
	}
	return RestoreTargetSpec{}, nil
}

// ValidateRestoreTarget is the one rule for where a backup may land. The
// restore checks (EvaluateRestoreChecks) and the restore itself
// (RestoreBackup) both call it, so the Recovery page never approves a target
// the restore then refuses. On success it returns what will happen, in a
// sentence; on refusal a *RestoreTargetError.
//
//   - An instance backup lands only offline: onto an empty server (crewship
//     recover) or as an isolated drill (crewship backup drill) — and those two
//     take nothing else.
//   - Replace needs a workspace backup that holds everything: a custom
//     (partial) backup would delete what it does not carry.
//   - A new workspace needs a workspace backup; a crew target a crew backup.
//   - A new name must be a valid slug and free on this server, deleted
//     workspaces included: workspaces.slug stays UNIQUE after a soft delete,
//     and a crew target lands in a new workspace under the same name.
func ValidateRestoreTarget(ctx context.Context, m *Manifest, t RestoreTargetSpec, slugs SlugLookup) (string, error) {
	if m == nil {
		return "", refuse(ErrInvalidManifest, "the backup has no manifest")
	}
	ws := ""
	if m.Contents.Workspace != nil {
		ws = m.Contents.Workspace.Slug
	}
	offline := t.Target == TargetEmptyServer || t.Target == TargetIsolated
	switch {
	case m.Scope == ScopeInstance && t.Target == "":
		return "", refuse(ErrInvalidScope, "instance scope restore is not supported yet (V1.5): an instance backup restores offline with `crewship recover`")
	case m.Scope == ScopeInstance && !offline:
		return "", refuse(ErrInvalidScope, "an instance backup restores only onto an empty server (crewship recover) or as an isolated drill (crewship backup drill)")
	case m.Scope != ScopeInstance && offline:
		return "", refuse(ErrInvalidScope, "only an instance backup restores onto an empty server or as an isolated drill; this is a %s backup", m.Scope)
	}
	if !offline {
		if err := refusePostponed(ctx, m, t); err != nil {
			return "", err
		}
	}
	switch t.Target {
	case TargetEmptyServer:
		return "runs offline with `crewship recover` into an empty data directory; nothing on this server changes", nil
	case TargetIsolated:
		return "runs offline with `crewship backup drill` in a throwaway directory; nothing on this server changes", nil
	case "":
		return "adds what is missing to the workspace the backup was made of; what is there stays as it is today", nil
	case TargetReplace:
		if m.Scope != ScopeWorkspace {
			return "", refuse(ErrInvalidScope, "--replace is only supported for workspace-scope bundles; this is a %s backup", m.Scope)
		}
		if m.Kind == KindCustom {
			return "", refuse(ErrInvalidScope, "--replace is refused for a custom bundle (it carries only %s): replacing would delete everything else in the workspace; restore it under a new name", strings.Join(m.Categories, ", "))
		}
		st, err := lookup(ctx, slugs, ws)
		if err != nil {
			return "", err
		}
		if detail, handled, err := replaceTargetByID(ctx, m, t, ws, st); handled || err != nil {
			return detail, err
		}
		switch st {
		case SlugLive:
			return "replaces workspace " + ws + " on this server; its current data is overwritten", nil
		case SlugDeleted:
			return "workspace " + ws + " was deleted on this server; the restore brings it back", nil
		}
		return "workspace " + ws + " is not on this server; it is created", nil
	case TargetNewWorkspace:
		if m.Scope != ScopeWorkspace {
			return "", refuse(ErrInvalidScope, "a new workspace needs a workspace backup (--as-workspace is only valid for workspace-scope bundles; this bundle is %s)", m.Scope)
		}
		if err := checkNewName(ctx, slugs, t.NewName); err != nil {
			return "", err
		}
		return "lands as a new workspace " + t.NewName + "; nothing on this server changes", nil
	case TargetCrew:
		if m.Scope != ScopeCrew {
			return "", refuse(ErrInvalidScope, "a crew target needs a crew backup (--as-crew is only valid for crew-scope bundles; this bundle is %s)", m.Scope)
		}
		if err := checkNewName(ctx, slugs, t.NewName); err != nil {
			return "", err
		}
		return "lands as crew " + t.NewName + " in a new workspace of the same name; no other crew changes", nil
	}
	return "", refuse(ErrInvalidScope, "unknown target %q", t.Target)
}

func checkNewName(ctx context.Context, slugs SlugLookup, name string) error {
	switch {
	case name == "":
		return refuse(ErrInvalidScope, "give the new name it lands under")
	case !slug.Valid(name):
		return refuse(ErrInvalidScope, "%q is not a valid name: use lowercase letters, digits, - and _", name)
	}
	st, err := lookup(ctx, slugs, name)
	if err != nil {
		return err
	}
	switch st {
	case SlugLive:
		return refuse(ErrRestoreNameTaken, "a workspace named %s already exists on this server; pick another name", name)
	case SlugDeleted:
		return refuse(ErrRestoreNameTaken, "%s belonged to a workspace deleted on this server, and the name stays reserved; pick another name", name)
	}
	return nil
}

func lookup(ctx context.Context, slugs SlugLookup, s string) (SlugState, error) {
	if slugs == nil || s == "" {
		return SlugFree, nil
	}
	st, err := slugs(ctx, s)
	if err != nil {
		return SlugFree, fmt.Errorf("backup: look up workspace %q: %w", s, err)
	}
	return st, nil
}

// replaceTargetByID answers a replace target when the backup's workspace id
// resolves to a workspace that is not the one holding its name: the backup's
// workspace was renamed here, or its name now belongs to another workspace.
// It names every workspace the replace would wipe, and refuses when those are
// two different live workspaces. handled is false when the id lookup is not
// available or tells nothing the name lookup did not, and the caller answers
// by name as before.
func replaceTargetByID(ctx context.Context, m *Manifest, t RestoreTargetSpec, ws string, slugState SlugState) (string, bool, error) {
	if t.WorkspaceByID == nil || m.Contents.Workspace == nil || m.Contents.Workspace.ID == "" {
		return "", false, nil
	}
	id := m.Contents.Workspace.ID
	slugAtID, idState, err := t.WorkspaceByID(ctx, id)
	if err != nil {
		return "", true, fmt.Errorf("backup: look up workspace id %q: %w", id, err)
	}
	if idState == SlugFree || slugAtID == ws {
		// Nothing holds the id, or the id and the name are the same
		// workspace: the name answer is complete.
		return "", false, nil
	}
	byID := &replaceMatch{ID: id, Slug: slugAtID, Deleted: idState == SlugDeleted}
	if slugState == SlugFree {
		if byID.Deleted {
			return "the backup's workspace (now " + byID.label() + ") was deleted on this server; the restore brings it back under the name " + ws, true, nil
		}
		return "replaces workspace " + byID.label() + ", which holds the backup's workspace id; its current data is overwritten and it is renamed back to " + ws, true, nil
	}
	// The name belongs to a different workspace than the id (the slug
	// lookup does not report that workspace's id; its name identifies it).
	bySlug := &replaceMatch{Slug: ws, Deleted: slugState == SlugDeleted}
	if err := refuseAmbiguousReplace(ws, byID, bySlug); err != nil {
		return "", true, err
	}
	return "replaces two workspaces on this server: " + byID.label() + ", which holds the backup's workspace id, and " + bySlug.label() +
		", which holds its name; the current data of both is deleted", true, nil
}
