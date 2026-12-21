package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
)

// maxDeliverBytes matches the sidecar's and the server's upload limit.
const maxDeliverBytes = 10 << 20

// newDeliverCommand hands a file to a linked crew from inside an agent run.
// It goes through the local sidecar, which adds this crew's identity; the
// server checks that the link allows delivery ("Deliver files") and stores
// the file in the other crew's shared/incoming/<this crew's slug>/ folder.
func newDeliverCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "deliver <file>",
		Short: "Deliver a file to a linked crew (agent runs only)",
		Long: "Delivers a file to a crew linked to yours, when the link allows Deliver files. " +
			"The other crew finds it in /crew/shared/incoming/<your crew slug>/. " +
			"Runs inside an agent run through the local sidecar; no human profile.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			crew, _ := cmd.Flags().GetString("crew")
			crew = strings.TrimSpace(crew)
			if crew == "" || len(crew) > 128 || strings.ContainsAny(crew, " \t\r\n/\\?#%\x00") {
				return cli.WithExitCode(errors.New("--crew must be the linked crew's slug (see GET http://127.0.0.1:9119/connections)"), cli.ExitValidation)
			}
			endpoint, _ := cmd.Flags().GetString("sidecar")
			if err := validateAgentSidecarOrigin(endpoint); err != nil {
				return cli.WithExitCode(err, cli.ExitValidation)
			}
			src := args[0]
			info, err := os.Stat(src)
			if err != nil {
				return cli.WithExitCode(fmt.Errorf("cannot read %s: %w", src, err), cli.ExitValidation)
			}
			if !info.Mode().IsRegular() {
				return cli.WithExitCode(fmt.Errorf("%s is not a regular file", src), cli.ExitValidation)
			}
			if info.Size() > maxDeliverBytes {
				return cli.WithExitCode(fmt.Errorf("%s is %d bytes; the limit is 10 MB", src, info.Size()), cli.ExitValidation)
			}
			dest, _ := cmd.Flags().GetString("as")
			if dest == "" {
				dest = filepath.Base(src)
			}
			f, err := os.Open(src)
			if err != nil {
				return err
			}
			defer f.Close()

			var body bytes.Buffer
			mw := multipart.NewWriter(&body)
			if err := mw.WriteField("path", dest); err != nil {
				return err
			}
			fw, err := mw.CreateFormFile("file", filepath.Base(src))
			if err != nil {
				return err
			}
			if _, err := io.Copy(fw, io.LimitReader(f, maxDeliverBytes+1)); err != nil {
				return err
			}
			if err := mw.Close(); err != nil {
				return err
			}

			req, err := http.NewRequestWithContext(cmd.Context(), http.MethodPost, endpoint+"/connections/"+url.PathEscape(crew)+"/files", &body)
			if err != nil {
				return err
			}
			req.Header.Set("Content-Type", mw.FormDataContentType())
			client := &http.Client{Timeout: 60 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
			resp, err := client.Do(req)
			if err != nil {
				return fmt.Errorf("cannot reach the local sidecar: %w", err)
			}
			defer resp.Body.Close()
			reply, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
			var result map[string]any
			_ = json.Unmarshal(reply, &result)
			if resp.StatusCode < 200 || resp.StatusCode > 299 {
				msg := strings.TrimSpace(string(reply))
				if s, ok := result["error"].(string); ok && s != "" {
					msg = s
				}
				code := cli.ExitValidation
				if resp.StatusCode == http.StatusForbidden {
					code = cli.ExitAuth
				}
				return cli.WithExitCode(fmt.Errorf("delivery to %s refused (%d): %s", crew, resp.StatusCode, msg), code)
			}
			if result == nil {
				result = map[string]any{"status": "delivered"}
			}
			result["crew"] = crew
			return resolvedFormatter(cmd).Machine(result)
		},
	}
	cmd.Flags().String("crew", "", "Slug of the linked crew to deliver to (required)")
	cmd.Flags().String("as", "", "Name or relative path in the other crew's incoming folder (default: the file's name)")
	cmd.Flags().String("sidecar", "http://127.0.0.1:9119", "Local sidecar HTTP origin (loopback only)")
	return cmd
}

func init() { rootCmd.AddCommand(newDeliverCommand()) }
