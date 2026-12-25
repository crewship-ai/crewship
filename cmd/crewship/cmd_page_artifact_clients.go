package main

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"
)

// newArtifactClientsCommand manages the people without an account who open an
// App through a personal link:
//
//	page artifact clients release <slug>                     GET    …/artifact/client-release
//	page artifact clients preview <slug>                     POST   …/artifact/client-preview
//	page artifact clients approve <slug>                     PUT    …/artifact/client-release
//	page artifact clients public <slug>                      GET    …/artifact/public-link
//	page artifact clients public-off <slug>                  DELETE …/artifact/public-link
//	page artifact clients list <slug>                        GET    …/artifact/client-links
//	page artifact clients add <slug> <email>...              POST   …/artifact/client-links
//	page artifact clients renew <slug> <client-id>           POST   …/client-links/{client}/renew
//	page artifact clients close|reopen <slug> <client-id>    PATCH  …/client-links/{client}
//	page artifact clients revoke <slug> <client-id>          DELETE …/client-links/{client}
//	page artifact clients erase <slug> <client-id>           DELETE …/client-links/{client}/data
//	page artifact clients messages <slug> <client-id>        GET    …/client-links/{client}/messages
//	page artifact clients message <slug> <client-id> <text>  POST   …/client-links/{client}/messages
//	page artifact clients answers <slug>                     GET    …/artifact/answers
//	page artifact clients own-answers|save-draft|send …      GET, PUT, POST …/artifact/answers/{form}
func newArtifactClientsCommand() *cobra.Command {
	clients := &cobra.Command{Use: "clients", Short: "Let people without an account open one App and answer its forms (workspace flag artifact_client_links)"}
	release := &cobra.Command{Use: "release <slug>", Args: cobra.ExactArgs(1), Short: "Read what clients see now and what the shared version offers", RunE: func(cmd *cobra.Command, args []string) error {
		return artifactCLIRequest(cmd, "GET", "/api/v1/pages/"+pagePathEscape(args[0])+"/artifact/client-release", nil)
	}}
	approve := &cobra.Command{Use: "approve <slug>", Args: cobra.ExactArgs(1), Short: "Approve the fields, forms and files of the shared version that clients see (owner)",
		Long: "Everything you do not name stays hidden. Read `release` first: it lists what can be approved. Drawings go with the App as PDF; name the DXF with --file only when clients may download it too. A chosen picture that can show where it was taken stops the approval; --remove-location makes and shares a new version with clean copies and approves that one. A video, or a document whose pictures can't be cleaned or checked, stops it too, until you leave it out or confirm it with --accept-location.",
		RunE: func(cmd *cobra.Command, args []string) error {
			base, _ := cmd.Flags().GetInt64("base-release")
			body, err := clientChoice(cmd)
			if err != nil {
				return err
			}
			body["base_release"] = base
			if clean, _ := cmd.Flags().GetBool("remove-location"); clean {
				body["remove_location"] = true
			}
			if accepted, _ := cmd.Flags().GetStringArray("accept-location"); len(accepted) > 0 {
				body["accept_location"] = accepted
			}
			return artifactCLIRequest(cmd, "PUT", "/api/v1/pages/"+pagePathEscape(args[0])+"/artifact/client-release", body)
		}}
	approve.Flags().Int64("base-release", 0, "Release this one replaces (0 for the first)")
	preview := &cobra.Command{Use: "preview <slug>", Args: cobra.ExactArgs(1), Short: "Preview what clients would see without approving a release (owner, pages:write)", RunE: func(cmd *cobra.Command, args []string) error {
		body, err := clientChoice(cmd)
		if err != nil {
			return err
		}
		return artifactCLIRequest(cmd, "POST", "/api/v1/pages/"+pagePathEscape(args[0])+"/artifact/client-preview", body)
	}}
	preview.Flags().Int64("version", 0, "Saved version to preview, including an unshared draft")
	approve.Flags().Int64("version", 0, "Shared version you looked at")
	for _, cmd := range []*cobra.Command{preview, approve} {
		cmd.Flags().StringArray("show", nil, "Fields of a collection, as collection=field,field (repeatable)")
		cmd.Flags().StringSlice("form", nil, "Form that keeps answers for each person (repeatable)")
		cmd.Flags().StringArray("file", nil, "Attached file, by its path (repeatable)")
		_ = cmd.MarkFlagRequired("version")
	}
	approve.Flags().Bool("remove-location", false, "Replace pictures that can show where they were taken with clean copies in a new shared version")
	approve.Flags().StringArray("accept-location", nil, "File that clients get as it is although it may show where it was made, by its path (repeatable)")
	list := &cobra.Command{Use: "list <slug>", Args: cobra.ExactArgs(1), Short: "List clients, whether their links work and when they answered", RunE: func(cmd *cobra.Command, args []string) error {
		return artifactCLIRequest(cmd, "GET", "/api/v1/pages/"+pagePathEscape(args[0])+"/artifact/client-links", nil)
	}}
	add := &cobra.Command{Use: "add <slug> <email>...", Args: cobra.MinimumNArgs(2), Short: "Send a personal link to each address (owner)",
		Long: "The server mails each link. When it cannot, the link is in the output, once: only its hash is stored.",
		RunE: func(cmd *cobra.Command, args []string) error {
			name, _ := cmd.Flags().GetString("name")
			if name != "" && len(args) > 2 {
				return errors.New("--name fits one client; add the others separately")
			}
			people := make([]map[string]any, len(args)-1)
			for i, email := range args[1:] {
				people[i] = map[string]any{"email": email, "name": name}
			}
			body, err := clientLinkOptions(cmd)
			if err != nil {
				return err
			}
			body["clients"] = people
			return artifactCLIRequest(cmd, "POST", "/api/v1/pages/"+pagePathEscape(args[0])+"/artifact/client-links", body)
		}}
	add.Flags().String("name", "", "What the client is called in the App")
	renew := &cobra.Command{Use: "renew <slug> <client-id>", Args: cobra.ExactArgs(2), Short: "Send a new link to the same client; the one before stops working and answers stay (owner)", RunE: func(cmd *cobra.Command, args []string) error {
		body, err := clientLinkOptions(cmd)
		if err != nil {
			return err
		}
		return artifactCLIRequest(cmd, "POST", "/api/v1/pages/"+pagePathEscape(args[0])+"/artifact/client-links/"+pagePathEscape(args[1])+"/renew", body)
	}}
	for _, cmd := range []*cobra.Command{add, renew} {
		cmd.Flags().Int("expires-in-days", 30, "How long the link works, 1 to 365")
		cmd.Flags().Bool("no-email", false, "Do not mail the link, print it instead")
		cmd.Flags().String("code-file", "", "Also ask for the access code in this file")
	}
	renew.Flags().Bool("no-code", false, "Ask for no access code; a revoked client needs this or --code-file")
	renew.MarkFlagsMutuallyExclusive("code-file", "no-code")
	state := func(use, short string, closed bool) *cobra.Command {
		return &cobra.Command{Use: use + " <slug> <client-id>", Args: cobra.ExactArgs(2), Short: short, RunE: func(cmd *cobra.Command, args []string) error {
			return artifactCLIRequest(cmd, "PATCH", "/api/v1/pages/"+pagePathEscape(args[0])+"/artifact/client-links/"+pagePathEscape(args[1]), map[string]any{"answers_closed": closed})
		}}
	}
	revoke := &cobra.Command{Use: "revoke <slug> <client-id>", Args: cobra.ExactArgs(2), Short: "End the link and every sign-in of a client now; answers stay (owner, workspace owner or admin)", RunE: func(cmd *cobra.Command, args []string) error {
		return artifactCLIRequest(cmd, "DELETE", "/api/v1/pages/"+pagePathEscape(args[0])+"/artifact/client-links/"+pagePathEscape(args[1]), nil)
	}}
	erase := &cobra.Command{Use: "erase <slug> <client-id>", Args: cobra.ExactArgs(2), Short: "Delete a client with the link, answers and messages for good (owner, workspace owner or admin)", RunE: func(cmd *cobra.Command, args []string) error {
		if yes, _ := cmd.Flags().GetBool("yes"); !yes {
			return errors.New("this cannot be undone; repeat with --yes")
		}
		return artifactCLIRequest(cmd, "DELETE", "/api/v1/pages/"+pagePathEscape(args[0])+"/artifact/client-links/"+pagePathEscape(args[1])+"/data", nil)
	}}
	erase.Flags().Bool("yes", false, "Confirm that the answers and messages are deleted for good")
	messages := &cobra.Command{Use: "messages <slug> <client-id>", Args: cobra.ExactArgs(2), Short: "Read the messages with one client", RunE: func(cmd *cobra.Command, args []string) error {
		return artifactCLIRequest(cmd, "GET", "/api/v1/pages/"+pagePathEscape(args[0])+"/artifact/client-links/"+pagePathEscape(args[1])+"/messages", nil)
	}}
	message := &cobra.Command{Use: "message <slug> <client-id> <text>", Args: cobra.ExactArgs(3), Short: "Write to one client; other clients do not see it (owner or Edit)", RunE: func(cmd *cobra.Command, args []string) error {
		key, _ := cmd.Flags().GetString("key")
		return artifactCLIRequest(cmd, "POST", "/api/v1/pages/"+pagePathEscape(args[0])+"/artifact/client-links/"+pagePathEscape(args[1])+"/messages", map[string]any{"key": key, "body": args[2]})
	}}
	message.Flags().String("key", "", "16 to 64 letters, digits, _ or -; the same key and text are sent once (required)")
	_ = message.MarkFlagRequired("key")
	answers := &cobra.Command{Use: "answers <slug>", Args: cobra.ExactArgs(1), Short: "Read what clients and members sent last (owner or Edit)", RunE: func(cmd *cobra.Command, args []string) error {
		path := "/api/v1/pages/" + pagePathEscape(args[0]) + "/artifact/answers"
		if client, _ := cmd.Flags().GetString("client"); client != "" {
			path += "?client=" + pagePathEscape(client)
		}
		return artifactCLIRequest(cmd, "GET", path, nil)
	}}
	answers.Flags().String("client", "", "Only this client")
	own := &cobra.Command{Use: "own-answers <slug> <form>", Args: cobra.ExactArgs(2), Short: "Read your own draft and answers to a form", RunE: func(cmd *cobra.Command, args []string) error {
		return artifactCLIRequest(cmd, "GET", "/api/v1/pages/"+pagePathEscape(args[0])+"/artifact/answers/"+pagePathEscape(args[1]), nil)
	}}
	public := &cobra.Command{Use: "public <slug>", Args: cobra.ExactArgs(1), Short: "Read whether anyone with the link can open the App, its address and what they see (workspace flag artifact_public_links)",
		Long: "Only the owner of the App turns the link on, signed in to the web, in Share. The command line has no way to do it, because an agent may hold the token it uses.", RunE: func(cmd *cobra.Command, args []string) error {
			return artifactCLIRequest(cmd, "GET", "/api/v1/pages/"+pagePathEscape(args[0])+"/artifact/public-link", nil)
		}}
	publicOff := &cobra.Command{Use: "public-off <slug>", Args: cobra.ExactArgs(1), Short: "Stop the public link now and for good (owner, workspace owner or admin)", RunE: func(cmd *cobra.Command, args []string) error {
		return artifactCLIRequest(cmd, "DELETE", "/api/v1/pages/"+pagePathEscape(args[0])+"/artifact/public-link", nil)
	}}
	clients.AddCommand(release, preview, approve, public, publicOff, list, add, renew, state("close", "Stop a client from answering; the App stays open", true), state("reopen", "Let a client answer again", false), revoke, erase, messages, message, answers, own,
		clientOwnAnswersCommand("save-draft", "PUT", "Save a draft that only you see"), clientOwnAnswersCommand("send", "POST", "Send your own answers to a form"))
	return clients
}

// clientOwnAnswersCommand saves the caller's own answers to a form.
func clientOwnAnswersCommand(use, method, short string) *cobra.Command {
	cmd := &cobra.Command{Use: use + " <slug> <form>", Args: cobra.ExactArgs(2), Short: short, RunE: func(cmd *cobra.Command, args []string) error {
		file, _ := cmd.Flags().GetString("file")
		values, err := readArtifactFormValues(cmd, file)
		if err != nil {
			return err
		}
		version, _ := cmd.Flags().GetInt64("version")
		revision, _ := cmd.Flags().GetInt64("revision")
		body := map[string]any{"version": version, "revision": revision, "values": values}
		if method == "POST" {
			body["key"], _ = cmd.Flags().GetString("key")
		}
		return artifactCLIRequest(cmd, method, "/api/v1/pages/"+pagePathEscape(args[0])+"/artifact/answers/"+pagePathEscape(args[1]), body)
	}}
	cmd.Flags().String("file", "", "JSON object with the answers, - for standard input")
	cmd.Flags().Int64("version", 0, "Version of the App whose form you filled in")
	cmd.Flags().Int64("revision", 0, "Revision from own-answers (0 for the first save)")
	if method == "POST" {
		cmd.Flags().String("key", "", "16 to 64 letters, digits, _ or -; the same key and answers are sent once (required)")
		_ = cmd.MarkFlagRequired("key")
	}
	_ = cmd.MarkFlagRequired("file")
	_ = cmd.MarkFlagRequired("version")
	return cmd
}

func parseClientFields(shown []string) (map[string][]string, error) {
	out := map[string][]string{}
	for _, item := range shown {
		name, fields, ok := strings.Cut(item, "=")
		if !ok || name == "" || fields == "" {
			return nil, fmt.Errorf("--show %q: write collection=field,field", item)
		}
		out[name] = append(out[name], strings.Split(fields, ",")...)
	}
	return out, nil
}

// clientLinkOptions reads the shared flags. The code comes from a file, so it
// does not stay in the history of the shell.
func clientLinkOptions(cmd *cobra.Command) (map[string]any, error) {
	days, _ := cmd.Flags().GetInt("expires-in-days")
	quiet, _ := cmd.Flags().GetBool("no-email")
	body := map[string]any{"expires_in_days": days, "send_email": !quiet}
	if name, _ := cmd.Flags().GetString("code-file"); name != "" {
		raw, err := os.ReadFile(name)
		if err != nil {
			return nil, err
		}
		body["code"] = strings.TrimSpace(string(raw))
		if body["code"] == "" {
			return nil, fmt.Errorf("%s holds no access code", name)
		}
	}
	if none, err := cmd.Flags().GetBool("no-code"); err == nil && none {
		body["code"] = ""
	}
	return body, nil
}

func clientChoice(cmd *cobra.Command) (map[string]any, error) {
	version, _ := cmd.Flags().GetInt64("version")
	fields, _ := cmd.Flags().GetStringArray("show")
	forms, _ := cmd.Flags().GetStringSlice("form")
	files, _ := cmd.Flags().GetStringArray("file")
	collections, err := parseClientFields(fields)
	if err != nil {
		return nil, err
	}
	return map[string]any{"version": version, "collections": collections, "forms": append([]string{}, forms...), "files": append([]string{}, files...)}, nil
}
