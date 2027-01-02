package backup

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/crewship-ai/crewship/internal/emailidentity"
)

// PersonMatch is a person in a bundle whom a restore would treat as an account
// this server already has: the bundle's work becomes theirs. Roles says what
// the bundle made of them; a restore does not bring it back.
type PersonMatch struct {
	BundleID    string   `json:"bundle_id"`
	BundleEmail string   `json:"bundle_email"`
	ServerID    string   `json:"server_id"`
	ServerEmail string   `json:"server_email"`
	Roles       []string `json:"roles"`

	sameAddress bool // by the rule that sign-in uses
}

func (m PersonMatch) String() string {
	roles := "none"
	if len(m.Roles) > 0 {
		roles = strings.Join(m.Roles, ", ")
	}
	return fmt.Sprintf("%s (%s) in the bundle is %s (%s) here. Their work is joined to this account. Not restored, roles in the bundle: %s", m.BundleEmail, m.BundleID, m.ServerEmail, m.ServerID, roles)
}

// ErrPeopleConflict means that one person of the bundle is two accounts here.
var ErrPeopleConflict = errors.New("backup: the bundle's people do not fit the accounts on this server")

// ErrPeopleUnconfirmed is wrapped by PeopleUnconfirmedError.
var ErrPeopleUnconfirmed = errors.New("backup: an instance administrator has to confirm who the people in this bundle are")

// PeopleUnconfirmedError stops a restore before its first write. Matches are
// shown only to an instance administrator.
type PeopleUnconfirmedError struct {
	Matches []PersonMatch
	Code    string
}

func (e *PeopleUnconfirmedError) Unwrap() error { return ErrPeopleUnconfirmed }

func (e *PeopleUnconfirmedError) Error() string {
	if e.Code == "" {
		return ErrPeopleUnconfirmed.Error() + ". Some of them match accounts on this server, and nothing proves that they are the same people. Nothing was restored. Ask an instance administrator to run this restore"
	}
	lines := make([]string, len(e.Matches))
	for i, m := range e.Matches {
		lines[i] = m.String()
	}
	return fmt.Sprintf("%s. Nothing was restored. Check each of them outside this backup:\n  %s\nTo confirm exactly these, run the restore again with --confirm-people %s (confirm_people in the API)",
		ErrPeopleUnconfirmed, strings.Join(lines, "\n  "), e.Code)
}

// matchPeople finds the bundle's people among the accounts of this server, by
// address and by id. An id that belongs to somebody with another address here
// is returned as that account, also when the address has an account of its own;
// confirmPeople refuses it. So is an address that names two accounts here.
func matchPeople(ctx context.Context, tx *sql.Tx, dump *DBDump) ([]PersonMatch, error) {
	if dump == nil || len(dump.Tables["users"]) == 0 {
		return nil, nil
	}
	if exists, err := tableExistsTx(ctx, tx, "users"); err != nil || !exists {
		return nil, err
	}
	var out []PersonMatch
	for _, row := range dump.Tables["users"] {
		m := PersonMatch{BundleID: rowString(row, "id"), BundleEmail: rowString(row, "email")}
		if m.BundleID == "" || m.BundleEmail == "" {
			continue
		}
		var sameID bool
		err := tx.QueryRowContext(ctx, `SELECT email FROM users WHERE id=?`, m.BundleID).Scan(&m.ServerEmail)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("backup: look up a person by id: %w", err)
		}
		sameID = err == nil
		byAddress, found, err := emailidentity.LookupID(ctx, tx, m.BundleEmail)
		if err != nil {
			return nil, fmt.Errorf("backup: look up a person by address: %w", err)
		}
		switch {
		case sameID && (found != emailidentity.Found || byAddress != m.BundleID):
			m.ServerID = m.BundleID
		case found == emailidentity.Ambiguous:
			m.ServerID, m.ServerEmail = "more than one account", m.BundleEmail
		case found == emailidentity.Found:
			m.ServerID, m.sameAddress = byAddress, true
			if err := tx.QueryRowContext(ctx, `SELECT email FROM users WHERE id=?`, byAddress).Scan(&m.ServerEmail); err != nil {
				return nil, fmt.Errorf("backup: read a matching person: %w", err)
			}
		default:
			continue
		}
		m.Roles = rolesInDump(dump, m.BundleID)
		out = append(out, m)
	}
	slices.SortFunc(out, func(a, b PersonMatch) int { return strings.Compare(a.BundleID, b.BundleID) })
	return out, nil
}

// rolesInDump says what the bundle makes of a person.
func rolesInDump(dump *DBDump, userID string) []string {
	names := map[string]string{}
	for _, table := range []string{"workspaces", "crews"} {
		for _, row := range dump.Tables[table] {
			names[rowString(row, "id")] = rowString(row, "slug")
		}
	}
	var out []string
	for _, in := range []struct{ table, column, kind string }{
		{"workspace_members", "workspace_id", "workspace"}, {"crew_members", "crew_id", "crew"},
	} {
		for _, row := range dump.Tables[in.table] {
			if rowString(row, "user_id") != userID {
				continue
			}
			role := rowString(row, "role")
			if role == "" {
				role = "member"
			}
			id := rowString(row, in.column)
			name := names[id]
			if name == "" {
				name = id
			}
			out = append(out, fmt.Sprintf("%s in %s %s", role, in.kind, name))
		}
	}
	slices.Sort(out)
	return out
}

// confirmPeople lets a restore go on when nobody in the bundle is taken for an
// account here, or when an instance administrator confirmed who they are. Where
// the bundle comes from changes nothing: it carries no proof of that. It
// returns the confirmed matches. Anybody else learns only whom to ask.
func confirmPeople(ctx context.Context, tx *sql.Tx, dump *DBDump, manifest *Manifest, opts RestoreOptions) ([]PersonMatch, error) {
	matches, err := matchPeople(ctx, tx, dump)
	if err != nil {
		return nil, err
	}
	if len(matches) == 0 {
		return nil, nil
	}
	if !opts.InstanceAdmin {
		return nil, &PeopleUnconfirmedError{}
	}
	var different []string
	for _, m := range matches {
		if !m.sameAddress {
			different = append(different, fmt.Sprintf("%s (%s) in the bundle, %s (%s) here", m.BundleEmail, m.BundleID, m.ServerEmail, m.ServerID))
		}
	}
	if len(different) > 0 {
		return nil, fmt.Errorf("%w: an id belongs to a different address here, or an address to more than one account, so nothing shows who they are. Nothing was restored:\n  %s", ErrPeopleConflict, strings.Join(different, "\n  "))
	}
	code, err := peopleCode(manifest, matches)
	if err != nil {
		return nil, err
	}
	if !hmac.Equal([]byte(code), []byte(strings.TrimSpace(opts.ConfirmPeople))) {
		return nil, &PeopleUnconfirmedError{Matches: matches, Code: code}
	}
	return matches, nil
}

// peopleCode stands for exactly these matches in exactly this bundle.
func peopleCode(manifest *Manifest, matches []PersonMatch) (string, error) {
	raw, err := json.Marshal(struct {
		Payload string
		Matches []PersonMatch
	}{manifest.Checksums.PayloadSHA256, matches})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:16]), nil
}
