package main

import (
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/spf13/cobra"
)

// Composio managed-integration commands live under `crewship integration
// composio`. Slice 2a ships the read-only inventory mirror of
// GET /api/v1/integrations/composio/inventory (API↔CLI parity).

// composioInventoryResponse mirrors the server's wire shape.
type composioInventoryResponse struct {
	Enabled     bool                    `json:"enabled" yaml:"enabled"`
	AuthConfigs []composioAuthConfig    `json:"auth_configs" yaml:"auth_configs"`
	Users       []composioUserInventory `json:"users" yaml:"users"`
}

type composioToolkit struct {
	Slug string `json:"slug" yaml:"slug"`
	Logo string `json:"logo,omitempty" yaml:"logo,omitempty"`
}

type composioAuthConfig struct {
	ID      string          `json:"id" yaml:"id"`
	Name    string          `json:"name" yaml:"name"`
	Status  string          `json:"status" yaml:"status"`
	Toolkit composioToolkit `json:"toolkit" yaml:"toolkit"`
}

type composioConnectedAccount struct {
	ID      string          `json:"id" yaml:"id"`
	UserID  string          `json:"user_id" yaml:"user_id"`
	Status  string          `json:"status" yaml:"status"`
	Toolkit composioToolkit `json:"toolkit" yaml:"toolkit"`
}

type composioUserInventory struct {
	UserID            string                     `json:"user_id" yaml:"user_id"`
	ConnectedAccounts []composioConnectedAccount `json:"connected_accounts" yaml:"connected_accounts"`
}

type composioToolkitCategory struct {
	Name string `json:"name" yaml:"name"`
}

type composioToolkitMeta struct {
	Description string                    `json:"description" yaml:"description"`
	ToolsCount  int                       `json:"tools_count" yaml:"tools_count"`
	Categories  []composioToolkitCategory `json:"categories" yaml:"categories"`
}

type composioToolkitInfo struct {
	Slug string              `json:"slug" yaml:"slug"`
	Name string              `json:"name" yaml:"name"`
	Meta composioToolkitMeta `json:"meta" yaml:"meta"`
}

type composioToolkitsResponse struct {
	Enabled  bool                  `json:"enabled" yaml:"enabled"`
	Total    int                   `json:"total" yaml:"total"`
	Toolkits []composioToolkitInfo `json:"toolkits" yaml:"toolkits"`
}

type composioTool struct {
	Slug        string          `json:"slug" yaml:"slug"`
	Name        string          `json:"name" yaml:"name"`
	Description string          `json:"description" yaml:"description"`
	Toolkit     composioToolkit `json:"toolkit" yaml:"toolkit"`
}

type composioToolsResponse struct {
	Enabled bool           `json:"enabled" yaml:"enabled"`
	Total   int            `json:"total" yaml:"total"`
	Tools   []composioTool `json:"tools" yaml:"tools"`
}

type composioTriggerType struct {
	Slug        string          `json:"slug" yaml:"slug"`
	Name        string          `json:"name" yaml:"name"`
	Description string          `json:"description" yaml:"description"`
	Type        string          `json:"type" yaml:"type"`
	Toolkit     composioToolkit `json:"toolkit" yaml:"toolkit"`
}

type composioTriggerTypesResponse struct {
	Enabled  bool                  `json:"enabled" yaml:"enabled"`
	Total    int                   `json:"total" yaml:"total"`
	Triggers []composioTriggerType `json:"triggers" yaml:"triggers"`
}

type composioTriggerInstance struct {
	ID            string         `json:"id" yaml:"id"`
	TriggerName   string         `json:"trigger_name" yaml:"trigger_name"`
	UserID        string         `json:"user_id" yaml:"user_id"`
	TriggerConfig map[string]any `json:"trigger_config" yaml:"trigger_config"`
	DisabledAt    string         `json:"disabled_at" yaml:"disabled_at"`
}

type composioActiveTriggersResponse struct {
	Enabled  bool                      `json:"enabled" yaml:"enabled"`
	Triggers []composioTriggerInstance `json:"triggers" yaml:"triggers"`
}

type composioCreateTriggerResponse struct {
	Enabled bool                    `json:"enabled" yaml:"enabled"`
	Trigger composioTriggerInstance `json:"trigger" yaml:"trigger"`
}

type composioSettingsResponse struct {
	Configured bool   `json:"configured" yaml:"configured"`
	Source     string `json:"source" yaml:"source"`
	Label      string `json:"label" yaml:"label"`
	Reconnect  bool   `json:"reconnect,omitempty" yaml:"reconnect,omitempty"`

	ReconnectApps []struct {
		AgentID   string `json:"agent_id" yaml:"agent_id"`
		AgentName string `json:"agent_name" yaml:"agent_name"`
		AgentSlug string `json:"agent_slug" yaml:"agent_slug"`
		Toolkit   string `json:"toolkit" yaml:"toolkit"`
		Mode      string `json:"mode" yaml:"mode"`
	} `json:"reconnect_apps,omitempty" yaml:"reconnect_apps,omitempty"`
	SuspendedKey bool `json:"suspended_key,omitempty" yaml:"suspended_key,omitempty"`
}

// printReconnect says what an upgrade switched off and how to get it back.
func (s composioSettingsResponse) printReconnect(f *cli.Formatter) {
	if s.SuspendedKey {
		fmt.Println("A key from before the upgrade is stored but not used: it may be a copy of a key shared with other workspaces.")
		fmt.Println("Revoke it in Composio, then save your own key or run `crewship integration composio key remove`.")
	}
	if !s.Reconnect {
		return
	}
	fmt.Println(composioReconnect)
	if len(s.ReconnectApps) == 0 {
		return
	}
	rows := make([][]string, 0, len(s.ReconnectApps))
	for _, a := range s.ReconnectApps {
		app := a.Toolkit
		if app == "" {
			app = "(all apps)"
		}
		rows = append(rows, []string{a.AgentSlug, app, a.Mode})
	}
	f.Table([]string{"AGENT", "APP", "MODE"}, rows)
}

const composioNotConfigured = "Composio is not configured. Save a key from this workspace's own Composio project with `crewship integration composio key set` or from the dashboard (Integrations -> Composio)."

const composioReconnect = "The upgrade switched off every Composio app: earlier versions could use a key shared with other workspaces.\n" +
	"Save the workspace's own key, connect the accounts and bind each agent again with `crewship integration composio bind`."

var composioCmd = &cobra.Command{
	Use:   "composio",
	Short: "Composio managed integrations (catalog + connected users)",
}

var composioInventoryCmd = &cobra.Command{
	Use:   "inventory",
	Short: "Show the Composio connector catalog and connected accounts per user",
	Long: "Lists the project's auth-config catalog (connectable apps) and every " +
		"connected account grouped by Composio user_id. This is the operator " +
		"inventory; agents are scoped to a single user_id and never see the full list.",
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}

		var inv composioInventoryResponse
		if err := getJSON(client, "/api/v1/integrations/composio/inventory", &inv); err != nil {
			return err
		}

		f := newFormatter()
		// Structured output (json/yaml/ndjson): dump the whole response once.
		return f.AutoHuman(inv, func() {
			if !inv.Enabled {
				fmt.Println(composioNotConfigured)
				return
			}

			fmt.Println("Connector catalog (auth configs):")
			catRows := make([][]string, 0, len(inv.AuthConfigs))
			for _, ac := range inv.AuthConfigs {
				catRows = append(catRows, []string{ac.Toolkit.Slug, ac.Name, ac.Status})
			}
			f.Table([]string{"TOOLKIT", "NAME", "STATUS"}, catRows)

			fmt.Println("\nConnected users:")
			userRows := make([][]string, 0, len(inv.Users))
			for _, u := range inv.Users {
				userRows = append(userRows, []string{u.UserID, strings.Join(distinctToolkits(u), ","), fmt.Sprintf("%d", len(u.ConnectedAccounts))})
			}
			f.Table([]string{"USER_ID", "APPS", "ACCOUNTS"}, userRows)
		})
	},
}

// distinctToolkits returns the sorted unique toolkit slugs a user has
// connected, for the compact "APPS" column.
func distinctToolkits(u composioUserInventory) []string {
	seen := map[string]struct{}{}
	for _, a := range u.ConnectedAccounts {
		seen[a.Toolkit.Slug] = struct{}{}
	}
	out := make([]string, 0, len(seen))
	for s := range seen {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

var composioToolkitsCmd = &cobra.Command{
	Use:   "toolkits",
	Short: "Browse the Composio app catalog (1000+ connectable apps)",
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		search, _ := cmd.Flags().GetString("search")
		category, _ := cmd.Flags().GetString("category")
		limit, _ := cmd.Flags().GetInt("limit")

		path := "/api/v1/integrations/composio/toolkits"
		q := url.Values{}
		if search != "" {
			q.Set("search", search)
		}
		if category != "" {
			q.Set("category", category)
		}
		if limit > 0 {
			q.Set("limit", strconv.Itoa(limit))
		}
		if enc := q.Encode(); enc != "" {
			path += "?" + enc
		}

		var res composioToolkitsResponse
		if err := getJSON(client, path, &res); err != nil {
			return err
		}

		f := newFormatter()
		return f.AutoHuman(res, func() {
			if !res.Enabled {
				fmt.Println(composioNotConfigured)
				return
			}
			rows := make([][]string, 0, len(res.Toolkits))
			for _, t := range res.Toolkits {
				cat := ""
				if len(t.Meta.Categories) > 0 {
					cat = t.Meta.Categories[0].Name
				}
				rows = append(rows, []string{t.Slug, t.Name, cat, fmt.Sprintf("%d", t.Meta.ToolsCount)})
			}
			f.Table([]string{"SLUG", "NAME", "CATEGORY", "TOOLS"}, rows)
			fmt.Printf("\nShowing %d of %d apps. Narrow with --search / --category.\n", len(res.Toolkits), res.Total)
		})
	},
}

var composioToolsCmd = &cobra.Command{
	Use:   "tools <toolkit>",
	Short: "List the tools a Composio toolkit exposes (e.g. github has 846)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		search, _ := cmd.Flags().GetString("search")
		limit, _ := cmd.Flags().GetInt("limit")

		path := "/api/v1/integrations/composio/tools"
		q := url.Values{}
		q.Set("toolkit", args[0])
		if search != "" {
			q.Set("search", search)
		}
		if limit > 0 {
			q.Set("limit", strconv.Itoa(limit))
		}
		path += "?" + q.Encode()

		var res composioToolsResponse
		if err := getJSON(client, path, &res); err != nil {
			return err
		}

		f := newFormatter()
		return f.AutoHuman(res, func() {
			if !res.Enabled {
				fmt.Println(composioNotConfigured)
				return
			}
			rows := make([][]string, 0, len(res.Tools))
			for _, t := range res.Tools {
				rows = append(rows, []string{t.Slug, t.Name, t.Description})
			}
			f.Table([]string{"SLUG", "NAME", "DESCRIPTION"}, rows)
			fmt.Printf("\nShowing %d of %d tools for %q. Narrow with --search.\n", len(res.Tools), res.Total, args[0])
		})
	},
}

var composioTriggersCmd = &cobra.Command{
	Use:   "triggers",
	Short: "Composio triggers (event subscriptions like GMAIL_NEW_MESSAGE)",
}

var composioTriggersTypesCmd = &cobra.Command{
	Use:   "types",
	Short: "List available Composio trigger types (filter by toolkit)",
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		toolkit, _ := cmd.Flags().GetString("toolkit")
		search, _ := cmd.Flags().GetString("search")
		limit, _ := cmd.Flags().GetInt("limit")

		path := "/api/v1/integrations/composio/triggers"
		q := url.Values{}
		if toolkit != "" {
			q.Set("toolkit", toolkit)
		}
		if search != "" {
			q.Set("search", search)
		}
		if limit > 0 {
			q.Set("limit", strconv.Itoa(limit))
		}
		if enc := q.Encode(); enc != "" {
			path += "?" + enc
		}

		var res composioTriggerTypesResponse
		if err := getJSON(client, path, &res); err != nil {
			return err
		}

		f := newFormatter()
		return f.AutoHuman(res, func() {
			if !res.Enabled {
				fmt.Println(composioNotConfigured)
				return
			}
			rows := make([][]string, 0, len(res.Triggers))
			for _, t := range res.Triggers {
				rows = append(rows, []string{t.Slug, t.Toolkit.Slug, t.Type, t.Description})
			}
			f.Table([]string{"SLUG", "TOOLKIT", "TYPE", "DESCRIPTION"}, rows)
			fmt.Printf("\nShowing %d of %d trigger types. Narrow with --toolkit / --search.\n", len(res.Triggers), res.Total)
		})
	},
}

var composioTriggersActiveCmd = &cobra.Command{
	Use:   "active",
	Short: "List active Composio trigger instances (across all users)",
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		var res composioActiveTriggersResponse
		if err := getJSON(client, "/api/v1/integrations/composio/triggers/active", &res); err != nil {
			return err
		}
		f := newFormatter()
		return f.AutoHuman(res, func() {
			if !res.Enabled {
				fmt.Println(composioNotConfigured)
				return
			}
			rows := make([][]string, 0, len(res.Triggers))
			for _, t := range res.Triggers {
				state := "active"
				if t.DisabledAt != "" {
					state = "disabled"
				}
				rows = append(rows, []string{t.ID, t.TriggerName, t.UserID, state})
			}
			f.Table([]string{"ID", "TRIGGER", "USER_ID", "STATE"}, rows)
		})
	},
}

var composioTriggersEnableCmd = &cobra.Command{
	Use:   "enable <slug>",
	Short: "Create/enable a Composio trigger instance for a user",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		user, _ := cmd.Flags().GetString("user")
		if strings.TrimSpace(user) == "" {
			return fmt.Errorf("--user is required (the Composio user_id the trigger fires for)")
		}
		var res composioCreateTriggerResponse
		if err := postJSON(client, "/api/v1/integrations/composio/triggers", map[string]any{
			"slug": args[0], "user_id": user,
		}, &res); err != nil {
			return err
		}
		fmt.Printf("Trigger %s enabled for user %q (id: %s).\n", args[0], res.Trigger.UserID, res.Trigger.ID)
		return nil
	},
}

// composioDefaultResponse mirrors the server's /default wire shape.
type composioDefaultResponse struct {
	EnabledFlag        bool   `json:"enabled_flag" yaml:"enabled_flag"`
	DefaultUserID      string `json:"default_user_id" yaml:"default_user_id"`
	DefaultMCPServerID string `json:"default_mcp_server_id" yaml:"default_mcp_server_id"`
	ConnectedUserCount int    `json:"connected_user_count" yaml:"connected_user_count"`
}

var composioDefaultCmd = &cobra.Command{
	Use:   "default",
	Short: "Manage the workspace-wide default Composio connector",
	Long: "When the server's COMPOSIO_DEFAULT_CONNECTOR flag is ON, every agent " +
		"without an explicit per-agent Composio binding automatically gets a " +
		"default connector with full access to all the workspace's connected " +
		"apps (legacy non-Composio MCP servers are turned off). Use `set`/`enable` " +
		"to provision (or re-point) that default and `show` to inspect it.",
}

// printComposioDefault renders a composioDefaultResponse as a table (shared by
// show/set/enable).
func printComposioDefault(f *cli.Formatter, d composioDefaultResponse) {
	flag := "OFF"
	if d.EnabledFlag {
		flag = "ON"
	}
	user := d.DefaultUserID
	if user == "" {
		user = "(not set)"
	}
	srv := d.DefaultMCPServerID
	if srv == "" {
		srv = "(not provisioned)"
	}
	f.Table([]string{"FLAG", "DEFAULT_USER", "DEFAULT_SERVER", "CONNECTED_USERS"},
		[][]string{{flag, user, srv, fmt.Sprintf("%d", d.ConnectedUserCount)}})
	if !d.EnabledFlag {
		fmt.Println("\nNote: COMPOSIO_DEFAULT_CONNECTOR is OFF on the server — the default")
		fmt.Println("connector is provisioned but agents won't inherit it until the flag is set.")
	}
}

var composioDefaultShowCmd = &cobra.Command{
	Use:   "show",
	Short: "Show the default-connector state (flag, default user/server, connected users)",
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		var d composioDefaultResponse
		if err := getJSON(client, "/api/v1/integrations/composio/default", &d); err != nil {
			return err
		}
		f := newFormatter()
		return f.AutoHuman(d, func() {
			printComposioDefault(f, d)
		})
	},
}

var composioDefaultSetCmd = &cobra.Command{
	Use:   "set <user_id>",
	Short: "Set the default connector's Composio user and (re)provision the default server",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		var d composioDefaultResponse
		if err := putJSON(client, "/api/v1/integrations/composio/default",
			map[string]string{"user_id": args[0]}, &d); err != nil {
			return err
		}
		fmt.Printf("Default Composio connector set to user %q (server %s).\n", d.DefaultUserID, d.DefaultMCPServerID)
		return nil
	},
}

var composioDefaultEnableCmd = &cobra.Command{
	Use:   "enable",
	Short: "Provision the default connector, auto-deriving the user when exactly one is connected",
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		var d composioDefaultResponse
		if err := putJSON(client, "/api/v1/integrations/composio/default",
			map[string]any{}, &d); err != nil {
			return err
		}
		fmt.Printf("Default Composio connector provisioned for user %q (server %s).\n", d.DefaultUserID, d.DefaultMCPServerID)
		return nil
	},
}

var composioKeyCmd = &cobra.Command{
	Use:   "key",
	Short: "Manage the workspace Composio API key",
}

var composioKeyShowCmd = &cobra.Command{
	Use:   "show",
	Short: "Show whether/how Composio is configured (never prints the key)",
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		var s composioSettingsResponse
		if err := getJSON(client, "/api/v1/integrations/composio/settings", &s); err != nil {
			return err
		}
		f := newFormatter()
		return f.AutoHuman(s, func() {
			if !s.Configured {
				fmt.Println("Composio: not configured. Save a key from this workspace's own Composio project:")
				fmt.Println("  crewship integration composio key set --key <ak_...>")
				fmt.Println("(or from the dashboard: Integrations -> Composio).")
				s.printReconnect(f)
				return
			}
			fmt.Printf("Composio: configured (source: %s)\n", s.Source)
			if s.Label != "" {
				fmt.Printf("  Label:    %s\n", s.Label)
			}
			s.printReconnect(f)
		})
	},
}

var composioKeySetCmd = &cobra.Command{
	Use:   "set",
	Short: "Set & validate the workspace Composio API key (stored encrypted)",
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		key, _ := cmd.Flags().GetString("key")
		label, _ := cmd.Flags().GetString("label")
		if strings.TrimSpace(key) == "" {
			return fmt.Errorf("--key is required")
		}
		var s composioSettingsResponse
		if err := putJSON(client, "/api/v1/integrations/composio/settings", map[string]string{
			"api_key": key, "label": label,
		}, &s); err != nil {
			return err
		}
		fmt.Printf("Composio key saved & validated (source: %s).\n", s.Source)
		return nil
	},
}

var composioKeyRemoveCmd = &cobra.Command{
	Use:   "remove",
	Short: "Remove the workspace Composio API key",
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		if err := deleteJSON(client, "/api/v1/integrations/composio/settings"); err != nil {
			return err
		}
		fmt.Println("Composio workspace key removed.")
		return nil
	},
}

var composioConnectCmd = &cobra.Command{
	Use:   "connect <toolkit>",
	Short: "Start an OAuth connect link to authorize an app for a Composio user",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		user, _ := cmd.Flags().GetString("user")
		if strings.TrimSpace(user) == "" {
			return fmt.Errorf("--user is required (the Composio user_id to connect the account under)")
		}
		var res struct {
			RedirectURL string `json:"redirect_url" yaml:"redirect_url"`
			UserID      string `json:"user_id" yaml:"user_id"`
		}
		if err := postJSON(client, "/api/v1/integrations/composio/connect", map[string]string{
			"toolkit": args[0], "user_id": user,
		}, &res); err != nil {
			return err
		}
		fmt.Printf("Open this URL to authorize %s for user %q:\n\n  %s\n", args[0], res.UserID, res.RedirectURL)
		return nil
	},
}

// composioBindAppResult mirrors one provisioned app in the bind response.
type composioBindAppResult struct {
	Toolkit  string `json:"toolkit" yaml:"toolkit"`
	Mode     string `json:"mode" yaml:"mode"`
	Endpoint string `json:"endpoint" yaml:"endpoint"`
}

// composioBindResponse mirrors the server's bind wire shape.
type composioBindResponse struct {
	AgentID string                  `json:"agent_id" yaml:"agent_id"`
	UserID  string                  `json:"user_id" yaml:"user_id"`
	Apps    []composioBindAppResult `json:"apps" yaml:"apps"`
}

type composioAgentBinding struct {
	Toolkit  string `json:"toolkit" yaml:"toolkit"`
	Mode     string `json:"mode" yaml:"mode"`
	UserID   string `json:"user_id" yaml:"user_id"`
	Endpoint string `json:"endpoint" yaml:"endpoint"`
	// Suspended: the agent does not get the app until it is bound again.
	Suspended bool `json:"suspended,omitempty" yaml:"suspended,omitempty"`
}

type composioListBindingsResponse struct {
	AgentID  string                 `json:"agent_id" yaml:"agent_id"`
	Bindings []composioAgentBinding `json:"bindings" yaml:"bindings"`
}

// composioAppSpec mirrors the per-app scope in the bind request body.
type composioAppSpec struct {
	Toolkit string   `json:"toolkit" yaml:"toolkit"`
	Mode    string   `json:"mode" yaml:"mode"`
	Tools   []string `json:"tools,omitempty" yaml:"tools,omitempty"`
}

// parseComposioApp parses a `--app` value of the form
// `toolkit[:mode[:tool1,tool2]]` (e.g. `gmail`, `calendar:read`,
// `gmail:custom:GMAIL_FETCH_EMAILS,GMAIL_LIST_THREADS`). Mode defaults to "full".
func parseComposioApp(spec string) (composioAppSpec, error) {
	parts := strings.SplitN(strings.TrimSpace(spec), ":", 3)
	toolkit := strings.TrimSpace(parts[0])
	if toolkit == "" {
		return composioAppSpec{}, fmt.Errorf("invalid --app %q: toolkit is required", spec)
	}
	app := composioAppSpec{Toolkit: toolkit, Mode: "full"}
	if len(parts) >= 2 && strings.TrimSpace(parts[1]) != "" {
		app.Mode = strings.ToLower(strings.TrimSpace(parts[1]))
	}
	if len(parts) == 3 {
		app.Tools = splitCSV(parts[2])
	}
	if app.Mode == "custom" && len(app.Tools) == 0 {
		return composioAppSpec{}, fmt.Errorf("invalid --app %q: custom mode needs a tool list (toolkit:custom:TOOL_A,TOOL_B)", spec)
	}
	return app, nil
}

var composioBindCmd = &cobra.Command{
	Use:   "bind <agent-slug-or-id>",
	Short: "Assign a Composio user's apps (with per-app tool scope) to an agent",
	Long: "Binds a Composio user_id to an agent so the agent gets per-app, " +
		"tool-scoped Composio MCP servers at runtime. Use repeatable --app flags " +
		"of the form toolkit[:mode[:tool1,tool2]] where mode is full|read|custom, " +
		"e.g. --app gmail:full --app calendar:read " +
		"--app gmail:custom:GMAIL_FETCH_EMAILS,GMAIL_LIST_THREADS. " +
		"--toolkits a,b is a shorthand for binding each at full scope. " +
		"Without --app and --toolkits the agent gets EVERY connected app at full scope.",
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		user, _ := cmd.Flags().GetString("user")
		if strings.TrimSpace(user) == "" {
			return fmt.Errorf("--user is required (the Composio user_id to bind the agent to)")
		}
		appFlags, _ := cmd.Flags().GetStringArray("app")
		toolkitsCSV, _ := cmd.Flags().GetString("toolkits")
		// Given but naming nothing (an unset shell variable) is not "every app".
		if cmd.Flags().Changed("toolkits") && len(splitCSV(toolkitsCSV)) == 0 {
			return fmt.Errorf("--toolkits names no app; leave the flag out to bind every connected app at full scope")
		}
		agentID, err := resolveAgentID(client, args[0])
		if err != nil {
			return err
		}

		var apps []composioAppSpec
		for _, raw := range appFlags {
			app, perr := parseComposioApp(raw)
			if perr != nil {
				return perr
			}
			apps = append(apps, app)
		}
		// --toolkits shorthand: each toolkit at full scope.
		for _, tk := range splitCSV(toolkitsCSV) {
			apps = append(apps, composioAppSpec{Toolkit: tk, Mode: "full"})
		}

		body := map[string]any{"user_id": user}
		if len(apps) > 0 {
			body["apps"] = apps
		}

		var res composioBindResponse
		if err := postJSON(client, "/api/v1/integrations/composio/agents/"+agentID+"/bind", body, &res); err != nil {
			return err
		}
		fmt.Printf("Bound agent %s to Composio user %q (%d app(s)):\n", args[0], res.UserID, len(res.Apps))
		for _, a := range res.Apps {
			fmt.Printf("  %-14s %-10s %s\n", a.Toolkit, a.Mode, a.Endpoint)
		}
		return nil
	},
}

var composioUnbindCmd = &cobra.Command{
	Use:   "unbind <agent-slug-or-id>",
	Short: "Remove an agent's Composio access (one app with --app, else all)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		app, _ := cmd.Flags().GetString("app")
		agentID, err := resolveAgentID(client, args[0])
		if err != nil {
			return err
		}
		path := "/api/v1/integrations/composio/agents/" + agentID + "/bind"
		if tk := strings.TrimSpace(app); tk != "" {
			path += "?" + url.Values{"toolkit": {tk}}.Encode()
		}
		if err := deleteJSON(client, path); err != nil {
			return err
		}
		if tk := strings.TrimSpace(app); tk != "" {
			fmt.Printf("Unbound app %q from agent %s.\n", tk, args[0])
		} else {
			fmt.Printf("Unbound all Composio apps from agent %s.\n", args[0])
		}
		return nil
	},
}

var composioBindingsCmd = &cobra.Command{
	Use:   "bindings <agent-slug-or-id>",
	Short: "Show an agent's Composio user binding(s)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		agentID, err := resolveAgentID(client, args[0])
		if err != nil {
			return err
		}
		var res composioListBindingsResponse
		if err := getJSON(client, "/api/v1/integrations/composio/agents/"+agentID+"/bind", &res); err != nil {
			return err
		}
		f := newFormatter()
		return f.AutoHuman(res, func() {
			if len(res.Bindings) == 0 {
				fmt.Printf("Agent %s has no Composio bindings.\n", args[0])
				return
			}
			rows := make([][]string, 0, len(res.Bindings))
			for _, b := range res.Bindings {
				state := "on"
				if b.Suspended {
					state = "off, bind again"
				}
				rows = append(rows, []string{b.Toolkit, b.Mode, state, b.UserID, b.Endpoint})
			}
			f.Table([]string{"TOOLKIT", "MODE", "STATE", "USER_ID", "ENDPOINT"}, rows)
		})
	},
}

var composioAccountCmd = &cobra.Command{
	Use:   "account",
	Short: "Manage a Composio connected account (revoke / refresh / remove)",
}

var composioAccountRevokeCmd = &cobra.Command{
	Use:   "revoke <account-id>",
	Short: "De-authorize a connected account at the provider",
	Long: "Revokes a connected account's credentials upstream. The account row " +
		"survives but must be re-connected before it can be used again. The " +
		"account-id is the Composio account id shown by `integration composio inventory`.",
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		if err := postJSON(client, "/api/v1/integrations/composio/accounts/"+url.PathEscape(args[0])+"/revoke", nil, nil); err != nil {
			return err
		}
		fmt.Printf("Connected account %s revoked.\n", args[0])
		return nil
	},
}

var composioAccountRefreshCmd = &cobra.Command{
	Use:   "refresh <account-id>",
	Short: "Refresh a connected account's credentials",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		if err := postJSON(client, "/api/v1/integrations/composio/accounts/"+url.PathEscape(args[0])+"/refresh", nil, nil); err != nil {
			return err
		}
		fmt.Printf("Connected account %s refreshed.\n", args[0])
		return nil
	},
}

var composioAccountRemoveCmd = &cobra.Command{
	Use:   "remove <account-id>",
	Short: "Permanently delete a connected account at the provider",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		if err := deleteJSON(client, "/api/v1/integrations/composio/accounts/"+url.PathEscape(args[0])); err != nil {
			return err
		}
		fmt.Printf("Connected account %s deleted.\n", args[0])
		return nil
	},
}

func init() {
	composioConnectCmd.Flags().String("user", "", "Composio user_id to connect the account under (required)")
	composioToolkitsCmd.Flags().String("search", "", "Filter apps by name/slug")
	composioToolkitsCmd.Flags().String("category", "", "Filter by category (e.g. email, developer-tools)")
	composioToolkitsCmd.Flags().Int("limit", 0, "Max apps to return (default server-side)")
	composioToolsCmd.Flags().String("search", "", "Filter tools by name/slug")
	composioToolsCmd.Flags().Int("limit", 0, "Max tools to return (default server-side)")

	composioTriggersTypesCmd.Flags().String("toolkit", "", "Filter trigger types by toolkit slug")
	composioTriggersTypesCmd.Flags().String("search", "", "Filter trigger types by name/slug")
	composioTriggersTypesCmd.Flags().Int("limit", 0, "Max trigger types to return (default server-side)")
	composioTriggersEnableCmd.Flags().String("user", "", "Composio user_id the trigger fires for (required)")
	composioTriggersCmd.AddCommand(composioTriggersTypesCmd, composioTriggersActiveCmd, composioTriggersEnableCmd)

	composioKeySetCmd.Flags().String("key", "", "Composio project API key (ak_…)")
	composioKeySetCmd.Flags().String("label", "", "Human-friendly project label (optional)")
	composioKeyCmd.AddCommand(composioKeyShowCmd, composioKeySetCmd, composioKeyRemoveCmd)

	composioDefaultCmd.AddCommand(composioDefaultShowCmd, composioDefaultSetCmd, composioDefaultEnableCmd)
	composioCmd.AddCommand(composioDefaultCmd)

	composioCmd.AddCommand(composioInventoryCmd)
	composioCmd.AddCommand(composioToolkitsCmd)
	composioCmd.AddCommand(composioToolsCmd)
	composioCmd.AddCommand(composioTriggersCmd)
	composioCmd.AddCommand(composioKeyCmd)
	composioCmd.AddCommand(composioConnectCmd)

	composioAccountCmd.AddCommand(composioAccountRevokeCmd, composioAccountRefreshCmd, composioAccountRemoveCmd)
	composioCmd.AddCommand(composioAccountCmd)

	composioBindCmd.Flags().String("user", "", "Composio user_id to bind the agent to (required)")
	composioBindCmd.Flags().StringArray("app", nil, "App + tool scope, repeatable: toolkit[:mode[:tool1,tool2]] (mode = full|read|custom)")
	composioBindCmd.Flags().String("toolkits", "", "Shorthand: comma-separated toolkit slugs to bind at full scope")
	composioUnbindCmd.Flags().String("app", "", "Toolkit slug to unbind (optional; omit to remove all the agent's Composio apps)")
	composioCmd.AddCommand(composioBindCmd, composioUnbindCmd, composioBindingsCmd)

	integrationCmd.AddCommand(composioCmd)
}
