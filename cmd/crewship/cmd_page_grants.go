package main

// `crewship page grant|revoke|grants` — the Pages ACL from the command line
// (docs/specs/pages.md §7.1b, §11, §11b decision 13).
//
//	GET    /api/v1/pages/{slug}/grants   page grants <slug>
//	PUT    /api/v1/pages/{slug}/grants   page grant  <slug> --user|--crew|--agent <ref> --level …
//	DELETE /api/v1/pages/{slug}/grants   page revoke <slug> --user|--crew|--agent <ref>
//
// The flags are the PRD's, verbatim (§7.1b):
//
//	crewship page grant  fleet-201 --agent watcher --level produce --panels sluzby,zatizeni
//	crewship page grant  fleet-201 --crew  lookout --level read
//	crewship page grant  fleet-201 --user  ada@example.com --level write
//	crewship page grant  fleet-201 --everyone --level read
//	crewship page revoke fleet-201 --agent watcher
//	crewship page grants fleet-201
//
// Three properties this file holds to:
//
//  1. REVOKE IS SYMMETRIC WITH GRANT (§11b decision 13). The same three
//     subject flags, resolved by the same references. "An asymmetric revoke is
//     how a grant becomes impossible to remove", and the CLI is where that
//     asymmetry would first be felt.
//
//  2. THE SUBJECT IS A REFERENCE, NOT AN ID. `--agent watcher`, not a CUID.
//     The server resolves it, exactly as it resolves `owner: crew/lookout` in
//     a page spec — one resolution path, on the side that owns the tables.
//
//  3. IT NEVER DECIDES ANYTHING. Whether a grant may be issued, and whether a
//     stored one is still worth anything, are server-side questions (§7.1
//     rule 5). `page grants` prints the server's own verdict on each row,
//     including the word "inert" and the reason — a client that filtered those
//     out would be hiding the one thing the operator needs to see.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/spf13/cobra"
)

// ── The wire (mirrors internal/api/pages_grants.go) ────────────────────────

type pageGrantJSON struct {
	SubjectType string   `json:"subject_type" yaml:"subject_type"`
	Subject     string   `json:"subject" yaml:"subject"`
	SubjectID   string   `json:"subject_id" yaml:"subject_id"`
	Level       string   `json:"level" yaml:"level"`
	Panels      []string `json:"panels" yaml:"panels"`
	GrantedBy   string   `json:"granted_by" yaml:"granted_by"`
	GrantedAt   string   `json:"granted_at" yaml:"granted_at"`
	Live        bool     `json:"live" yaml:"live"`
	InertReason string   `json:"inert_reason" yaml:"inert_reason"`
}

type pageGrantsJSON struct {
	Page   string          `json:"page" yaml:"page"`
	Grants []pageGrantJSON `json:"grants" yaml:"grants"`
	// CanDelegateAgentEdit is the server's answer for the caller: only the
	// page's owner grants an agent write or produce.
	CanDelegateAgentEdit bool `json:"can_delegate_agent_edit" yaml:"can_delegate_agent_edit"`
}

// pageGrantWriteBody is the PUT body.
type pageGrantWriteBody struct {
	ReplaceLevels []string `json:"replace_levels,omitempty" yaml:"replace_levels,omitempty"`
	SubjectType   string   `json:"subject_type" yaml:"subject_type"`
	Subject       string   `json:"subject" yaml:"subject"`
	Level         string   `json:"level" yaml:"level"`
	Panels        []string `json:"panels,omitempty" yaml:"panels,omitempty"`
}

// ── grant ──────────────────────────────────────────────────────────────────

var pageGrantCmd = &cobra.Command{
	Use:     "grant <slug>",
	Aliases: []string{"share"},
	Short:   "Grant read, comment, propose, produce or write on a page to a user, a crew or an agent",
	Long: `Widen who reaches a page. Three verbs, deliberately separate:

  read     may see the page and its panels
  propose  an agent only: may see the page and, on a shared Document, propose
           changes that a person accepts or rejects; never edits. Elsewhere it
           reaches the page like read. The default for --agent.
  produce  may push payloads into NAMED panels (--panels)
  write    may edit the page spec — add, remove and re-arrange panels

  crewship page grant brief --agent writer
  crewship page grant fleet-201 --agent watcher --level produce --panels sluzby
  crewship page grant fleet-201 --crew lookout --level read
  crewship page grant fleet-201 --user ada@example.com --level write
  crewship page grant fleet-201 --everyone --level read
  crewship page grant fleet-201 --user user-id --level read --replace

By default grants are additive. --replace changes an existing direct user grant
by ID and verifies it. Crew, folder, workspace and producer access can still apply.

--everyone grants to every current member of the workspace, including anyone
who joins later, and carries read, comment or write: produce names a producer,
and everyone is not one. On an artifact, read and comment reach only the shared
version, and write the latest version; neither lets a member share a version.
An agent never matches it. A guest and a non-member gain nothing on a Word,
Sheet, project or Design. A private artifact refuses the grant with exit 5.

Access to an HTML artifact, App or presentation includes the entire source of
its shared version, including files the app never opens. The command says so on
standard error before it grants anything.

Two rules the server enforces and this command cannot talk it out of:

  A grant widens access to the PAGE, never to a crew's data. A grantee
  still sees only the panels their own crew membership permits; the rest
  arrive as sealed placeholders.

  Only a human issues a grant. An agent holding "write" may rebuild the
  page freely but can never widen who reaches it — not even to an agent
  in its own crew.

  Only the page's owner grants an agent "write" or "produce", or a crew
  "produce" (the owning user, or a member of the owning crew while the
  crew is not deleted): produce pushes the page's data, which is Edit of
  its data, and a crew's agents and routines push with a crew grant. A
  workspace admin can grant an agent read and a crew read or write, and
  can revoke any grant, but "--agent … --level write|produce" or
  "--crew … --level produce" from anyone else is refused with exit 4. An agent write or produce grant the owner
  did not issue, or whose issuer stopped owning the page, reaches nothing
  and has ended for good, also after its issuer comes to own the page; the
  owner issues a new one.

An agent's authority is a subset of yours and is re-checked every time it
is used: if you lose access to a crew, every grant you issued narrows
with you. "crewship page grants <slug>" shows which rows are still live.`,
	Args: pageGrantArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		subjectType, subject, err := pageGrantSubjectFromFlags(cmd)
		if err != nil {
			return err
		}
		level := strings.ToLower(strings.TrimSpace(mustFlagString(cmd, "level")))
		if level == "" && subjectType == "agent" && cmd.CalledAs() != "share" {
			// An agent starts at Propose; Edit is asked for by name.
			level = "propose"
		}
		if level == "" {
			return cli.WithExitCode(errors.New(
				`--level is required: "read" (see the page), "produce" (push into named panels) or "write" (edit the spec)`),
				cli.ExitValidation)
		}
		if level != "read" && level != "comment" && level != "propose" && level != "produce" && level != "write" {
			return cli.WithExitCode(errors.New("unknown page grant level"), cli.ExitValidation)
		}
		if level == "propose" && subjectType != "agent" {
			return cli.WithExitCode(errors.New(`"propose" names an agent; people get read, comment or write`), cli.ExitValidation)
		}
		if level == "comment" && subjectType == "agent" || cmd.CalledAs() == "share" && (subjectType == "agent" || level == "produce") {
			return cli.WithExitCode(errors.New("page share/comment grants are for people; agent production uses page grant --level produce"), cli.ExitValidation)
		}
		panels, _ := cmd.Flags().GetStringSlice("panels")
		panels = pageGrantCleanPanels(panels)
		if len(panels) > 0 && level != "produce" {
			return cli.WithExitCode(fmt.Errorf(
				"--panels scopes a produce grant and nothing else; %q covers the whole page", level), cli.ExitValidation)
		}

		client, err := pageClient()
		if err != nil {
			return err
		}
		body := pageGrantWriteBody{SubjectType: subjectType, Subject: subject, Level: level, Panels: panels}
		path := "/api/v1/pages/" + pagePathEscape(args[0]) + "/grants"
		replace, _ := cmd.Flags().GetBool("replace")
		if replace {
			if subjectType != "user" || level == "produce" {
				return cli.WithExitCode(errors.New("--replace requires --user ID and read, comment or write"), cli.ExitValidation)
			}
		}
		// Said without looking: who grants may not be allowed to read the source.
		fmt.Fprintf(cmd.ErrOrStderr(), "If %s is an HTML artifact, App or presentation, this access includes the entire source of its shared version, including files the app never opens.\n", args[0])
		if replace {
			return replacePageUserGrant(client, path, args[0], body)
		}
		resp, err := client.Put(path, body)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if err := pageCheckError(resp); err != nil {
			return err
		}
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			return fmt.Errorf("read response: %w", err)
		}
		f := newFormatter()
		switch f.Format {
		case "json", "yaml", "ndjson":
			return pageEmitMachine(f, raw, "{}")
		}
		scope := ""
		if len(panels) > 0 {
			scope = fmt.Sprintf(", scoped to %s", strings.Join(panels, ", "))
		}
		who := subjectType + "/" + subject
		if subjectType == "workspace" {
			who = "everyone in the workspace"
		}
		fmt.Printf("Granted %s on %s to %s%s.\n", level, args[0], who, scope)
		return nil
	},
}

// ── revoke ─────────────────────────────────────────────────────────────────

var pageRevokeCmd = &cobra.Command{
	Use:   "revoke <slug>",
	Short: "Withdraw a user's, crew's or agent's grants on a page",
	Long: `Withdraw a grant. Symmetric with "page grant": the same three subject
flags, the same references.

  crewship page revoke fleet-201 --agent watcher
  crewship page revoke fleet-201 --user ada@example.com --level produce

With no --level, every level that subject holds on the page is withdrawn —
"this agent no longer reaches this page" is the thing you mean during an
incident, and having to name each of three grants is how one gets missed.`,
	Args: pageGrantArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		subjectType, subject, err := pageGrantSubjectFromFlags(cmd)
		if err != nil {
			return err
		}
		level := strings.ToLower(strings.TrimSpace(mustFlagString(cmd, "level")))

		client, err := pageClient()
		if err != nil {
			return err
		}
		q := url.Values{}
		q.Set("subject_type", subjectType)
		if subject != "" {
			q.Set("subject", subject)
		}
		if level != "" {
			q.Set("level", level)
		}
		// The subject travels on the query string, not in a body: a DELETE
		// body is optional in HTTP and proxies drop it, and a revoke whose
		// subject went missing in flight would remove either nothing or
		// everything.
		resp, err := client.Delete("/api/v1/pages/" + pagePathEscape(args[0]) + "/grants?" + q.Encode())
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if err := pageCheckError(resp); err != nil {
			return err
		}
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			return fmt.Errorf("read response: %w", err)
		}
		f := newFormatter()
		switch f.Format {
		case "json", "yaml", "ndjson":
			return pageEmitMachine(f, raw, "{}")
		}
		what := "every grant"
		if level != "" {
			what = level
		}
		who := subjectType + "/" + subject
		if subjectType == "workspace" {
			who = "everyone in the workspace"
		}
		fmt.Printf("Revoked %s on %s from %s.\n", what, args[0], who)
		return nil
	},
}

// ── grants ─────────────────────────────────────────────────────────────────

var pageGrantsCmd = &cobra.Command{
	Use:   "grants <slug>",
	Short: "List a page's grants, and say which of them are still live",
	Long: `Show the page's ACL.

The STATUS column is the server's use-time verdict, not a stored field: a
grant is only worth anything while the human who issued it could issue it
again today. A row that reads "inert" is still stored and still visible —
it simply authorises nothing, and the reason says why.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := pageClient()
		if err != nil {
			return err
		}
		resp, err := client.Get("/api/v1/pages/" + pagePathEscape(args[0]) + "/grants")
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if err := pageCheckError(resp); err != nil {
			return err
		}
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			return fmt.Errorf("read response: %w", err)
		}
		f := newFormatter()
		switch f.Format {
		case "json", "yaml", "ndjson":
			return pageEmitMachine(f, raw, "{}")
		}
		var doc pageGrantsJSON
		if err := json.Unmarshal(raw, &doc); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
		if len(doc.Grants) == 0 {
			if f.Format != "quiet" {
				fmt.Printf("Page %s has no grants — it is reachable by its owner, workspace admins, and the crews that own its panels.\n", args[0])
				fmt.Println("Widen it: crewship page grant " + args[0] + " --crew <slug> --level read")
			}
			return nil
		}
		rows := make([][]string, 0, len(doc.Grants))
		for _, g := range doc.Grants {
			rows = append(rows, []string{
				g.SubjectType + "/" + pageDash(g.Subject), pageDash(g.Level),
				pageDash(strings.Join(g.Panels, ",")), pageDash(g.GrantedBy),
				pageDash(g.GrantedAt), pageGrantStatus(g),
			})
		}
		f.Table([]string{"SUBJECT", "LEVEL", "PANELS", "GRANTED BY", "GRANTED AT", "STATUS"}, rows)
		return nil
	},
}

// pageGrantStatus renders the server's verdict. The reason travels with the
// word: "inert" on its own tells an operator something is wrong without
// telling them what to fix.
func pageGrantStatus(g pageGrantJSON) string {
	if g.Live {
		return "live"
	}
	if strings.TrimSpace(g.InertReason) == "" {
		return "inert"
	}
	return "inert — " + g.InertReason
}

// pageGrantSubjectFromFlags reads exactly one of --user / --crew / --agent.
//
// Exactly one, enforced here rather than left to the server: two subject flags
// on one command line is an operator who meant two commands, and picking one
// of them silently is how the other grant never gets issued.
func pageGrantSubjectFromFlags(cmd *cobra.Command) (subjectType, subject string, err error) {
	found := make([]string, 0, 4)
	for _, kind := range []string{"user", "crew", "agent"} {
		if ref := strings.TrimSpace(mustFlagString(cmd, kind)); ref != "" {
			found = append(found, kind)
			subjectType, subject = kind, ref
		}
	}
	if everyone, _ := cmd.Flags().GetBool("everyone"); everyone {
		found = append(found, "everyone")
		subjectType, subject = "workspace", ""
	}
	switch len(found) {
	case 1:
		return subjectType, subject, nil
	case 0:
		return "", "", cli.WithExitCode(errors.New(
			"name the subject: --user <email>, --crew <slug>, --agent <slug> or --everyone"), cli.ExitValidation)
	default:
		return "", "", cli.WithExitCode(fmt.Errorf(
			"--%s and --%s were both given; a grant has exactly one subject, so run one command per subject",
			found[0], found[1]), cli.ExitValidation)
	}
}

// pageGrantOldWorkspaceSubject is the refusal for the retired boolean subject:
// --workspace is the global workspace selector and takes a value.
var pageGrantOldWorkspaceSubject = cli.WithExitCode(errors.New(
	"--workspace selects a workspace and takes a value; to name everyone in the workspace as the subject, use --everyone"),
	cli.ExitValidation)

// pageGrantArgs refuses the old boolean spelling. The global string flag would
// otherwise swallow the next flag as a workspace name, or take a former boolean
// literal such as --workspace=false as one and send a mutation there.
func pageGrantArgs(cmd *cobra.Command, args []string) error {
	if _, literal := strconv.ParseBool(flagWorkspace); literal == nil || strings.HasPrefix(flagWorkspace, "-") {
		return pageGrantOldWorkspaceSubject
	}
	return cobra.ExactArgs(1)(cmd, args)
}

// pageGrantFlagError names the replacement when the old spelling ends the
// command line, where the global flag has no value to swallow.
func pageGrantFlagError(_ *cobra.Command, err error) error {
	if strings.Contains(err.Error(), "needs an argument") && strings.Contains(err.Error(), "--workspace") {
		return pageGrantOldWorkspaceSubject
	}
	return err
}

// pageGrantCleanPanels drops blanks and duplicates while keeping the order
// they were written in.
func pageGrantCleanPanels(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, raw := range in {
		id := strings.TrimSpace(raw)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// mustFlagString (cmd_credential_binding.go) reads a string flag, trimmed,
// treating a lookup miss as empty.

func init() {
	for _, c := range []*cobra.Command{pageGrantCmd, pageRevokeCmd} {
		c.Flags().String("user", "", "Subject: a workspace member, by email or id")
		c.Flags().String("crew", "", "Subject: a crew, by slug or id")
		c.Flags().String("agent", "", "Subject: an agent, by slug or id")
		c.Flags().Bool("everyone", false, "Subject: everyone in the workspace (read, comment or write only, never produce)")
	}
	pageGrantCmd.SetFlagErrorFunc(pageGrantFlagError)
	pageRevokeCmd.SetFlagErrorFunc(pageGrantFlagError)
	pageGrantCmd.Flags().Bool("replace", false, "Replace and verify an existing direct user level by user ID")
	pageGrantCmd.Flags().String("level", "", `What is granted: "read", "comment", "propose" (agents; the default for --agent), "produce" or "write"`)
	pageGrantCmd.Flags().StringSlice("panels", nil,
		"Panel ids a produce grant covers (comma-separated, or repeat the flag); omit to cover every panel")
	pageRevokeCmd.Flags().String("level", "",
		`Withdraw only this level ("read", "comment", "propose", "produce", "write"); omit to withdraw every level the subject holds`)

	pageCmd.AddCommand(pageGrantCmd)
	pageCmd.AddCommand(pageRevokeCmd)
	pageCmd.AddCommand(pageGrantsCmd)
}

// Older servers ignore replace_levels. Verify the complete direct set even after a successful PUT.
func replacePageUserGrant(client *cli.Client, path, slug string, body pageGrantWriteBody) error {
	var producer string
	read := func() ([]byte, map[string]bool, error) {
		resp, err := client.Get(path)
		if err != nil {
			return nil, nil, err
		}
		defer resp.Body.Close()
		if err := pageCheckError(resp); err != nil {
			return nil, nil, err
		}
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, nil, err
		}
		var doc pageGrantsJSON
		if err := json.Unmarshal(raw, &doc); err != nil {
			return nil, nil, err
		}
		held := map[string]bool{}
		producer = ""
		for _, g := range doc.Grants {
			if g.SubjectType == "user" && g.SubjectID == body.Subject && g.Level == "produce" {
				producer = "all panels"
				if len(g.Panels) > 0 {
					producer = strings.Join(g.Panels, ", ")
				}
				if !g.Live {
					producer += " (inactive)"
				}
			}
			if g.SubjectType == "user" && g.SubjectID == body.Subject && (g.Level == "read" || g.Level == "comment" || g.Level == "write") {
				held[g.Level] = g.Live
			}
		}
		return raw, held, nil
	}
	raw, held, err := read()
	if err != nil {
		return err
	}
	if len(held) == 0 {
		return cli.WithExitCode(errors.New("no direct grant for that user ID. Check page grants first"), cli.ExitValidation)
	}
	if len(held) != 1 || !held[body.Level] {
		for _, level := range []string{"read", "comment", "write"} {
			if _, ok := held[level]; ok {
				body.ReplaceLevels = append(body.ReplaceLevels, level)
			}
		}
		resp, putErr := client.Put(path, body)
		if putErr == nil {
			putErr = pageCheckError(resp)
			resp.Body.Close()
		}
		raw, held, err = read()
		if resp != nil && putErr != nil && resp.StatusCode < 500 && resp.StatusCode != 408 {
			return putErr
		}
		if err != nil {
			return fmt.Errorf("could not verify the change. Check page grants: %w", err)
		}
		if len(held) != 1 || !held[body.Level] {
			return errors.New("could not verify a single live direct level. Older servers may keep both grants. Check page grants before retrying")
		}
	}
	effective := pageEffectiveUserLevel(client, strings.TrimSuffix(path, "/grants")+"/access", body.Subject)
	f := newFormatter()
	switch f.Format {
	case "json", "yaml", "ndjson":
		var doc map[string]json.RawMessage
		if err := json.Unmarshal(raw, &doc); err != nil {
			return err
		}
		doc["effective_level"], _ = json.Marshal(effective)
		raw, err = json.Marshal(doc)
		if err != nil {
			return err
		}
		return pageEmitMachine(f, raw, "{}")
	}
	fmt.Printf("Verified direct %s access on %s for user/%s. Effective access: %s.\n", body.Level, slug, body.Subject, effective)
	if producer != "" {
		fmt.Printf("Direct produce grant: %s.\n", producer)
	}
	return nil
}

// The access endpoint combines all paths visible to the caller.
func pageEffectiveUserLevel(client *cli.Client, path, id string) string {
	q := url.Values{"limit": {"1000"}}
	for pages := 0; pages < 20; pages++ {
		resp, err := client.Get(path + "?" + q.Encode())
		if err != nil {
			break
		}
		var doc struct {
			Subjects []struct {
				Type        string                             `json:"subject_type" yaml:"subject_type"`
				ID          string                             `json:"subject_id" yaml:"subject_id"`
				Permissions struct{ Read, Comment, Edit bool } `json:"effective_permissions" yaml:"effective_permissions"`
			} `json:"subjects" yaml:"subjects"`
			Next string `json:"next_cursor" yaml:"next_cursor"`
		}
		err = pageCheckError(resp)
		if err == nil {
			err = json.NewDecoder(resp.Body).Decode(&doc)
		}
		resp.Body.Close()
		if err != nil {
			break
		}
		for _, s := range doc.Subjects {
			if s.Type != "user" || s.ID != id {
				continue
			}
			switch {
			case s.Permissions.Edit:
				return "write"
			case s.Permissions.Comment:
				return "comment"
			case s.Permissions.Read:
				return "read"
			}
		}
		if doc.Next == "" {
			break
		}
		q.Set("cursor", doc.Next)
	}
	return "unknown"
}
