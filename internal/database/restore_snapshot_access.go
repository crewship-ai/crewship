package database

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// SnapshotAccess compares who and what could get in when a snapshot was taken
// with who and what can get in now.
type SnapshotAccess struct {
	Returns   []string // what restoring the snapshot would give back or change
	Lost      []string // what exists only now; restoring takes it away and nothing else
	Notes     []string // what the operator has to know or do, whatever the comparison says
	Work      SnapshotWork
	Damaged   []string // damaged tables of the current database that decide nothing
	Chats     SnapshotChats
	Composio  SnapshotComposio
	Ended     SnapshotEndedLinks
	Suspended int // accounts that the upgrade suspended and that stay so
	repair    snapshotRepair
}

// SnapshotAccessError says why a snapshot was not restored: it would bring old
// access back, or the two databases could not be compared.
type SnapshotAccessError struct {
	Returns []string
	Err     error // set when the comparison itself failed
}

func (e *SnapshotAccessError) Error() string {
	var work *snapshotWorkError
	if errors.As(e.Err, &work) {
		return "unfinished work could start by itself after the restore: " + work.Error()
	}
	if e.Err != nil {
		return "the access in the snapshot could not be compared with the access in the current database: " + e.Err.Error()
	}
	return fmt.Sprintf("the snapshot would bring back access that was changed or removed since it was taken (%d in total)", len(e.Returns))
}

func (e *SnapshotAccessError) Unwrap() error { return e.Err }

// accessColumn is one compared property. Its expression names columns of the
// table in braces. A property without show never has its value printed.
type accessColumn struct {
	compareIfPresent string // internal link that only has meaning when both schemas store it
	label, expr      string
	show             bool
	least            string // the value that gives the least; going back to it is a plain loss
	amount           bool   // a number or 'unlimited'; only going up is a difference
}

// accessKind is one table that lets somebody in. Every column of the table has
// to be named in an expression or in ignored: a column nobody knows could
// restrict access in a way nobody would compare, so it stops the restore.
type accessKind struct {
	name, table string
	current     string // select current rows before checking keys in a table with history
	where       string // which rows give access now; @now is the current time
	key         string // identity of a row across both databases
	who         string // what to print, never a secret
	columns     []accessColumn
	ignored     string            // columns that do not decide access
	missing     map[string]string // value of a column an older schema does not have
	needs       string            // without this column no row gives access
	wide        bool              // a table about more than access: unknown columns are fine
	required    bool              // a database without the table cannot be compared
	existing    bool              // compare only rows that both databases have
	narrows     string            // a row that may also restrict, so losing it is a difference
	losing      string            // what losing such a row means
	owner       string            // table the row belongs to; new rows of a new owner say nothing
	ownerKey    string            // the id in that table
}

const (
	accessUser      = `COALESCE((SELECT email FROM users WHERE id=%s),'unknown account')`
	accessWorkspace = `COALESCE((SELECT slug FROM workspaces WHERE id=%s),'unknown workspace')`
	accessCrew      = `COALESCE((SELECT slug FROM crews WHERE id=%s),'unknown crew')`
	accessPage      = `COALESCE((SELECT slug FROM pages WHERE id=%s),'unknown page')`
	accessMember    = `COALESCE((SELECT u.email||' in '||w.slug FROM workspace_members m JOIN users u ON u.id=m.user_id JOIN workspaces w ON w.id=m.workspace_id WHERE m.id=%s),'unknown member')`
	accessSubject   = `CASE {subject_type} WHEN 'user' THEN COALESCE((SELECT email FROM users WHERE id={subject_id}),'unknown account') ELSE {subject_type}||' '||{subject_id} END`
)

// A deleted credential reaches nobody, and an upgrade may drop what is left of
// its assignments.
const accessCredentialExists = `EXISTS(SELECT 1 FROM credentials c WHERE c.id={credential_id} AND c.deleted_at IS NULL)`

func unexpired(column string) string {
	// An expiry nobody can read does not prove that the access ended.
	return `COALESCE(julianday(` + column + `)>julianday(@now),1)`
}

func accessKinds() []accessKind {
	in := fmt.Sprintf
	kinds := []accessKind{
		{
			name: "account", table: "users", key: `{id}`, who: `{email}`, required: true,
			columns: []accessColumn{
				{label: "email", expr: `{email}`, show: true},
				{label: "password", expr: `{hashed_password}`},
				{label: "state", expr: `CASE WHEN {suspended_at} IS NULL THEN 'active' ELSE 'suspended' END`, show: true},
			},
			missing: map[string]string{"suspended_at": "NULL"},
			ignored: "full_name avatar_url email_verified created_at updated_at onboarding_completed failed_login_count locked_until last_failed_login_at onboarding_skipped_at suspended_reason access_revoked_at authority_revision instance_role",
		},
		{
			name: "workspace member", table: "workspace_members", key: `{workspace_id}||'/'||{user_id}`, required: true,
			who: in(accessUser, `{user_id}`) + `||' in '||` + in(accessWorkspace, `{workspace_id}`),
			columns: []accessColumn{
				{label: "role", expr: `{role}`, show: true},
				{label: "access mode", expr: `{access_mode}`, show: true},
				{label: "capabilities", expr: `{capabilities}`},
			},
			missing: map[string]string{"access_mode": "'trusted'", "capabilities": "NULL"},
			ignored: "id created_at updated_at access_revision web_execution_revision",
		},
		{
			name: "crew member", table: "crew_members", key: `{crew_id}||'/'||{user_id}`, required: true,
			who:     in(accessUser, `{user_id}`) + `||' in crew '||` + in(accessCrew, `{crew_id}`),
			columns: []accessColumn{{label: "role", expr: `COALESCE({role},'workspace role')`, show: true}},
			missing: map[string]string{"role": "NULL"},
			narrows: `{role} IS NOT NULL`, // a crew role can be lower than the workspace one
			ignored: "id created_at",
		},
		{
			name: "direct grant", table: "access_grants",
			key:     `{member_id}||'/'||{resource_kind}||'/'||COALESCE({agent_id},{project_id},{routine_id},{crew_id},'')||'/'||{operation}`,
			who:     in(accessMember, `{member_id}`) + `||': '||{operation}||' on '||{resource_kind}`,
			missing: map[string]string{"routine_id": "NULL", "crew_id": "NULL"},
			ignored: "id created_by created_at",
		},
		{
			name: "file grant", table: "crew_file_grants", key: `{crew_id}||'/'||{user_id}||'/'||{storage_key}`,
			who:     in(accessUser, `{user_id}`) + `||' in crew '||` + in(accessCrew, `{crew_id}`),
			where:   `{expires_at} IS NULL OR ` + unexpired(`{expires_at}`),
			columns: []accessColumn{{label: "level", expr: `{level}`, show: true}, {label: "expiry", expr: `{expires_at}`, show: true}},
			ignored: "id workspace_id created_by created_at",
		},
		{
			name: "page grant", table: "page_grants", key: `{page_id}||'/'||{subject_type}||'/'||{subject_id}||'/'||{level}`,
			who:     accessSubject + `||': '||{level}||' on '||` + in(accessPage, `{page_id}`),
			where:   `{retired_at} IS NULL`,
			columns: []accessColumn{{label: "panels", expr: `{panel_ids}`}},
			missing: map[string]string{"retired_at": "NULL"},
			ignored: "granted_by_user_id granted_at",
		},
		{
			name: "folder access", table: "page_folder_acl", key: `{folder_id}||'/'||{subject_type}||'/'||{subject_id}`,
			who:     accessSubject + `||' on folder '||COALESCE((SELECT slug FROM page_folders WHERE id={folder_id}),'unknown folder')`,
			columns: []accessColumn{{label: "write access", expr: `{can_write}`, show: true}},
			ignored: "can_read set_by_user_id set_at",
		},
		{
			name: "folder", table: "page_folders", key: `{id}`, who: `{slug}`, wide: true, existing: true,
			columns: []accessColumn{{label: "agent access", expr: `{agent_access}`, show: true}, {label: "owner crew", expr: `{owner_crew_id}`}},
			missing: map[string]string{"agent_access": "'none'"},
		},
		{
			name: "page owner", table: "pages", key: `{id}`, who: `{slug}`, wide: true, existing: true,
			columns: []accessColumn{
				{label: "owner", expr: `COALESCE('user '||{owner_user_id},'crew '||{owner_crew_id})`},
				{label: "folder", expr: `{folder_id}`},
				{label: "state", expr: `CASE WHEN {archived_at} IS NULL THEN 'in use' ELSE 'archived' END`, show: true, least: "archived"},
			},
			missing: map[string]string{"folder_id": "NULL", "archived_at": "NULL"},
		},
		{
			name: "page visible to others", table: "pages", key: `{id}`, who: `{slug}`, wide: true, existing: true,
			where:   `{private_audience}=0`,
			missing: map[string]string{"private_audience": "0"},
		},
		{
			name: "invitation", table: "workspace_invitations", key: `{id}`,
			who:   `{email}||' to '||` + in(accessWorkspace, `{workspace_id}`),
			where: `{accepted_at} IS NULL AND {token} NOT LIKE 'revoked:%' AND ` + unexpired(`{expires_at}`),
			columns: []accessColumn{
				{label: "email", expr: `{email}`, show: true},
				{label: "role", expr: `{role}`, show: true},
				{label: "access mode", expr: `{access_mode}`, show: true},
				{label: "rights", expr: `{rights_json}`},
				{label: "expiry", expr: `{expires_at}`, show: true},
				{label: "approval", expr: `{approved_at}`, show: true},
				{label: "link", expr: `CASE WHEN {token} LIKE 'sha256:%' THEN {token} ELSE char(1)||'sha256:v1:'||char(1)||{token} END`},
			},
			missing: map[string]string{"access_mode": "'trusted'", "rights_json": "'[]'", "approved_at": "NULL"},
			ignored: "invited_by created_at approved_by",
		},
		{
			name: "account link", table: "verification_tokens", key: `{identifier}||'/'||{token}`, who: `{identifier}||' ('||{purpose}||')'`,
			where:   `{purpose} IN ('password_reset','account_setup') AND ` + unexpired(`{expires}`),
			missing: map[string]string{"purpose": "'password_reset'"},
		},
		{
			name: "CLI pairing", table: "cli_pairings", key: `{id}`, who: in(accessUser, `{user_id}`),
			where:   `{status}='pending' AND ` + unexpired(`{expires_at}`),
			columns: []accessColumn{{label: "code", expr: `{code}`}},
			missing: map[string]string{"source_session_id": "NULL"},
			ignored: "adapter_hint created_at consumed_at source_session_id",
		},
		{
			name: "routine webhook", table: "pipeline_webhooks", key: `{id}`,
			who:   `{name}||' in '||` + in(accessWorkspace, `{workspace_id}`),
			where: `{deleted_at} IS NULL AND {enabled}<>0`,
			columns: []accessColumn{
				{label: "address", expr: `COALESCE(NULLIF({token_hash},''),char(1)||'sh1:'||char(1)||{token})`},
				{label: "signing secret", expr: `{signing_secret}`},
				{label: "previous signing secret", expr: `CASE WHEN ` + unexpired(`{previous_secret_expires_at}`) + ` THEN {previous_signing_secret} END`},
				{label: "routine", expr: `{target_pipeline_id}`},
				{label: "kind", expr: `{ingress_profile}`, show: true},
			},
			missing: map[string]string{"token_hash": "NULL", "previous_signing_secret": "NULL", "previous_secret_expires_at": "NULL", "ingress_profile": "'crewship'"},
			ignored: "target_pipeline_version inputs_template rate_limit_per_min last_fired_at last_status last_run_id fire_count created_at updated_at consecutive_fire_failures signal_event_type signal_correlation_path",
		},
		{
			name: "agent webhook", table: "agents", key: `{id}`, wide: true, needs: "webhook_secret",
			who:   `{slug}||' in '||` + in(accessWorkspace, `{workspace_id}`),
			where: `{deleted_at} IS NULL AND COALESCE({webhook_secret},'')<>''`,
			columns: []accessColumn{
				{label: "secret", expr: `{webhook_secret}`},
				{label: "previous secret", expr: `CASE WHEN ` + unexpired(`{previous_webhook_secret_expires_at}`) + ` THEN {previous_webhook_secret} END`},
				{label: "timestamp check", expr: `{webhook_require_timestamp}`, show: true},
			},
			missing: map[string]string{"previous_webhook_secret": "NULL", "previous_webhook_secret_expires_at": "NULL", "webhook_require_timestamp": "0"},
		},
		{
			name: "person responsible for approvals", table: "agent_approval_owners", key: `{agent_id}`,
			who: in(accessUser, `{user_id}`) + `||' for agent '||COALESCE((SELECT slug FROM agents WHERE id={agent_id}),'unknown agent')`,
			// Only current appointments are unique by agent. An ended
			// appointment neither grants nor restricts current access.
			current: `{ended_at} IS NULL`,
			where:   `{user_id} IS NOT NULL`,
			columns: []accessColumn{{label: "person", expr: in(accessUser, `{user_id}`), show: true}},
			narrows: "1", losing: "goes away, and this person could approve what the agent asks for",
			ignored: "id workspace_id set_by_user_id set_at ended_by_user_id",
		},
		{
			name: "page webhook", table: "page_webhooks", key: `{id}`,
			who:   `COALESCE({name},'unnamed')||' on '||COALESCE((SELECT p.slug FROM page_panels l JOIN pages p ON p.id=l.page_id WHERE l.id={panel_id}),'unknown page')`,
			where: `{revoked_at} IS NULL`,
			columns: []accessColumn{
				{label: "address", expr: `{token_hash}`},
				{label: "panel", expr: `{panel_id}`},
				{label: "creator", expr: `{created_by_user_id}`},
				{label: "creator's role counts", expr: `{issuer_role_counts}`, show: true},
			},
			missing: map[string]string{"issuer_role_counts": "1"},
			ignored: "created_at last_fired_at fire_count",
		},
		{
			name: "public page link", table: "page_public_tokens", key: `{id}`, who: in(accessPage, `{page_id}`),
			where: `{revoked_at} IS NULL AND ` + unexpired(`{expires_at}`),
			columns: []accessColumn{
				{label: "address", expr: `{token_hash}`},
				{label: "password", expr: `{password_hash}`},
				{label: "expiry", expr: `{expires_at}`, show: true},
				{label: "shows where data comes from", expr: `{show_provenance}`, show: true},
			},
			ignored: "created_by_user_id last_seen_at created_at",
		},
		{
			name: "shared chat link", table: "chat_read_shares", key: `{id}`,
			who:     `'chat shared by '||` + in(accessUser, `{issued_by_user_id}`),
			where:   `{revoked_at} IS NULL AND ` + unexpired(`{expires_at}`),
			columns: []accessColumn{{label: "address", expr: `hex({token_hash})`}, {label: "chat", expr: `{chat_id}`}, {label: "expiry", expr: `{expires_at}`, show: true}},
			ignored: "workspace_id agent_id created_at",
		},
		{
			name: "open port", table: "port_exposures", key: `{id}`,
			who: `'port '||{container_port}||' of crew '||` + in(accessCrew, `{crew_id}`),
			where: `{revoked_at} IS NULL AND {status} IN ('PENDING','ACTIVE') AND ` + unexpired(`{expires_at}`) + `
				AND NOT (COALESCE({token_hash},'')='' AND {token} LIKE 'redacted:%')`, // no address opens it
			columns: []accessColumn{
				{label: "address", expr: `COALESCE(NULLIF({token_hash},''),char(1)||'sh1:'||char(1)||{token})`},
				{label: "port", expr: `{container_port}`, show: true},
				{label: "state", expr: `{status}`, show: true},
				{label: "expiry", expr: `{expires_at}`, show: true},
			},
			missing: map[string]string{"token_hash": "NULL"},
			ignored: "workspace_id agent_id chat_id container_id container_ip description revoked_reason created_at",
		},
		{
			name: "client link", table: "artifact_client_recipients", key: `{id}`, who: `{email}||' on '||` + in(accessPage, `{page_id}`),
			where: `{revoked_at} IS NULL AND ` + unexpired(`{expires_at}`),
			columns: []accessColumn{
				{label: "email", expr: `{email}`, show: true},
				{label: "address", expr: `{token_hash}`},
				{label: "next address", expr: `{next_token_hash}`},
				{label: "code", expr: `{code_hash}`},
				{label: "expiry", expr: `{expires_at}`, show: true},
				{label: "answers", expr: `CASE WHEN {answers_closed_at} IS NULL THEN 'open' ELSE 'closed' END`, show: true},
			},
			ignored: "workspace_id name next_expires_at ttl_days issued_by_user_id created_at link_issued_at last_seen_at",
		},
		{
			name: "public artifact", table: "artifact_client_releases", key: `{page_id}`, who: in(accessPage, `{page_id}`), needs: "public_id",
			where:   `{public_id} IS NOT NULL`,
			columns: []accessColumn{{label: "address", expr: `{public_id}`}, {label: "left out", expr: `{public_without_json}`}},
			missing: map[string]string{"public_without_json": "'[]'"},
			ignored: "workspace_id release version view_json forms_json files_json approved_by_user_id approved_at public_at",
		},
		{
			name: "chat participant", table: "chat_participants", key: `{chat_id}||'/'||{user_id}`,
			who:     in(accessUser, `{user_id}`) + `||' in chat '||{chat_id}`,
			columns: []accessColumn{{label: "role", expr: `{role}`, show: true}},
			ignored: "joined_at",
		},
		{
			name: "chat", table: "chats", key: `{id}`, who: `{id}`, wide: true, existing: true,
			columns: []accessColumn{
				// Adding the first participant makes a private chat a group one.
				{label: "visibility", expr: `{visibility}`, show: true, least: "private"},
				{label: "author", expr: `{created_by}`},
				{label: "limited to one person", expr: `{private_artifact_author_user_id}`},
			},
			missing: map[string]string{"visibility": "'private'", "private_artifact_author_user_id": "NULL"},
		},
		{
			name: "conversation member", table: "workspace_conversation_members", key: `{conversation_id}||'/'||{user_id}`,
			who:     in(accessUser, `{user_id}`) + `||' in '||COALESCE((SELECT title FROM workspace_conversations WHERE id={conversation_id}),'unknown conversation')`,
			where:   `{is_member}<>0`,
			missing: map[string]string{"is_member": "1", "muted": "0"},
			ignored: "joined_at last_read_sequence muted",
		},
		{
			name: "conversation open to everybody", table: "workspace_conversations", key: `{id}`, who: `{title}`, wide: true, existing: true,
			where:   `{deleted_at} IS NULL AND {visibility}='public' AND {kind}='channel'`,
			missing: map[string]string{"visibility": "'public'"},
		},
		{
			// Which crews may use it is part of the credential: with the last crew
			// gone it can be open to more people, not to fewer.
			name: "credential", table: "credentials", key: `{id}`, wide: true,
			who:   `{name}||' in '||` + in(accessWorkspace, `{workspace_id}`),
			where: `{deleted_at} IS NULL AND {status}='ACTIVE'`, // nothing else is delivered
			columns: []accessColumn{
				{label: "scope", expr: `{scope}`, show: true},
				{label: "crew", expr: `{crew_id}`},
				{label: "assigned crews", expr: `(SELECT group_concat(crew_id) FROM (SELECT crew_id FROM credential_crews WHERE credential_id={id} ORDER BY crew_id))`},
				{label: "security level", expr: `{security_level}`, show: true},
				{label: "sensitivity", expr: `{sensitivity}`, show: true},
				{label: "handle only", expr: `{handle_only}`, show: true},
				{label: "allowed hosts", expr: `{allowed_hosts}`, show: true},
				{label: "delivery to agents", expr: `{agent_delivery}`, show: true},
				{label: "kind", expr: `{type}`, show: true},
				{label: "provider", expr: `{provider}`, show: true},
				{label: "user name", expr: `{username}`},
				{label: "folder", expr: `{folder_id}`},
				{label: "Keeper crew", expr: `{keeper_crew_id}`},
				{label: "OAuth client secret", expr: `{oauth_client_secret_enc}`},
				{label: "account", expr: `COALESCE({account_email},'')||'/'||COALESCE({account_label},'')`},
				{label: "OAuth client or scopes", expr: `COALESCE({oauth_client_id},'')||' '||COALESCE({oauth_auth_url},'')||' '||COALESCE({oauth_token_url},'')||' '||COALESCE({oauth_scopes},'')||' '||{oauth_resource}||' '||{oauth_issuer}`},
			},
			missing: map[string]string{"folder_id": "NULL", "keeper_crew_id": "NULL", "oauth_client_secret_enc": "NULL", "username": "NULL", "oauth_client_id": "NULL", "oauth_auth_url": "NULL", "oauth_token_url": "NULL", "oauth_scopes": "NULL", "oauth_resource": "''", "oauth_issuer": "''", "security_level": "1", "sensitivity": "'STANDARD'", "handle_only": "0", "allowed_hosts": "'[]'", "agent_delivery": "''"},
		},
		{
			// A person who replaces the value leaves a record; compareSecrets
			// looks at every other change of it.
			name: "secret of credential", table: "credential_audit", key: `{id}`, wide: true,
			who:     `COALESCE((SELECT name FROM credentials WHERE id={credential_id}),'unknown credential')`,
			where:   `0`,
			narrows: `{event_type} IN ('ROTATE','FIELD_CHANGED')`,
			losing:  "was replaced by hand, and the old one comes back",
			owner:   "credentials", ownerKey: `{credential_id}`,
		},
		{
			name: "credential of an agent", table: "agent_credentials", key: `{agent_id}||'/'||{credential_id}`,
			who:   `COALESCE((SELECT name FROM credentials WHERE id={credential_id}),'unknown credential')||' for '||COALESCE((SELECT slug FROM agents WHERE id={agent_id}),'unknown agent')`,
			where: `({expires_at} IS NULL OR ` + unexpired(`{expires_at}`) + `) AND ` + accessCredentialExists,
			columns: []accessColumn{
				{label: "expiry", expr: `{expires_at}`, show: true},
				{label: "name", expr: `{env_var_name}`, show: true},
				{label: "priority", expr: `{priority}`, show: true},
			},
			// Also an expired one: while the row exists, the credential reaches
			// the agent in no other way, and its name is taken.
			narrows: `(
				EXISTS(SELECT 1 FROM agent_credentials o WHERE o.agent_id={agent_id} AND o.credential_id<>{credential_id} AND o.env_var_name={env_var_name})
				OR EXISTS(SELECT 1 FROM credential_bindings b JOIN agents a ON a.id={agent_id} AND a.workspace_id=b.workspace_id
					WHERE (b.credential_id={credential_id} OR b.slot={env_var_name})
					AND (b.scope='WORKSPACE' OR b.agent_id=a.id OR b.crew_id=a.crew_id))
				OR EXISTS(SELECT 1 FROM credential_crews l JOIN agents a ON a.id={agent_id} AND a.crew_id=l.crew_id JOIN credentials c ON c.id=l.credential_id
					WHERE c.id={credential_id} OR c.name={env_var_name}))`,
			missing: map[string]string{"mount_type": "'env'", "expires_at": "NULL", "lease_source": "NULL", "lease_issued_at": "NULL", "lease_request_id": "NULL"},
			ignored: "id created_at mount_type lease_source lease_issued_at lease_request_id",
		},
		{
			name: "credential binding", table: "credential_bindings", key: `{id}`,
			who:   `COALESCE((SELECT name FROM credentials WHERE id={credential_id}),'unknown credential')||' as '||{slot}||' for '||lower({scope})`,
			where: accessCredentialExists,
			columns: []accessColumn{
				{label: "credential", expr: `{credential_id}`},
				{label: "scope", expr: `{scope}`, show: true},
				{label: "crew", expr: `{crew_id}`},
				{label: "agent", expr: `{agent_id}`},
				{label: "name", expr: `{slot}`, show: true},
			},
			// It hides whatever a wider scope or a crew has under the same name.
			narrows: `{scope}<>'WORKSPACE' AND (
				EXISTS(SELECT 1 FROM credential_bindings b WHERE b.workspace_id={workspace_id} AND b.slot={slot} AND b.id<>{id}
					AND (b.scope='WORKSPACE' OR (b.scope='CREW' AND {scope}='AGENT')))
				OR EXISTS(SELECT 1 FROM credential_crews l JOIN credentials c ON c.id=l.credential_id WHERE c.workspace_id={workspace_id} AND c.name={slot}))`,
			missing: map[string]string{"bedrock_model": "NULL", "inherited_from_binding_id": "NULL", "bedrock_model_overridden": "0"},
			ignored: "created_by created_at updated_at bedrock_model inherited_from_binding_id bedrock_model_overridden",
		},
		{
			name: "standing approval", table: "waitpoint_trust_grants", key: `{id}`,
			who:   `'step '||{step_id}||' in '||` + in(accessWorkspace, `{workspace_id}`),
			where: `{revoked_at} IS NULL AND ({expires_at} IS NULL OR ` + unexpired(`{expires_at}`) + `) AND ({max_uses} IS NULL OR {uses}<{max_uses})`,
			columns: []accessColumn{
				{label: "definition", expr: `{definition_hash}`},
				{label: "uses left", expr: `CASE WHEN {max_uses} IS NULL THEN 'unlimited' ELSE {max_uses}-{uses} END`, show: true, amount: true},
				{label: "expiry", expr: `{expires_at}`, show: true},
			},
			ignored: "pipeline_id granted_by_user_id granted_at reason prior_approvals revoked_by_user_id revoke_reason",
		},
	}
	return append(kinds, resourceKinds()...)
}

type accessRow struct {
	schema  map[string]bool // shared across rows of this table
	who     string
	gives   bool
	narrows bool // it also takes something away
	owner   sql.NullString
	values  []sql.NullString
}

var accessPlaceholder = regexp.MustCompile(`\{(\w+)\}`)

// readAccess lists the rows of one kind that give or narrow access in db, and
// the identities of all its rows.
func readAccess(db *sql.DB, kind accessKind, now time.Time) (map[string]accessRow, map[string]bool, error) {
	columns, err := columnSet(db, kind.table)
	if err != nil {
		return nil, nil, err
	}
	if len(columns) == 0 {
		if kind.required {
			return nil, nil, fmt.Errorf("there is no table %s", kind.table)
		}
		return nil, nil, nil
	}
	if kind.needs != "" && !columns[kind.needs] {
		return nil, nil, nil
	}
	known := map[string]bool{}
	for _, name := range strings.Fields(kind.ignored) {
		known[name] = true
	}
	var unknown error
	expand := func(expr string) string {
		return accessPlaceholder.ReplaceAllStringFunc(expr, func(match string) string {
			name := match[1 : len(match)-1]
			known[name] = true
			if columns[name] {
				return `t."` + name + `"`
			}
			if value, ok := kind.missing[name]; ok {
				return value
			}
			unknown = fmt.Errorf("%s has no column %s", kind.table, name)
			return "NULL"
		})
	}
	narrows := kind.narrows
	if narrows == "" {
		narrows = "0"
	}
	where := kind.where
	if where == "" {
		where = "1"
	}
	owner := kind.ownerKey
	if owner == "" {
		owner = "NULL"
	}
	query := `SELECT CAST(` + expand(kind.key) + ` AS TEXT),CAST(` + expand(owner) + ` AS TEXT),CAST(` + expand(kind.who) + ` AS TEXT),(` + expand(narrows) + `),(` + expand(where) + `)`
	for _, column := range kind.columns {
		query += `,CAST(` + expand(column.expr) + ` AS TEXT)`
	}
	query += ` FROM "` + kind.table + `" t`
	if kind.current != "" {
		query += " WHERE " + expand(kind.current)
	}
	if unknown != nil {
		return nil, nil, unknown
	}
	if !kind.wide {
		for name := range columns {
			if !known[name] {
				return nil, nil, fmt.Errorf("%s has a column this version does not know: %s", kind.table, name)
			}
		}
	}
	if err := checkAccessTable(db, kind.table); err != nil {
		return nil, nil, err
	}
	rows, err := db.Query(query, sql.Named("now", now.UTC().Format("2006-01-02T15:04:05.000Z"))) // nosemgrep: gosql-sqli — expressions are constants
	if err != nil {
		return nil, nil, fmt.Errorf("read %s: %w", kind.table, err)
	}
	defer rows.Close()
	giving, all := map[string]accessRow{}, map[string]bool{}
	for rows.Next() {
		var key, who sql.NullString
		var gives sql.NullBool
		row := accessRow{schema: columns, values: make([]sql.NullString, len(kind.columns))}
		into := []any{&key, &row.owner, &who, &row.narrows, &gives}
		for i := range row.values {
			into = append(into, &row.values[i])
		}
		if err := rows.Scan(into...); err != nil {
			return nil, nil, fmt.Errorf("read %s: %w", kind.table, err)
		}
		if !key.Valid || all[key.String] {
			return nil, nil, fmt.Errorf("%s has rows that cannot be told apart", kind.table)
		}
		all[key.String] = true
		// A row whose state cannot be decided counts as one that gives access.
		row.gives = !gives.Valid || gives.Bool
		if !row.gives && !row.narrows {
			continue
		}
		for i := range row.values {
			row.values[i].String = accessDigest(row.values[i].String)
		}
		row.who = who.String
		if !who.Valid {
			row.who = "unnamed"
		}
		giving[key.String] = row
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("read %s: %w", kind.table, err)
	}
	return giving, all, nil
}

func checkAccessTable(db *sql.DB, table string) error {
	var found string
	if err := db.QueryRow(`PRAGMA integrity_check('` + table + `')`).Scan(&found); err != nil { // nosemgrep: gosql-sqli — table names are constants
		return fmt.Errorf("check %s: %w", table, err)
	}
	if found != "ok" {
		return fmt.Errorf("%s is damaged: %s", table, found)
	}
	return nil
}

// ids lists the ids of a table; a table that is not there has none.
func ids(db *sql.DB, table string) (map[string]bool, error) {
	columns, err := columnSet(db, table)
	if err != nil || len(columns) == 0 {
		return nil, err
	}
	rows, err := db.Query(`SELECT CAST(id AS TEXT) FROM "` + table + `"`) // nosemgrep: gosql-sqli — table names are constants
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", table, err)
	}
	defer rows.Close()
	found := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("read %s: %w", table, err)
		}
		found[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read %s: %w", table, err)
	}
	return found, nil
}

// goesUp reports whether the snapshot has more of an amount than there is now.
// An amount that cannot be read counts as more.
func goesUp(now, was string) bool {
	if now == "unlimited" {
		return false
	}
	left, errNow := strconv.ParseInt(now, 10, 64)
	before, errWas := strconv.ParseInt(was, 10, 64)
	return errNow != nil || errWas != nil || before > left
}

// accessDigest turns an address that an older version stored in the clear,
// marked "\x01<scheme>\x01<address>", into the digest a newer one keeps.
func accessDigest(value string) string {
	if !strings.HasPrefix(value, "\x01") {
		return value
	}
	scheme, address, _ := strings.Cut(value[1:], "\x01")
	sum := sha256.Sum256([]byte(address))
	return scheme + hex.EncodeToString(sum[:])
}

// CompareSnapshotAccess reads both databases and changes neither. An error
// means that they could not be compared, never that they are the same.
func CompareSnapshotAccess(dbPath, snapshotPath string) (SnapshotAccess, error) {
	return compareSnapshotAccess(dbPath, snapshotPath, nil)
}

// compareSnapshotAccess also compares a staged copy, which has the repair done
// already.
func compareSnapshotAccess(dbPath, snapshotPath string, staged *snapshotRepair) (SnapshotAccess, error) {
	var result SnapshotAccess
	for _, path := range []string{dbPath, snapshotPath} {
		if _, err := os.Stat(path); err != nil { // opening a missing file would create it
			return result, err
		}
	}
	// The current database is read with its WAL: a change confirmed a moment
	// ago may be only there.
	current, err := sql.Open("sqlite", currentPath(dbPath)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return result, err
	}
	defer current.Close()
	current.SetMaxOpenConns(1)
	snapshot, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: snapshotPath, RawQuery: "mode=ro&immutable=1"}).String())
	if err != nil {
		return result, err
	}
	defer func() { _ = snapshot.Close() }()
	snapshot.SetMaxOpenConns(1)

	// One transaction: what is checked here is what is compared below.
	if _, err := current.Exec(`BEGIN`); err != nil {
		return result, fmt.Errorf("current database: %w", err)
	}
	defer func() { _, _ = current.Exec(`ROLLBACK`) }()
	if result.Damaged, err = damagedSideTables(current); err != nil {
		return SnapshotAccess{}, err
	}
	if err := wholeDatabase(context.Background(), snapshot, true); err != nil {
		return SnapshotAccess{}, err
	}
	if err := knownTables(current); err != nil {
		return SnapshotAccess{}, fmt.Errorf("current database: %w", err)
	}
	if err := knownTables(snapshot); err != nil {
		return SnapshotAccess{}, fmt.Errorf("snapshot: %w", err)
	}
	now := time.Now()
	if staged != nil {
		result.repair = *staged
	} else {
		if result.repair.chats, err = readRepairedChats(current, snapshot, dbPath, snapshotPath); err != nil {
			return SnapshotAccess{}, err
		}
		if result.repair.composio, result.Composio.Before, err = readComposioOff(current, snapshot, snapshotPath); err != nil {
			return SnapshotAccess{}, err
		}
		if result.repair.links, err = readEndedLinks(current, snapshot, now); err != nil {
			return SnapshotAccess{}, err
		}
		if result.repair.accounts, err = readReviewedAccounts(current, snapshot); err != nil {
			return SnapshotAccess{}, err
		}
		if result.repair.noFirstAdministrators, err = endsFirstAdministrators(current, snapshot, result.repair.accounts); err != nil {
			return SnapshotAccess{}, err
		}
	}
	result.Chats = snapshotChats(result.repair.chats)
	if result.repair.links != nil {
		result.Ended = result.repair.links.SnapshotEndedLinks
	}
	result.Suspended = len(result.repair.accounts)
	if result.repair.composio != nil {
		result.Composio = result.repair.composio.summary()
	}
	if staged == nil && !result.repair.empty() {
		repaired, remove, err := repairedSnapshot(dbPath, snapshotPath, result.repair)
		if err != nil {
			return SnapshotAccess{}, fmt.Errorf("snapshot: %w", err)
		}
		defer remove()
		_ = snapshot.Close()
		snapshot = repaired
	}

	for _, kind := range accessKinds() {
		live, liveAll, err := readAccess(current, kind, now)
		if err != nil {
			return SnapshotAccess{}, fmt.Errorf("current database: %w", err)
		}
		old, _, err := readAccess(snapshot, kind, now)
		if err != nil {
			return SnapshotAccess{}, fmt.Errorf("snapshot: %w", err)
		}
		if liveAll == nil && len(old) > 0 {
			return SnapshotAccess{}, fmt.Errorf("current database: %s cannot be read as the snapshot has it", kind.table)
		}
		for key, was := range old {
			if !was.gives {
				continue
			}
			is, ok := live[key]
			if !ok || !is.gives {
				if kind.existing && !liveAll[key] {
					continue // the thing itself was deleted, not the access to it
				}
				result.Returns = append(result.Returns, fmt.Sprintf("%s %q comes back", kind.name, was.who))
				continue
			}
			var changes []string
			for i, column := range kind.columns {
				if name := column.compareIfPresent; name != "" && (!was.schema[name] || !is.schema[name]) {
					continue
				}
				if was.values[i] == is.values[i] {
					continue
				}
				if kind.table == "users" && column.label != "email" && slices.ContainsFunc(result.repair.accounts, func(a reviewedAccount) bool { return a.ID == key }) {
					continue // the restored copy has neither the old sign-in nor access
				}
				if (column.least != "" && was.values[i].String == column.least) || (column.amount && !goesUp(is.values[i].String, was.values[i].String)) {
					result.Lost = append(result.Lost, fmt.Sprintf("%s of %s %q", column.label, kind.name, is.who))
					continue
				}
				change := column.label
				if column.show {
					change += fmt.Sprintf(" (now %q, snapshot %q)", is.values[i].String, was.values[i].String)
				}
				changes = append(changes, change)
			}
			if len(changes) > 0 {
				result.Returns = append(result.Returns, fmt.Sprintf("%s %q changes back: %s", kind.name, is.who, strings.Join(changes, ", ")))
			}
		}
		var owners map[string]bool
		if kind.owner != "" {
			if owners, err = ids(snapshot, kind.owner); err != nil {
				return SnapshotAccess{}, fmt.Errorf("snapshot: %w", err)
			}
		}
		for key, is := range live {
			was, ok := old[key]
			if kind.existing || (ok && (was.gives || !is.gives)) {
				continue
			}
			if kind.owner != "" && !owners[is.owner.String] {
				continue
			}
			if off := result.repair.composio; off != nil && kind.table == "composio_settings" && slices.Contains(off.Shared, is.owner.String) {
				continue // nobody uses this key now, and the restored copy leaves it out
			}
			if !ok && is.narrows {
				losing := kind.losing
				if losing == "" {
					losing = "goes away, and it also restricts access"
				}
				result.Returns = append(result.Returns, fmt.Sprintf("%s %q %s", kind.name, is.who, losing))
				continue
			}
			result.Lost = append(result.Lost, fmt.Sprintf("%s %q", kind.name, is.who))
		}
	}
	if err := compareSecrets(current, snapshot, &result); err != nil {
		return SnapshotAccess{}, err
	}
	if err := compareAdmins(current, snapshot, &result); err != nil {
		return SnapshotAccess{}, err
	}
	var work currentWork
	if work.holds, _, err = readHolds(current); err != nil {
		return SnapshotAccess{}, fmt.Errorf("current database: %w", err)
	}
	if work.services, err = readServices(current); err != nil {
		return SnapshotAccess{}, fmt.Errorf("current database: %w", err)
	}
	if work.backups, err = readBackupPlans(current); err != nil {
		return SnapshotAccess{}, fmt.Errorf("current database: %w", err)
	}
	if work.plans, err = readSchedules(current); err != nil {
		return SnapshotAccess{}, fmt.Errorf("current database: %w", err)
	}
	if work.today, err = readTodayWork(current); err != nil {
		return SnapshotAccess{}, fmt.Errorf("current database: %w", err)
	}
	if work.retention, _, err = readRetention(current, false); err != nil {
		return SnapshotAccess{}, fmt.Errorf("current database: %w", err)
	}
	plan, err := planSnapshotWork(work, snapshot, now)
	if err != nil {
		return SnapshotAccess{}, &snapshotWorkError{err}
	}
	result.Work = plan.SnapshotWork
	features, err := switchedFeatures(current, snapshot)
	if err != nil {
		return SnapshotAccess{}, err
	}
	if len(features) > 0 {
		result.Notes = append(result.Notes, "These features and applications go back to the setting in the snapshot. Check them after the restore: "+strings.Join(features, ", ")+".")
	}
	hasCredentials, err := ids(snapshot, "credentials")
	if err != nil {
		return SnapshotAccess{}, fmt.Errorf("snapshot: %w", err)
	}
	if len(hasCredentials) > 0 {
		result.Notes = append(result.Notes, "Stored credentials get the values from the snapshot. A token refreshed since then may have to be connected once more.")
	}
	sort.Strings(result.Returns)
	result.Returns = slices.Compact(result.Returns) // several replacements of one secret
	sort.Strings(result.Lost)
	if _, err := current.Exec(`ROLLBACK`); err != nil {
		return SnapshotAccess{}, fmt.Errorf("current database: %w", err)
	}
	return result, errors.Join(current.Close(), snapshot.Close())
}
