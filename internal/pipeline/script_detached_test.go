package pipeline

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The part of the stop that ends what a script had detached runs here over a
// made-up process table and prints its signals instead of sending them.
func TestScriptStopTakesOnlyItsOwnDetachedProcesses(t *testing.T) {
	const mark = "CREWSHIP_SCRIPT_CONTROL=/tmp/control-1"
	root := t.TempDir()
	add := func(pid, start int, name, env string) {
		dir := filepath.Join(root, fmt.Sprint(pid))
		require.NoError(t, os.Mkdir(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "stat"), []byte(fmt.Sprintf("%d (%s) S 1 %d %d%s %d 0 0\n", pid, name, pid, pid, strings.Repeat(" 0", 15), start)), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "environ"), []byte(env), 0o600))
	}
	add(1, 10, "init", "")
	add(100, 500, "server", "A=1\x00"+mark+"\x00")
	add(101, 300, "older", mark+"\x00")
	add(102, 500, "tmux: server", mark+"\x00")
	add(103, 500, "in a session", mark+"\x00TMUX=/tmp/x,1,0\x00")
	add(104, 500, "another script", mark+"0\x00")
	add(105, 500, "a copy", "NOTE=dump\n"+mark+"\nend\x00")
	add(106, 500, "a) name", mark)
	_, script, ok := strings.Cut(scriptStopWrapper, "script_end_detached() {")
	require.True(t, ok)
	script, _, ok = strings.Cut(script, "script_left() {")
	require.True(t, ok)
	start := scriptStopWrapper[strings.Index(scriptStopWrapper, "script_start() {"):]
	start, _, _ = strings.Cut(start, "\n")
	for since, want := range map[string]string{"400": "-KILL 100\n-KILL 106\n", "": ""} {
		text := start + "\ncontrol=/tmp/control-1; crewship_since=" + since + "\nscript_end_detached() {" + script + "script_end_detached\n"
		text = strings.ReplaceAll(strings.ReplaceAll(text, "/proc/", root+"/"), "/bin/kill", "echo")
		out, err := exec.Command("sh", "-c", text).CombinedOutput()
		require.Equal(t, want, string(out), "since %q: %v", since, err)
	}
}

func TestScriptLookIgnoresTheEnvironmentOfTheContainer(t *testing.T) {
	if !strings.Contains(scriptStopWrapper, "script_left() {\ncrewship_execs=''\n") {
		t.Fatal("the look takes crewship_execs from the container")
	}
}
