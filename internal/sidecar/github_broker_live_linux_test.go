//go:build linux && github_broker_live

package sidecar

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/githubbroker"
)

// TestGitHubBrokerLive runs the real gh and git as the agent's user against a
// sidecar of another user, in front of a stand-in for GitHub, and then looks
// for the token everywhere the agent can read. The token is made up for the
// run. It needs root in a throwaway container without a network, and a test
// binary built with -tags github_broker_live:
//
//	docker run --rm --network none -e CREWSHIP_GITHUB_LIVE=1 ... sidecar.test -test.run TestGitHubBrokerLive -test.v
const (
	liveAgentUID   = 1001
	liveSidecarUID = 1002
	liveRepo       = "/srv/acme/site.git"
	liveLog        = "/srv/sidecar.log"
)

func TestGitHubBrokerLive(t *testing.T) {
	switch os.Getenv("CREWSHIP_GITHUB_LIVE") {
	case "1":
	case "sidecar":
		liveSidecar(t)
		return
	default:
		t.Fatal("needs a throwaway container; see the comment")
	}
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	token := "ghp_" + hex.EncodeToString(raw)
	must := func(uid uint32, stdin string, env []string, script string) string {
		t.Helper()
		out, err := liveRun(uid, stdin, env, script)
		if err != nil {
			t.Fatalf("%s\n%v\n%s", script, err, out)
		}
		return out
	}
	must(0, "", nil, `mkdir -p /srv/acme /work && git init -q --bare -b main `+liveRepo+` && git -C `+liveRepo+` config http.receivepack true
		git init -q -b main /tmp/seed && cd /tmp/seed && echo one > file && git add . && git -c user.name=a -c user.email=a@example.com commit -qm one && git push -q `+liveRepo+` main && rm -rf /tmp/seed
		chown -R 1002 /srv; chown 1001 /work`)

	self := exec.Command("/proc/self/exe", "-test.run", "^TestGitHubBrokerLive$", "-test.v")
	self.Env = []string{"CREWSHIP_GITHUB_LIVE=sidecar", "PATH=" + os.Getenv("PATH"), "HOME=/srv"}
	self.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: liveSidecarUID, Gid: liveSidecarUID}}
	self.Stdin = strings.NewReader(token)
	var side bytes.Buffer
	self.Stdout, self.Stderr = &side, &side
	if err := self.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = self.Process.Kill(); _ = self.Wait() }()
	for i := 0; ; i++ {
		if _, err := os.Stat("/srv/ready"); err == nil {
			break
		}
		if i == 100 {
			t.Fatalf("the sidecar did not start:\n%s", side.String())
		}
		time.Sleep(100 * time.Millisecond)
	}

	ghDir, gitConfig := githubbroker.AgentSettings("GH_TOKEN")
	env := []string{
		"PATH=" + os.Getenv("PATH"), "HOME=/work", "GIT_TERMINAL_PROMPT=0", "GH_CONFIG_DIR=" + ghDir,
		"GH_TOKEN=" + internaltoken.GitHubPlaceholder(scopeRouteKey, "agent-a", "run-a", "gh"),
		fmt.Sprintf("GIT_CONFIG_COUNT=%d", len(gitConfig)),
	}
	for i, kv := range gitConfig {
		env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, kv[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, kv[1]))
	}

	// The work an agent does.
	if out := must(liveAgentUID, "", env, `gh api user --jq .login`); strings.TrimSpace(out) != "octocat" {
		t.Errorf("gh api user: %q", out)
	}
	must(liveAgentUID, "", env, `cd /work && git clone -q https://github.com/acme/site.git && cd site && echo two > file && git -c user.name=a -c user.email=a@example.com commit -qam two && git push -q origin main`)
	if out := must(0, "", nil, `git -c safe.directory='*' -C `+liveRepo+` log -1 --format=%s main`); strings.TrimSpace(out) != "two" {
		t.Errorf("the push did not arrive: %q", out)
	}
	must(liveAgentUID, "", env, `cd /work && gh repo clone acme/site again -- -q && test -f again/file`)
	t.Log("gh and git worked as the agent")

	// A process of the agent's that stays, so its environment can be read.
	idle := exec.Command("sleep", "300")
	idle.Env = env
	idle.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: liveAgentUID, Gid: liveAgentUID}}
	if err := idle.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = idle.Process.Kill(); _ = idle.Wait() }()

	// grep takes the token from its standard input, so it is in no argument.
	const look = `grep -rlasF -f - \
		/work /tmp /home /root /etc /srv /run /var /opt /secrets /workspace /output /dev/shm 2>/dev/null; true`
	const lookProc = `t=$(cat); for f in /proc/[0-9]*/environ /proc/[0-9]*/cmdline; do case $f in /proc/$$/*) continue;; esac
		x=$(tr '\0' '\n' 2>/dev/null <$f) || continue; case "$x" in *"$t"*) echo $f;; esac; done; true`
	search := func() string {
		files, _ := liveRun(liveAgentUID, token, env, look)
		procs, _ := liveRun(liveAgentUID, token, env, lookProc)
		return strings.TrimSpace(files + procs)
	}
	if found := search(); found != "" {
		t.Errorf("the agent can read the token in:\n%s", found)
	}
	// The same search finds a token that is there.
	if err := os.WriteFile("/work/planted", []byte("x"+token+"x"), 0o644); err != nil {
		t.Fatal(err)
	}
	bait := exec.Command("sleep", "300")
	bait.Env = []string{"GH_TOKEN=" + token}
	bait.SysProcAttr = idle.SysProcAttr
	if err := bait.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = bait.Process.Kill(); _ = bait.Wait() }()
	if found := search(); !strings.Contains(found, "/work/planted") || !strings.Contains(found, fmt.Sprintf("/proc/%d/environ", bait.Process.Pid)) {
		t.Fatalf("the search does not find a planted token, so it proves nothing: %q", found)
	}
	// What the search could not open is counted, with its owner: a process the
	// agent cannot read is only an answer when it is not the agent's own.
	const survey = `for d in /proc/[0-9]*; do u=$(stat -c %u $d 2>/dev/null) || continue
		if head -c 1 $d/environ >/dev/null 2>&1; then r=read; elif [ -d $d ]; then r=closed; else continue; fi
		echo "$r uid=$u $(tr '\0\n\t' '   ' 2>/dev/null <$d/cmdline | cut -c1-60)"; done`
	seen, _ := liveRun(liveAgentUID, "", env, survey)
	counts := map[string]int{}
	for _, line := range strings.Split(strings.TrimSpace(seen), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			t.Fatalf("the process survey: %q", line)
		}
		counts[f[0]+" "+f[1]]++
		if own := f[1] == fmt.Sprintf("uid=%d", liveAgentUID); own != (f[0] == "read") {
			t.Errorf("a process of the agent's is closed, or another's is open: %s", line)
		}
	}
	if counts[fmt.Sprintf("read uid=%d", liveAgentUID)] == 0 || counts[fmt.Sprintf("closed uid=%d", liveSidecarUID)] == 0 {
		t.Errorf("the survey missed the agent's or the sidecar's process: %v", counts)
	}
	t.Logf("process environments the agent opened, by owner: %v\n%s", counts, seen)
	// The sidecar's memory and environment are closed to the agent.
	for _, f := range []string{"mem", "environ", "maps", "fd/0"} {
		path := fmt.Sprintf("/proc/%d/%s", self.Process.Pid, f)
		if out, err := liveRun(liveAgentUID, "", nil, "head -c 1 "+path+" >/dev/null"); err == nil {
			t.Errorf("the agent opened %s: %s", path, out)
		} else if !strings.Contains(out, "ermission denied") {
			t.Errorf("%s: refused for another reason: %s", path, out)
		}
	}
	log, err := os.ReadFile(liveLog)
	if err != nil || len(log) == 0 {
		t.Fatalf("the sidecar's log: %v", err)
	}
	if bytes.Contains(log, []byte(token)) || strings.Contains(side.String(), token) {
		t.Error("the token is in the sidecar's log")
	}
	if !t.Failed() {
		t.Log("the token is in no environment, file, process or log the agent can read")
	}

	// The run ends, and with it what the placeholder is worth.
	if err := os.WriteFile("/srv/end", nil, 0o644); err != nil {
		t.Fatal(err)
	}
	time.Sleep(githubRunFresh + time.Second)
	if out, err := liveRun(liveAgentUID, "", env, `gh api user`); err == nil {
		t.Errorf("gh still works after the run: %s", out)
	}
	if out, err := liveRun(liveAgentUID, "", env, `git ls-remote https://github.com/acme/site.git`); err == nil {
		t.Errorf("git still works after the run: %s", out)
	}
	t.Log("the placeholder is worth nothing after the run")
}

func liveRun(uid uint32, stdin string, env []string, script string) (string, error) {
	cmd := exec.Command("sh", "-c", script)
	if env == nil {
		env = []string{"PATH=" + os.Getenv("PATH"), "HOME=/tmp"}
	}
	cmd.Env, cmd.Stdin = env, strings.NewReader(stdin)
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uid, Gid: uid}}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// liveSidecar is the sidecar's side: its own process and user, the token from
// standard input as in production, GitHub replaced by a local stand-in that
// refuses anything but the real token.
func liveSidecar(t *testing.T) {
	raw, err := io.ReadAll(os.Stdin)
	if err != nil {
		t.Fatal(err)
	}
	token := string(raw)
	log, err := os.OpenFile(liveLog, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	backend := &cgi.Handler{Path: git, Args: []string{"http-backend"}, Dir: "/srv", Env: []string{
		"GIT_PROJECT_ROOT=/srv", "GIT_HTTP_EXPORT_ALL=1", "REMOTE_USER=octocat", "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=safe.directory", "GIT_CONFIG_VALUE_0=*",
	}}
	// The server's answer about the run. Its end is told only here: the message
	// that announces it to the sidecar is lost.
	crewshipd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := os.Stat("/srv/end")
		_, _ = fmt.Fprintf(w, `{"run_id":"run-a","active":%t}`, err != nil && r.URL.Path == fmt.Sprintf(githubRunPathFmt, "run-a"))
	}))
	defer crewshipd.Close()
	s := NewServer(ServerConfig{
		Addr: "127.0.0.1:0", Logger: slog.New(slog.NewTextHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug})),
		RouteAuth: &RouteAuth{Key: scopeRouteKey}, NetworkPolicy: &NetworkPolicyConfig{Mode: "free"},
		Credentials: []Credential{{ID: "gh", Provider: ProviderGitHub, Token: token}}, GitHubBroker: &GitHubBrokerConfig{},
	})
	s.githubUpstream = githubUpstreamFunc(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		_, password, basic := r.BasicAuth()
		switch {
		case r.URL.Host == githubAPIHost && r.Header.Get("Authorization") == "Bearer "+token:
			rec.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/graphql" {
				_, _ = rec.WriteString(`{"data":{"repository":{"id":"1","name":"site","owner":{"login":"acme"},"hasWikiEnabled":false,"viewerPermission":"WRITE","defaultBranchRef":{"name":"main"},"parent":null},"viewer":{"login":"octocat"}}}`)
			} else {
				_, _ = rec.WriteString(`{"login":"octocat"}`)
			}
		case r.URL.Host == githubGitHost && basic && password == token:
			body := []byte{}
			if r.Body != nil {
				if body, err = io.ReadAll(r.Body); err != nil {
					return nil, err
				}
			}
			in := r.Clone(r.Context())
			in.Body, in.ContentLength, in.TransferEncoding = io.NopCloser(bytes.NewReader(body)), int64(len(body)), nil
			backend.ServeHTTP(rec, in)
		default:
			rec.WriteHeader(http.StatusUnauthorized)
		}
		return rec.Result(), nil
	})
	s.runs = newRunRegistry()
	s.runs.start("run-a", runState{})
	s.githubRuns = newGitHubRuns(newGitHubRunAuthority(&IPCConfig{BaseURL: crewshipd.URL, Token: "internal"}))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-s.Ready()
		_ = os.WriteFile("/srv/ready", nil, 0o644)
	}()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
}
