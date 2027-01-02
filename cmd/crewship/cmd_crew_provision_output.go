package main

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
)

// Trigger exactly once. A watched build prints only its final snapshot in
// machine formats, so a script never mistakes acceptance for completion.
func startCrewBuild(cmd *cobra.Command, client *cli.Client, crewID, slug, action string) error {
	var resp *http.Response
	var err error
	switch action {
	case "provision":
		resp, err = client.Post("/api/v1/crews/"+crewID+"/provision", nil)
	case "rebuild":
		resp, err = client.Post("/api/v1/crews/"+crewID+"/rebuild", nil)
	default:
		return errors.New("unknown crew build action")
	}
	if err != nil {
		return err
	}
	if err := cli.CheckError(resp); err != nil {
		return err
	}

	f := newFormatter()
	noWatch, _ := cmd.Flags().GetBool("no-watch")
	if noWatch && !f.RoutesToHuman() {
		var ack struct {
			CrewID  string `json:"crew_id" yaml:"crew_id"`
			Status  string `json:"status" yaml:"status"`
			Message string `json:"message,omitempty" yaml:"message,omitempty"`
		}
		if err := cli.ReadJSON(resp, &ack); err != nil {
			return err
		}
		if ack.Status == "" {
			return errors.New("build response is missing its status")
		}
		ack.CrewID = crewID
		return f.Machine(ack)
	}
	resp.Body.Close()

	if noWatch {
		if f.Format == "quiet" {
			_, err := fmt.Fprintln(f.Writer, crewID)
			return err
		}
		if action == "rebuild" {
			cli.PrintSuccess(fmt.Sprintf("Rebuild started for crew %q; the previous image stays selected until the new build succeeds.", slug))
		} else {
			cli.PrintSuccess(fmt.Sprintf("Provisioning started for crew %q.", slug))
		}
		return nil
	}
	if f.RoutesToHuman() && f.Format != "quiet" {
		verb := "Building"
		if action == "rebuild" {
			verb = "Rebuilding"
		}
		fmt.Fprintf(f.Writer, "%s%s container image for %q…%s\n", cli.Bold, verb, slug, cli.Reset)
	}
	return watchProvision(cmd.Context(), client, crewID, slug)
}

func writeBuildResult(f *cli.Formatter, result provisionStatusResponse) error {
	if f.Format == "quiet" {
		if _, err := fmt.Fprintln(f.Writer, result.Status); err != nil {
			return err
		}
	} else if err := f.Machine(result); err != nil {
		return err
	}
	if result.Status == "failed" {
		return errors.New("provisioning failed")
	}
	return nil
}
