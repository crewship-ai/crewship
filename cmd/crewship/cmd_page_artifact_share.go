package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/spf13/cobra"
)

// artifactShareReview is what the server says sharing a private artifact opens.
type artifactShareReview struct {
	EndsPrivate   bool  `json:"ends_private" yaml:"ends_private"`
	Version       int64 `json:"version" yaml:"version"`
	LatestVersion int64 `json:"latest_version" yaml:"latest_version"`
	Subjects      []struct {
		SubjectType string `json:"subject_type" yaml:"subject_type"`
		Label       string `json:"label" yaml:"label"`
		Sees        string `json:"sees" yaml:"sees"`
		CanEdit     bool   `json:"can_edit" yaml:"can_edit"`
		CanComment  bool   `json:"can_comment" yaml:"can_comment"`
		ViaFolder   bool   `json:"via_folder" yaml:"via_folder"`
	} `json:"subjects" yaml:"subjects"`
	WithheldCrews   bool                `json:"withheld_crews" yaml:"withheld_crews"`
	WithheldCanEdit bool                `json:"withheld_can_edit" yaml:"withheld_can_edit"`
	Folder          string              `json:"folder" yaml:"folder"`
	FolderAgents    string              `json:"folder_agents" yaml:"folder_agents"`
	PublicLinks     []artifactShareLink `json:"public_links" yaml:"public_links"`
	ClientLinks     []artifactShareLink `json:"client_links" yaml:"client_links"`
	KeepPublicLinks bool                `json:"keep_public_links" yaml:"keep_public_links"`
	KeepClientLinks bool                `json:"keep_client_links" yaml:"keep_client_links"`
	ReviewToken     string              `json:"review_token" yaml:"review_token"`
	// workbook: its contents open to named people only, never through a crew.
	workbook bool
}

type artifactShareLink struct {
	Label     string `json:"label" yaml:"label"`
	ExpiresAt string `json:"expires_at" yaml:"expires_at"`
}

// opensNothing: nobody new gets in, by a person's name, a rule or a link.
func (r artifactShareReview) opensNothing() bool {
	return len(r.Subjects) == 0 && !r.WithheldCrews && (r.FolderAgents == "" || r.FolderAgents == "none") && !(r.KeepPublicLinks && len(r.PublicLinks) > 0) && !(r.KeepClientLinks && len(r.ClientLinks) > 0)
}

func (r artifactShareReview) String() string {
	what := "artifact"
	if r.workbook {
		what = "workbook"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "This %s is private. Sharing v%d ends that.\n", what, r.Version)
	if r.opensNothing() {
		b.WriteString("Nobody new can open it yet.\n")
	} else {
		b.WriteString("What sharing opens:\n")
	}
	for _, s := range r.Subjects {
		line := fmt.Sprintf("  %s %s", s.SubjectType, s.Label)
		switch {
		case s.CanEdit:
			line += ", can edit"
		case s.CanComment:
			line += ", can comment"
		}
		if s.Sees == "name" {
			line += ", sees only its name through this grant"
		}
		if s.Sees == "latest" && r.LatestVersion != r.Version {
			line += fmt.Sprintf(", sees the latest version (v%d)", r.LatestVersion)
		}
		if s.ViaFolder {
			line += ", through the folder"
		}
		b.WriteString(line + "\n")
	}
	if r.WithheldCrews {
		if r.workbook {
			b.WriteString("  one or more crews you cannot see. Their members see only its name.\n")
		} else {
			b.WriteString("  one or more crews you cannot see. Their members can open it")
			if r.WithheldCanEdit {
				b.WriteString(" and some can edit")
			}
			b.WriteString(", also people listed here with fewer rights.\n")
		}
	}
	// Whoever edits through a crew is not listed one by one, so it is said once for all.
	editors := r.WithheldCanEdit
	for _, s := range r.Subjects {
		editors = editors || s.SubjectType == "crew" && s.CanEdit
	}
	if editors && r.LatestVersion != r.Version {
		fmt.Fprintf(&b, "Editors may also see the latest version (v%d).\n", r.LatestVersion)
	}
	switch r.FolderAgents {
	case "read":
		b.WriteString("By the folder's rule, agents of its crew can read it.\n")
	case "propose":
		b.WriteString("By the folder's rule, agents of its crew can read it and propose changes.\n")
	}
	links := func(kind, flag string, found []artifactShareLink, keep bool) {
		if len(found) == 0 {
			return
		}
		switch {
		case keep:
			fmt.Fprintf(&b, "%s that work again:\n", kind)
		case r.workbook:
			fmt.Fprintf(&b, "%s from before are turned off for good:\n", kind)
		default:
			fmt.Fprintf(&b, "%s from before are turned off for good (%s keeps them):\n", kind, flag)
		}
		for _, l := range found {
			name := l.Label
			if name == "" {
				name = "anyone who has the address"
			}
			if l.ExpiresAt != "" {
				name += ", until " + l.ExpiresAt
			}
			b.WriteString("  " + name + "\n")
		}
	}
	links("Public links", "--keep-public-links", r.PublicLinks, r.KeepPublicLinks)
	links("Client links", "--keep-client-links", r.ClientLinks, r.KeepClientLinks)
	var none []string
	if r.KeepPublicLinks && len(r.PublicLinks) == 0 {
		none = append(none, "public")
	}
	if r.KeepClientLinks && len(r.ClientLinks) == 0 {
		none = append(none, "client")
	}
	if len(none) > 0 {
		fmt.Fprintf(&b, "There are no %s links to keep: making an artifact private turns its links off for good, so create new ones after sharing.\n", strings.Join(none, " or "))
	}
	return b.String()
}

func newPageArtifactShareCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "share <slug>", Args: cobra.ExactArgs(1), Short: "Choose the version that readers see",
		Long: `Pin a retained version as the shared version, the one readers see.

Readers can download the entire source of the shared version, including files
the app never opens. The command first lists all its files and asks, also when
the artifact is shared already. Code can contain data too. If the list is not
complete, the command shares nothing.

Sharing a private artifact ends its privacy, so the command also prints who can
open it then. --yes confirms exactly what was printed.

Making an artifact private revokes its public and client links, and sharing
again does not automatically reactivate them; create new ones after sharing. A
link in the printed list is turned off too, unless you keep it with
--keep-public-links or --keep-client-links; --yes alone never keeps it.

If the list changes before the share is done, nothing is shared and the command
fails. Run it again to read the new list.`,
		Example: "  crewship page artifact share quarterly-review --base-version 3 --version 2\n  crewship page artifact share quarterly-review --base-version 3 --version 2 --dry-run",
		RunE:    runPageArtifactShare}
	cmd.Flags().Int64("base-version", 0, "Exact latest version read before the operation")
	cmd.Flags().Int64("version", 0, "Retained version to share")
	cmd.Flags().Bool("dry-run", false, "Only show the files readers get and, when sharing ends the artifact's privacy, who can open it then")
	cmd.Flags().Bool("yes", false, "Confirm the printed lists without asking")
	cmd.Flags().Bool("keep-public-links", false, "Keep the public links in the printed list, if there are any")
	cmd.Flags().Bool("keep-client-links", false, "Keep the client links in the printed list, if there are any")
	return cmd
}

func runPageArtifactShare(cmd *cobra.Command, args []string) error {
	base, _ := cmd.Flags().GetInt64("base-version")
	version, _ := cmd.Flags().GetInt64("version")
	if base < 1 || version < 1 {
		return cli.WithExitCode(errors.New("--base-version and --version are required positive versions"), cli.ExitValidation)
	}
	path := "/api/v1/pages/" + pagePathEscape(args[0]) + "/artifact/share"
	plain := map[string]any{"base_version": base, "version": version}
	if os.Getenv("CREWSHIP_AGENT_TOKEN") != "" {
		// A run cannot share; the server says so.
		return artifactCLIRequest(cmd, "POST", path, plain)
	}
	ask := map[string]any{"base_version": base, "version": version, "dry_run": true}
	keep := map[string]any{}
	for _, kind := range []string{"public", "client"} {
		if on, _ := cmd.Flags().GetBool("keep-" + kind + "-links"); on {
			ask["keep_"+kind+"_links"], keep["keep_"+kind+"_links"] = true, true
		}
	}
	client, err := pageClient()
	if err != nil {
		return err
	}
	resp, err := client.Post(path, ask)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if err = pageCheckError(resp); err != nil {
		return err
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 9<<20))
	if err != nil {
		return err
	}
	var review artifactShareReview
	if err = json.Unmarshal(raw, &review); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	source, err := readArtifactShareSource(client, args[0], version)
	if err != nil {
		return fmt.Errorf("nothing was shared; the files of v%d could not be listed: %w", version, err)
	}
	printed := source.String()
	if review.EndsPrivate {
		printed += review.String()
	}
	// --yes confirms what was printed, so a list that was not printed is not confirmed.
	if _, err = fmt.Fprint(cmd.ErrOrStderr(), printed); err != nil {
		return fmt.Errorf("nothing was shared; the list could not be printed: %w", err)
	}
	if dry, _ := cmd.Flags().GetBool("dry-run"); dry {
		return pageEmitMachine(resolvedFormatter(cmd), raw, "{}")
	}
	if yes, _ := cmd.Flags().GetBool("yes"); !yes && !confirmInteractive("Share it?") {
		return errors.New("nothing was shared; confirm the list, or pass --yes")
	}
	if !review.EndsPrivate {
		return artifactCLIRequest(cmd, "POST", path, plain)
	}
	confirm := map[string]any{"base_version": base, "version": version, "confirm": true, "review_token": review.ReviewToken}
	for name, on := range keep {
		confirm[name] = on
	}
	return artifactCLIRequest(cmd, "POST", path, confirm)
}
