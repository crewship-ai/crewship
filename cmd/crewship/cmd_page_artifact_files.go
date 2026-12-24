package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
)

// artifactFilesAddWait is longer than the server's own limit for one import
// (100 seconds), so that its answer arrives.
const artifactFilesAddWait = 130 * time.Second

// Files attached to an artifact version are copied by the server from a crew;
// this command sends paths. In an agent run the paths are the container's own; a
// person names a crew and paths inside it. Only --upload sends bytes.
func newArtifactFilesCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "files", Short: "Attach photos, PDFs and other crew files to artifact versions"}

	add := &cobra.Command{Use: "add <slug> <source>...", Short: "Copy crew files into a new artifact version", Args: cobra.MinimumNArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		body, err := artifactFilesBody(cmd)
		if err != nil {
			return err
		}
		to, _ := cmd.Flags().GetString("to")
		crew, _ := cmd.Flags().GetString("crew")
		agent := os.Getenv("CREWSHIP_AGENT_TOKEN") != ""
		if upload, _ := cmd.Flags().GetBool("upload"); upload {
			if agent || crew != "" {
				return cli.WithExitCode(errors.New("--upload sends your own files: it takes no --crew and is not available in an agent run"), cli.ExitValidation)
			}
			return artifactFilesUpload(cmd, args[0], args[1:], body)
		}
		if as, _ := cmd.Flags().GetString("as"); as != "" {
			return cli.WithExitCode(errors.New("--as works only with --upload"), cli.ExitValidation)
		}
		if agent == (crew != "") {
			return cli.WithExitCode(errors.New("a person passes --crew, or --upload for files on this computer; an agent run passes neither"), cli.ExitValidation)
		}
		if !agent {
			client, err := pageClient()
			if err != nil {
				return err
			}
			if crew, err = resolveCrewID(client, crew); err != nil {
				return err
			}
		}
		files := make([]map[string]any, 0, len(args)-1)
		for _, source := range args[1:] {
			file := map[string]any{"path": artifactFileTarget(to, source)}
			if agent {
				local, err := filepath.Abs(source)
				if err != nil {
					return cli.WithExitCode(err, cli.ExitValidation)
				}
				// The digest makes the server refuse a file that changes
				// between this check and its copy.
				digest, err := artifactLocalDigest(local)
				if err != nil {
					return cli.WithExitCode(err, cli.ExitValidation)
				}
				file["source"], file["sha256"] = local, digest
			} else {
				file["source"] = map[string]any{"crew_id": crew, "path": source}
			}
			files = append(files, file)
		}
		body["add"] = files
		if !agent {
			return projectCLIRequest(cmd, "POST", artifactFilesPath(args[0]), body, artifactFilesAddWait)
		}
		return artifactCLIRequest(cmd, "POST", artifactFilesPath(args[0]), body)
	}}
	add.Long = `Copy files from a crew into a new version of an artifact. The version keeps
its own copy: changing or deleting the source later does not affect it.

In an agent run, sources are container paths under /output/<your agent>/ or
/crew/shared/. A person passes --crew and paths inside that crew: shared/...
for the shared folder, or <crew-id>/<agent>/... for an agent's output. With
--upload a person uploads files from this computer instead; --as gives one file
its path in the artifact, so it can take the place of another. Of an uploaded
picture the server keeps a copy without the place where it was taken. Limits:
32 MiB per file, 64 MiB per call, 256 files and 256 MiB per version.`
	add.Example = `  crewship page artifact files add trip --base-version 3 --to photos /crew/shared/trip/*.jpg
  crewship page artifact files add trip --base-version 3 --crew travel --to docs shared/plan.pdf
  crewship page artifact files add garden --base-version 3 --upload --as docs/offer.pdf ./price-offer.pdf`
	add.Flags().String("to", "", "Folder inside the artifact, for example photos")
	add.Flags().String("crew", "", "Source crew slug or ID (required for a person without --upload)")
	add.Flags().Bool("upload", false, "Upload files from this computer instead of copying them from a crew")
	add.Flags().String("as", "", "Path in the artifact for one --upload file, for example docs/offer.pdf")

	remove := &cobra.Command{Use: "remove <slug> <path>...", Short: "Remove attached files in a new artifact version", Args: cobra.MinimumNArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		body, err := artifactFilesBody(cmd)
		if err != nil {
			return err
		}
		body["remove"] = args[1:]
		return artifactCLIRequest(cmd, "POST", artifactFilesPath(args[0]), body)
	}}
	remove.Long = "Remove attached files in a new version. Earlier versions keep them, so this does not free storage."
	remove.Example = "  crewship page artifact files remove trip --base-version 4 photos/old.jpg"
	for _, c := range []*cobra.Command{add, remove} {
		c.Flags().Int64("base-version", 0, "Exact latest version read before the change")
		c.Flags().String("message", "", "Version message")
	}

	list := &cobra.Command{Use: "list <slug>", Short: "List the files attached to an artifact version", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		endpoint := artifactFilesPath(args[0])
		var params []string
		for _, name := range []string{"version", "since"} {
			n, _ := cmd.Flags().GetInt64(name)
			if n < 0 {
				return cli.WithExitCode(fmt.Errorf("--%s must be nonnegative", name), cli.ExitValidation)
			}
			if n > 0 {
				params = append(params, name+"="+strconv.FormatInt(n, 10))
			}
		}
		if len(params) > 0 {
			endpoint += "?" + strings.Join(params, "&")
		}
		return artifactCLIRequest(cmd, "GET", endpoint, nil)
	}}
	list.Example = "  crewship page artifact files list trip --version 4 --since 2"
	list.Flags().Int64("version", 0, "Exact version; 0 reads the latest one you may read")
	list.Flags().Int64("since", 0, "Also report changes since this older version (owner and admins)")

	status := &cobra.Command{Use: "status <slug> <local-file>...", Short: "Compare local files with the latest attached files", Args: cobra.MinimumNArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		to, _ := cmd.Flags().GetString("to")
		raw, err := artifactFilesRead(cmd, artifactFilesPath(args[0]))
		if err != nil {
			return err
		}
		var view struct {
			Version int64 `json:"version" yaml:"version"`
			Files   []struct {
				Path   string `json:"path" yaml:"path"`
				SHA256 string `json:"sha256" yaml:"sha256"`
			} `json:"files" yaml:"files"`
		}
		if json.Unmarshal(raw, &view) != nil || view.Version < 1 {
			return errors.New("invalid artifact files response")
		}
		attached := map[string]string{}
		for _, f := range view.Files {
			attached[f.Path] = f.SHA256
		}
		out := map[string]any{"version": view.Version}
		groups := map[string][]string{"new": {}, "changed": {}, "same": {}}
		for _, local := range args[1:] {
			digest, err := artifactLocalDigest(local)
			if err != nil {
				return cli.WithExitCode(err, cli.ExitValidation)
			}
			state := "new"
			if have, ok := attached[artifactFileTarget(to, local)]; ok {
				state = "changed"
				if have == digest {
					state = "same"
				}
			}
			groups[state] = append(groups[state], local)
		}
		for state, files := range groups {
			out[state] = files
		}
		result, err := json.Marshal(out)
		if err != nil {
			return err
		}
		return pageEmitMachine(resolvedFormatter(cmd), result, "{}")
	}}
	status.Example = "  crewship page artifact files status trip --to photos /crew/shared/trip/*.jpg"
	status.Flags().String("to", "", "Folder inside the artifact the files belong to")

	cmd.AddCommand(add, remove, list, newArtifactFilesGetCommand(), newArtifactFilesDrawingCommand(), status)
	return cmd
}

func newArtifactFilesGetCommand() *cobra.Command {
	get := &cobra.Command{Use: "get <slug> <path>", Short: "Save one attached file locally", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		if os.Getenv("CREWSHIP_AGENT_TOKEN") != "" {
			return cli.WithExitCode(errors.New("files get is not available in an agent run"), cli.ExitValidation)
		}
		out, _ := cmd.Flags().GetString("out")
		if out == "" || out == "-" {
			return cli.WithExitCode(errors.New("--out must name a local file"), cli.ExitValidation)
		}
		version, _ := cmd.Flags().GetInt64("version")
		endpoint := artifactFilesPath(args[0])
		query := ""
		if version > 0 {
			query = "?version=" + strconv.FormatInt(version, 10)
		}
		raw, err := artifactFilesRead(cmd, endpoint+query)
		if err != nil {
			return err
		}
		var view struct {
			Version int64 `json:"version" yaml:"version"`
			Files   []struct {
				Path   string `json:"path" yaml:"path"`
				SHA256 string `json:"sha256" yaml:"sha256"`
				Size   int64  `json:"size" yaml:"size"`
			} `json:"files" yaml:"files"`
		}
		if json.Unmarshal(raw, &view) != nil || view.Version < 1 {
			return errors.New("invalid artifact files response")
		}
		for _, f := range view.Files {
			if f.Path != args[1] {
				continue
			}
			client, err := pageClient()
			if err != nil {
				return err
			}
			response, err := client.WithContext(cmd.Context()).Get(endpoint + "/" + f.SHA256 + "?version=" + strconv.FormatInt(view.Version, 10))
			if err != nil {
				return err
			}
			defer response.Body.Close()
			if err = pageCheckError(response); err != nil {
				return err
			}
			if err = saveArtifactFile(out, response.Body, f.SHA256, f.Size); err != nil {
				return err
			}
			receipt, err := json.Marshal(map[string]any{"path": f.Path, "version": view.Version, "sha256": f.SHA256, "size": f.Size, "out": out})
			if err != nil {
				return err
			}
			return pageEmitMachine(resolvedFormatter(cmd), receipt, "{}")
		}
		return fmt.Errorf("version %d has no attached file %q", view.Version, args[1])
	}}
	get.Example = "  crewship page artifact files get trip photos/a.jpg --out a.jpg"
	get.Flags().Int64("version", 0, "Exact version; 0 reads the latest one you may read")
	get.Flags().String("out", "", "Local output path (required)")
	return get
}

func newArtifactFilesDrawingCommand() *cobra.Command {
	drawing := &cobra.Command{Use: "drawing <slug> <path>", Short: "Show or save the PDF made of an attached DXF drawing", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		out, _ := cmd.Flags().GetString("out")
		if out != "" && os.Getenv("CREWSHIP_AGENT_TOKEN") != "" {
			return cli.WithExitCode(errors.New("--out is not available in an agent run"), cli.ExitValidation)
		}
		version, _ := cmd.Flags().GetInt64("version")
		if version < 0 {
			return cli.WithExitCode(errors.New("--version must be nonnegative"), cli.ExitValidation)
		}
		query := url.Values{"path": {args[1]}}
		if version > 0 {
			query.Set("version", strconv.FormatInt(version, 10))
		}
		endpoint := "/api/v1/pages/" + pagePathEscape(args[0]) + "/artifact/drawing"
		if out == "" {
			return artifactCLIRequest(cmd, "GET", endpoint+"?"+query.Encode(), nil)
		}
		raw, err := artifactFilesRead(cmd, endpoint+"?"+query.Encode())
		if err != nil {
			return err
		}
		var view struct {
			Version int64  `json:"version" yaml:"version"`
			State   string `json:"state" yaml:"state"`
			Reason  string `json:"reason" yaml:"reason"`
			PDF     struct {
				SHA256 string `json:"sha256" yaml:"sha256"`
				Size   int64  `json:"size" yaml:"size"`
			} `json:"pdf" yaml:"pdf"`
		}
		if json.Unmarshal(raw, &view) != nil || view.Version < 1 {
			return errors.New("invalid artifact drawing response")
		}
		if view.State != "ready" {
			if view.State == "pending" {
				return errors.New("the PDF is being made; try again in a moment")
			}
			return fmt.Errorf("there is no PDF of this drawing: %s", strings.TrimSpace(view.State+" "+view.Reason))
		}
		query.Set("version", strconv.FormatInt(view.Version, 10))
		query.Set("pdf", view.PDF.SHA256)
		client, err := pageClient()
		if err != nil {
			return err
		}
		response, err := client.WithContext(cmd.Context()).Get(endpoint + "?" + query.Encode())
		if err != nil {
			return err
		}
		defer response.Body.Close()
		if err = pageCheckError(response); err != nil {
			return err
		}
		if err = saveArtifactFile(out, response.Body, view.PDF.SHA256, view.PDF.Size); err != nil {
			return err
		}
		receipt, err := json.Marshal(map[string]any{"path": args[1], "version": view.Version, "sha256": view.PDF.SHA256, "size": view.PDF.Size, "out": out})
		if err != nil {
			return err
		}
		return pageEmitMachine(resolvedFormatter(cmd), receipt, "{}")
	}}
	drawing.Long = `Show how far the PDF of an attached DXF drawing is, and what the drawing has
that the PDF does not show. The first request asks the server to make it. With
--out the finished PDF is saved locally.`
	drawing.Example = "  crewship page artifact files drawing garden drawings/plan.dxf --out plan.pdf"
	drawing.Flags().Int64("version", 0, "Exact version; 0 reads the latest one you may read")
	drawing.Flags().String("out", "", "Save the PDF to this local file")
	return drawing
}

// saveArtifactFile replaces out only with complete, verified bytes.
func saveArtifactFile(out string, body io.Reader, digest string, size int64) error {
	tmp, err := os.CreateTemp(filepath.Dir(out), ".crewship-file-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, hash), io.LimitReader(body, size+1))
	if err = errors.Join(err, tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	if n != size || hex.EncodeToString(hash.Sum(nil)) != digest {
		return errors.New("the download is incomplete or damaged; nothing was saved")
	}
	return os.Rename(tmp.Name(), out)
}

func artifactFilesPath(slug string) string {
	return "/api/v1/pages/" + pagePathEscape(slug) + "/artifact/files"
}

func artifactFileTarget(to, source string) string {
	return path.Join(strings.Trim(to, "/"), path.Base(filepath.ToSlash(source)))
}

func artifactFilesBody(cmd *cobra.Command) (map[string]any, error) {
	base, _ := cmd.Flags().GetInt64("base-version")
	if base < 1 {
		return nil, cli.WithExitCode(errors.New("--base-version must be the exact positive latest version"), cli.ExitValidation)
	}
	body := map[string]any{"base_version": base}
	if message, _ := cmd.Flags().GetString("message"); message != "" {
		body["message"] = message
	}
	return body, nil
}

// artifactFilesUpload sends local files as one form: the change first, then the
// files in its order. The form is made while it is sent.
func artifactFilesUpload(cmd *cobra.Command, slug string, sources []string, body map[string]any) error {
	to, _ := cmd.Flags().GetString("to")
	as, _ := cmd.Flags().GetString("as")
	if as != "" && (len(sources) != 1 || to != "") {
		return cli.WithExitCode(errors.New("--as names one file and does not go with --to"), cli.ExitValidation)
	}
	add := make([]map[string]any, 0, len(sources))
	for _, source := range sources {
		// Also refuses a folder before anything is sent.
		if _, err := artifactLocalDigest(source); err != nil {
			return cli.WithExitCode(err, cli.ExitValidation)
		}
		target := as
		if target == "" {
			target = artifactFileTarget(to, source)
		}
		add = append(add, map[string]any{"path": target})
	}
	body["add"] = add
	change, err := json.Marshal(body)
	if err != nil {
		return err
	}
	client, err := pageClient()
	if err != nil {
		return err
	}
	reader, writer := io.Pipe()
	defer reader.Close()
	form := multipart.NewWriter(writer)
	go func() { writer.CloseWithError(writeArtifactFilesForm(form, change, sources)) }()
	response, err := postMultipart(cmd.Context(), client, artifactFilesPath(slug), form.FormDataContentType(), reader)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if err = pageCheckError(response); err != nil {
		return err
	}
	receipt, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return err
	}
	return pageEmitMachine(resolvedFormatter(cmd), receipt, "{}")
}

func writeArtifactFilesForm(form *multipart.Writer, change []byte, sources []string) error {
	if err := form.WriteField("change", string(change)); err != nil {
		return err
	}
	for _, source := range sources {
		part, err := form.CreateFormFile("file", filepath.Base(source))
		if err != nil {
			return err
		}
		file, err := os.Open(source)
		if err != nil {
			return err
		}
		_, err = io.Copy(part, file)
		_ = file.Close()
		if err != nil {
			return err
		}
	}
	return form.Close()
}

func artifactLocalDigest(name string) (string, error) {
	info, err := os.Stat(name)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a file; pass files, for example folder/*.jpg", name)
	}
	f, err := os.Open(name)
	if err != nil {
		return "", err
	}
	defer f.Close()
	hash := sha256.New()
	if _, err = io.Copy(hash, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func artifactFilesRead(cmd *cobra.Command, endpoint string) (out []byte, err error) {
	if os.Getenv("CREWSHIP_AGENT_TOKEN") != "" {
		err = artifactCLIRequestWithResultTransport(cmd, "GET", endpoint, nil, nil, func(raw []byte) error {
			out = raw
			return nil
		})
		return out, err
	}
	client, err := pageClient()
	if err != nil {
		return nil, err
	}
	response, err := client.WithContext(cmd.Context()).Get(endpoint)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if err = pageCheckError(response); err != nil {
		return nil, err
	}
	return io.ReadAll(io.LimitReader(response.Body, 9<<20))
}
