package backup

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/pages"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// What a restore did with something that acts, connects or is shared.
const (
	RestoredNot        = "not_restored"
	RestoredOff        = "off"
	RestoredRestricted = "restricted"
)

// RestoreChange is one line of the list that a restore gives before and after
// it runs: what of the bundle does not come back as it was. It never carries a
// secret value.
type RestoreChange struct {
	What  string   `json:"what"`
	State string   `json:"state"`
	Count int      `json:"count"`
	Names []string `json:"names,omitempty"`
	// Next says where a person turns it on again.
	Next string `json:"next"`
}

const maxChangeNames = 20

// missingRule says what becomes of a bundle row that is not here today. A row
// that is here stays as it is, whatever the bundle says.
type missingRule struct {
	what, next string
	state      string
	set        map[string]any // on top of the bundle's row
	reset      []string       // back to the schema's default, which is the strict one
}

// missingRules: a consent that is gone was taken back, as far as anybody can
// tell, so it does not return. A connection returns switched off. An object
// returns with the least it can do.
var missingRules = map[string]missingRule{
	// Lasting consents.
	"routine_http_credential_approvals":  {what: "Routine steps that may use a credential", next: "Approve them on the routine.", state: RestoredNot},
	"routine_version_approvals":          {what: "Approved routine versions", next: "Approve the version on the routine.", state: RestoredNot},
	"agent_mcp_bindings":                 {what: "Tools connected to an agent", next: "Connect the tool on the agent.", state: RestoredNot},
	"crew_connections":                   {what: "Crews that may read each other's files", next: "Connect the crews in their settings.", state: RestoredNot},
	"crew_shared_documents":              {what: "Documents shared with a crew", next: "Share the document again.", state: RestoredNot},
	"workspace_conversation_agents":      {what: "Agents in a conversation", next: "Add the agent to the conversation.", state: RestoredNot},
	"notification_channel_agents":        {what: "Agents that may send through a channel", next: "Allow the agent on the channel.", state: RestoredNot},
	"provider_login_pools":               {what: "Shared provider sign-ins", next: "Set up the sharing in the credentials.", state: RestoredNot},
	"provider_login_pool_members":        {what: "Sign-ins in a shared set", next: "Add them to the shared set.", state: RestoredNot},
	"project_guest_issue_intake":         {what: "Projects where guests may file issues", next: "Allow it on the project.", state: RestoredNot},
	"workspace_artifact_creation_policy": {what: "Permission for agents to create artifacts", next: "Set it in the workspace settings.", state: RestoredNot},
	"workspace_artifact_creation_crews":  {what: "Crews that may create artifacts", next: "Set it in the workspace settings.", state: RestoredNot},
	"composio_settings":                  {what: "Composio connection", next: "Connect Composio in the workspace settings.", state: RestoredNot},
	"keeper_governance_settings":         {what: "Keeper settings", next: "Set them in the workspace settings.", state: RestoredNot},
	"agent_skills":                       {what: "Skills assigned to an agent", next: "Assign the skill on the agent.", state: RestoredNot},
	"artifact_library_publications":      {what: "Artifacts published in the library", next: "Publish the version again.", state: RestoredNot},
	"page_project_live":                  {what: "Published artifact apps", next: "Publish the version again.", state: RestoredNot},
	"page_grants":                        {what: "People and agents an artifact was shared with", next: "Share the artifact again.", state: RestoredNot},

	// Connections to the outside.
	"workspace_mcp_servers": {what: "Tool servers of the workspace", next: "Turn the server on in the integrations.", state: RestoredOff, set: map[string]any{"enabled": 0}},
	"crew_mcp_servers":      {what: "Tool servers of a crew", next: "Turn the server on in the crew.", state: RestoredOff, set: map[string]any{"enabled": 0}},
	"hooks_config":          {what: "Hooks", next: "Turn the hook on in the settings.", state: RestoredOff, set: map[string]any{"enabled": 0}},
	"notification_channels": {what: "Notification channels", next: "Turn the channel on in the notifications.", state: RestoredOff, set: map[string]any{"enabled": 0}},
	"backup_destinations":   {what: "Places backups are copied to", next: "Turn the place on in the backups.", state: RestoredOff, set: map[string]any{"enabled": 0}},

	// Objects with settings that protect something.
	"crews": {what: "Crews with their network and freedom at the default", next: "Set them on the crew.", state: RestoredRestricted,
		reset: []string{"network_mode", "allowed_domains", "network_runtime_domains", "allow_private_endpoints", "allow_codex_outer_sandbox", "autonomy_level", "autonomy_set_by_user_id", "autonomy_set_at", "autonomy_reason", "behavior_mode", "mcp_config_json"}},
	"page_panels": {what: "Artifact panels that nothing fills", next: "Choose who fills the panel on the artifact.", state: RestoredRestricted,
		set: map[string]any{"producer_designated_by_user_id": nil, "producer_retired_at": restoredNow}},
	"page_rule_authors": {what: "Artifact panel rules", next: "Approve the rule on the artifact.", state: RestoredOff,
		set: map[string]any{"set_by_user_id": nil, "set_by_agent_id": nil}},
	"pipelines": {what: "Routines that are not published", next: "Publish the routine again.", state: RestoredRestricted,
		set: map[string]any{"publication_withdrawn_at": restoredNow, "publication_last_withdrawn_at": restoredNow}},

	// Content that others could see.
	"attachments": {what: "Files that were shared with a crew", next: "Share the file with the crew again.", state: RestoredRestricted,
		set: map[string]any{"shared_crew_id": nil}},
	"mission_comments": {what: "Comments that guests could see", next: "Show the comment to guests again.", state: RestoredRestricted,
		set: map[string]any{"guest_visible": 0, "guest_project_id": nil}},
	"chat_attachment_documents": {what: "Documents opened from a file in a chat", next: "Each is an artifact of its own now. The chat has the file as it was sent.", state: RestoredNot},
	"craft_agent_created_documents": {what: "Documents an agent could edit", next: "Allow the agent's edits on the document.", state: RestoredRestricted,
		set: map[string]any{"edits_off_at": restoredNow}},
	"artifact_data_collections": {what: "Artifact data that clients could see", next: "Show the data to clients again.", state: RestoredRestricted,
		set: map[string]any{"hidden_from_clients": 1}},
	"artifact_data_documents": {what: "Artifact entries that clients could see", next: "Show the entry to clients again.", state: RestoredRestricted,
		set: map[string]any{"awaits_show": 1, "shown_at": nil, "shown_by_user_id": nil}},

	// Records of something that is over.
	"crew_network_requests": {what: "Requests for a network address", next: "The crew asks again when it needs the address.", state: RestoredOff,
		set: map[string]any{"state": "revoked"}},
	"credential_rotations": {what: "Old credential values still in use", next: "Nothing to do: only the new value works.", state: RestoredOff,
		set: map[string]any{"old_value": "", "status": "CANCELLED"}},
	"pipeline_waitpoints": {what: "Waiting steps that were settled here or took an answer from outside", next: "Answer what still waits in the Inbox.", state: RestoredOff,
		set: map[string]any{"callback_token_hash": nil}},
	"credential_folders": {what: "Credential folders whose values nobody can show", next: "Set who may show them on the folder.", state: RestoredRestricted},
}

// restoredNow stands for the time of the restore.
type restoredTime struct{}

var restoredNow = restoredTime{}

// referenceNames are where the name of a row without one comes from.
var referenceNames = []struct{ column, table string }{
	{"pipeline_id", "pipelines"}, {"agent_id", "agents"}, {"page_id", "pages"}, {"panel_id", "page_panels"},
	{"conversation_id", "workspace_conversations"}, {"from_crew_id", "crews"}, {"crew_id", "crews"}, {"credential_id", "credentials"},
	{"project_id", "projects"}, {"pool_id", "provider_login_pools"},
}

// askAgain applies missingRules. It looks at what is here in the transaction
// that writes, so a change made meanwhile counts.
func (r *todaysRights) askAgain(ctx context.Context, tx *sql.Tx, dump *DBDump, notRestored map[string]int) ([]RestoreChange, error) {
	names := changeNames(dump)
	keys := primaryKeys{}
	now := tsformat.Format(time.Now())
	tables := make([]string, 0, len(missingRules))
	for table := range missingRules {
		tables = append(tables, table)
	}
	slices.Sort(tables)
	// Read before any row is changed: a rule must not see the work of another.
	if err := holdUnrecordedRules(ctx, tx, dump, keys); err != nil {
		return nil, err
	}
	var out []RestoreChange
	for _, table := range tables {
		rule := missingRules[table]
		if len(dump.Tables[table]) == 0 {
			continue
		}
		if exists, err := tableExistsTx(ctx, tx, table); err != nil {
			return nil, err
		} else if !exists {
			continue
		}
		columns := map[string]bool{}
		for column := range rule.set {
			has, err := tableHasColumn(ctx, tx, table, column)
			if err != nil {
				return nil, err
			}
			columns[column] = has
		}
		change := RestoreChange{What: rule.what, State: rule.state, Next: rule.next}
		stay := make([]map[string]any, 0, len(dump.Tables[table]))
		for _, row := range dump.Tables[table] {
			here, err := hereToday(ctx, tx, keys, table, row)
			if err != nil {
				return nil, err
			}
			if here || r.trash.stays(table, row) {
				stay = append(stay, row)
				continue
			}
			name := names.of(table, row)
			drop, matters := false, true
			switch {
			case rule.state == RestoredNot:
				drop = true
				matters = table != "page_grants" || rowString(row, "retired_at") == ""
			case table == "pipeline_waitpoints":
				if drop, err = endedHere(ctx, tx, row); err != nil {
					return nil, err
				}
				matters = drop || row["callback_token_hash"] != nil
			case table == "credential_folders":
				// A stricter rule of the bundle stays.
				policy := rowString(row, "reveal_policy")
				if matters = policy == "admins"; matters {
					row["reveal_policy"] = "nobody"
				}
			default:
				matters = wasOpen(table, row)
			}
			if drop {
				notRestored[table]++
			} else {
				for column, value := range rule.set {
					if !columns[column] {
						continue
					}
					if value == restoredNow {
						if rowString(row, column) != "" {
							continue // it was off already, since then
						}
						value = now
					}
					row[column] = value
				}
				for _, column := range rule.reset {
					delete(row, column)
				}
				stay = append(stay, row)
			}
			if matters {
				change.Count++
				if name != "" && len(change.Names) < maxChangeNames && !slices.Contains(change.Names, name) {
					change.Names = append(change.Names, name)
				}
			}
		}
		dump.Tables[table] = stay
		if change.Count > 0 {
			slices.Sort(change.Names)
			out = append(out, change)
		}
	}
	return out, nil
}

// hereToday takes a row that was deleted here for missing: the restore writes
// it anew.
func hereToday(ctx context.Context, tx *sql.Tx, keys primaryKeys, table string, row map[string]any) (bool, error) {
	here, err := keys.here(ctx, tx, table, row)
	if err != nil || !here {
		return false, err
	}
	if has, err := tableHasColumn(ctx, tx, table, "deleted_at"); err != nil || !has {
		return here, err
	}
	var deleted bool
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(deleted_at,'')<>'' FROM `+quoteIdent(table)+` WHERE id=?`, rowString(row, "id")).Scan(&deleted); err != nil {
		return false, fmt.Errorf("backup: look for a deleted row of %s: %w", table, err)
	}
	return !deleted, nil
}

// endedHere: a step that waits in the bundle and is gone here, in a run that is
// here, was settled since. It must not ask again.
func endedHere(ctx context.Context, tx *sql.Tx, row map[string]any) (ended bool, err error) {
	if rowString(row, "status") != "pending" {
		return false, nil
	}
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pipeline_runs WHERE id=?)`, rowString(row, "pipeline_run_id")).Scan(&ended); err != nil {
		return false, fmt.Errorf("backup: look for the run of a waiting step: %w", err)
	}
	return ended, nil
}

// wasOpen keeps the list to rows for which something changes.
func wasOpen(table string, row map[string]any) bool {
	on := func(column string) bool {
		switch fmt.Sprint(row[column]) {
		case "<nil>", "", "0", "false":
			return false
		}
		return true
	}
	switch table {
	case "attachments":
		return on("shared_crew_id")
	case "mission_comments":
		return on("guest_visible") || on("guest_project_id")
	case "craft_agent_created_documents":
		return !on("edits_off_at")
	case "artifact_data_collections":
		return !on("hidden_from_clients")
	case "artifact_data_documents":
		return !on("awaits_show")
	case "crew_network_requests":
		return rowString(row, "state") != "revoked"
	case "credential_rotations":
		return rowString(row, "status") == "ACTIVE"
	case "page_panels":
		return !on("producer_retired_at")
	case "pipelines":
		return !on("publication_withdrawn_at")
	case "crews":
		return on("allowed_domains") || on("network_runtime_domains") || on("allow_private_endpoints") || on("allow_codex_outer_sandbox") ||
			on("mcp_config_json") || on("network_mode") && rowString(row, "network_mode") != "restricted" ||
			on("autonomy_level") && rowString(row, "autonomy_level") != "guided" || on("behavior_mode") && rowString(row, "behavior_mode") != "warn"
	}
	return !slices.Contains([]string{"workspace_mcp_servers", "crew_mcp_servers", "hooks_config", "notification_channels", "backup_destinations"}, table) || on("enabled")
}

// holdUnrecordedRules: where a page has no record of who set a rule, the server
// works it out from the page's versions. On a returning page the rule waits for
// somebody here instead, so it comes back with a record that names nobody. The
// versions keep their authors.
func holdUnrecordedRules(ctx context.Context, tx *sql.Tx, dump *DBDump, keys primaryKeys) error {
	key := func(page, panel, kind, fingerprint string) string {
		return strings.Join([]string{page, panel, kind, fingerprint}, "\x00")
	}
	recorded := map[string]bool{}
	for _, row := range dump.Tables["page_rule_authors"] {
		recorded[key(rowString(row, "page_id"), rowString(row, "panel_id"), rowString(row, "kind"), rowString(row, "fingerprint"))] = true
	}
	for _, row := range dump.Tables["pages"] {
		var doc pages.Document
		// The server finds no rules in a page that does not decode either.
		if json.Unmarshal([]byte(rowString(row, "spec_json")), &doc) != nil {
			continue
		}
		rules := pages.RulesOf(&doc)
		if len(rules) == 0 {
			continue
		}
		if here, err := keys.here(ctx, tx, "pages", row); err != nil {
			return err
		} else if here {
			continue
		}
		id := rowString(row, "id")
		for _, rule := range rules {
			k := key(id, rule.PanelID, rule.Kind, rule.Fingerprint)
			if recorded[k] {
				continue
			}
			recorded[k] = true
			dump.Tables["page_rule_authors"] = append(dump.Tables["page_rule_authors"], map[string]any{
				"page_id": id, "panel_id": rule.PanelID, "kind": rule.Kind, "fingerprint": rule.Fingerprint,
				"set_by_user_id": nil, "set_by_agent_id": nil, "target_crew_id": nil, "set_at": tsformat.Format(time.Now()),
			})
		}
	}
	return nil
}

type changeNameIndex map[string]map[string]string

func changeNames(dump *DBDump) changeNameIndex {
	index := changeNameIndex{}
	for _, ref := range referenceNames {
		if index[ref.table] != nil {
			continue
		}
		index[ref.table] = map[string]string{}
		for _, row := range dump.Tables[ref.table] {
			index[ref.table][rowString(row, "id")] = ownName(row)
		}
	}
	return index
}

func ownName(row map[string]any) string {
	for _, column := range []string{"name", "title", "slug", "filename", "host"} {
		if name := rowString(row, column); name != "" {
			return name
		}
	}
	return ""
}

func (index changeNameIndex) of(table string, row map[string]any) string {
	if table != "artifact_data_collections" {
		if name := ownName(row); name != "" {
			return name
		}
	}
	for _, ref := range referenceNames {
		if name := index[ref.table][rowString(row, ref.column)]; name != "" {
			return name
		}
	}
	return ""
}
