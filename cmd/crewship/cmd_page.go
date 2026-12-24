package main

// `crewship page` — the Pages CLI (docs/specs/pages.md §11).
//
// One command per endpoint, which is the repo rule and the contract agents
// actually read:
//
//	GET    /api/v1/pages                          page list
//	GET    /api/v1/pages/{slug}                   page get <slug>
//	POST   /api/v1/pages                          page create --file <yaml>
//	PATCH  /api/v1/pages/{slug}                   page update <slug> --file <yaml>
//	DELETE /api/v1/pages/{slug}                   page delete <slug> --yes
//	PUT    /api/v1/pages/{slug}/panels/{id}/data  page set <slug>/<panel> --data -
//
// Two things this file deliberately does NOT do:
//
//  1. It never sends provenance. There is no flag, no field and no branch here
//     through which a producer could claim a run id, a timestamp or an
//     identity — §4 rule 5 makes those server-attached and §7.1b makes agent
//     identity a property of the token. `page set` sends exactly the JSON it
//     read, and nothing else.
//
//  2. It never invents freshness. `fresh` / `stale` / `failed` /
//     `never_produced` are the server's verdict (§4 rule 2, §11b decision 8);
//     the CLI repeats the word it was given and shows the ABSOLUTE timestamp
//     next to it (§4 rule 3 — "age shown in absolute terms, not 'a while
//     ago'"). A stale panel that reads like a fresh one is the exact failure
//     the freshness contract exists to prevent.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/pages"
	"github.com/spf13/cobra"
)

var pageCmd = &cobra.Command{
	Use:   "page",
	Short: "Author and feed Pages — panel dashboards fed by producers, not queries",
	Long: `A Page is a slug-addressable board of panels. It holds no query, no
datasource and no credentials: it renders the last payload a producer
pushed, plus the provenance the server attached to that push.

Authoring is a YAML document (kind: Page); feeding it is one command:

  crewship page create --file fleet.page.yaml
  crewship page list
  crewship page get fleet-201
  crewship page get fleet-201 --format json
  echo '{"items":[{"name":"api","state":"ok"}]}' | crewship page set fleet-201/sluzby --data -
  crewship page update fleet-201 --file fleet.page.yaml
  crewship page delete fleet-201 --yes

Provenance — producer, run id, timestamp — is attached server-side and
appears in every panel footer. Freshness (fresh / stale / failed /
never_produced) is computed server-side from the panel's declared SLA.`,
}

// ── The wire (mirrors internal/api/pages_handler.go) ───────────────────────

type pageProvenanceJSON struct {
	Producer   string `json:"producer" yaml:"producer"`
	RunID      string `json:"run_id" yaml:"run_id"`
	ProducedAt string `json:"produced_at" yaml:"produced_at"`
}

type pagePanelJSON struct {
	ID string `json:"id" yaml:"id"`
	// §11b decision 14: a panel the caller may not see arrives as exactly
	// {panel_id, span, sealed, owner_crew_name}. The renderer keys on `sealed`
	// being PRESENT rather than on a field being absent, so a serialisation
	// bug can never be mistaken for a permission decision.
	PanelID       string `json:"panel_id" yaml:"panel_id"`
	Sealed        bool   `json:"sealed" yaml:"sealed"`
	OwnerCrewName string `json:"owner_crew_name" yaml:"owner_crew_name"`

	Schema     string              `json:"schema" yaml:"schema"`
	Title      string              `json:"title" yaml:"title"`
	Owner      string              `json:"owner" yaml:"owner"`
	Producer   string              `json:"producer" yaml:"producer"`
	SLASeconds int                 `json:"sla_seconds" yaml:"sla_seconds"`
	SLA        json.RawMessage     `json:"sla" yaml:"sla"`
	Span       int                 `json:"span" yaml:"span"`
	State      string              `json:"state" yaml:"state"`
	Reason     string              `json:"reason" yaml:"reason"`
	Data       json.RawMessage     `json:"data" yaml:"data"`
	Provenance *pageProvenanceJSON `json:"provenance" yaml:"provenance"`

	// The authored half. The server sends these only to a caller who may edit
	// the spec (attachAuthoredHalf), and until they were read here the human
	// output could not show them at all: someone auditing their own page saw
	// state and data and had no way to learn that the panel carries a wake
	// gate, an on_failure crew, a refresh trigger or buttons. `--format json`
	// was unaffected, so agents were fine and only people were misled.
	Icon      string          `json:"icon" yaml:"icon"`
	Tab       string          `json:"tab" yaml:"tab"`
	Public    bool            `json:"public" yaml:"public"`
	Refresh   string          `json:"refresh" yaml:"refresh"`
	Wake      json.RawMessage `json:"wake" yaml:"wake"`
	OnFailure json.RawMessage `json:"on_failure" yaml:"on_failure"`
	Actions   json.RawMessage `json:"actions" yaml:"actions"`
}

// authoredSummary renders the sensor and action half as one line per feature,
// or "" when the panel declares none of it.
//
// A summary rather than the YAML: the point is that a reader auditing a page
// learns the gate EXISTS. What it says is `page export`'s job, and printing a
// nested block per panel would bury the data the panel is actually showing.
func (p pagePanelJSON) authoredSummary() []string {
	var out []string
	if p.Tab != "" {
		out = append(out, "tab:      "+p.Tab)
	}
	if p.Public {
		out = append(out, "public:   yes — this panel is served on the page's public links")
	}
	if n := jsonArrayLen(p.Wake); n > 0 {
		out = append(out, fmt.Sprintf("wake:     %d gate(s) — see `crewship automation list`", n))
	}
	if len(bytes.TrimSpace(p.OnFailure)) > 0 && string(bytes.TrimSpace(p.OnFailure)) != "null" {
		out = append(out, "on_fail:  declared — an SLA lapse opens an issue")
	}
	if p.Refresh != "" {
		out = append(out, "refresh:  "+p.Refresh)
	}
	if n := jsonArrayLen(p.Actions); n > 0 {
		out = append(out, fmt.Sprintf("actions:  %d — dispatch with `crewship page action`", n))
	}
	return out
}

// jsonArrayLen counts a raw JSON array without caring what is in it.
func jsonArrayLen(raw json.RawMessage) int {
	if len(bytes.TrimSpace(raw)) == 0 {
		return 0
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return 0
	}
	return len(items)
}

type pageJSON struct {
	CreatedByTest bool `json:"created_by_test" yaml:"created_by_test"`
	// CreatedByAgent is absent when the server does not know.
	CreatedByAgent bool            `json:"created_by_agent,omitempty" yaml:"created_by_agent,omitempty"`
	Archived       bool            `json:"archived" yaml:"archived"`
	ArchivedAt     string          `json:"archived_at,omitempty" yaml:"archived_at,omitempty"`
	ID             string          `json:"id" yaml:"id"`
	Slug           string          `json:"slug" yaml:"slug"`
	Name           string          `json:"name" yaml:"name"`
	Description    string          `json:"description" yaml:"description"`
	Owner          string          `json:"owner" yaml:"owner"`
	Icon           string          `json:"icon" yaml:"icon"`
	Color          string          `json:"color" yaml:"color"`
	Panels         []pagePanelJSON `json:"panels" yaml:"panels"`
	UpdatedAt      string          `json:"updated_at" yaml:"updated_at"`
	// RulesOnHold is there for a caller who may edit the page.
	RulesOnHold            []pageRuleOnHoldJSON `json:"rules_on_hold,omitempty" yaml:"rules_on_hold,omitempty"`
	RulesOnHoldUnavailable bool                 `json:"rules_on_hold_unavailable,omitempty" yaml:"rules_on_hold_unavailable,omitempty"`
}

// pageListRowJSON is one index row. `panel_count` is what the server sends;
// `panels` is read as a number too, because a list that carries a count under
// the plural noun is the other reasonable shape and reading both costs a line.
type pageListRowJSON struct {
	CreatedByTest       bool           `json:"created_by_test" yaml:"created_by_test"`
	CreatedByAgent      bool           `json:"created_by_agent,omitempty" yaml:"created_by_agent,omitempty"`
	Archived            bool           `json:"archived" yaml:"archived"`
	ArchivedAt          string         `json:"archived_at,omitempty" yaml:"archived_at,omitempty"`
	CanMove             bool           `json:"can_move" yaml:"can_move"`
	CanRemoveFromFolder bool           `json:"can_remove_from_folder" yaml:"can_remove_from_folder"`
	Slug                string         `json:"slug" yaml:"slug"`
	Name                string         `json:"name" yaml:"name"`
	Owner               string         `json:"owner" yaml:"owner"`
	PanelCount          int            `json:"panel_count" yaml:"panel_count"`
	Panels              json.Number    `json:"panels" yaml:"panels"`
	PanelStates         map[string]int `json:"panel_states" yaml:"panel_states"`
	State               string         `json:"state" yaml:"state"`
	LastProducedAt      string         `json:"last_produced_at" yaml:"last_produced_at"`
	UpdatedAt           string         `json:"updated_at" yaml:"updated_at"`
	// Reach is how the caller reaches the page (owner, role, crew:<slug>,
	// panel_crew:<slug>, grant) — the server's answer about the caller,
	// repeated, never derived here from the owner column.
	Reach []string `json:"reach" yaml:"reach"`
}

// slaLabel renders the panel's SLA. `sla_seconds` is canonical (§11b decision
// 3); the `sla` fallback exists because §4 rule 1 makes the SLA mandatory, so a
// panel that carries it in the older sugar form must still print it rather than
// print nothing and read as a panel that cannot go stale.
func (p pagePanelJSON) slaLabel() string {
	if p.SLASeconds > 0 {
		return fmt.Sprintf("%ds", p.SLASeconds)
	}
	raw := strings.TrimSpace(string(p.SLA))
	if raw == "" || raw == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(p.SLA, &s) == nil {
		return s
	}
	return raw
}

func (r pageListRowJSON) panelCount() int {
	if r.PanelCount > 0 {
		return r.PanelCount
	}
	if n, err := r.Panels.Int64(); err == nil {
		return int(n)
	}
	return 0
}

// pageWriteJSON is what create and update send: the PARSED spec as JSON
// (§11b decision 2). The CLI parses the YAML; the server validates it. Sending
// the document verbatim as a string would leave the server holding an opaque
// blob it is required by §10b.1 to validate.
type pageWriteJSON struct {
	CreatedByTest *bool                `json:"created_by_test,omitempty" yaml:"created_by_test,omitempty"`
	AllowEmpty    bool                 `json:"allow_empty,omitempty" yaml:"allow_empty,omitempty"`
	Slug          string               `json:"slug" yaml:"slug"`
	Name          string               `json:"name" yaml:"name"`
	Description   string               `json:"description,omitempty" yaml:"description,omitempty"`
	Panels        []pageWritePanelJSON `json:"panels" yaml:"panels"`
	// Owner hands the page to a crew instead of to whoever ran the command.
	//
	// It is NOT part of the page document, and that is the decision rather than
	// an oversight: the document is the spec, and a spec that carried ownership
	// would re-assert it on every `page update` — turning a re-apply into a
	// silent transfer. Ownership is decided once, at creation, and moving it
	// afterwards is a transfer with its own rules (§7.1 rule 1b). So this rides
	// on the create REQUEST, is set from --owner, and `update` never sends it.
	//
	// Omitted means the server's default: the creator owns the page.
	Owner string `json:"owner,omitempty" yaml:"owner,omitempty"`
	// Icon and Color are the page's avatar (#2563) — a crew icon name and a
	// crew palette key, set from --icon / --color. Like Owner they are NOT part
	// of the document: the document is the contract, the avatar is the
	// picture beside it. Pointers, because on `update` the server reads an
	// omitted field as "keep" and "" as "clear", and a flag not passed must
	// be the former.
	Icon  *string `json:"icon,omitempty" yaml:"icon,omitempty"`
	Color *string `json:"color,omitempty" yaml:"color,omitempty"`
}

// pageAvatarPatchJSON is the body `page update` sends when only --icon or
// --color was passed: no name, no panels, so the server touches nothing else.
type pageAvatarPatchJSON struct {
	Icon  *string `json:"icon,omitempty" yaml:"icon,omitempty"`
	Color *string `json:"color,omitempty" yaml:"color,omitempty"`
}

// pageAvatarFromFlags reads --icon and --color as pointers: nil when the flag
// was not passed, a pointer to "" when it was passed empty (clear).
func pageAvatarFromFlags(cmd *cobra.Command) (icon, color *string) {
	if cmd.Flags().Changed("icon") {
		v, _ := cmd.Flags().GetString("icon")
		v = strings.TrimSpace(v)
		icon = &v
	}
	if cmd.Flags().Changed("color") {
		v, _ := cmd.Flags().GetString("color")
		v = strings.TrimSpace(v)
		color = &v
	}
	return icon, color
}

type pageWritePanelJSON struct {
	ID     string `json:"id" yaml:"id"`
	Schema string `json:"schema" yaml:"schema"`
	Title  string `json:"title,omitempty" yaml:"title,omitempty"`
	// The panel's glyph (internal/pages/icons.go). ParseDocument has already
	// refused anything outside the closed set, and the server refuses it again.
	Icon string `json:"icon,omitempty" yaml:"icon,omitempty"`
	// The tab this panel renders under (internal/pages/tabs.go). Sent for the
	// same reason as the icon: it is authored page structure, and a field the
	// CLI drops is a field `crewship page update --file page.yaml` deletes.
	Tab        string `json:"tab,omitempty" yaml:"tab,omitempty"`
	Owner      string `json:"owner" yaml:"owner"`
	Producer   string `json:"producer" yaml:"producer"`
	SLASeconds int    `json:"sla_seconds" yaml:"sla_seconds"`
	Span       int    `json:"span" yaml:"span"`
	Public     bool   `json:"public,omitempty" yaml:"public,omitempty"`
	// Actions ride through verbatim (§8b.1). The CLI does not interpret them:
	// ParseDocument already refused anything the vocabulary does not admit, and
	// the server validates again, which is the gate. Re-encoding them field by
	// field here would be a place for the two representations to drift.
	Actions []pages.PanelAction `json:"actions,omitempty" yaml:"actions,omitempty"`
	// Wake gates and on_failure ride through verbatim for the same reason
	// (§5, §4 rule 4). The predicate in `when:` is parsed by the SERVER, which
	// is where the panel's schema is known and where the refusal has to
	// happen; a CLI-side parse would be a second grammar to keep in step.
	Wake      []pages.PanelWake     `json:"wake,omitempty" yaml:"wake,omitempty"`
	OnFailure *pages.PanelOnFailure `json:"on_failure,omitempty" yaml:"on_failure,omitempty"`
	// The event that runs this panel's producer (internal/pages/refresh.go).
	// Sent for the reason the tab is: a field the CLI drops is a field
	// `crewship page update --file page.yaml` DELETES — and here what is
	// deleted is the `automations` row that makes the trigger real, so the
	// page would go on looking like it refreshes and stop doing it.
	Refresh string `json:"refresh,omitempty" yaml:"refresh,omitempty"`
}

// ── list ───────────────────────────────────────────────────────────────────

var pageListCmd = &cobra.Command{
	Use:   "list",
	Short: "List the pages in this workspace",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		query := url.Values{}
		if err := pageCatalogFilters(cmd, query); err != nil {
			return err
		}
		audience, _ := cmd.Flags().GetString("audience")
		if audience != "" {
			if audience != "all" && audience != "personal" {
				return errors.New("audience must be all or personal")
			}
			query.Set("audience", audience)
		}
		for _, flag := range []string{"test-items", "archived"} {
			value, _ := cmd.Flags().GetString(flag)
			if value != "exclude" && value != "only" && value != "include" {
				return fmt.Errorf("%s must be exclude, only or include", flag)
			}
			if cmd.Flags().Changed(flag) {
				query.Set(strings.ReplaceAll(flag, "-", "_"), value)
			}
		}
		if agent, _ := cmd.Flags().GetBool("created-by-agent"); agent {
			query.Set("created_by_agent", "only")
		}
		for _, flag := range []string{"limit", "offset"} {
			if cmd.Flags().Changed(flag) {
				value, _ := cmd.Flags().GetInt(flag)
				if value < 0 || (flag == "limit" && (value == 0 || value > 500)) {
					return fmt.Errorf("invalid %s", flag)
				}
				query.Set(flag, fmt.Sprint(value))
			}
		}
		client, err := pageClient()
		if err != nil {
			return err
		}
		path := "/api/v1/pages"
		if len(query) > 0 {
			path += "?" + query.Encode()
		}
		resp, err := client.Get(path)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if err := pageCheckError(resp); err != nil {
			return err
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return fmt.Errorf("read response: %w", err)
		}

		f := newFormatter()
		switch f.Format {
		case "json", "yaml", "ndjson":
			return pageEmitMachine(f, body, "[]")
		}

		var rows []pageListRowJSON
		if err := json.Unmarshal(body, &rows); err != nil {
			// A wrapped envelope ({"pages": [...]}) is the other convention in
			// this repo; read it rather than printing nothing.
			var wrapped struct {
				Pages []pageListRowJSON `json:"pages" yaml:"pages"`
				Rows  []pageListRowJSON `json:"rows" yaml:"rows"`
			}
			if err2 := json.Unmarshal(body, &wrapped); err2 != nil {
				return fmt.Errorf("decode response: %w", err)
			}
			rows = wrapped.Pages
			if rows == nil {
				rows = wrapped.Rows
			}
		}
		// The empty-state prose is for a human. Under `quiet` the contract is
		// one id per line and nothing else, so a sentence here would be piped
		// into the next command as if it were a slug.
		if len(rows) == 0 {
			if f.Format != "quiet" {
				fmt.Println("No pages yet.")
				fmt.Println("Author one: crewship page create --file <page.yaml>")
			}
			return nil
		}
		// f.Table rather than a tabwriter: `quiet` is a repo-wide contract —
		// print rows[i][0], one per line, so the next command can consume it —
		// and a hand-rolled table silently ignores it, printing the full human
		// table with headers into whatever was meant to read ids.
		out := make([][]string, 0, len(rows))
		for _, row := range rows {
			out = append(out, []string{
				row.Slug, row.Name, fmt.Sprintf("%d", row.panelCount()),
				pageDash(row.State), pageDash(row.Owner), pageDash(strings.Join(row.Reach, ", ")),
				pageDash(row.LastProducedAt),
			})
		}
		f.Table([]string{"SLUG", "NAME", "PANELS", "STATE", "OWNER", "REACH", "LAST DATA"}, out)
		return nil
	},
}

// ── get ────────────────────────────────────────────────────────────────────

var pageGetCmd = &cobra.Command{
	Use:   "get <slug>",
	Short: "Show one page: its panels, their data, freshness and provenance",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := pageClient()
		if err != nil {
			return err
		}
		resp, err := client.Get("/api/v1/pages/" + pagePathEscape(args[0]))
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if err := pageCheckError(resp); err != nil {
			return err
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return fmt.Errorf("read response: %w", err)
		}

		f := newFormatter()
		switch f.Format {
		case "json", "yaml", "ndjson":
			// The server's document, passed through. Re-encoding it from a
			// typed struct would silently drop any field this build does not
			// know about, and a machine format that quietly loses fields is
			// worse than one that never had them.
			return pageEmitMachine(f, body, "{}")
		}

		var page pageJSON
		if err := json.Unmarshal(body, &page); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
		printPageHuman(page)
		return nil
	},
}

// printPageHuman renders the page for a person.
//
// Every panel prints its state IN WORDS and, when it has data, the absolute
// timestamp and the provenance triple. §4 rule 3 forbids the relative form:
// "a while ago" is precisely the phrase the PRD names as the thing not to
// print, because it reads as "recently" whatever the number behind it is.
func printPageHuman(page pageJSON) {
	fmt.Printf("%s%s%s  (%s)\n", cli.Bold, page.Name, cli.Reset, page.Slug)
	if page.Description != "" {
		fmt.Printf("%s\n", page.Description)
	}
	if page.Owner != "" {
		fmt.Printf("owner: %s\n", page.Owner)
	}
	if page.Icon != "" || page.Color != "" {
		fmt.Printf("icon:  %s\n", pageAvatarLabel(page.Icon, page.Color))
	}
	fmt.Println()

	if len(page.Panels) == 0 {
		fmt.Println("This page has no panels you can see.")
		return
	}
	for _, p := range page.Panels {
		if p.Sealed {
			// The slot is on the page and its width is real; everything else
			// about it belongs to a crew this caller is not in.
			fmt.Printf("%s[%s]%s  sealed — owned by %s, and not visible to you\n\n",
				cli.Dim, pageDash(p.PanelID), cli.Reset, pageDash(p.OwnerCrewName))
			continue
		}
		title := p.Title
		if title == "" {
			title = p.ID
		}
		fmt.Printf("%s%s%s  [%s]  %s\n", cli.Bold, title, cli.Reset, p.ID, p.Schema)
		fmt.Printf("  state:    %s%s\n", p.State, pageReasonSuffix(p))
		fmt.Printf("  owner:    %s\n", pageDash(p.Owner))
		fmt.Printf("  producer: %s\n", pageDash(p.Producer))
		if sla := p.slaLabel(); sla != "" {
			fmt.Printf("  sla:      %s\n", sla)
		}
		for _, line := range p.authoredSummary() {
			fmt.Printf("  %s\n", line)
		}
		if prov := p.Provenance; prov != nil {
			// The footer §4 rule 5 requires: producer, run id, timestamp —
			// every one of them written by the server.
			fmt.Printf("  produced: %s by %s (run %s)\n",
				pageDash(prov.ProducedAt), pageDash(prov.Producer), pageDash(prov.RunID))
		} else {
			fmt.Printf("  produced: — nothing has been pushed to this panel yet\n")
		}
		if len(p.Data) > 0 && string(p.Data) != "null" {
			var pretty bytes.Buffer
			if err := json.Indent(&pretty, p.Data, "  ", "  "); err == nil {
				fmt.Printf("  data:     %s\n", pretty.String())
			} else {
				fmt.Printf("  data:     %s\n", string(p.Data))
			}
		}
		fmt.Println()
	}
}

// pageAvatarLabel prints the avatar the way the picker names it: the icon,
// then the colour, an em dash for whichever half is not set.
func pageAvatarLabel(icon, color string) string {
	return pageDash(icon) + " · " + pageDash(color)
}

func pageReasonSuffix(p pagePanelJSON) string {
	if strings.TrimSpace(p.Reason) == "" {
		return ""
	}
	return " — " + p.Reason
}

// ── create / update ────────────────────────────────────────────────────────

var pageCreateCmd = &cobra.Command{
	Use:   "create",
	Short: "Create a page from a YAML (or JSON) page document",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		doc, err := pageDocumentFromFlag(cmd)
		if err != nil {
			return err
		}
		owner, err := pageOwnerFromFlag(cmd)
		if err != nil {
			return err
		}
		allowEmpty, _ := cmd.Flags().GetBool("allow-empty")
		if allowEmpty && (len(doc.Spec.Panels) != 0 || owner != "") {
			return cli.WithExitCode(errors.New("--allow-empty requires no panels and the default human owner"), cli.ExitValidation)
		}
		client, err := pageClient()
		if err != nil {
			return err
		}
		body := pageWriteFrom(doc)
		body.AllowEmpty = allowEmpty
		if cmd.Flags().Changed("test-item") {
			value, _ := cmd.Flags().GetBool("test-item")
			body.CreatedByTest = &value
		}
		body.Owner = owner
		body.Icon, body.Color = pageAvatarFromFlags(cmd)
		resp, err := client.Post("/api/v1/pages", body)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if err := pageCheckError(resp); err != nil {
			return err
		}
		return pagePrintWriteResult(resp, "created")
	},
}

var pageUpdateCmd = &cobra.Command{
	Use:   "update <slug>",
	Short: "Replace a page's spec from a YAML (or JSON) page document, or change its icon and colour",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		icon, color := pageAvatarFromFlags(cmd)
		path, _ := cmd.Flags().GetString("file")
		// The avatar alone is a legitimate update (#2563): no document, so
		// the server keeps the name, the description and every panel exactly
		// as they are. A document with the flags beside it sends both.
		var body any
		if strings.TrimSpace(path) == "" && (icon != nil || color != nil) {
			body = pageAvatarPatchJSON{Icon: icon, Color: color}
		} else {
			doc, err := pageDocumentFromFlag(cmd)
			if err != nil {
				if icon == nil && color == nil {
					return cli.WithExitCode(errors.New("--file is required: a page is authored as a YAML document (kind: Page); "+
						"to change only the icon or colour, pass --icon or --color without --file"), cli.ExitValidation)
				}
				return err
			}
			if doc.Metadata.Slug != "" && doc.Metadata.Slug != args[0] {
				return cli.WithExitCode(fmt.Errorf(
					"the document declares slug %q but you asked to update %q; a page's slug is its address",
					doc.Metadata.Slug, args[0]), cli.ExitValidation)
			}
			write := pageWriteFrom(doc)
			write.Slug = ""
			write.Icon, write.Color = icon, color
			body = write
		}
		client, err := pageClient()
		if err != nil {
			return err
		}
		resp, err := client.Patch("/api/v1/pages/"+pagePathEscape(args[0]), body)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if err := pageCheckError(resp); err != nil {
			return err
		}
		return pagePrintWriteResult(resp, "updated")
	},
}

// pageOwnerFromFlag reads --owner and refuses anything that is not a crew.
//
// Why a crew is the only value worth typing: page ownership decides who may
// push to a `script`- or `webhook`-produced panel by hand (mayProduce,
// internal/api/pages_authz.go), and isPageOwner counts every MEMBER of an
// owning crew. So `--owner crew/ops` is what turns "the person who ran the
// command may hand-write these panels" into "the ops crew may" — which is the
// difference between a personal page and a team's board.
//
// `user/<self>` is refused rather than accepted as a no-op: it is already the
// default, and admitting it would invite `user/<somebody-else>`, which the
// server refuses anyway because handing a page to another person is a transfer
// and not a creation.
func pageOwnerFromFlag(cmd *cobra.Command) (string, error) {
	raw := strings.TrimSpace(cmd.Flags().Lookup("owner").Value.String())
	if raw == "" {
		return "", nil
	}
	kind, ref, ok := strings.Cut(raw, "/")
	if !ok || kind != "crew" || strings.TrimSpace(ref) == "" {
		return "", cli.WithExitCode(fmt.Errorf(
			"--owner %q must be crew/<slug>: a page is owned by its creator unless it is handed to a crew, "+
				"and every member of that crew may then hand-write its script-produced panels", raw), cli.ExitValidation)
	}
	return raw, nil
}

// pageDocumentFromFlag reads and validates the authored document.
//
// Validation happens here as well as on the server, and that is not
// duplication for its own sake: a typo in a panel's schema should cost a local
// error message naming the line, not a round trip. The server's validation is
// the gate (§10b.1); this one is the fast fail.
func pageDocumentFromFlag(cmd *cobra.Command) (*pages.Document, error) {
	path, _ := cmd.Flags().GetString("file")
	if strings.TrimSpace(path) == "" {
		return nil, cli.WithExitCode(errors.New("--file is required: a page is authored as a YAML document (kind: Page)"), cli.ExitValidation)
	}
	var raw []byte
	var err error
	if path == "-" {
		raw, err = io.ReadAll(os.Stdin)
	} else {
		raw, err = os.ReadFile(path)
	}
	if err != nil {
		return nil, cli.WithExitCode(fmt.Errorf("read %s: %w", path, err), cli.ExitValidation)
	}
	var doc *pages.Document
	allowEmpty, _ := cmd.Flags().GetBool("allow-empty")
	if allowEmpty {
		doc, err = pages.ParseDocumentAllowEmpty(raw)
	} else {
		doc, err = pages.ParseDocument(raw)
	}
	if err != nil {
		return nil, cli.WithExitCode(err, cli.ExitValidation)
	}
	return doc, nil
}

// pageWriteFrom flattens the parsed document into the request body.
//
// `sla: 30s` becomes `sla_seconds: 30` here — §11b decision 3: one
// representation in the database, one on the wire, one for humans.
func pageWriteFrom(doc *pages.Document) *pageWriteJSON {
	out := &pageWriteJSON{
		Slug:        doc.Metadata.Slug,
		Name:        doc.Metadata.Name,
		Description: doc.Metadata.Description,
		Panels:      make([]pageWritePanelJSON, 0, len(doc.Spec.Panels)),
	}
	for i := range doc.Spec.Panels {
		p := &doc.Spec.Panels[i]
		sla, _ := p.SLADuration() // already validated by ParseDocument
		out.Panels = append(out.Panels, pageWritePanelJSON{
			ID:         p.ID,
			Schema:     string(p.Schema),
			Title:      p.Title,
			Icon:       string(p.Icon),
			Tab:        p.Tab,
			Owner:      p.Owner,
			Producer:   p.Producer,
			SLASeconds: int(sla.Seconds()),
			Span:       p.Span,
			Public:     p.Public,
			Actions:    p.Actions,
			Wake:       p.Wake,
			OnFailure:  p.OnFailure,
			Refresh:    string(p.Refresh),
		})
	}
	return out
}

func pagePrintWriteResult(resp *http.Response, verb string) error {
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}
	f := newFormatter()
	switch f.Format {
	case "json", "yaml", "ndjson":
		return pageEmitMachine(f, body, "{}")
	}
	var page pageJSON
	if err := json.Unmarshal(body, &page); err != nil {
		fmt.Printf("Page %s.\n", verb)
		return nil
	}
	fmt.Printf("Page %s: %s (%s), %d panel(s).\n", verb, page.Name, page.Slug, len(page.Panels))
	pagePrintRulesOnHold(page)
	return nil
}

// ── delete ─────────────────────────────────────────────────────────────────

var pageDeleteCmd = &cobra.Command{
	Use:   "delete <slug>",
	Short: "Delete a page and its panels, or several archived pages with --archived",
	Long: `Delete a page with its panels, versions, data and comments. This cannot be undone.

With --archived the command takes up to 200 pages and deletes only those that
are in the archive. It previews every page, asks once, and reports each page.
The rights are the same as for deleting one page. A page that was restored or
changed after the preview is left alone. The exit code is not 0 when any page
was not deleted.`,
	Example: `  crewship page delete fleet-201 --yes
  crewship page delete old-report smoke-test-1 --archived --dry-run
  crewship page delete old-report smoke-test-1 --archived --yes`,
	Args: pageDeleteArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		if archived, _ := cmd.Flags().GetBool("archived"); archived {
			return runPageArchiveDelete(cmd, args)
		}
		// §11b decision 5: every destructive command in this CLI gates on
		// confirmAction, and --yes is what makes it scriptable. A delete an
		// agent cannot run non-interactively is not usable by an agent.
		if err := confirmAction(cmd, fmt.Sprintf("Delete page %q and every panel on it?", args[0])); err != nil {
			return err
		}
		client, err := pageClient()
		if err != nil {
			return err
		}
		resp, err := client.Delete("/api/v1/pages/" + pagePathEscape(args[0]))
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if err := pageCheckError(resp); err != nil {
			return err
		}
		// A 204 carries no body, so there is nothing to pass through — but a
		// command that answers only in prose is one an agent cannot check.
		// Every other page command honours --format; this synthesises the
		// receipt the server had no body to send.
		if f := newFormatter(); f.Format != "table" && f.Format != "" {
			return f.Machine(map[string]any{"slug": args[0], "deleted": true})
		}
		fmt.Printf("Page %s deleted.\n", args[0])
		return nil
	},
}

// ── set ────────────────────────────────────────────────────────────────────

var pageSetCmd = &cobra.Command{
	Use:   "set <slug>/<panel>",
	Short: "Push a panel's payload (JSON on stdin with --data -)",
	Long: `Push one panel's payload. This is the single write path, and it is
what appears in every producer script:

  watch-services --json | crewship page set fleet-201/sluzby --data -

--data accepts "-" for stdin, "@path" for a file, or a literal JSON
document. The body is the payload and nothing else: the producer, the
run id and the timestamp are attached by the SERVER, from the token and
its own clock, and cannot be supplied by the caller.

A producer reporting its own failure passes --state failed; the payload
is still stored, and the panel renders as failed rather than as current.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		slug, panel, ok := strings.Cut(args[0], "/")
		if !ok || strings.TrimSpace(slug) == "" || strings.TrimSpace(panel) == "" {
			return cli.WithExitCode(fmt.Errorf(
				"expected <page>/<panel>, got %q", args[0]), cli.ExitValidation)
		}
		data, _ := cmd.Flags().GetString("data")
		payload, err := pageReadPayload(data)
		if err != nil {
			return err
		}
		if len(bytes.TrimSpace(payload)) == 0 {
			return cli.WithExitCode(errors.New("the payload is empty; a push carries the panel's JSON"), cli.ExitValidation)
		}
		// Parsed only to fail early on malformed JSON — the bytes that go on
		// the wire are the bytes that were read, unmodified. Re-encoding them
		// would be a chance to add a field, and this command adds none.
		var probe any
		if err := json.Unmarshal(payload, &probe); err != nil {
			return cli.WithExitCode(fmt.Errorf("the payload is not JSON: %w", err), cli.ExitValidation)
		}

		client, err := pageClient()
		if err != nil {
			return err
		}
		path := fmt.Sprintf("/api/v1/pages/%s/panels/%s/data", pagePathEscape(slug), pagePathEscape(panel))
		// The producer's own verdict rides on the QUERY STRING, never in the
		// body: a `state` key next to the payload's keys would read as part of
		// the payload, and §4 rule 2 keeps the two apart.
		if state, _ := cmd.Flags().GetString("state"); strings.TrimSpace(state) != "" {
			path += "?state=" + pagePathEscape(state)
		}
		resp, err := client.Put(path, bytes.NewReader(payload))
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if err := pageCheckError(resp); err != nil {
			return err
		}
		body, _ := io.ReadAll(resp.Body)

		f := newFormatter()
		switch f.Format {
		case "json", "yaml", "ndjson":
			return pageEmitMachine(f, body, "{}")
		}
		var ack struct {
			State      string              `json:"state" yaml:"state"`
			Provenance *pageProvenanceJSON `json:"provenance" yaml:"provenance"`
		}
		_ = json.Unmarshal(body, &ack)
		if ack.Provenance != nil {
			fmt.Printf("Pushed %d bytes to %s/%s — %s, produced %s by %s (run %s).\n",
				len(payload), slug, panel, pageDash(ack.State),
				pageDash(ack.Provenance.ProducedAt), pageDash(ack.Provenance.Producer), pageDash(ack.Provenance.RunID))
			return nil
		}
		fmt.Printf("Pushed %d bytes to %s/%s.\n", len(payload), slug, panel)
		return nil
	},
}

// pageReadPayload resolves --data into bytes: "-" is stdin, "@path" is a file,
// anything else is the literal document.
func pageReadPayload(data string) ([]byte, error) {
	switch {
	case strings.TrimSpace(data) == "" || data == "-":
		raw, err := io.ReadAll(os.Stdin)
		if err != nil {
			return nil, cli.WithExitCode(fmt.Errorf("read stdin: %w", err), cli.ExitValidation)
		}
		return raw, nil
	case strings.HasPrefix(data, "@"):
		raw, err := os.ReadFile(strings.TrimPrefix(data, "@"))
		if err != nil {
			return nil, cli.WithExitCode(fmt.Errorf("read %s: %w", data[1:], err), cli.ExitValidation)
		}
		return raw, nil
	default:
		return []byte(data), nil
	}
}

// ── Shared plumbing ────────────────────────────────────────────────────────

func pageClient() (*cli.Client, error) {
	if err := requireAuth(); err != nil {
		return nil, err
	}
	if err := requireWorkspace(); err != nil {
		return nil, err
	}
	return newAPIClient(), nil
}

// pageCheckError is cli.CheckError plus the 422 rejection envelope.
//
// The envelope (internal/sidecar/memory_write.go's shape) carries neither
// "error" nor "detail", so CheckError falls through to dumping the raw body:
// `API error (422): {"rejected":true,…}`. That is not a message, it is a JSON
// blob with a number in front — and the whole point of the richer envelope is
// that it says what was refused and what the limit is. So it is read here.
func pageCheckError(resp *http.Response) error {
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	if resp.StatusCode == http.StatusUnprocessableEntity {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		var rej struct {
			Rejected bool           `json:"rejected" yaml:"rejected"`
			Kind     string         `json:"kind" yaml:"kind"`
			Message  string         `json:"message" yaml:"message"`
			Detail   map[string]any `json:"detail" yaml:"detail"`
		}
		if json.Unmarshal(raw, &rej) == nil && rej.Rejected && strings.TrimSpace(rej.Message) != "" {
			return cli.WithExitCode(errors.New(rej.Message), cli.ExitValidation)
		}
		// Not the rejection shape after all — hand the body back so CheckError
		// renders it the way it renders every other error.
		resp.Body = io.NopCloser(bytes.NewReader(raw))
	}
	// 429 gets the same treatment and for the same reason. writePushLimited
	// (internal/api/pages_data.go) deliberately sends more than a bare status:
	// the SCOPE, because "this panel is too fast" and "this workspace is too
	// fast" ask the producer for different fixes, and the seconds to wait. Its
	// own comment says "a bare 429 leaves it to guess which one it is" — and a
	// bare 429 is exactly what a producer got here, because CheckError reads
	// `error` and nothing else. A push loop that cannot read the interval backs
	// off by guessing, which is how a rate-limited loop becomes a tighter one.
	if resp.StatusCode == http.StatusTooManyRequests {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		var lim struct {
			Error      string `json:"error" yaml:"error"`
			Reason     string `json:"reason" yaml:"reason"`
			Scope      string `json:"scope" yaml:"scope"`
			RetryAfter int    `json:"retry_after_secs" yaml:"retry_after_secs"`
		}
		if json.Unmarshal(raw, &lim) == nil && strings.TrimSpace(lim.Reason) != "" {
			msg := lim.Reason
			// The scope is half the answer and it was decoded and then dropped.
			// "this panel is too fast" and "this workspace is too fast" ask the
			// producer for different fixes, and a reason that names neither
			// leaves the caller doing what a bare 429 would have left them
			// doing.
			if scope := strings.TrimSpace(lim.Scope); scope != "" {
				msg = fmt.Sprintf("%s (%s limit)", msg, scope)
			}
			if lim.RetryAfter > 0 {
				msg = fmt.Sprintf("%s — retry in %ds", msg, lim.RetryAfter)
			}
			return cli.WithExitCode(errors.New(msg), cli.ExitRateLimited)
		}
		resp.Body = io.NopCloser(bytes.NewReader(raw))
	}
	if err := artifactQuotaCheck(resp); err != nil {
		return err
	}
	return cli.CheckError(resp)
}

// pageEmitMachine prints a server document in a machine format without
// re-encoding it through a typed struct.
func pageEmitMachine(f *cli.Formatter, body []byte, empty string) error {
	if len(bytes.TrimSpace(body)) == 0 {
		body = []byte(empty)
	}
	var doc any
	if err := json.Unmarshal(body, &doc); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	switch f.Format {
	case "yaml":
		return f.YAML(doc)
	case "ndjson":
		return f.NDJSON(doc)
	default:
		return f.JSON(doc)
	}
}

// pagePathEscape keeps a slug that is not a slug (an operator typo, a slash, a
// query separator) from rewriting the request path.
func pagePathEscape(s string) string { return url.PathEscape(s) }

func pageDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "—"
	}
	return s
}

func init() {
	pageCreateCmd.Flags().Bool("test-item", false, "Explicitly mark this new human-created Page as a test item")
	pageCreateCmd.Flags().Bool("allow-empty", false, "Create an empty human-owned Page before document initialization; no panels or crew owner")
	pageCreateCmd.Flags().String("file", "", "Page document to author from (YAML or JSON; - for stdin)")
	// Create only. `update` re-applies a spec, and ownership is not part of the
	// spec — see pageWriteJSON.Owner.
	pageCreateCmd.Flags().String("owner", "", "Hand the page to a crew (crew/<slug>); default is the creator")
	pageCreateCmd.Flags().String("icon", "", "The page's icon: a crew icon name (the crew icon picker's set)")
	pageCreateCmd.Flags().String("color", "", "The page's colour: a crew palette key (blue, emerald, violet, amber, rose, cyan, lime, fuchsia)")
	pageUpdateCmd.Flags().String("file", "", "Page document to replace the spec with (YAML or JSON; - for stdin); optional when only --icon or --color changes")
	pageUpdateCmd.Flags().String("icon", "", `The page's icon: a crew icon name; pass "" to clear it`)
	pageUpdateCmd.Flags().String("color", "", `The page's colour: a crew palette key; pass "" to clear it`)
	pageDeleteCmd.Flags().BoolP("yes", "y", false, "Skip the interactive confirmation prompt")
	pageSetCmd.Flags().String("data", "-", `Payload: "-" for stdin, "@path" for a file, or a literal JSON document`)
	pageSetCmd.Flags().String("state", "", `The producer's own verdict: "ok" (default) or "failed"`)

	pageListCmd.Flags().StringP("query", "q", "", "Plain substring search in Page name and slug")
	pageListCmd.Flags().StringSlice("kind", nil, "Artifact kinds: project,dashboard,page,docs,word,sheet,slides,design; docs is a Docs document, word native Word only (repeatable or comma-separated)")
	pageListCmd.Flags().StringSlice("access", nil, "Access state: private,open (repeatable or comma-separated)")
	pageListCmd.Flags().StringSlice("version-state", nil, "Version state: shared,unshared,unversioned (repeatable or comma-separated)")
	pageListCmd.Flags().StringSlice("owner", nil, "Canonical owner: me,user/<id>,crew/<slug> (repeatable or comma-separated)")
	pageListCmd.Flags().String("folder", "", "Folder slug, or ~unfiled for Pages outside folders")
	pageListCmd.Flags().String("sort", "", "Catalog order: updated,name,kind")
	pageListCmd.Flags().String("empty", "", "Pages with nothing to open yet (exclude|only|include); omitted includes them")
	pageListCmd.Flags().String("test-items", "exclude", "Test item filter (exclude|only|include)")
	pageListCmd.Flags().Bool("created-by-agent", false, "Only artifacts recorded as created by an agent in a chat; older ones may be unrecorded")
	pageListCmd.Flags().String("archived", "exclude", "Archive filter (exclude|only|include)")
	pageListCmd.Flags().String("audience", "", "List all accessible Pages or only your explicitly private Pages (all|personal)")
	pageListCmd.Flags().Int("limit", 100, "Maximum rows after authorization and audience filtering (1-500; unpaged when omitted)")
	pageListCmd.Flags().Int("offset", 0, "Rows to skip after authorization and audience filtering")
	pageCmd.AddCommand(pageListCmd)
	pageCmd.AddCommand(pageGetCmd)
	pageCmd.AddCommand(pageCreateCmd)
	pageCmd.AddCommand(pageUpdateCmd)
	pageCmd.AddCommand(pageDeleteCmd)
	pageCmd.AddCommand(pageSetCmd)

	rootCmd.AddCommand(pageCmd)
}
