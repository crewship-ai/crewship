package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/hooks"
)

// Every full-dataset probe takes this interface. It has no write, login,
// token-refresh, websocket or routine execution operation.
type datasetVerifyReader interface {
	Get(string) (*http.Response, error)
}
type verifyObject = map[string]any
type datasetVerifyRow struct {
	area, status   string
	scenarioAbsent bool
	ids            []string
	detail         string
}
type datasetVerifier struct {
	server                                string
	mentionAuthor, mentionRoom, mentionID string
	reader                                datasetVerifyReader
	ws, actor, owner, crew, issue, lead   string
	rows                                  []datasetVerifyRow
}

func vfString(o verifyObject, k string) string       { s, _ := o[k].(string); return s }
func vfObject(o verifyObject, k string) verifyObject { m, _ := o[k].(map[string]any); return m }
func vfBool(o verifyObject, k string) bool           { b, _ := o[k].(bool); return b }
func vfArray(x any) ([]verifyObject, bool) {
	a, ok := x.([]any)
	if !ok {
		return nil, false
	}
	rows := make([]verifyObject, 0, len(a))
	for _, v := range a {
		r, ok := v.(map[string]any)
		if !ok {
			return nil, false
		}
		rows = append(rows, r)
	}
	return rows, true
}

var errDatasetHooksPaused = errors.New("lifecycle hooks paused")

type datasetHTTPStatus int

func (s datasetHTTPStatus) Error() string { return fmt.Sprintf("HTTP %d", s) }
func (v *datasetVerifier) read(path string) (any, error) {
	resp, err := v.reader.Get(path)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		if path == "/api/v1/hooks" && resp.StatusCode == 503 {
			var body struct{ Error string }
			if json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&body) == nil && body.Error == hooks.PausedMessage {
				return nil, errDatasetHooksPaused
			}
		}
		return nil, datasetHTTPStatus(resp.StatusCode)
	}
	var raw any
	err = json.NewDecoder(resp.Body).Decode(&raw)
	return raw, err
}
func (v *datasetVerifier) object(path string) (verifyObject, error) {
	raw, e := v.read(path)
	if e != nil {
		return nil, e
	}
	o, ok := raw.(map[string]any)
	if !ok {
		return nil, errors.New("expected object")
	}
	return o, nil
}
func (v *datasetVerifier) list(path string, keys ...string) ([]verifyObject, error) {
	raw, e := v.read(path)
	if e != nil {
		return nil, e
	}
	if rows, ok := vfArray(raw); ok {
		return rows, nil
	}
	o, _ := raw.(map[string]any)
	for _, k := range keys {
		if rows, ok := vfArray(o[k]); ok {
			return rows, nil
		}
	}
	return nil, errors.New("expected list")
}
func vfFind(rows []verifyObject, k, s string) verifyObject {
	for _, r := range rows {
		if vfString(r, k) == s {
			return r
		}
	}
	return nil
}

var verifySafeID = regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9_.:-]{0,255}$")

func (v *datasetVerifier) row(area, status string, ids ...string) {
	seen := map[string]bool{}
	var safe []string
	for _, id := range ids {
		if id != "" && verifySafeID.MatchString(id) && !seen[id] {
			safe = append(safe, id)
			seen[id] = true
		}
	}
	if status == "OK" && len(safe) == 0 {
		status = "MISSING"
	}
	sort.Strings(safe)
	v.rows = append(v.rows, datasetVerifyRow{area: area, status: status, ids: safe})
}
func (v *datasetVerifier) evidence(area string, err error, ids ...string) {
	status := "OK"
	switch {
	case errors.Is(err, datasetHTTPStatus(403)):
		status = "POLICY"
	case errors.Is(err, datasetHTTPStatus(404)):
		status = "MISSING"
	case err != nil:
		status = "FAILED"
	}
	v.row(area, status, ids...)
}
func verifyFullDataset(client *cli.Client, out io.Writer, attested bool) error {
	v := datasetVerifier{reader: client, ws: client.GetWorkspaceID(), server: client.BaseURL}
	v.inspect()
	if attested && v.actor != "" {
		v.checkScenarioPrerequisite()
	}
	return v.print(out)
}
func (v *datasetVerifier) print(out io.Writer) error {
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "AREA\tSTATUS\tCOUNT\tIDS\tDETAIL")
	incomplete := 0
	for _, r := range v.rows {
		fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%s\n", r.area, r.status, len(r.ids), strings.Join(r.ids, ","), r.detail)
		if r.status == "MISSING" || r.status == "FAILED" {
			incomplete++
		}
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if incomplete > 0 {
		return fmt.Errorf("%d dataset checks missing or failed", incomplete)
	}
	return nil
}
func (v *datasetVerifier) inspect() {
	auth, authErr := v.object("/api/v1/workspaces/" + url.PathEscape(v.ws) + "/access/me")
	membership := vfString(auth, "membership_id")
	members, e := v.list("/api/v1/workspaces/"+url.PathEscape(v.ws)+"/members", "members")
	team := teamSeedPeople(v.ws)
	for _, m := range members {
		if len(team) > 0 && strings.EqualFold(vfString(vfObject(m, "user"), "email"), team[0].Email) {
			v.mentionAuthor = vfString(m, "user_id")
		}
		if membership != "" && vfString(m, "id") == membership {
			v.actor = vfString(m, "user_id")
		}
		if strings.EqualFold(vfString(vfObject(m, "user"), "email"), "demo@crewship.ai") && vfString(m, "role") == "OWNER" {
			v.owner = vfString(m, "user_id")
		}
	}
	v.evidence("identity", authErr, v.actor)
	v.evidence("users.demo-owner", e, v.owner)
	for _, want := range demoUsers {
		var id string
		for _, m := range members {
			if vfString(vfObject(m, "user"), "email") == want.Email && vfString(m, "role") == want.Role {
				id = vfString(m, "user_id")
				break
			}
		}
		v.evidence("users."+strings.ToLower(want.Role), e, id)
	}
	crews, e := v.list("/api/v1/crews", "crews", "data")
	v.crew = vfString(vfFind(crews, "slug", "engineering"), "id")
	v.evidence("crews.engineering", e, v.crew)
	v.chats()
	v.mailbox()
	v.inbox()
	v.board()
	v.operations()
	v.showcase()
}

// Read an existing receipt bound to the same server and workspace. A verify
// invocation must never create the seed directory, a lock or a recovery key.
func (v *datasetVerifier) receipt(name string, out any) error {
	configDir, e := cli.DefaultConfigDir()
	if e != nil {
		return e
	}
	key := sha256.Sum256([]byte(v.server + "\x00" + v.ws))
	path := filepath.Join(configDir, "dataset", fmt.Sprintf("%x", key[:16]), name)
	f, e := openNoFollow(path)
	if e != nil {
		return e
	}
	defer f.Close()
	info, e := f.Stat()
	if e != nil || !info.Mode().IsRegular() || !authFilePermOK(f, info) {
		return errors.New("unsafe private dataset receipt")
	}
	return json.NewDecoder(io.LimitReader(f, 4096)).Decode(out)
}
