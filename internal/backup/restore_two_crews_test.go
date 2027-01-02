package backup_test

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/backup"
)

// twoCrews is a runtime where something goes wrong in one crew.
type twoCrews struct {
	*recordingOps
	readOnly string // the crew whose folders take no files
	breaks   string // the crew whose files stop on the way
	done     func() // runs once the last crew has its files
	last     string
}

func (o *twoCrews) ExecAs(ctx context.Context, id, user string, cmd []string) (int, []byte, error) {
	if id == o.readOnly && strings.Contains(strings.Join(cmd, " "), "mktemp") {
		return 4, []byte("Permission denied"), nil
	}
	return o.recordingOps.ExecAs(ctx, id, user, cmd)
}

func (o *twoCrews) CopyToPath(ctx context.Context, id string, spec backup.ExtractSpec, content io.Reader) error {
	if id == o.breaks {
		return errors.New("the disk is full")
	}
	return o.recordingOps.CopyToPath(ctx, id, spec, content)
}

func (o *twoCrews) ExecWithInput(ctx context.Context, id, user string, cmd []string, in io.Reader) (int, []byte, error) {
	code, out, err := o.recordingOps.ExecWithInput(ctx, id, user, cmd, in)
	if o.done != nil && id == o.last && strings.Contains(strings.Join(cmd, " "), "merge()") {
		o.done()
	}
	return code, out, err
}

// Every crew is checked before the first one gets a file. Once files were
// added, a failure says so, crew by crew, and the same restore finishes the job.
func TestRestoreIsNotHalfDoneInSilence(t *testing.T) {
	db := openMigratedDB(t)
	ws := seedWorkspace(t, db)
	rightsExec(t, db,
		`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-owner','`+ws+`','u_admin','OWNER')`,
		`INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES('lost','`+ws+`','lost','Lost','u_admin','{"spec":{"panels":[{"id":"p","owner":"crew/x","public":true}]}}')`,
		`INSERT INTO page_versions(page_id,seq,spec_json,author_user_id) VALUES('lost',1,'{}','u_admin')`)
	actor := backup.Actor{UserID: "u_admin", Email: "admin@e2e.test", Role: "ADMIN"}
	name := func(id, _ string) string { return id }
	created, err := backup.CreateBackup(t.Context(), db, backup.CreateOptions{Scope: backup.ScopeWorkspace, WorkspaceID: ws,
		OutputDir: t.TempDir(), Actor: actor, Passphrase: "two-crews-restore", CrewContainerName: name, DockerOps: &recordingOps{includeMemory: true}})
	if err != nil {
		t.Fatal(err)
	}
	if len(created.Manifest.Contents.Crews) != 2 {
		t.Fatalf("the backup has %d crews", len(created.Manifest.Contents.Crews))
	}
	first, second := created.Manifest.Contents.Crews[0], created.Manifest.Contents.Crews[1]
	rightsExec(t, db, `DELETE FROM pages`)
	restore := func(ctx context.Context, ops *twoCrews) error {
		ops.recordingOps = &recordingOps{}
		_, err := backup.RestoreConfirmed(ctx, db, backup.RestoreOptions{Path: created.Path, Passphrase: "two-crews-restore",
			Actor: actor, ContainerFor: name, DockerOps: ops})
		return err
	}
	pages := func() int { return memberRows(t, db, `SELECT count(*) FROM pages`) }

	ops := &twoCrews{readOnly: second.ID}
	err = restore(t.Context(), ops)
	if !errors.Is(err, backup.ErrRestorePreflight) || !strings.Contains(err.Error(), "no files were added to any crew") || len(ops.written) != 0 || pages() != 0 {
		t.Errorf("a crew that takes no files: %v; written %q", err, ops.written)
	}

	ops = &twoCrews{breaks: second.ID}
	err = restore(t.Context(), ops)
	if err == nil || len(ops.written) == 0 || pages() != 0 {
		t.Fatalf("a crew that breaks: %v; written %q", err, ops.written)
	}
	for _, say := range []string{"the disk is full", "crew " + first.Slug + ": complete, ", "crew " + second.Slug + ": incomplete, at least 0 of ", "the database is as it was", "Run the same restore again"} {
		if !strings.Contains(err.Error(), say) {
			t.Errorf("the error does not say %q: %v", say, err)
		}
	}
	if strings.Contains(err.Error(), "no files were added") {
		t.Errorf("the error denies the files: %v", err)
	}

	if !strings.Contains(err.Error(), "crew files were already added") {
		t.Errorf("the error does not say that files were added: %v", err)
	}

	// The first crew breaks, so no file is confirmed.
	err = restore(t.Context(), &twoCrews{breaks: first.ID})
	if err == nil || !strings.Contains(err.Error(), "crew files may have been added (crew "+first.Slug+": incomplete, at least 0 of ") || strings.Contains(err.Error(), "already added") {
		t.Errorf("a first crew that breaks: %v", err)
	}

	// Later than the files, before the rows are kept.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sections := 0
	ops = &twoCrews{last: second.ID}
	ops.done = func() {
		if sections++; sections == 5 {
			cancel()
		}
	}
	err = restore(ctx, ops)
	if !errors.Is(err, context.Canceled) || pages() != 0 || !strings.Contains(err.Error(), "crew "+first.Slug+": complete, ") || !strings.Contains(err.Error(), "the database is as it was") {
		t.Errorf("a failure after the files (%d sections): %v", sections, err)
	}

	if err := restore(t.Context(), &twoCrews{}); err != nil || pages() != 1 {
		t.Fatalf("the repeated restore: %v, %d artifacts", err, pages())
	}
	if got := rightsList(t, db, `SELECT panel_id||' '||kind||' '||COALESCE(set_by_user_id,'nobody') FROM page_rule_authors`); !slices.Equal(got, []string{"p public nobody"}) {
		t.Errorf("rules are %q", got)
	}
	if got := rightsList(t, db, `SELECT author_user_id FROM page_versions`); !slices.Equal(got, []string{"u_admin"}) {
		t.Errorf("authors are %q", got)
	}
}
