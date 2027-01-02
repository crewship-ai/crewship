package backup

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
)

// CrewFiles is what a restore does with one crew's files: it adds the missing
// ones, also those deleted since the backup, and leaves every other alone.
type CrewFiles struct {
	Crew   string `json:"crew"`
	Added  int    `json:"added"`
	Kept   int    `json:"kept"` // here already, whatever they hold today
	Memory int    `json:"memory_added"`
	// MemoryFiles names some of the memory that comes back.
	MemoryFiles []string `json:"memory_files"`
}

const memoryFilesShown = 20

func (f CrewFiles) String() string {
	s := fmt.Sprintf("crew %s: %d missing files, also those deleted since the backup; %d that are here stay as they are", f.Crew, f.Added, f.Kept)
	if f.Memory > 0 {
		s += fmt.Sprintf("; agent memory that comes back: %d (%s", f.Memory, strings.Join(f.MemoryFiles, ", "))
		if f.Memory > len(f.MemoryFiles) {
			s += ", …"
		}
		s += ")"
	}
	return s
}

// execInputOps is what adding files needs beside DockerOps.
type execInputOps interface {
	ExecWithInput(ctx context.Context, containerID, user string, cmd []string, content io.Reader) (int, []byte, error)
}

// A restore prepares the files of one section in a folder of its own, named
// after a random id, which no other file has. The folder says so inside, and
// only that makes it a leftover that a later restore may remove.
const (
	restoreStagePrefix = ".crewship-restore-"
	restoreStageFiles  = "files"
)

func newRestoreStage() (string, error) {
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return "", err
	}
	return restoreStagePrefix + hex.EncodeToString(id), nil
}

// Names come on stdin. One character for each: l symlink, d directory, f
// anything else, - nothing.
const statusScript = `cd -- "$1" || exit 3
xargs -0 sh -c 'for p; do if [ -L "./$p" ]; then printf l; elif [ -d "./$p" ]; then printf d; elif [ -e "./$p" ]; then printf f; else printf %s -; fi; done' sh`

// A directory without write permission, such as a Go module cache, cannot be
// emptied before it gets one. No {} here: it runs inside a find.
const clearStage = `clear() { if [ -L "$1" ] || [ ! -d "$1" ]; then rm -f -- "$1"; else chmod -R u+w -- "$1"; rm -rf -- "$1"; fi; }
`

// clearLeftovers removes what restores that were interrupted left under $1. A
// folder counts only when its marker names the id in its own name.
const clearLeftovers = `find "$1" -type d -name '.crewship-restore-????????????????????????????????' -prune -exec sh -c '
` + clearStage + `
for d; do
  m=$d/restore-id
  if [ -f "$m" ] && [ ! -L "$m" ] && [ "$(cat -- "$m")" = "crewship restore ${d##*/.crewship-restore-}" ]; then clear "$d"; fi
done' sh {} + 2>/dev/null || :`

// stageFunction makes a folder nobody else has. One that is there already is an
// error and stays.
const stageFunction = clearStage + `stage() {
  mkdir -m 700 -- "$1"
  { printf "%s\n" "crewship restore ${1##*/.crewship-restore-}" >"$1/restore-id" && mkdir -m 700 -- "$1/files"; } || { clear "$1"; exit 6; }
}
`

const openStageScript = `set -eu
` + stageFunction + `stage "$1"`

// The agent and the memory writer share a crew's memory through the group. A
// new folder does not hand its group down on every disk, so each file gets the
// group and its access here, before it takes its place.
const shareMemoryScript = `set -eu
find "$1" -type f -exec chgrp 1002 {} + -exec chmod g+rw {} +
closed=$(find "$1" -type f \( ! -group 1002 -o ! -perm -060 \) -print)
[ -z "$closed" ] || { echo "memory files stay closed to their group: $closed" >&2; exit 7; }`

// Each missing file or directory appears at once and complete, by a rename
// that never replaces anything. An interrupted restore therefore leaves only
// whole files, and running it again adds the rest. The directory is entered
// before anything moves into it and has to be the one that was asked for, so
// no symlink leads out. After a NUL it names the files that were not added,
// because something took their place meanwhile.
const placeStageScript = `set -eu
` + stageFunction + `D=$1; S=$2/files; part=$3
dev=$(stat -c %d -- "$S")
move() { mv -nT -- "$1" "./$2" || [ -e "./$2" ] || [ -L "./$2" ]; }
place() {
  mode=
  if [ -d "$1" ] && [ ! -L "$1" ] && [ ! -w "$1" ]; then mode=$(stat -c %a -- "$1"); chmod u+w -- "$1"; fi
  if [ "$2" = "$dev" ]; then move "$1" "$3"
  else
    stage "./$part"; cp -a -- "$1" "./$part/files/file"; move "./$part/files/file" "$3"
    if [ ! -e "./$part/files/file" ] && [ ! -L "./$part/files/file" ]; then clear "$1"; fi
    clear "./$part"
  fi
  if [ -n "$mode" ] && [ ! -e "$1" ]; then chmod "$mode" -- "./$3"; fi
}
merge() {
  cd -P -- "$D$1"
  [ "$(pwd -P)" = "$D$1" ] || { echo "$D$1 is not the directory it was" >&2; exit 5; }
  here=$(stat -c %d .)
  for s in "$S$1"/* "$S$1"/.[!.]* "$S$1"/..?*; do
    [ -e "$s" ] || [ -L "$s" ] || continue
    n=${s##*/}
    if [ ! -e "./$n" ] && [ ! -L "./$n" ]; then place "$s" "$here" "$n"; fi
    if [ -d "$s" ] && [ ! -L "$s" ] && [ -d "./$n" ] && [ ! -L "./$n" ]; then ( merge "$1/$n" ); fi
  done
}
( merge "" )
cd -- "$S"
printf "\0"
find . ! -type d -print0
cd /
clear "$2"`

// missingFiles is what of one section goes into the container.
type missingFiles struct {
	drop map[string]bool
	// contentOf gives the content of a file that stays to the first missing
	// hard link to it, and firstLink the others to that link.
	contentOf, firstLink map[string]string
	entries, kept        int
	names                []string
}

func cleanEntry(name string) string { return path.Clean(strings.TrimPrefix(name, "./")) }

// planMissing reads a section and asks the container what is there already. A
// path that exists stays, whatever it is, with everything below it unless both
// are directories. What leave names is left out as if it stayed.
func planMissing(ctx context.Context, ops execInputOps, containerID string, spec ExtractSpec, r io.Reader, leave func(name string, dir bool) bool) (*missingFiles, error) {
	type entry struct {
		name, link string
		dir        bool
	}
	var entries []entry
	asked, folders := map[string]bool{}, map[string]bool{}
	var ask []string
	tr := newRestoreTarReader(ctx, r)
	defer tr.Close()
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		e := entry{name: cleanEntry(h.Name), dir: h.Typeflag == tar.TypeDir}
		if e.name == "." {
			continue
		}
		if h.Typeflag == tar.TypeLink {
			e.link = cleanEntry(h.Linkname)
		}
		entries = append(entries, e)
		folders[e.name] = folders[e.name] || e.dir
		folders[path.Dir(e.name)] = true
		for p := e.name; p != "." && p != "/" && !asked[p]; p = path.Dir(p) {
			asked[p] = true
			ask = append(ask, p)
		}
	}
	p := &missingFiles{drop: map[string]bool{}, contentOf: map[string]string{}, firstLink: map[string]string{}}
	if len(entries) == 0 {
		return p, nil
	}
	var in bytes.Buffer
	for _, name := range ask {
		in.WriteString(name)
		in.WriteByte(0)
	}
	code, out, err := ops.ExecWithInput(ctx, containerID, spec.User, []string{"sh", "-c", statusScript, "sh", spec.Dest}, &in)
	if err != nil {
		return nil, err
	}
	if code != 0 || len(out) != len(ask) || len(bytes.Trim(out, "ldf-")) != 0 {
		return nil, fmt.Errorf("cannot tell which files are in %s already (exit %d): %s", spec.Dest, code, strings.TrimSpace(string(out[:min(len(out), 300)])))
	}
	there := make(map[string]byte, len(ask))
	for i, name := range ask {
		there[name] = out[i]
	}
	stays := func(name string) bool {
		if there[name] != '-' || leave(name, folders[name]) {
			return true
		}
		for d := path.Dir(name); d != "." && d != "/"; d = path.Dir(d) {
			if there[d] == 'l' || there[d] == 'f' {
				return true
			}
		}
		return false
	}
	p.entries = len(entries)
	for _, e := range entries {
		switch {
		case stays(e.name):
			p.drop[e.name] = true
			if !e.dir && !(there[e.name] == '-' && leave(e.name, e.dir)) {
				p.kept++
			}
			continue
		case e.dir:
			continue
		}
		p.names = append(p.names, e.name)
		if e.link != "" && stays(e.link) {
			if first, ok := p.contentOf[e.link]; ok {
				p.firstLink[e.name] = first
			} else {
				p.contentOf[e.link] = e.name
			}
		}
	}
	return p, nil
}

// tar is the section without what stays. It names a file by the link that
// takes its content when the file itself stays.
func (p *missingFiles) tar(r io.ReadCloser, ctx context.Context) io.ReadCloser {
	return filterTar(r, func(h *tar.Header) bool {
		name := cleanEntry(h.Name)
		if name == "." {
			return false
		}
		if h.Typeflag == tar.TypeLink {
			target := cleanEntry(h.Linkname)
			if p.contentOf[target] == name {
				return false
			}
			if first, ok := p.firstLink[name]; ok {
				h.Linkname = first
				delete(h.PAXRecords, "linkpath")
			}
		} else if link, ok := p.contentOf[name]; ok && h.Typeflag == tar.TypeReg {
			h.Name = link
			delete(h.PAXRecords, "path")
			return true
		}
		return !p.drop[name]
	}, ctx)
}

// crewFilesPlan is what a restore adds to one crew.
type crewFilesPlan struct {
	containerID string
	docker      DockerOps
	ops         execInputOps
	stage       string // the name of its folder
	sections    []plannedSection
	// files says what is planned, and once finished what was done.
	files              CrewFiles
	added              int
	started, completed bool
}

type plannedSection struct {
	restoreSection
	plan *missingFiles
	in   string // where the stage goes
}

// count sets the files of the plan without those that something else took the
// place of, by section.
func (p *crewFilesPlan) count(taken map[string]map[string]bool) {
	p.files = CrewFiles{Crew: p.files.Crew, MemoryFiles: []string{}}
	for _, s := range p.sections {
		p.files.Kept += s.plan.kept
		for _, name := range s.plan.names {
			if taken[s.name][name] {
				p.files.Kept++
				continue
			}
			p.files.Added++
			if isMemoryEntry(name) {
				p.files.Memory++
				if len(p.files.MemoryFiles) < memoryFilesShown {
					p.files.MemoryFiles = append(p.files.MemoryFiles, name)
				}
			}
		}
	}
}

// planCrewFiles finds a crew's missing files and checks that its running
// container takes them. It adds none: a restore plans every crew before it
// changes the first. A dry run only counts.
func planCrewFiles(ctx context.Context, docker DockerOps, containerID, bundleSlug, slug string, payload *ExtractedPayload, dryRun bool) (*crewFilesPlan, error) {
	ops, ok := docker.(execInputOps)
	if !ok {
		return nil, fmt.Errorf("%w for crew %s: this container runtime cannot say which files are there already", ErrRestorePreflight, slug)
	}
	stage, err := newRestoreStage()
	if err != nil {
		return nil, err
	}
	p := &crewFilesPlan{containerID: containerID, docker: docker, ops: ops, stage: stage, files: CrewFiles{Crew: slug}}
	var problems []string
	for _, s := range crewRestoreSections(ctx, bundleSlug, payload) {
		r, ok, err := s.open()
		if err != nil {
			return nil, fmt.Errorf("%w for crew %s: %s: %w", ErrRestorePreflight, slug, s.name, err)
		}
		if !ok {
			continue
		}
		plan, err := planMissing(ctx, ops, containerID, s.spec, r, func(name string, dir bool) bool { return payload.trash.skipsFile(bundleSlug, s.name, name, dir) })
		_ = r.Close()
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %s: %v", s.name, restorePreflightRemediation(s.spec.Dest, slug), err))
			continue
		}
		if plan.entries > 0 {
			p.sections = append(p.sections, plannedSection{restoreSection: s, plan: plan, in: s.spec.Dest})
		}
	}
	p.count(nil)
	for i := range p.sections {
		s := &p.sections[i]
		if len(problems) > 0 || dryRun || len(s.plan.names) == 0 {
			continue
		}
		r, _, err := s.open()
		if err != nil {
			return nil, err
		}
		filtered := s.plan.tar(r, ctx)
		dirs, paths, err := sectionWriteDirs(filtered, ctx)
		_ = filtered.Close()
		if err == nil && s.name == "crew-memory" {
			// Only the memory folders are open to the memory writer.
			if err = prepareRestoreMemoryDirs(ctx, docker, containerID, dirs, false); err == nil {
				first := ""
				for dir := range dirs {
					if first == "" || dir < first {
						first = dir
					}
				}
				s.in = path.Join(s.spec.Dest, first)
			}
		}
		if err == nil {
			probe := s.spec
			// Folders that are here keep their times and permissions.
			probe.PreserveModes, probe.PreserveTimes, probe.UnlinkFirst = false, false, true
			err = probeWritable(ctx, docker, containerID, slug, probe, dirs, paths)
		}
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", s.name, err))
		}
	}
	if len(problems) > 0 {
		return nil, fmt.Errorf("%w for crew %s (no files were added to any crew): %s", ErrRestorePreflight, slug, strings.Join(problems, "; "))
	}
	return p, nil
}

// add puts the planned files into the container. Nothing that is there changes,
// neither its content nor its owner or permissions.
func (p *crewFilesPlan) add(ctx context.Context) error {
	taken := map[string]map[string]bool{}
	for _, s := range p.sections {
		if _, err := p.run(ctx, s, clearLeftovers, s.spec.Dest); err != nil {
			return fmt.Errorf("backup: add files of crew %s: %s: %w", p.files.Crew, s.name, err)
		}
		if len(s.plan.names) == 0 {
			continue
		}
		p.started = true
		left, err := p.addSection(ctx, s)
		if err != nil {
			return fmt.Errorf("backup: add files of crew %s: %s: %w", p.files.Crew, s.name, err)
		}
		taken[s.name] = left
		p.added += len(s.plan.names) - len(left)
	}
	p.count(taken)
	p.completed = true
	return nil
}

func (p *crewFilesPlan) run(ctx context.Context, s plannedSection, script string, args ...string) ([]byte, error) {
	code, out, err := p.ops.ExecWithInput(ctx, p.containerID, s.spec.User, append([]string{"sh", "-c", script, "sh"}, args...), strings.NewReader(""))
	if err == nil && code != 0 {
		err = fmt.Errorf("exit %d: %s", code, strings.TrimSpace(string(out[:min(len(out), 2000)])))
	}
	return out, err
}

func (p *crewFilesPlan) addSection(ctx context.Context, s plannedSection) (left map[string]bool, err error) {
	stage := path.Join(s.in, p.stage)
	if _, err := p.run(ctx, s, openStageScript, stage); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_, _ = p.run(context.WithoutCancel(ctx), s, clearLeftovers, s.spec.Dest)
		}
	}()
	r, _, err := s.open()
	if err != nil {
		return nil, err
	}
	filtered := s.plan.tar(r, ctx)
	into := s.spec
	into.Dest, into.UnlinkFirst = path.Join(stage, restoreStageFiles), false
	err = p.docker.CopyToPath(ctx, p.containerID, into, &restoreReadGuard{ctx: ctx, r: filtered, b: readBudget(ctx), decoded: true, generated: true})
	_ = filtered.Close()
	if err != nil {
		return nil, err
	}
	if s.name == "crew-memory" {
		if _, err := p.run(ctx, s, shareMemoryScript, into.Dest); err != nil {
			return nil, err
		}
	}
	// A copy to another disk is prepared beside its place, in a folder with an
	// id of its own.
	part, err := newRestoreStage()
	if err != nil {
		return nil, err
	}
	out, err := p.run(ctx, s, placeStageScript, s.spec.Dest, stage, part)
	if err != nil {
		return nil, err
	}
	// Warnings come before the first NUL.
	_, names, ok := bytes.Cut(out, []byte{0})
	if !ok {
		return nil, errors.New("the container did not say which files were added")
	}
	left = map[string]bool{}
	for _, name := range bytes.Split(names, []byte{0}) {
		if len(name) > 0 {
			left[cleanEntry(string(name))] = true
		}
	}
	return left, nil
}

// filesAddedBefore says what a restore that failed already added, crew by crew.
// It is err itself while no crew was touched.
func filesAddedBefore(plans []*crewFilesPlan, err error) error {
	if err == nil {
		return nil
	}
	var crews []string
	touched, added := false, 0
	for _, p := range plans {
		planned := 0
		for _, s := range p.sections {
			planned += len(s.plan.names)
		}
		touched = touched || p.started
		added += p.added
		switch {
		case p.completed:
			crews = append(crews, fmt.Sprintf("crew %s: complete, %d files added", p.files.Crew, p.files.Added))
		case p.started:
			crews = append(crews, fmt.Sprintf("crew %s: incomplete, at least %d of %d files added", p.files.Crew, p.added, planned))
		default:
			crews = append(crews, fmt.Sprintf("crew %s: no files added", p.files.Crew))
		}
	}
	if !touched {
		return err
	}
	// A section that broke off does not say what it added.
	files := "crew files were already added"
	if added == 0 {
		files = "crew files may have been added"
	}
	return fmt.Errorf("%w. The restore is incomplete: the database is as it was, but %s (%s). Each added file is whole and no file that was here changed. Run the same restore again to add the rest", err, files, strings.Join(crews, "; "))
}
