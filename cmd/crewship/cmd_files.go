package main

// crewship files: one command for every crew file place, speaking the same
// routes as the web explorer (docs/specs/crew-files.md). An address names the
// place and the path inside it:
//
//   agent:<agent>/<path>            the agent's home (/output/<agent>)
//   crew:<crew>/shared/<path>       the crew's shared folder (/crew/shared)
//   chat:<agent>/<chat-id>/<path>   one chat's attachments (read and copy out)
//   run:<agent>/<run-id>/<path>     one run's records (read and copy out)
//
// `crew files` and `agent files` stay as they were; this command adds the
// moves, copies, trash and activity the explorer offers.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/spf13/cobra"
)

// fileAddr is a parsed address: the crew it belongs to and the path as the
// content routes take it (`<crewId>/…` or `shared/…`).
type fileAddr struct {
	raw     string
	crewID  string
	content string
}

// filesAddress is the parsed, unresolved form: which place, whose, and the rest.
type filesAddress struct {
	kind  string // agent, crew, chat, run
	owner string // agent or crew slug/id
	sub   string // chat id or run id (chat, run)
	rest  string // path inside the place
}

func parseFilesAddress(s string) (filesAddress, error) {
	kind, body, ok := strings.Cut(s, ":")
	if !ok || body == "" {
		return filesAddress{}, fmt.Errorf("%q is not a file address: use agent:<agent>/<path>, crew:<crew>/shared/<path>, chat:<agent>/<chat-id>/<path> or run:<agent>/<run-id>/<path>", s)
	}
	parts := strings.SplitN(strings.Trim(body, "/"), "/", 3)
	a := filesAddress{kind: kind, owner: parts[0]}
	clean := func(p string) (string, error) {
		if p == "" {
			return "", nil
		}
		c := path.Clean("/" + p)[1:]
		for _, seg := range strings.Split(p, "/") {
			if seg == ".." {
				return "", fmt.Errorf("%q: a path may not climb out of its place", s)
			}
		}
		return c, nil
	}
	var err error
	switch kind {
	case "agent":
		a.rest, err = clean(strings.Join(parts[1:], "/"))
	case "crew":
		if len(parts) < 2 || parts[1] != "shared" {
			return filesAddress{}, fmt.Errorf("%q: a crew address is crew:<crew>/shared/<path>", s)
		}
		a.rest, err = clean(strings.Join(parts[2:], "/"))
	case "chat", "run":
		if len(parts) < 2 || parts[1] == "" {
			return filesAddress{}, fmt.Errorf("%q: use %s:<agent>/<%s-id>/<path>", s, kind, kind)
		}
		a.sub = parts[1]
		if len(parts) == 3 {
			a.rest, err = clean(parts[2])
		}
	default:
		return filesAddress{}, fmt.Errorf("%q: unknown place %q (agent, crew, chat or run)", s, kind)
	}
	if err != nil {
		return filesAddress{}, err
	}
	if a.owner == "" {
		return filesAddress{}, fmt.Errorf("%q names no agent or crew", s)
	}
	return a, nil
}

// contentPath joins the place and the path the way the content routes take them.
func (a filesAddress) contentPath(crewID, agentSlug string) string {
	var base string
	switch a.kind {
	case "crew":
		base = "shared"
	case "agent":
		base = crewID + "/" + agentSlug
	case "chat":
		base = crewID + "/" + agentSlug + "/attachments/" + a.sub
	case "run":
		base = crewID + "/" + agentSlug + "/runs/" + a.sub
	}
	if a.rest == "" {
		return base
	}
	return base + "/" + a.rest
}

// listSubdir is the content path as the crew listing's `subdir`: relative to
// the crew's output root, or `shared/…`.
func listSubdir(crewID, content string) string {
	if strings.HasPrefix(content, crewID+"/") {
		return strings.TrimPrefix(content, crewID+"/")
	}
	if content == crewID {
		return ""
	}
	return content
}

type filesResolver struct {
	client *cli.Client
	agents map[string][2]string // ref → crew id, slug
	crews  map[string]string
}

func (r *filesResolver) resolve(raw string) (fileAddr, error) {
	a, err := parseFilesAddress(raw)
	if err != nil {
		return fileAddr{}, err
	}
	if a.kind == "crew" {
		id, ok := r.crews[a.owner]
		if !ok {
			if id, err = resolveCrewID(r.client, a.owner); err != nil {
				return fileAddr{}, err
			}
			r.crews[a.owner] = id
		}
		return fileAddr{raw: raw, crewID: id, content: a.contentPath(id, "")}, nil
	}
	ag, ok := r.agents[a.owner]
	if !ok {
		id, err := resolveAgentID(r.client, a.owner)
		if err != nil {
			return fileAddr{}, err
		}
		var body struct {
			CrewID *string `json:"crew_id" yaml:"crew_id"`
			Slug   string  `json:"slug" yaml:"slug"`
		}
		if err := getJSON(r.client, "/api/v1/agents/"+url.PathEscape(id), &body); err != nil {
			return fileAddr{}, err
		}
		if body.CrewID == nil || *body.CrewID == "" {
			return fileAddr{}, fmt.Errorf("agent %q is not in a crew, so it has no crew files", a.owner)
		}
		ag = [2]string{*body.CrewID, body.Slug}
		r.agents[a.owner] = ag
	}
	return fileAddr{raw: raw, crewID: ag[0], content: a.contentPath(ag[0], ag[1])}, nil
}

func newFilesResolver() (*filesResolver, error) {
	client, err := requireAuthAndWorkspace()
	if err != nil {
		return nil, err
	}
	return &filesResolver{client: client, agents: map[string][2]string{}, crews: map[string]string{}}, nil
}

func filesBase(crewID string) string { return "/api/v1/crews/" + url.PathEscape(crewID) + "/files" }

// filesIdempotencyKey is one key per command run: a retry by the shell after a
// lost answer would be a new run, and a new key, on purpose.
func filesIdempotencyKey() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// filesDo sends one request with optional headers and returns the response
// after the error check.
func filesDo(ctx context.Context, client *cli.Client, method, p string, body io.Reader, headers map[string]string) (*http.Response, error) {
	req, err := client.NewRequest(ctx, method, p, body)
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	if err := cli.CheckError(resp); err != nil {
		resp.Body.Close()
		return nil, err
	}
	return resp, nil
}

func filesPostJSON(ctx context.Context, client *cli.Client, p string, payload any, headers map[string]string) (map[string]any, error) {
	b, _ := json.Marshal(payload)
	h := map[string]string{"Content-Type": "application/json", "Idempotency-Key": filesIdempotencyKey()}
	for k, v := range headers {
		h[k] = v
	}
	resp, err := filesDo(ctx, client, http.MethodPost, p, bytes.NewReader(b), h)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return out, nil
}

func filesOutput(cmd *cobra.Command, body any, human func() error) error {
	if jq, _ := cmd.Flags().GetString("filter"); jq != "" {
		return emitJSONFiltered(cmd, body)
	}
	f := newFormatter()
	switch f.Format {
	case "json":
		return f.JSON(body)
	case "yaml":
		return f.YAML(body)
	}
	return human()
}

var filesCmd = &cobra.Command{
	Use:   "files",
	Short: "Work with crew files: list, copy, move, trash and restore across places",
	Long: `Every crew file lives in a place, and the place decides who sees it.
An address names the place and the path inside it:

  agent:<agent>/<path>            the agent's home (/output/<agent>)
  crew:<crew>/shared/<path>       the crew's shared folder (/crew/shared)
  chat:<agent>/<chat-id>/<path>   one chat's attachments (read, copy out)
  run:<agent>/<run-id>/<path>     one run's records (read, copy out)

The server decides every action with the same rules as the web explorer:
what you may read, change, move or share is your role in the crew, or a
grant on that item.

Examples:
  crewship files ls agent:alex/
  crewship files put ./brief.pdf crew:ops/shared/briefs/
  crewship files cp run:alex/r_123/report.md agent:alex/
  crewship files mv agent:alex/draft.md crew:ops/shared/final.md
  crewship files rm agent:alex/old.csv          # to the trash
  crewship files trash ls crew:ops
  crewship files restore crew:ops <trash-id>
  crewship files log crew:ops/shared/`,
}

var filesLsCmd = &cobra.Command{
	Use:     "ls <address>",
	Aliases: []string{"list"},
	Short:   "List a folder with what you may do on each item",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		recursive, _ := cmd.Flags().GetBool("recursive")
		return filesList(cmd, args[0], recursive, false)
	},
}

var filesTreeCmd = &cobra.Command{
	Use:   "tree <address>",
	Short: "Show a folder and everything below it",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return filesList(cmd, args[0], true, true)
	},
}

func filesList(cmd *cobra.Command, raw string, recursive, tree bool) error {
	r, err := newFilesResolver()
	if err != nil {
		return err
	}
	a, err := r.resolve(raw)
	if err != nil {
		return err
	}
	q := url.Values{}
	if sub := listSubdir(a.crewID, a.content); sub != "" {
		q.Set("subdir", sub)
	}
	if recursive {
		q.Set("recursive", "true")
	}
	p := filesBase(a.crewID)
	if enc := q.Encode(); enc != "" {
		p += "?" + enc
	}
	var body any
	if err := getJSON(r.client, p, &body); err != nil {
		return err
	}
	return filesOutput(cmd, body, func() error {
		items := extractFileList(body)
		if len(items) == 0 {
			fmt.Printf("%sNothing here.%s\n", cli.Dim, cli.Reset)
			return nil
		}
		sort.Slice(items, func(i, j int) bool { return fmt.Sprint(items[i]["path"]) < fmt.Sprint(items[j]["path"]) })
		root := storageKeyOf(a.crewID, a.content)
		if !tree {
			fmt.Printf("%s%-44s  %10s  %s%s\n", cli.Bold, "NAME", "SIZE", "YOU MAY", cli.Reset)
		}
		for _, it := range items {
			name, _ := it["name"].(string)
			key, _ := it["path"].(string)
			isDir, _ := it["is_dir"].(bool)
			size, _ := it["size"].(float64)
			acts := joinActions(it["actions"])
			if tree {
				rel := strings.TrimPrefix(strings.TrimPrefix(key, root), "/")
				depth := strings.Count(rel, "/")
				suffix := ""
				if isDir {
					suffix = "/"
				}
				fmt.Printf("%s%s%s\n", strings.Repeat("  ", depth), name, suffix)
				continue
			}
			if recursive {
				name = strings.TrimPrefix(strings.TrimPrefix(key, root), "/")
			}
			sz := fmt.Sprintf("%d", int64(size))
			if isDir {
				name += "/"
				sz = "-"
			}
			fmt.Printf("%-44s  %10s  %s\n", truncateString(name, 44), sz, acts)
		}
		return nil
	})
}

// storageKeyOf turns a content path back into the storage key the listing uses.
func storageKeyOf(crewID, content string) string {
	if content == "shared" || strings.HasPrefix(content, "shared/") {
		return "crews/" + crewID + "/" + content
	}
	return content
}

func joinActions(v any) string {
	list, _ := v.([]any)
	out := make([]string, 0, len(list))
	for _, a := range list {
		if s, ok := a.(string); ok {
			out = append(out, s)
		}
	}
	return strings.Join(out, ",")
}

var filesGetCmd = &cobra.Command{
	Use:   "get <address> [local-path]",
	Short: "Download a file (to stdout, or a local file or folder)",
	Args:  cobra.RangeArgs(1, 2),
	RunE: func(cmd *cobra.Command, args []string) error {
		r, err := newFilesResolver()
		if err != nil {
			return err
		}
		a, err := r.resolve(args[0])
		if err != nil {
			return err
		}
		resp, err := filesDo(cmd.Context(), r.client, http.MethodGet, filesBase(a.crewID)+"/download?path="+url.QueryEscape(a.content), nil, nil)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if len(args) == 1 || args[1] == "-" {
			_, err := io.Copy(os.Stdout, resp.Body)
			return err
		}
		out := args[1]
		if st, err := os.Stat(out); err == nil && st.IsDir() {
			out = filepath.Join(out, path.Base(a.content))
		}
		af, err := cli.NewAtomicFile(out)
		if err != nil {
			return err
		}
		defer af.Close()
		n, err := io.Copy(af, resp.Body)
		if err != nil {
			return fmt.Errorf("copy: %w", err)
		}
		if err := af.Commit(); err != nil {
			return fmt.Errorf("commit: %w", err)
		}
		fmt.Fprintf(os.Stderr, "%s[saved %d bytes → %s]%s\n", cli.Dim, n, out, cli.Reset)
		return nil
	},
}

var filesPutCmd = &cobra.Command{
	Use:   "put <local-path> <address>",
	Short: "Upload a file (or a folder with -r); refuses a taken name unless --replace",
	Long: `Upload a local file. An address ending in / is a folder: the file
keeps its own name there. With -r a local folder is uploaded with everything
below it, keeping its layout. A taken name is refused unless --replace (which
overwrites whatever version is there) or --keep-both (which saves under a
free name such as "report (2).md").`,
	Args: cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		r, err := newFilesResolver()
		if err != nil {
			return err
		}
		replace, _ := cmd.Flags().GetBool("replace")
		keepBoth, _ := cmd.Flags().GetBool("keep-both")
		recursive, _ := cmd.Flags().GetBool("recursive")
		if replace && keepBoth {
			return fmt.Errorf("--replace and --keep-both are mutually exclusive")
		}
		st, err := os.Stat(args[0])
		if err != nil {
			return err
		}
		target := args[1]
		if strings.HasSuffix(target, "/") || strings.HasSuffix(target, ":") {
			target = strings.TrimSuffix(target, "/") + "/" + filepath.Base(filepath.Clean(args[0]))
		}
		if !st.IsDir() {
			return filesPutOne(cmd, r, args[0], target, replace, keepBoth)
		}
		if !recursive {
			return fmt.Errorf("%s is a folder; pass -r to upload it with everything below it", args[0])
		}
		root := filepath.Clean(args[0])
		count := 0
		err = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !d.Type().IsRegular() {
				return nil
			}
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			count++
			return filesPutOne(cmd, r, p, target+"/"+filepath.ToSlash(rel), replace, keepBoth)
		})
		if err != nil {
			return err
		}
		cli.PrintSuccess(fmt.Sprintf("Uploaded %d files to %s.", count, target))
		return nil
	},
}

func filesPutOne(cmd *cobra.Command, r *filesResolver, local, target string, replace, keepBoth bool) error {
	a, err := r.resolve(target)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(local)
	if err != nil {
		return err
	}
	dest := a.content
	for n := 2; ; n++ {
		headers := map[string]string{"Content-Type": "application/octet-stream", "Idempotency-Key": filesIdempotencyKey()}
		if !replace {
			headers["If-None-Match"] = "*"
		}
		resp, err := filesDo(cmd.Context(), r.client, http.MethodPut, filesBase(a.crewID)+"/save?path="+url.QueryEscape(dest), bytes.NewReader(data), headers)
		if err == nil {
			resp.Body.Close()
			break
		}
		if !keepBoth || !isConflict(err) || n > 999 {
			if isConflict(err) {
				return fmt.Errorf("%s already exists; pass --replace to overwrite it or --keep-both to save under a new name", dest)
			}
			return err
		}
		dest = keepBothPath(a.content, n)
	}
	cli.PrintSuccess(fmt.Sprintf("Uploaded %d bytes to %s.", len(data), dest))
	return nil
}

func isConflict(err error) bool {
	var apiErr *cli.APIError
	return errors.As(err, &apiErr) && apiErr.Status == http.StatusConflict
}

// keepBothPath is "report (n).md" next to "report.md".
func keepBothPath(p string, n int) string {
	dir, name := path.Split(p)
	ext := path.Ext(name)
	if ext == name {
		ext = ""
	}
	return fmt.Sprintf("%s%s (%d)%s", dir, strings.TrimSuffix(name, ext), n, ext)
}

func filesMoveCmd(copy bool) *cobra.Command {
	use, short := "mv <from> <to>", "Move or rename an item (within a crew)"
	if copy {
		use, short = "cp <from> <to>", "Copy an item; a chat attachment or a run record can be copied out"
	}
	return &cobra.Command{
		Use:   use,
		Short: short,
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := newFilesResolver()
			if err != nil {
				return err
			}
			from, err := r.resolve(args[0])
			if err != nil {
				return err
			}
			target := args[1]
			if strings.HasSuffix(target, "/") {
				target += path.Base(from.content)
			}
			to, err := r.resolve(target)
			if err != nil {
				return err
			}
			if from.crewID != to.crewID {
				return fmt.Errorf("both addresses must be in the same crew; download and upload to cross crews")
			}
			if _, err := filesPostJSON(cmd.Context(), r.client, filesBase(from.crewID)+"/move", map[string]any{"from": from.content, "to": to.content, "copy": copy}, nil); err != nil {
				return err
			}
			verb := "Moved"
			if copy {
				verb = "Copied"
			}
			cli.PrintSuccess(fmt.Sprintf("%s %s → %s.", verb, args[0], target))
			return nil
		},
	}
}

var filesMkdirCmd = &cobra.Command{
	Use:   "mkdir <address>",
	Short: "Create a folder",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		r, err := newFilesResolver()
		if err != nil {
			return err
		}
		a, err := r.resolve(args[0])
		if err != nil {
			return err
		}
		if _, err := filesPostJSON(cmd.Context(), r.client, filesBase(a.crewID)+"/mkdir", map[string]any{"path": a.content}, nil); err != nil {
			return err
		}
		cli.PrintSuccess("Created " + args[0] + ".")
		return nil
	},
}

var filesRmCmd = &cobra.Command{
	Use:     "rm <address>",
	Aliases: []string{"trash-item"},
	Short:   "Move an item to the crew's trash (restore it with files restore)",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		r, err := newFilesResolver()
		if err != nil {
			return err
		}
		a, err := r.resolve(args[0])
		if err != nil {
			return err
		}
		out, err := filesPostJSON(cmd.Context(), r.client, filesBase(a.crewID)+"/trash", map[string]any{"path": a.content}, nil)
		if err != nil {
			return err
		}
		cli.PrintSuccess(fmt.Sprintf("%s is in the trash (id %v). Restore it with: crewship files restore %s %v", args[0], out["id"], crewRefOf(args[0]), out["id"]))
		return nil
	},
}

// crewRefOf is the address to name the crew in a follow-up command.
func crewRefOf(raw string) string {
	kind, body, _ := strings.Cut(raw, ":")
	owner, _, _ := strings.Cut(body, "/")
	if kind == "crew" {
		return "crew:" + owner
	}
	return "agent:" + owner
}

// crewOf resolves crew:<crew> or agent:<agent> (with or without a path) to its crew id.
func crewOf(r *filesResolver, raw string) (string, error) {
	kind, body, ok := strings.Cut(raw, ":")
	if !ok {
		return resolveCrewID(r.client, raw)
	}
	owner, _, _ := strings.Cut(body, "/")
	if kind == "crew" {
		return resolveCrewID(r.client, owner)
	}
	a, err := r.resolve("agent:" + owner)
	if err != nil {
		return "", err
	}
	return a.crewID, nil
}

var filesTrashCmd = &cobra.Command{Use: "trash", Short: "What was moved to a crew's trash"}

var filesTrashLsCmd = &cobra.Command{
	Use:   "ls <crew:crew|agent:agent>",
	Short: "List the crew's trash you may see",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		r, err := newFilesResolver()
		if err != nil {
			return err
		}
		crewID, err := crewOf(r, args[0])
		if err != nil {
			return err
		}
		var body any
		if err := getJSON(r.client, filesBase(crewID)+"/trash", &body); err != nil {
			return err
		}
		return filesOutput(cmd, body, func() error {
			items := extractFileList(body)
			if len(items) == 0 {
				fmt.Printf("%sThe trash is empty.%s\n", cli.Dim, cli.Reset)
				return nil
			}
			fmt.Printf("%s%-26s  %-40s  %s%s\n", cli.Bold, "ID", "FROM", "DELETED", cli.Reset)
			for _, it := range items {
				fmt.Printf("%-26v  %-40s  %v\n", it["id"], truncateString(fmt.Sprint(it["original_path"]), 40), it["deleted_at"])
			}
			return nil
		})
	},
}

var filesRestoreCmd = &cobra.Command{
	Use:   "restore <crew:crew|agent:agent> <trash-id>",
	Short: "Put a trashed item back where it was (or --to another address)",
	Args:  cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		r, err := newFilesResolver()
		if err != nil {
			return err
		}
		crewID, err := crewOf(r, args[0])
		if err != nil {
			return err
		}
		payload := map[string]any{}
		if to, _ := cmd.Flags().GetString("to"); to != "" {
			a, err := r.resolve(to)
			if err != nil {
				return err
			}
			payload["to"] = a.content
		}
		out, err := filesPostJSON(cmd.Context(), r.client, filesBase(crewID)+"/trash/"+url.PathEscape(args[1])+"/restore", payload, nil)
		if err != nil {
			if isConflict(err) {
				return fmt.Errorf("the name is taken where it was; restore it elsewhere with --to <address>")
			}
			return err
		}
		cli.PrintSuccess(fmt.Sprintf("Restored to %v.", out["path"]))
		return nil
	},
}

var filesLogCmd = &cobra.Command{
	Use:   "log <address>",
	Short: "Who did what to an item or folder: people, the CLI and agents",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		r, err := newFilesResolver()
		if err != nil {
			return err
		}
		a, err := r.resolve(args[0])
		if err != nil {
			return err
		}
		var body any
		if err := getJSON(r.client, filesBase(a.crewID)+"/activity?path="+url.QueryEscape(a.content), &body); err != nil {
			return err
		}
		return filesOutput(cmd, body, func() error {
			items := extractFileList(body)
			if len(items) == 0 {
				fmt.Printf("%sNothing recorded yet.%s\n", cli.Dim, cli.Reset)
				return nil
			}
			for _, ev := range items {
				who := fmt.Sprint(ev["actor_name"])
				if ev["actor_kind"] == "agent" || who == "" || who == "<nil>" {
					who = fmt.Sprint(ev["actor"])
				}
				to := ""
				if t, ok := ev["to"].(string); ok && t != "" {
					to = " → " + t
				}
				fmt.Printf("%v  %-12s  %-8v  %s%s  (%v)\n", ev["at"], truncateString(who, 12), ev["action"], ev["path"], to, ev["source"])
			}
			return nil
		})
	},
}

var filesPurgeCmd = &cobra.Command{
	Use:   "purge <crew:crew|agent:agent> <trash-id>",
	Short: "Delete a trashed item for good",
	Args:  cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		r, err := newFilesResolver()
		if err != nil {
			return err
		}
		crewID, err := crewOf(r, args[0])
		if err != nil {
			return err
		}
		if err := confirmAction(cmd, fmt.Sprintf("Delete trash item %s for good? This cannot be undone.", args[1])); err != nil {
			return err
		}
		resp, err := filesDo(cmd.Context(), r.client, http.MethodDelete, filesBase(crewID)+"/trash/"+url.PathEscape(args[1]), nil, nil)
		if err != nil {
			return err
		}
		resp.Body.Close()
		cli.PrintSuccess("Deleted for good.")
		return nil
	},
}

var filesShareCmd = &cobra.Command{
	Use:   "share <address> <user-id> [viewer|editor|manager]",
	Short: "Share one item with a workspace member outside the crew",
	Long: `Give one workspace member access to one item. The share opens that
item (and, for a folder, what is in it) and nothing around it: not its
siblings, not the names of the folders above it. The member's workspace role
still caps the level, so a workspace VIEWER stays a viewer.`,
	Args: cobra.RangeArgs(2, 3),
	RunE: func(cmd *cobra.Command, args []string) error {
		r, err := newFilesResolver()
		if err != nil {
			return err
		}
		a, err := r.resolve(args[0])
		if err != nil {
			return err
		}
		level := "viewer"
		if len(args) == 3 {
			level = args[2]
		}
		payload := map[string]any{"path": a.content, "user_id": args[1], "level": level}
		if exp, _ := cmd.Flags().GetString("expires"); exp != "" {
			payload["expires_at"] = exp
		}
		out, err := filesPostJSON(cmd.Context(), r.client, filesBase(a.crewID)+"/grants", payload, nil)
		if err != nil {
			return err
		}
		cli.PrintSuccess(fmt.Sprintf("Shared %s with %s as %v (grant %v).", args[0], args[1], out["effective_level"], out["id"]))
		return nil
	},
}

var filesSharesCmd = &cobra.Command{
	Use:   "shares <address>",
	Short: "Who an item is shared with outside the crew",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		r, err := newFilesResolver()
		if err != nil {
			return err
		}
		a, err := r.resolve(args[0])
		if err != nil {
			return err
		}
		var body any
		if err := getJSON(r.client, filesBase(a.crewID)+"/grants?path="+url.QueryEscape(a.content), &body); err != nil {
			return err
		}
		return filesOutput(cmd, body, func() error {
			items := extractFileList(body)
			if len(items) == 0 {
				fmt.Printf("%sNot shared with anyone outside the crew.%s\n", cli.Dim, cli.Reset)
				return nil
			}
			for _, g := range items {
				fmt.Printf("%-26v  %-30v  %-8v  %v\n", g["id"], g["email"], g["level"], g["path"])
			}
			return nil
		})
	},
}

var filesUnshareCmd = &cobra.Command{
	Use:   "unshare <crew:crew|agent:agent> <grant-id>",
	Short: "Remove a share",
	Args:  cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		r, err := newFilesResolver()
		if err != nil {
			return err
		}
		crewID, err := crewOf(r, args[0])
		if err != nil {
			return err
		}
		resp, err := filesDo(cmd.Context(), r.client, http.MethodDelete, filesBase(crewID)+"/grants/"+url.PathEscape(args[1]), nil, nil)
		if err != nil {
			return err
		}
		resp.Body.Close()
		cli.PrintSuccess("Share removed.")
		return nil
	},
}

var filesSharedWithMeCmd = &cobra.Command{
	Use:   "shared-with-me <crew:crew>",
	Short: "Items of a crew you are not in that were shared with you",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		r, err := newFilesResolver()
		if err != nil {
			return err
		}
		crewID, err := crewOf(r, args[0])
		if err != nil {
			return err
		}
		var body any
		if err := getJSON(r.client, filesBase(crewID)+"/shared-with-me", &body); err != nil {
			return err
		}
		return filesOutput(cmd, body, func() error {
			items := extractFileList(body)
			if len(items) == 0 {
				fmt.Printf("%sNothing in this crew is shared with you.%s\n", cli.Dim, cli.Reset)
				return nil
			}
			for _, g := range items {
				fmt.Printf("%-8v  %v\n", g["level"], g["path"])
			}
			return nil
		})
	},
}

func init() {
	filesLsCmd.Flags().BoolP("recursive", "r", false, "List everything below the folder")
	jqExprFlag(filesLsCmd)
	jqExprFlag(filesTreeCmd)
	jqExprFlag(filesTrashLsCmd)
	jqExprFlag(filesLogCmd)
	filesPutCmd.Flags().Bool("replace", false, "Overwrite a file that is already there")
	filesPutCmd.Flags().Bool("keep-both", false, "Save under a free name when the name is taken")
	filesPutCmd.Flags().BoolP("recursive", "r", false, "Upload a local folder with everything below it")
	filesRestoreCmd.Flags().String("to", "", "Restore to this address instead of where it was")
	filesPurgeCmd.Flags().BoolP("yes", "y", false, "Skip confirmation")
	filesShareCmd.Flags().String("expires", "", "When the share ends (RFC 3339)")
	jqExprFlag(filesSharesCmd)
	jqExprFlag(filesSharedWithMeCmd)

	filesTrashCmd.AddCommand(filesTrashLsCmd)
	filesCmd.AddCommand(filesLsCmd, filesTreeCmd, filesGetCmd, filesPutCmd, filesMoveCmd(false), filesMoveCmd(true),
		filesMkdirCmd, filesRmCmd, filesTrashCmd, filesRestoreCmd, filesPurgeCmd, filesLogCmd,
		filesShareCmd, filesSharesCmd, filesUnshareCmd, filesSharedWithMeCmd)
	rootCmd.AddCommand(filesCmd)
}
