package backup

import (
	"archive/tar"
	"context"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// shellCrew runs the real commands against folders that stand for the crew's
// container. Only the roots and the user and group ids differ.
type shellCrew struct {
	restoreRecOps
	root string
	// before runs ahead of the command that moves files into place.
	before func()
	// copies makes every folder look like one on another disk, where a rename
	// cannot reach.
	copies bool
	// memoryMode is what the disk makes of the mode of a new memory folder.
	memoryMode string
	// cut stops an extraction after so many bytes.
	cut int64
}

func newShellCrew(t *testing.T) *shellCrew {
	t.Helper()
	c := &shellCrew{root: t.TempDir()}
	for _, dir := range []string{ContainerWorkspacePath, ContainerCrewPath, ContainerOutputPath, ContainerHomePath, ContainerToolsPath, ContainerVarLibPath} {
		if err := os.MkdirAll(c.root+dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return c
}

func (c *shellCrew) run(ctx context.Context, args []string, in io.Reader) (int, []byte, error) {
	var pairs []string
	for _, dir := range []string{ContainerWorkspacePath, ContainerCrewPath, ContainerOutputPath, ContainerHomePath, ContainerToolsPath, ContainerVarLibPath} {
		pairs = append(pairs, dir, c.root+dir)
	}
	replace := strings.NewReplacer(append(pairs, "1001", strconv.Itoa(os.Getuid()), "1002", strconv.Itoa(os.Getgid()))...)
	mapped := make([]string, len(args))
	for i, arg := range args {
		mapped[i] = replace.Replace(arg)
		if c.copies {
			mapped[i] = strings.Replace(mapped[i], `dev=$(stat -c %d -- "$S")`, "dev=another", 1)
		}
		if c.memoryMode != "" {
			mapped[i] = strings.ReplaceAll(mapped[i], "chmod 2775 ", "chmod "+c.memoryMode+" ")
		}
	}
	if c.before != nil && strings.Contains(strings.Join(args, " "), "merge()") {
		c.before()
	}
	cmd := exec.CommandContext(ctx, mapped[0], mapped[1:]...)
	cmd.Stdin = in
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), out, nil
	}
	return 0, out, err
}

func (c *shellCrew) ExecAs(ctx context.Context, _ string, _ string, args []string) (int, []byte, error) {
	return c.run(ctx, args, nil)
}

func (c *shellCrew) ExecWithInput(ctx context.Context, _, _ string, args []string, in io.Reader) (int, []byte, error) {
	return c.run(ctx, args, in)
}

func (c *shellCrew) CopyToPath(ctx context.Context, _ string, spec ExtractSpec, r io.Reader) error {
	if c.cut > 0 {
		r = io.LimitReader(r, c.cut)
	}
	code, out, err := c.run(ctx, extractCommand(spec), r)
	if err == nil && (code != 0 || c.cut > 0) {
		err = errors.New("extraction stopped: " + string(out))
	}
	return err
}

func (c *shellCrew) write(t *testing.T, name, body string, mode fs.FileMode) {
	t.Helper()
	p := c.root + name
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
}

// tree is every path under dir with its type, permissions and content.
func tree(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == dir {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		text := info.Mode().String()
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			to, err := os.Readlink(p)
			if err != nil {
				return err
			}
			text += " to " + to
		case !d.IsDir():
			body, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			text += " " + string(body)
		}
		out[strings.TrimPrefix(p, dir)] = text
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func addAlpha(t *testing.T, c *shellCrew, dryRun bool, entries ...payloadEntry) (CrewFiles, error) {
	t.Helper()
	plan, err := planCrewFiles(context.Background(), c, "box", "alpha", "alpha", acceptanceRestorePayload(t, entries), dryRun)
	if err != nil {
		return CrewFiles{}, err
	}
	if !dryRun {
		err = filesAddedBefore([]*crewFilesPlan{plan}, plan.add(context.Background()))
	}
	return plan.files, err
}

func TestRestoreAddsOnlyMissingFiles(t *testing.T) {
	for _, copies := range []bool{false, true} {
		t.Run("copies "+strconv.FormatBool(copies), func(t *testing.T) { restoreAddsOnlyMissingFiles(t, copies) })
	}
}

func restoreAddsOnlyMissingFiles(t *testing.T, copies bool) {
	c := newShellCrew(t)
	c.copies = copies
	outside := t.TempDir()
	c.write(t, "/workspace/kept.txt", "today", 0o600)
	c.write(t, "/workspace/dir/kept.txt", "today", 0o640)
	c.write(t, "/workspace/was-a-dir", "a file today", 0o644)
	c.write(t, "/workspace/was-a-file/inside.txt", "a folder today", 0o644)
	c.write(t, "/crew/shared/.memory/notes.md", "what the agent knows today", 0o644)
	c.write(t, "/home/agent/.profile", "today", 0o644)
	if err := os.Chmod(c.root+"/workspace/dir", 0o711); err != nil {
		t.Fatal(err)
	}
	c.write(t, "/crew/agents/robin/.memory/kept.md", "today", 0o644)
	if err := os.Chmod(c.root+"/crew/shared/.memory", fs.ModeSetgid|0o775); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, c.root+"/workspace/link"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("nowhere", c.root+"/workspace/broken"); err != nil {
		t.Fatal(err)
	}
	before := tree(t, c.root)
	entries := []payloadEntry{
		{name: "workspace/alpha/dir/", typeflag: tar.TypeDir},
		{name: "workspace/alpha/kept.txt", body: []byte("backup")},
		{name: "workspace/alpha/dir/kept.txt", body: []byte("backup")},
		{name: "workspace/alpha/dir/lost.txt", body: []byte("lost")},
		{name: "workspace/alpha/gone/deep/lost.txt", body: []byte("deep")},
		{name: "workspace/alpha/with space\nand line", body: []byte("odd")},
		{name: "workspace/alpha/was-a-dir/child.txt", body: []byte("backup")},
		{name: "workspace/alpha/was-a-file", body: []byte("backup")},
		{name: "workspace/alpha/link/evil.txt", body: []byte("backup")},
		{name: "workspace/alpha/broken", body: []byte("backup")},
		{name: "workspace/alpha/first", typeflag: tar.TypeLink, linkname: "kept.txt"},
		{name: "workspace/alpha/second", typeflag: tar.TypeLink, linkname: "kept.txt"},
		{name: "crew/alpha/shared/.memory/notes.md", body: []byte("backup")},
		{name: "crew/alpha/shared/.memory/deleted.md", body: []byte("deleted since")},
		// A memory folder without the shared mode stays without it.
		{name: "crew/alpha/agents/robin/.memory/lost.md", body: []byte("robin")},
		{name: "crew/alpha/agents/new/.memory/lost.md", body: []byte("new")},
		{name: "volumes/alpha/home/.profile", body: []byte("backup")},
		{name: "volumes/alpha/home/.config/tool", body: []byte("settings")},
	}

	planned, err := addAlpha(t, c, true, entries...)
	if err != nil {
		t.Fatal(err)
	}
	if now := tree(t, c.root); !maps.Equal(before, now) {
		t.Fatalf("a dry run changed files\nbefore %q\nafter  %q", before, now)
	}
	if planned.Added != 9 || planned.Kept != 8 || planned.Memory != 3 || len(planned.MemoryFiles) != 3 || planned.MemoryFiles[0] != "shared/.memory/deleted.md" {
		t.Fatalf("planned %+v", planned)
	}

	done, err := addAlpha(t, c, false, entries...)
	if err != nil {
		t.Fatal(err)
	}
	if done.String() != planned.String() {
		t.Errorf("done %s, announced %s", done, planned)
	}
	now := tree(t, c.root)
	for name, was := range before {
		if now[name] != was {
			t.Errorf("%s changed from %q to %q", name, was, now[name])
		}
		delete(now, name)
	}
	for name, body := range map[string]string{
		"/workspace/dir/lost.txt": "lost", "/workspace/gone/deep/lost.txt": "deep", "/workspace/with space\nand line": "odd",
		"/workspace/first": "backup", "/workspace/second": "backup",
		"/crew/shared/.memory/deleted.md": "deleted since", "/crew/agents/robin/.memory/lost.md": "robin", "/crew/agents/new/.memory/lost.md": "new", "/home/agent/.config/tool": "settings",
	} {
		if !strings.HasSuffix(now[name], " "+body) {
			t.Errorf("%q holds %q, want %q", name, now[name], body)
		}
		delete(now, name)
	}
	delete(now, "/workspace/gone")
	delete(now, "/workspace/gone/deep")
	delete(now, "/home/agent/.config")
	if mode := now["/crew/agents/new/.memory"]; !strings.HasPrefix(mode, "dgrwxrwsr-x") && !strings.HasPrefix(mode, "dgrwxrwxr-x") {
		t.Errorf("a new memory folder is %q", mode)
	}
	delete(now, "/crew/agents/new")
	delete(now, "/crew/agents/new/.memory")
	if len(now) != 0 {
		t.Errorf("left behind: %q", now)
	}
	if left := tree(t, outside); len(left) != 0 {
		t.Errorf("a symlink led the restore outside: %q", left)
	}

	again, err := addAlpha(t, c, false, entries...)
	if err != nil || again.Added != 0 || again.Kept != 17 {
		t.Errorf("a second restore: %+v, %v", again, err)
	}
}

// An interrupted restore leaves no half-written file that the next one would
// take for an existing file.
func TestInterruptedFilesAreAddedAgain(t *testing.T) {
	c := newShellCrew(t)
	c.write(t, "/workspace/kept.txt", "today", 0o644)
	before := tree(t, c.root)
	whole := strings.Repeat("0123456789abcdef", 64<<10)
	entries := []payloadEntry{
		{name: "workspace/alpha/kept.txt", body: []byte("backup")},
		{name: "workspace/alpha/small.txt", body: []byte("small")},
		{name: "workspace/alpha/large.bin", body: []byte(whole)},
	}
	c.cut = 300 << 10
	if _, err := addAlpha(t, c, false, entries...); err == nil || !strings.Contains(err.Error(), "Run the same restore again") {
		t.Fatalf("a cut extraction: %v", err)
	}
	if now := tree(t, c.root); !maps.Equal(before, now) {
		t.Fatalf("a cut extraction left files: %d entries", len(now))
	}
	// Killed before it could clean up.
	leftovers := []string{"/workspace", "/workspace/deep", "/crew/shared/.memory"}
	for i, dir := range leftovers {
		stage, err := newRestoreStage()
		if err != nil {
			t.Fatal(err)
		}
		leftovers[i] = dir + "/" + stage
		c.write(t, leftovers[i]+"/restore-id", "crewship restore "+strings.TrimPrefix(stage, restoreStagePrefix)+"\n", 0o600)
		c.write(t, leftovers[i]+"/files/large.bin", whole[:1000], 0o400)
	}
	entries = append(entries, payloadEntry{name: "crew/alpha/shared/.memory/notes.md", body: []byte("notes")})
	c.cut = 0
	files, err := addAlpha(t, c, false, entries...)
	if err != nil || files.Added != 3 || files.Kept != 1 {
		t.Fatalf("the repeated restore: %+v, %v", files, err)
	}
	body, err := os.ReadFile(c.root + "/workspace/large.bin")
	if err != nil || string(body) != whole {
		t.Fatalf("large.bin has %d of %d bytes: %v", len(body), len(whole), err)
	}
	for name := range tree(t, c.root) {
		if strings.Contains(name, restoreStagePrefix) {
			t.Errorf("%s stayed", name)
		}
	}
}

// The agent works while its files are added.
func TestFilesThatAppearMeanwhileStay(t *testing.T) {
	c := newShellCrew(t)
	outside := t.TempDir()
	c.write(t, "/workspace/dir/kept.txt", "today", 0o644)
	c.before = func() {
		c.before = nil
		c.write(t, "/workspace/new.txt", "written meanwhile", 0o600)
		if err := os.Rename(c.root+"/workspace/dir", c.root+"/workspace/moved"); err != nil {
			t.Error(err)
		}
		if err := os.Symlink(outside, c.root+"/workspace/dir"); err != nil {
			t.Error(err)
		}
	}
	files, err := addAlpha(t, c, false,
		payloadEntry{name: "workspace/alpha/new.txt", body: []byte("backup")},
		payloadEntry{name: "workspace/alpha/dir/lost.txt", body: []byte("backup")},
		payloadEntry{name: "workspace/alpha/free.txt", body: []byte("backup")})
	if err != nil {
		t.Fatal(err)
	}
	if files.Added != 1 || files.Kept != 2 {
		t.Errorf("reported %+v", files)
	}
	now := tree(t, c.root+"/workspace")
	if now["/new.txt"] != "-rw------- written meanwhile" || !strings.HasSuffix(now["/free.txt"], " backup") {
		t.Errorf("files are %q", now)
	}
	if left := tree(t, outside); len(left) != 0 {
		t.Errorf("a symlink led the restore outside: %q", left)
	}
}

// A container that cannot answer stops the restore before any file.
func TestFilesNeedAKnownState(t *testing.T) {
	c := newShellCrew(t)
	if err := os.RemoveAll(c.root + "/output"); err != nil {
		t.Fatal(err)
	}
	_, err := addAlpha(t, c, false,
		payloadEntry{name: "workspace/alpha/lost.txt", body: []byte("backup")},
		payloadEntry{name: "memory/alpha/report.txt", body: []byte("backup")})
	if !errors.Is(err, ErrRestorePreflight) {
		t.Fatalf("got %v", err)
	}
	if now := tree(t, c.root+"/workspace"); len(now) != 0 {
		t.Errorf("files were added all the same: %q", now)
	}
}

// Only what a restore made itself is its own to remove. A name proves nothing.
func TestRestoreLeavesFilesThatOnlyLookLikeItsOwn(t *testing.T) {
	for _, copies := range []bool{false, true} {
		c := newShellCrew(t)
		c.copies = copies
		id := strings.Repeat("ab", 16)
		for _, dir := range []string{"/workspace", "/workspace/dir", "/crew/shared/.memory"} {
			c.write(t, dir+"/.crewship-restore-probe", "mine", 0o600)
			c.write(t, dir+"/.crewship-restore/notes.txt", "mine", 0o640)
			c.write(t, dir+"/.crewship-restore-part/large.bin", "mine", 0o604)
			// No marker, one of another folder, and one that is a link.
			c.write(t, dir+"/"+restoreStagePrefix+id+"/files/a.txt", "mine", 0o600)
			c.write(t, dir+"/"+restoreStagePrefix+strings.Repeat("cd", 16)+"/restore-id", "crewship restore "+id+"\n", 0o600)
			linked := strings.Repeat("ef", 16)
			c.write(t, dir+"/marker", "crewship restore "+linked+"\n", 0o600)
			c.write(t, dir+"/"+restoreStagePrefix+linked+"/a.txt", "mine", 0o600)
			if err := os.Symlink("../marker", c.root+dir+"/"+restoreStagePrefix+linked+"/restore-id"); err != nil {
				t.Fatal(err)
			}
		}
		before := tree(t, c.root)
		files, err := addAlpha(t, c, false,
			payloadEntry{name: "workspace/alpha/lost.txt", body: []byte("lost")},
			payloadEntry{name: "workspace/alpha/dir/lost.txt", body: []byte("lost")},
			payloadEntry{name: "workspace/alpha/.crewship-restore/notes.txt", body: []byte("backup")},
			payloadEntry{name: "workspace/alpha/.crewship-restore/lost.txt", body: []byte("lost")},
			payloadEntry{name: "crew/alpha/shared/.memory/lost.md", body: []byte("lost")})
		if err != nil || files.Added != 4 || files.Kept != 1 {
			t.Fatalf("copies %t: %+v, %v", copies, files, err)
		}
		now := tree(t, c.root)
		for name, was := range before {
			if now[name] != was {
				t.Errorf("copies %t: %s changed from %q to %q", copies, name, was, now[name])
			}
		}
		if len(now) != len(before)+4 {
			t.Errorf("copies %t: %d entries became %d, want 4 more", copies, len(before), len(now))
		}
	}
}

// A folder that has the very name of the stage is not the restore's.
func TestRestoreStopsAtAFolderWithItsName(t *testing.T) {
	c := newShellCrew(t)
	plan, err := planCrewFiles(t.Context(), c, "box", "alpha", "alpha",
		acceptanceRestorePayload(t, []payloadEntry{{name: "workspace/alpha/lost.txt", body: []byte("lost")}}), false)
	if err != nil {
		t.Fatal(err)
	}
	c.write(t, "/workspace/"+plan.stage+"/mine.txt", "mine", 0o600)
	before := tree(t, c.root)
	if err := plan.add(t.Context()); err == nil {
		t.Error("the restore took the folder")
	}
	if now := tree(t, c.root); !maps.Equal(before, now) {
		t.Errorf("before %q\nafter  %q", before, now)
	}
}

// The report counts what was added, not what was planned.
func TestMemoryThatAppearsMeanwhileIsNotReported(t *testing.T) {
	c := newShellCrew(t)
	c.write(t, "/crew/shared/.memory/kept.md", "today", 0o644)
	c.before = func() {
		c.before = nil
		c.write(t, "/crew/shared/.memory/first.md", "written meanwhile", 0o600)
		c.write(t, "/crew/shared/.memory/topic/today.md", "written meanwhile", 0o600)
	}
	files, err := addAlpha(t, c, false,
		payloadEntry{name: "crew/alpha/shared/.memory/first.md", body: []byte("backup")},
		payloadEntry{name: "crew/alpha/shared/.memory/second.md", body: []byte("backup")},
		payloadEntry{name: "crew/alpha/shared/.memory/topic/third.md", body: []byte("backup")})
	if err != nil {
		t.Fatal(err)
	}
	if files.Added != 2 || files.Kept != 1 || files.Memory != 2 || strings.Join(files.MemoryFiles, " ") != "shared/.memory/second.md shared/.memory/topic/third.md" {
		t.Errorf("reported %+v", files)
	}
}

// A folder shared from a Mac drops setgid without an error.
func TestMemoryFoldersComeBackWhereSetgidIsDropped(t *testing.T) {
	note := payloadEntry{name: "crew/alpha/agents/robin/.memory/daily/note.md", body: []byte("remember")}
	for mode, comesBack := range map[string]bool{"775": true, "755": false} {
		t.Run(mode, func(t *testing.T) {
			c := newShellCrew(t)
			c.memoryMode = mode
			files, err := addAlpha(t, c, false, note)
			body, readErr := os.ReadFile(c.root + "/crew/agents/robin/.memory/daily/note.md")
			if !comesBack {
				if !errors.Is(err, ErrRestorePreflight) || readErr == nil {
					t.Fatalf("a memory folder closed to its group was accepted: %v, %q", err, body)
				}
				return
			}
			if err != nil || readErr != nil || string(body) != "remember" || files.Memory != 1 {
				t.Fatalf("the memory did not come back: %v, %v, %q, %+v", err, readErr, body, files)
			}
			info, err := os.Stat(c.root + "/crew/agents/robin/.memory/daily/note.md")
			if err != nil || info.Mode().Perm()&0o060 != 0o060 {
				t.Fatalf("the agents cannot change the memory: %v, %v", info.Mode(), err)
			}
		})
	}
}

func TestMemoryComesBackOpenToItsGroup(t *testing.T) {
	c := newShellCrew(t)
	c.write(t, "/crew/agents/robin/.memory/kept.md", "today", 0o600)
	files, err := addAlpha(t, c, false,
		payloadEntry{name: "crew/alpha/agents/robin/.memory/kept.md", body: []byte("old")},
		payloadEntry{name: "crew/alpha/agents/robin/.memory/daily/note.md", body: []byte("remember")},
		payloadEntry{name: "crew/alpha/agents/robin/plain.txt", body: []byte("not memory")})
	if err != nil || files.Memory != 1 {
		t.Fatalf("%v, %+v", err, files)
	}
	got := tree(t, c.root+"/crew/agents/robin")
	for name, want := range map[string]string{
		"/.memory/kept.md":       "-rw------- today",
		"/.memory/daily":         "dgrwxrwxr-x",
		"/.memory/daily/note.md": "-rw-rw-r-- remember",
		"/plain.txt":             "-rw-r--r-- not memory",
	} {
		if got[name] != want {
			t.Errorf("%s is %q, want %q", name, got[name], want)
		}
	}
}

// The crew lives and an agent of it stays in the trash. The folders of that
// agent are left out, and what the crew shares comes back.
func TestRestoreLeavesOutTheFilesOfAnAgentInTheTrash(t *testing.T) {
	c := newShellCrew(t)
	c.write(t, "/crew/agents/dan/.memory/today.md", "today", 0o644)
	payload := acceptanceRestorePayload(t, []payloadEntry{
		{name: "crew/alpha/agents/dan/.memory/lost.md", body: []byte("dan")},
		{name: "crew/alpha/agents/dan/.claude.json", body: []byte("dan")},
		{name: "crew/alpha/runs/dan/run/state.json", body: []byte("dan")},
		{name: "crew/alpha/agents/dan-before/.memory/lost.md", body: []byte("dan")},
		{name: "memory/alpha/dan-before/report.txt", body: []byte("dan")},
		{name: "crew/alpha/agents/nobody/.memory/lost.md", body: []byte("dan")},
		{name: "memory/alpha/nobody/report.txt", body: []byte("dan")},
		{name: "memory/alpha/alpha/mission-1/progress.jsonl", body: []byte("shared")},
		{name: "memory/alpha/report.txt", body: []byte("shared")},
		{name: "memory/alpha/dan/attachments/file.txt", body: []byte("dan")},
		{name: "crew/alpha/agents/danny/.memory/lost.md", body: []byte("danny")},
		{name: "crew/alpha/shared/.memory/lost.md", body: []byte("shared")},
		{name: "memory/alpha/danny/report.txt", body: []byte("danny")},
		{name: "workspace/alpha/dan/lost.txt", body: []byte("shared")},
	})
	payload.trash = &keptTrash{filesStay: map[string]map[string]bool{"alpha": {"dan": true, "dan-before": true}},
		filesKnown: map[string]map[string]bool{"alpha": {"dan": true, "dan-before": true, "danny": true}}, filesUnclear: map[string]bool{}}
	before := tree(t, c.root)
	for _, dry := range []bool{true, false} {
		plan, err := planCrewFiles(t.Context(), c, "box", "alpha", "alpha", payload, dry)
		if err != nil {
			t.Fatal(err)
		}
		if plan.files.Added != 6 || plan.files.Kept != 0 {
			t.Errorf("dry run %t: %+v", dry, plan.files)
		}
		if !dry {
			if err := plan.add(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
	}
	if said := payload.trash.unclear(); len(said) != 1 || !slices.Equal(said[0].Names, []string{"alpha: agents/nobody", "alpha: output/nobody"}) {
		t.Errorf("folders nobody knows: %+v", said)
	}
	for name, content := range tree(t, c.root) {
		if _, was := before[name]; !was && content == "dan" && !strings.HasPrefix(name, "/workspace/") {
			t.Errorf("%s came back: %s", name, content)
		}
	}
}
