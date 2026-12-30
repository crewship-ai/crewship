package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
)

var crewConfigCmd = &cobra.Command{
	Use:   "config <slug-or-id>",
	Short: "Manage runtime configuration (devcontainer, mise, runtime_image) for a crew",
	Long: `Manage runtime configuration for a crew.

Examples:
  crewship crew config my-crew --show
  crewship crew config my-crew --devcontainer ./devcontainer.json
  crewship crew config my-crew --mise ./mise.json
  crewship crew config my-crew --runtime-image debian:bookworm-slim
  crewship crew config my-crew --export
  crewship crew config my-crew --clear

Container-privilege controls (#1380) merge onto the stored devcontainer_config
and are validated server-side on save:
  crewship crew config my-crew --privileged          # needs allow_privileged_credentials
  crewship crew config my-crew --cap-add NET_BIND_SERVICE
  crewship crew config my-crew --init-hook ./init.sh # runs on every container start
  crewship crew config my-crew --init-hook ""        # remove the start hook

--init is deprecated and does nothing: a PID 1 reaper (docker --init) is
always enabled for crew containers.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}

		show, _ := cmd.Flags().GetBool("show")
		exportJSON, _ := cmd.Flags().GetBool("export")
		clear, _ := cmd.Flags().GetBool("clear")
		devcontainerPath, _ := cmd.Flags().GetString("devcontainer")
		misePath, _ := cmd.Flags().GetString("mise")
		runtimeImage, _ := cmd.Flags().GetString("runtime-image")

		hasSet := devcontainerPath != "" || misePath != "" || runtimeImage != ""

		// #1380: security knobs merge onto the crew's stored devcontainer_config
		// and are server-validated on PATCH (privileged → 403 without the
		// workspace flag; disallowed cap → 400). They form their own set mode so
		// they never clobber image/features on the round-trip.
		privileged, _ := cmd.Flags().GetBool("privileged")
		capAdd, _ := cmd.Flags().GetStringSlice("cap-add")
		initHookPath, _ := cmd.Flags().GetString("init-hook")
		secChanged := cmd.Flags().Changed("privileged") ||
			cmd.Flags().Changed("cap-add") ||
			cmd.Flags().Changed("init-hook")

		// --init is a deprecated no-op (#1636). The runtime sets
		// HostConfig.Init for every crew container unconditionally (#1630):
		// PID 1 is `exec sleep infinity`, which never calls wait(), and every
		// sidecar is an orphan reparented onto it, so a crew without a reaper
		// leaks zombies until `fork: Resource temporarily unavailable`. There
		// is therefore no correct "off" to honour, and "on" is what already
		// happens. The flag used to succeed and write `"init"` into the crew's
		// devcontainer_config, which buildCrewContainerConfig then ignored —
		// a setting an operator could set, read back, and never see take
		// effect. It is accepted so existing scripts do not start failing,
		// warns, and forms no mode of its own.
		if cmd.Flags().Changed("init") {
			fmt.Fprintln(cmd.ErrOrStderr(),
				"warning: --init is a no-op and is ignored — a PID 1 reaper (docker --init) is always enabled for crew containers; the flag will be removed in a future release")
		}

		// Mutual exclusion: show / export / clear / set / security-set.
		modeCount := 0
		if show {
			modeCount++
		}
		if exportJSON {
			modeCount++
		}
		if clear {
			modeCount++
		}
		if hasSet {
			modeCount++
		}
		if secChanged {
			modeCount++
		}
		if modeCount == 0 {
			// A lone --init is not "no mode chosen" — it is a request the
			// runtime already satisfies. The warning above is the whole
			// outcome; erroring here would fail scripts that pass it.
			if cmd.Flags().Changed("init") {
				return nil
			}
			return fmt.Errorf("specify one of --show, --export, --clear, a set flag (--devcontainer, --mise, --runtime-image), or a security flag (--privileged, --cap-add, --init-hook)")
		}
		if modeCount > 1 {
			return fmt.Errorf("--show, --export, --clear, set flags (--devcontainer/--mise/--runtime-image), and security flags (--privileged/--cap-add/--init-hook) are mutually exclusive")
		}

		client := newAPIClient()
		crewID, err := resolveCrewID(client, args[0])
		if err != nil {
			return err
		}

		switch {
		case show:
			return showCrewConfig(cmd, client, crewID)
		case exportJSON:
			return exportCrewConfig(client, crewID)
		case clear:
			return clearCrewConfig(client, crewID)
		case secChanged:
			// --init-hook takes a script FILE (same shape as --devcontainer /
			// --mise); an explicitly empty value removes the hook. Read it here
			// so a missing file fails before any network call.
			initHook := ""
			setHook := cmd.Flags().Changed("init-hook")
			if setHook && initHookPath != "" {
				data, err := readConfigFile(initHookPath)
				if err != nil {
					return err
				}
				initHook = strings.TrimRight(data, "\n")
			}
			return setCrewSecurity(client, crewID,
				cmd.Flags().Changed("privileged"), privileged,
				cmd.Flags().Changed("cap-add"), capAdd,
				setHook, initHook)
		default:
			return setCrewConfig(client, crewID, devcontainerPath, misePath, runtimeImage)
		}
	},
}

// crewInfo is a minimal projection of GET /api/v1/crews/{id} fields we need.
type crewInfo struct {
	ID                 string           `json:"id" yaml:"id"`
	Name               string           `json:"name" yaml:"name"`
	Slug               string           `json:"slug" yaml:"slug"`
	RuntimeImage       *string          `json:"runtime_image" yaml:"runtime_image"`
	DevcontainerConfig *string          `json:"devcontainer_config" yaml:"devcontainer_config"`
	MiseConfig         *string          `json:"mise_config" yaml:"mise_config"`
	CachedImage        *string          `json:"cached_image" yaml:"cached_image"`
	ConfigHash         *string          `json:"config_hash" yaml:"config_hash"`
	Environment        *crewEnvironment `json:"environment" yaml:"environment"`
}

// provisionStatus is a minimal projection of GET /api/v1/crews/{id}/provision.
type provisionStatus struct {
	Status             string  `json:"status" yaml:"status"`
	CachedImage        *string `json:"cached_image" yaml:"cached_image"`
	ConfigHash         *string `json:"config_hash" yaml:"config_hash"`
	DevcontainerConfig *string `json:"devcontainer_config" yaml:"devcontainer_config"`
	MiseConfig         *string `json:"mise_config" yaml:"mise_config"`
	Error              string  `json:"error" yaml:"error"`
}

func fetchCrewInfo(client *cli.Client, crewID string) (*crewInfo, error) {
	resp, err := client.Get("/api/v1/crews/" + crewID)
	if err != nil {
		return nil, err
	}
	if err := cli.CheckError(resp); err != nil {
		return nil, err
	}
	var info crewInfo
	if err := cli.ReadJSON(resp, &info); err != nil {
		return nil, err
	}
	return &info, nil
}

func fetchProvisionStatus(client *cli.Client, crewID string) (*provisionStatus, error) {
	resp, err := client.Get("/api/v1/crews/" + crewID + "/provision")
	if err != nil {
		return nil, err
	}
	if err := cli.CheckError(resp); err != nil {
		return nil, err
	}
	var st provisionStatus
	if err := cli.ReadJSON(resp, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

func prettyJSON(s string) string {
	if s == "" {
		return "-"
	}
	var tmp interface{}
	if err := json.Unmarshal([]byte(s), &tmp); err != nil {
		return s
	}
	out, err := json.MarshalIndent(tmp, "", "  ")
	if err != nil {
		return s
	}
	return string(out)
}

func derefOrDash(s *string) string {
	if s == nil || *s == "" {
		return "-"
	}
	return *s
}

func showCrewConfig(cmd *cobra.Command, client *cli.Client, crewID string) error {
	info, err := fetchCrewInfo(client, crewID)
	if err != nil {
		return err
	}
	status, err := fetchProvisionStatus(client, crewID)
	if err != nil {
		return err
	}

	devStr := ""
	if info.DevcontainerConfig != nil {
		devStr = *info.DevcontainerConfig
	}
	miseStr := ""
	if info.MiseConfig != nil {
		miseStr = *info.MiseConfig
	}

	// The two configs are stored as JSON *strings*. Embedding them as parsed
	// documents rather than as escaped strings is what makes
	// `crew config X --show -f json | jq '.devcontainer_config.image'` work at
	// all — the same choice exportCrewConfig already makes below. A value that
	// does not parse is carried as the raw string rather than dropped, because
	// a hand-edited config that broke is exactly what you are looking at when
	// you run this.
	result := crewConfigShowResult{
		Name:               info.Name,
		Slug:               info.Slug,
		RuntimeImage:       derefOrEmpty(info.RuntimeImage),
		CachedImage:        derefOrEmpty(info.CachedImage),
		ConfigHash:         derefOrEmpty(info.ConfigHash),
		Status:             status.Status,
		DevcontainerConfig: parsedOrRaw(devStr),
		MiseConfig:         parsedOrRaw(miseStr),
		Environment:        info.Environment,
	}

	return resolvedFormatter(cmd).AutoHuman(result, func() {
		fmt.Printf("Name:          %s\n", info.Name)
		fmt.Printf("Slug:          %s\n", info.Slug)
		fmt.Printf("Runtime Image: %s\n", derefOrDash(info.RuntimeImage))
		fmt.Printf("Cached Image:  %s\n", derefOrDash(info.CachedImage))
		fmt.Printf("Config Hash:   %s\n", derefOrDash(info.ConfigHash))
		fmt.Printf("Status:        %s\n", status.Status)
		fmt.Println()
		if info.Environment.hidden() {
			fmt.Println(crewConfigHiddenNote)
			fmt.Printf("Privileged:    %t\n", info.Environment.Privileged)
			fmt.Printf("Features:      %s\n", strings.Join(info.Environment.Features, ", "))
			tools := make([]string, 0, len(info.Environment.Tools))
			for _, t := range info.Environment.Tools {
				tools = append(tools, strings.TrimSpace(t.Name+" "+t.Version))
			}
			fmt.Printf("Tools:         %s\n", strings.Join(tools, ", "))
			return
		}
		fmt.Println("Devcontainer Config:")
		fmt.Println(prettyJSON(devStr))
		fmt.Println()
		fmt.Println("Mise Config:")
		fmt.Println(prettyJSON(miseStr))
	})
}

// crewConfigShowResult is the machine-readable form of `crew config --show`.
type crewConfigShowResult struct {
	Name               string           `json:"name" yaml:"name"`
	Slug               string           `json:"slug" yaml:"slug"`
	RuntimeImage       string           `json:"runtime_image" yaml:"runtime_image"`
	CachedImage        string           `json:"cached_image" yaml:"cached_image"`
	ConfigHash         string           `json:"config_hash" yaml:"config_hash"`
	Status             string           `json:"status" yaml:"status"`
	DevcontainerConfig any              `json:"devcontainer_config" yaml:"devcontainer_config"`
	MiseConfig         any              `json:"mise_config" yaml:"mise_config"`
	Environment        *crewEnvironment `json:"environment,omitempty" yaml:"environment,omitempty"`
}

// derefOrEmpty is derefOrDash's machine twin: a missing value is an empty
// string, not the "-" a human column uses to keep its width.
func derefOrEmpty(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// parsedOrRaw turns a stored JSON string into a document, or hands back the
// raw string when it does not parse. nil for empty, so an unconfigured crew
// reads as `null` rather than `""`.
//
// cli.RawJSON rather than a decode into `any`: these are opaque documents
// (devcontainer.json, mise.toml-as-JSON) that this CLI only carries, and
// decoding one turns every number into a float64 — so a value past 53 bits
// would be re-emitted rounded, silently editing a config the caller asked to
// see. RawJSON is byte-identical under json/ndjson and decodes through
// json.Number under yaml.
func parsedOrRaw(s string) any {
	if s == "" {
		return nil
	}
	if json.Valid([]byte(s)) {
		return cli.RawJSON(s)
	}
	return s
}

func exportCrewConfig(client *cli.Client, crewID string) error {
	info, err := fetchCrewInfo(client, crewID)
	if err != nil {
		return err
	}

	if info.Environment.hidden() {
		// An export with empty configuration would clear the crew when applied.
		return fmt.Errorf("the configuration cannot be exported. %s", crewConfigHiddenNote)
	}

	out := map[string]interface{}{
		"runtime_image":       nil,
		"devcontainer_config": nil,
		"mise_config":         nil,
	}
	if info.RuntimeImage != nil && *info.RuntimeImage != "" {
		out["runtime_image"] = *info.RuntimeImage
	}
	if info.DevcontainerConfig != nil && *info.DevcontainerConfig != "" {
		// Embed parsed JSON if valid, else raw string.
		var parsed interface{}
		if err := json.Unmarshal([]byte(*info.DevcontainerConfig), &parsed); err == nil {
			out["devcontainer_config"] = parsed
		} else {
			out["devcontainer_config"] = *info.DevcontainerConfig
		}
	}
	if info.MiseConfig != nil && *info.MiseConfig != "" {
		var parsed interface{}
		if err := json.Unmarshal([]byte(*info.MiseConfig), &parsed); err == nil {
			out["mise_config"] = parsed
		} else {
			out["mise_config"] = *info.MiseConfig
		}
	}

	encoded, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return fmt.Errorf("encode export: %w", err)
	}
	fmt.Println(string(encoded))
	return nil
}

func clearCrewConfig(client *cli.Client, crewID string) error {
	empty := ""
	body := map[string]interface{}{
		"devcontainer_config": &empty,
		"mise_config":         &empty,
		"runtime_image":       &empty,
	}
	return patchCrew(client, crewID, body, "Runtime configuration cleared.")
}

func setCrewConfig(client *cli.Client, crewID, devcontainerPath, misePath, runtimeImage string) error {
	body := map[string]interface{}{}

	if devcontainerPath != "" {
		data, err := readConfigFile(devcontainerPath)
		if err != nil {
			return err
		}
		body["devcontainer_config"] = data
	}
	if misePath != "" {
		data, err := readConfigFile(misePath)
		if err != nil {
			return err
		}
		body["mise_config"] = data
	}
	if runtimeImage != "" {
		body["runtime_image"] = runtimeImage
	}

	return patchCrew(client, crewID, body, "Crew configuration updated.")
}

// setCrewSecurity merges the #1380 container-privilege knobs (privileged /
// capAdd / the start hook) onto the crew's stored devcontainer_config and
// PATCHes it back. The keys are top-level devcontainer.json fields the runtime
// honours; the server re-validates them on write (privileged requires the
// workspace allow_privileged_credentials flag → 403; capAdd is bounded to the
// NET_BIND_SERVICE allowlist → 400). We GET-merge rather than replace so image
// / features / mise stay intact.
//
// `init` is deliberately absent from this list (#1636): the runtime forces it
// on for every crew, so there is nothing here to set. See the --init handling
// in RunE.
func setCrewSecurity(client *cli.Client, crewID string,
	setPriv, privileged, setCap bool, capAdd []string,
	setHook bool, initHook string) error {
	info, err := fetchCrewInfo(client, crewID)
	if err != nil {
		return err
	}
	if info.Environment.hidden() {
		return fmt.Errorf("the privilege controls cannot be changed. %s", crewConfigHiddenNote)
	}
	if info.DevcontainerConfig == nil || *info.DevcontainerConfig == "" {
		return fmt.Errorf("crew has no devcontainer_config; set a base config with --devcontainer <file> before toggling privilege controls")
	}
	var cfg map[string]interface{}
	if err := json.Unmarshal([]byte(*info.DevcontainerConfig), &cfg); err != nil {
		return fmt.Errorf("stored devcontainer_config is not valid JSON: %w", err)
	}

	if setPriv {
		if privileged {
			cfg["privileged"] = true
		} else {
			delete(cfg, "privileged")
		}
	}
	if setCap {
		// Normalize CAP_ prefix / case so "cap_net_bind_service" and
		// "NET_BIND_SERVICE" both land as the canonical Docker cap name the
		// server allowlist compares against.
		if len(capAdd) == 0 {
			delete(cfg, "capAdd")
		} else {
			norm := make([]string, 0, len(capAdd))
			for _, c := range capAdd {
				norm = append(norm, normalizeCapCLI(c))
			}
			cfg["capAdd"] = norm
		}
	}
	if setHook {
		// The hook auto-executes on every container start. Removing it is a key
		// delete, not an empty string — devcontainer treats "" as a
		// present-but-empty command and it would survive the round-trip.
		if initHook == "" {
			delete(cfg, "postStartCommand")
		} else {
			cfg["postStartCommand"] = initHook
		}
	}

	encoded, err := json.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("encode devcontainer_config: %w", err)
	}
	s := string(encoded)
	body := map[string]interface{}{"devcontainer_config": &s}
	return patchCrew(client, crewID, body, "Crew privilege controls updated.")
}

// normalizeCapCLI upper-cases and strips a leading CAP_ from a capability name.
func normalizeCapCLI(raw string) string {
	up := strings.ToUpper(strings.TrimSpace(raw))
	return strings.TrimPrefix(up, "CAP_")
}

func readConfigFile(path string) (string, error) {
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return "", cli.NotFoundf("file not found: %s", path)
		}
		return "", fmt.Errorf("stat %s: %w", path, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	return string(data), nil
}

func patchCrew(client *cli.Client, crewID string, body map[string]interface{}, successMsg string) error {
	resp, err := client.Patch("/api/v1/crews/"+crewID, body)
	if err != nil {
		return err
	}
	if err := cli.CheckError(resp); err != nil {
		return err
	}
	resp.Body.Close()
	cli.PrintSuccess(successMsg)
	return nil
}

func init() {
	crewConfigCmd.Flags().Bool("show", false, "Pretty-print current runtime configuration")
	crewConfigCmd.Flags().Bool("export", false, "Export runtime configuration as JSON to stdout")
	crewConfigCmd.Flags().Bool("clear", false, "Clear all runtime configuration (sets to NULL)")
	crewConfigCmd.Flags().String("devcontainer", "", "Path to devcontainer.json file to upload")
	crewConfigCmd.Flags().String("mise", "", "Path to mise config JSON file to upload")
	crewConfigCmd.Flags().String("runtime-image", "", "Custom base image reference (e.g. debian:bookworm-slim)")
	crewConfigCmd.Flags().Bool("privileged", false, "Run the crew container privileged (server-validated: requires the workspace allow_privileged_credentials flag)")
	crewConfigCmd.Flags().Bool("init", false, "Deprecated no-op: a docker --init reaper (PID 1) is always enabled for crew containers")
	crewConfigCmd.Flags().StringSlice("cap-add", nil, "Linux capabilities to add (server-validated against the NET_BIND_SERVICE allowlist)")
	crewConfigCmd.Flags().String("init-hook", "", "Path to a start-hook script run on every container start (postStartCommand); pass an empty value to remove it")

	crewCmd.AddCommand(crewConfigCmd)
}
