package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/spf13/cobra"
)

// Artifacts use the same authenticated Page transport as the editor. A conflict
// is returned unchanged; the CLI never silently overwrites a head. After a lost
// publish reply it only reads base+1 to confirm its own save (reconcile).
func newPageArtifactCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "artifact", Short: "Create, version and discuss a multi-screen Page artifact"}
	// Cobra asks the parent chain, so this covers every subcommand.
	cmd.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		return cli.WithExitCode(err, cli.ExitValidation)
	})
	cmd.AddCommand(newArtifactDataCommand())
	cmd.AddCommand(newArtifactFilesCommand())
	cmd.AddCommand(newArtifactCheckCommand())
	cmd.AddCommand(newArtifactAddressCommand())
	cmd.AddCommand(newArtifactContentAccessCommand())
	cmd.AddCommand(newArtifactFormCommand())
	cmd.AddCommand(newArtifactClientsCommand())
	cmd.AddCommand(newArtifactTaskCommand())
	cmd.AddCommand(newArtifactSlidesCommands()...)
	cmd.AddCommand(newArtifactLibraryCommands()...)
	cmd.AddCommand(newPageArchiveCommands()...)
	for _, action := range []string{"create", "publish"} {
		action := action
		child := &cobra.Command{Use: action + " <slug>", Args: cobra.ExactArgs(1), Short: "Save a complete atomic file manifest", RunE: func(cmd *cobra.Command, args []string) error {
			template := ""
			if action == "create" {
				template, _ = cmd.Flags().GetString("template")
			}
			body, err := artifactCLITemplate(cmd, template)
			if err == nil && body == nil {
				body, err = readArtifactCLIManifest(cmd)
			}
			if err != nil {
				return err
			}
			endpoint := "/api/v1/pages/" + pagePathEscape(args[0]) + "/artifact/versions"
			if action == "create" {
				name, _ := cmd.Flags().GetString("name")
				if name == "" {
					return cli.WithExitCode(errors.New("--name is required"), cli.ExitValidation)
				}
				body["slug"], body["name"] = args[0], name
				if cmd.Flags().Changed("test-item") {
					value, _ := cmd.Flags().GetBool("test-item")
					body["created_by_test"] = value
				}
				endpoint = "/api/v1/pages/artifacts"
			} else {
				base, _ := cmd.Flags().GetInt64("base-version")
				if base < 1 || !cmd.Flags().Changed("base-version") {
					return cli.WithExitCode(errors.New("--base-version must be the exact positive latest version; use create for a new project"), cli.ExitValidation)
				}
				body["base_version"] = base
				if os.Getenv("CREWSHIP_AGENT_TOKEN") == "" {
					return artifactPublishHuman(cmd, args[0], base, body)
				}
			}
			return artifactCLIRequest(cmd, "POST", endpoint, body)
		}}
		child.Flags().String("file", "", "JSON complete manifest {entrypoint,files,message}; - reads stdin")
		if action == "create" {
			child.Flags().String("name", "", "Artifact title")
			child.Flags().Bool("test-item", false, "Explicitly mark this new human-created artifact as a test item")
			child.Flags().String("template", "", "Start from a template instead of --file: garden")
			child.Flags().String("language", "", "Language of the template: en or cs (default en)")
			child.Flags().String("time-zone", "", "Your time zone for the dates in the template, such as Europe/Prague (default UTC)")
		} else {
			child.Flags().Int64("base-version", -1, "Exact latest version read before editing")
		}
		cmd.AddCommand(child)
	}
	for _, action := range []string{"get", "versions", "comments"} {
		action := action
		child := &cobra.Command{Use: action + " <slug>", Args: cobra.ExactArgs(1), Short: "Read artifact content, retained versions or anchored comments", RunE: func(cmd *cobra.Command, args []string) error {
			readPath := "/api/v1/pages/" + pagePathEscape(args[0]) + "/artifact"
			if action == "comments" {
				readPath += "/comments"
			}
			if action != "versions" {
				version, _ := cmd.Flags().GetInt64("version")
				if version < 0 {
					return cli.WithExitCode(errors.New("version must be nonnegative"), cli.ExitValidation)
				}
				if version > 0 {
					readPath += "?version=" + strconv.FormatInt(version, 10)
				}
			}
			return artifactCLIRequest(cmd, "GET", readPath, nil)
		}}
		if action != "versions" {
			child.Flags().Int64("version", 0, "Exact retained version; 0 reads latest")
		}
		cmd.AddCommand(child)
	}
	for _, action := range []string{"restore", "share"} {
		action := action
		child := &cobra.Command{Use: action + " <slug>", Args: cobra.ExactArgs(1), Short: "Restore a retained version as new, or pin the shared version", RunE: func(cmd *cobra.Command, args []string) error {
			base, _ := cmd.Flags().GetInt64("base-version")
			version, _ := cmd.Flags().GetInt64("version")
			if base < 1 || version < 1 {
				return cli.WithExitCode(errors.New("--base-version and --version are required positive versions"), cli.ExitValidation)
			}
			versionPath := "/api/v1/pages/" + pagePathEscape(args[0]) + "/artifact/restore"
			if action == "share" {
				versionPath = "/api/v1/pages/" + pagePathEscape(args[0]) + "/artifact/share"
			}
			return artifactCLIRequest(cmd, "POST", versionPath, map[string]any{"base_version": base, "version": version})
		}}
		child.Flags().Int64("base-version", 0, "Exact latest version read before the operation")
		child.Flags().Int64("version", 0, "Retained version to restore or share")
		cmd.AddCommand(child)
	}
	reply := &cobra.Command{Use: "reply <slug> <comment-id>", Args: cobra.ExactArgs(2), Short: "Reply to a version-bound artifact comment", RunE: func(cmd *cobra.Command, args []string) error {
		text, _ := cmd.Flags().GetString("text")
		version, _ := cmd.Flags().GetInt64("version")
		if text == "" || version < 1 {
			return cli.WithExitCode(errors.New("--text and positive --version are required"), cli.ExitValidation)
		}
		clarification, _ := cmd.Flags().GetBool("needs-clarification")
		return artifactCLIRequest(cmd, "POST", "/api/v1/pages/"+pagePathEscape(args[0])+"/artifact/comments/"+pagePathEscape(args[1])+"/reply", map[string]any{"text": text, "version": version, "needs_clarification": clarification})
	}}
	reply.Flags().Bool("needs-clarification", false, "Ask for a fresh selection without claiming an edit")
	reply.Flags().String("text", "", "Describe the change or ask for a fresh selection")
	reply.Flags().Int64("version", 0, "Version addressed by this reply")
	availability := &cobra.Command{Use: "availability", Args: cobra.NoArgs, Short: "Read whether this workspace enables artifact projects", RunE: func(cmd *cobra.Command, _ []string) error {
		path := "/api/v1/pages/artifacts/availability"
		if agent, _ := cmd.Flags().GetString("agent"); strings.TrimSpace(agent) != "" {
			path += "?agent_id=" + url.QueryEscape(strings.TrimSpace(agent))
		}
		return artifactCLIRequest(cmd, "GET", path, nil)
	}}
	availability.Flags().String("agent", "", "Agent ID: also report whether this agent's crew may create artifact projects (can_create)")
	storage := &cobra.Command{Use: "storage", Args: cobra.NoArgs, Short: "Read this workspace's aggregate artifact storage usage (owners and admins)", RunE: func(cmd *cobra.Command, _ []string) error {
		return artifactCLIRequest(cmd, "GET", "/api/v1/pages/artifacts/storage", nil)
	}}
	cmd.AddCommand(reply, availability, storage)
	cmd.AddCommand(newPageArtifactCommentCommand())
	cmd.AddCommand(newPageArtifactReconcileCommand())
	return cmd
}

// readArtifactCLIManifest loads --file. Every refusal is a usage error (exit 2):
// nothing has reached the server yet.
// artifactCLITemplate is the part of a creation request that names a template;
// nil when the command does not.
func artifactCLITemplate(cmd *cobra.Command, template string) (map[string]any, error) {
	if template == "" {
		if cmd.Flags().Changed("language") || cmd.Flags().Changed("time-zone") {
			return nil, cli.WithExitCode(errors.New("--language and --time-zone need --template"), cli.ExitValidation)
		}
		return nil, nil
	}
	if cmd.Flags().Changed("file") {
		return nil, cli.WithExitCode(errors.New("use either --template or --file"), cli.ExitValidation)
	}
	body := map[string]any{"template": template}
	for flag, field := range map[string]string{"language": "language", "time-zone": "time_zone"} {
		if value, _ := cmd.Flags().GetString(flag); value != "" {
			body[field] = value
		}
	}
	return body, nil
}

func readArtifactCLIManifest(cmd *cobra.Command) (map[string]any, error) {
	body, err := loadArtifactCLIManifest(cmd)
	if err != nil {
		return nil, cli.WithExitCode(err, cli.ExitValidation)
	}
	return body, nil
}

func loadArtifactCLIManifest(cmd *cobra.Command) (map[string]any, error) {
	file, _ := cmd.Flags().GetString("file")
	if file == "" {
		return nil, fmt.Errorf("--file is required")
	}
	var reader io.Reader = cmd.InOrStdin()
	if file != "-" {
		f, err := os.Open(file)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		reader = f
	}
	raw, err := io.ReadAll(io.LimitReader(reader, (9<<20)+1))
	if err != nil || len(raw) > 9<<20 {
		return nil, fmt.Errorf("cannot read artifact manifest within 9 MiB")
	}
	if err := validateArtifactManifestJSON(raw); err != nil {
		return nil, err
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil || body == nil {
		return nil, fmt.Errorf("manifest must be a JSON object")
	}
	for key := range body {
		if key != "entrypoint" && key != "files" && key != "message" {
			return nil, fmt.Errorf("unknown manifest field %q", key)
		}
	}
	return body, nil
}

func init() { pageCmd.AddCommand(newPageArtifactCommand()) }

// Check the original input before map decoding can normalize duplicate keys or UTF-8.
func validateArtifactManifestJSON(raw []byte) error {
	if !utf8.Valid(raw) {
		return fmt.Errorf("manifest must be valid UTF-8")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	var value func(int) error
	value = func(depth int) error {
		if depth > 128 {
			return fmt.Errorf("manifest JSON nesting exceeds 128 levels")
		}
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		delimiter, container := token.(json.Delim)
		if !container {
			return nil
		}
		switch delimiter {
		case '{':
			seen := make(map[string]bool)
			for decoder.More() {
				token, err := decoder.Token()
				if err != nil {
					return err
				}
				key, ok := token.(string)
				if !ok || seen[key] {
					return fmt.Errorf("duplicate or invalid manifest field %q", key)
				}
				seen[key] = true
				if err := value(depth + 1); err != nil {
					return err
				}
			}
		case '[':
			for decoder.More() {
				if err := value(depth + 1); err != nil {
					return err
				}
			}
		default:
			return fmt.Errorf("invalid manifest JSON delimiter")
		}
		_, err = decoder.Token()
		return err
	}
	if err := value(0); err != nil {
		return fmt.Errorf("invalid manifest JSON: %w", err)
	}
	if _, err := decoder.Token(); err != io.EOF {
		return fmt.Errorf("manifest must contain exactly one JSON value")
	}
	return nil
}
