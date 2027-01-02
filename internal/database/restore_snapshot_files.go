package database

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/crewship-ai/crewship/internal/diskusage"
	"github.com/crewship-ai/crewship/internal/safepath"
)

// An older server deletes files that its database does not name: attachments
// as soon as it starts, files of pages after an hour, memory versions with its
// daily cleanup. After a restore the database does not name what came after
// the snapshot, so those files are copied aside before the database is
// replaced. The copy of the replaced database alone would have the rows and
// not the content.

// SnapshotFileOptions says where the server keeps its files and what the
// administrator has checked. An empty root means that the configuration does
// not have that store.
type SnapshotFileOptions struct {
	Storage string // storage.base_path
	Memory  string // storage.memory_root
	Pages   string // storage.page_projects_path

	// MissingChecked goes on although no file of a store is where the
	// configuration says.
	MissingChecked bool

	// BeforeSwap runs last, after the copying, and can still stop the restore.
	BeforeSwap func() error
}

// SnapshotFiles is what the older server would delete.
type SnapshotFiles struct {
	Items   []SnapshotFileItems `json:"items"`
	Files   int                 `json:"files"`
	Bytes   int64               `json:"bytes"`
	Dir     string              `json:"directory"`     // where the copies are
	Missing []string            `json:"missing"`       // named by the current database, not on the disk today
	Damaged []string            `json:"damaged"`       // copied, but the content is not what the name says
	NoFile  int                 `json:"without_files"` // attachments of the snapshot whose file is gone
	Links   []string            `json:"links"`         // in a copied folder of a chat; a link is not copied
}

// SnapshotFileItems counts the things of one kind that would lose a file. Two
// of them can share one file.
type SnapshotFileItems struct {
	Kind  string `json:"kind"`
	Count int    `json:"count"`
}

const (
	storeStorage = "storage"
	storeMemory  = "memory"
	storePages   = "pages"

	snapshotFilesInfix    = ".files-before-restore-"
	snapshotFilesManifest = "manifest.json"
	snapshotFilesFormat   = 1
)

// storedFile is one file, or one directory to keep whole, inside a store.
type storedFile struct {
	Store  string `json:"store"`
	Path   string `json:"path"` // slash-separated, below the root of the store
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256,omitempty"`
	Exec   bool   `json:"executable,omitempty"`

	digest string // what the content must be, where the name says it
}

func (f storedFile) name() string { return f.Store + "/" + f.Path }

type snapshotFilesPlan struct {
	report SnapshotFiles
	files  []storedFile
	dirs   []storedFile
	rows   []string // what decided, from both databases
	id     string
}

type filesManifest struct {
	Format   int          `json:"format"`
	ID       string       `json:"id"`
	Database string       `json:"database"`
	Snapshot string       `json:"snapshot"`
	Dirs     []storedFile `json:"directories"`
	Files    []storedFile `json:"files"`
	Missing  []string     `json:"missing"`
	Damaged  []string     `json:"damaged"`
	Links    []string     `json:"links"`
}

// PlanSnapshotFiles says what RestoreSnapshotReport would copy aside. It
// changes nothing.
func PlanSnapshotFiles(dbPath, snapshotPath string, options SnapshotFileOptions) (SnapshotFiles, error) {
	plan, err := planSnapshotFiles(dbPath, snapshotPath, options)
	return plan.report, err
}

func planSnapshotFiles(dbPath, snapshotPath string, options SnapshotFileOptions) (snapshotFilesPlan, error) {
	var plan snapshotFilesPlan
	for _, name := range []string{dbPath, snapshotPath} {
		if _, err := os.Stat(name); err != nil { // opening a missing file would create it
			return plan, err
		}
	}
	current, err := sql.Open("sqlite", currentPath(dbPath)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return plan, err
	}
	defer current.Close()
	current.SetMaxOpenConns(1)
	snapshot, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: snapshotPath, RawQuery: "mode=ro&immutable=1"}).String())
	if err != nil {
		return plan, err
	}
	defer snapshot.Close()
	snapshot.SetMaxOpenConns(1)

	today, err := readFileRefs(current)
	if err != nil {
		return plan, fmt.Errorf("files of the current database: %w", err)
	}
	old, err := readFileRefs(snapshot)
	if err != nil {
		return plan, fmt.Errorf("files of the snapshot: %w", err)
	}
	lost, trees := map[string]storedFile{}, map[string]storedFile{}
	counts := map[string]int{}
	for _, ref := range today.refs {
		if ref.kept(old) {
			continue
		}
		counts[ref.kind]++
		for _, file := range ref.files {
			lost[file.name()] = file
		}
	}
	// The older server first drops old revisions by its limits and then deletes
	// what is left without a row, and it rewrites the repositories. So what the
	// snapshot has is no promise, and the files of pages are copied whole.
	if len(today.pages) > 0 {
		counts[kindPages] = len(today.pages)
		tree := storedFile{Store: storePages, Path: "."}
		trees[tree.name()] = tree
	}
	for _, chat := range old.chats {
		trees[chat.name()] = chat
	}

	stores, err := openStores(options)
	if err != nil {
		return plan, err
	}
	defer stores.close()
	found := map[string]bool{}
	for _, name := range sortedKeys(lost) {
		file := lost[name]
		info, err := stores.stat(file)
		if errors.Is(err, fs.ErrNotExist) {
			plan.report.Missing = append(plan.report.Missing, name)
			continue
		}
		if err != nil {
			return plan, fmt.Errorf("read %s: %w", name, err)
		}
		found[file.Store] = true
		file.Size, file.Exec = info.Size(), info.Mode()&0o100 != 0
		plan.files = append(plan.files, file)
	}
	picked := map[string]storedFile{}
	for _, file := range plan.files {
		picked[file.name()] = file
	}
	for _, name := range sortedKeys(trees) {
		tree := trees[name]
		files, dirs, links, err := stores.walk(tree)
		if errors.Is(err, fs.ErrNotExist) {
			continue // the files of pages that are missing are named below
		}
		if err != nil {
			return plan, fmt.Errorf("read %s: %w", name, err)
		}
		if tree.Store == storePages {
			if len(links) > 0 { // the server never makes one, and the copy would not open
				return plan, fmt.Errorf("%s is not a regular file", links[0])
			}
		} else if len(files) > 0 {
			counts[kindChats]++
		}
		plan.dirs, plan.report.Links = append(plan.dirs, dirs...), append(plan.report.Links, links...)
		for _, file := range files {
			if _, have := picked[file.name()]; !have {
				picked[file.name()] = file
			}
		}
	}
	repositories := map[string]bool{}
	for _, dir := range plan.dirs {
		repositories[dir.name()] = true
	}
	for _, id := range sortedKeys(today.pages) {
		page := today.pages[id]
		for _, set := range []map[string]storedFile{page.sources, page.artifacts} {
			for _, named := range set {
				// The name is not a digest of the bytes in the file, so only
				// the server can say whether the content is right.
				if _, have := picked[named.name()]; have {
					found[storePages] = true
				} else if !slices.Contains(plan.report.Missing, named.name()) {
					plan.report.Missing = append(plan.report.Missing, named.name())
				}
			}
		}
		if repo := storePages + "/" + path.Join(page.ns, "git", hexDigest(id)); len(page.commits) > 0 && !repositories[repo] {
			plan.report.Missing = append(plan.report.Missing, repo)
		} else if len(page.commits) > 0 {
			found[storePages] = true
		}
	}
	slices.Sort(plan.report.Missing)
	plan.files = plan.files[:0]
	for _, name := range sortedKeys(picked) {
		plan.files = append(plan.files, picked[name])
	}
	for _, kind := range fileKinds {
		if counts[kind] > 0 {
			plan.report.Items = append(plan.report.Items, SnapshotFileItems{kind, counts[kind]})
		}
	}
	// All of them missing is more likely a wrong path than a lost store.
	if !options.MissingChecked {
		for _, store := range []string{storeStorage, storeMemory, storePages} {
			var names []string
			for _, name := range plan.report.Missing {
				if strings.HasPrefix(name, store+"/") {
					names = append(names, name)
				}
			}
			if len(names) == 0 || found[store] {
				continue
			}
			any, err := stores.anyOf(store, today)
			if err != nil {
				return plan, err
			}
			if !any {
				return plan, &SnapshotStoreError{Store: store, Root: stores.path[store], Files: len(names)}
			}
		}
	}
	if stores.root[storeStorage] != nil {
		for _, ref := range old.refs {
			if ref.kind != kindAttachments {
				continue
			}
			for _, file := range ref.files {
				if _, err := stores.stat(file); errors.Is(err, fs.ErrNotExist) {
					plan.report.NoFile++
				} else if err != nil {
					return plan, fmt.Errorf("read %s: %w", file.name(), err)
				}
			}
		}
	}
	plan.report.Files = len(plan.files)
	for _, file := range plan.files {
		plan.report.Bytes += file.Size
	}
	if len(plan.files) == 0 {
		return plan, nil
	}

	plan.rows = append(today.lines("current"), old.lines("snapshot")...)
	return plan, stores.outside(dbPath)
}

// inventory reads every file and names the copy. The name comes from the rows
// of both databases that decide, from the content of the files and from where
// they are, so a restore that was interrupted finds its copy again, and never
// one of other content.
func (p *snapshotFilesPlan) inventory(dbPath string, stores *stores) error {
	id := sha256.New()
	fmt.Fprintf(id, "format %d\n", snapshotFilesFormat)
	for _, store := range sortedKeys(stores.path) {
		fmt.Fprintf(id, "root %s %q\n", store, stores.path[store])
	}
	for _, row := range p.rows {
		fmt.Fprintln(id, row)
	}
	for i, file := range p.files {
		size, sum, err := hashRootFile(stores.root[file.Store], file.Path)
		if err != nil {
			return fmt.Errorf("read %s: %w", file.name(), err)
		}
		if size != file.Size {
			return fmt.Errorf("%s changed while it was read", file.name())
		}
		p.files[i].SHA256 = sum
		if file.digest != "" && sum != file.digest {
			p.report.Damaged = append(p.report.Damaged, file.name())
		}
		fmt.Fprintf(id, "file %q %d %s %t\n", file.name(), size, sum, file.Exec)
	}
	for _, dir := range p.dirs {
		fmt.Fprintf(id, "directory %q\n", dir.name())
	}
	for _, name := range p.report.Missing {
		fmt.Fprintf(id, "missing %q\n", name)
	}
	p.id = hex.EncodeToString(id.Sum(nil))
	p.report.Dir = dbPath + snapshotFilesInfix + p.id[:16]
	return nil
}

// SnapshotStoreError says that no file of a store is where it should be.
type SnapshotStoreError struct {
	Store, Root string
	Files       int
}

func (e *SnapshotStoreError) Error() string {
	setting := map[string]string{storeStorage: "storage.base_path", storeMemory: "storage.memory_root", storePages: "storage.page_projects_path"}[e.Store]
	if e.Root == "" {
		return fmt.Sprintf("%d file(s) have to be copied aside, but the configuration has no %s", e.Files, setting)
	}
	return fmt.Sprintf("%d file(s) have to be copied aside, but no file that the current database names is in %s (%s)", e.Files, e.Root, setting)
}

// putFilesAside copies everything of the plan and returns only when the copy is
// complete, checked and on the disk.
func putFilesAside(dbPath, snapshotPath string, options SnapshotFileOptions) (SnapshotFiles, error) {
	plan, err := planSnapshotFiles(dbPath, snapshotPath, options)
	if err != nil {
		return plan.report, err
	}
	// What a killed attempt left counts as free space. Its name can be another
	// one when the files changed since.
	left, err := filepath.Glob(globQuote(dbPath+snapshotFilesInfix) + strings.Repeat("[0-9a-f]", 16) + ".partial")
	if err != nil {
		return plan.report, err
	}
	for _, name := range left {
		if err := os.RemoveAll(name); err != nil {
			return plan.report, err
		}
	}
	if len(plan.files) == 0 {
		return plan.report, filesFit(dbPath, snapshotPath, nil)
	}
	stores, err := openStores(options)
	if err != nil {
		return plan.report, err
	}
	defer stores.close()
	if err := plan.inventory(dbPath, stores); err != nil {
		return plan.report, err
	}
	dir := plan.report.Dir
	if _, err := os.Lstat(dir); err == nil {
		if err := checkFilesSet(dir, plan); err != nil {
			return plan.report, fmt.Errorf("the earlier copy of the files in %s is not complete: %w. Move it away and try again", dir, err)
		}
		// The rename of the earlier attempt may not be on the disk yet.
		if err := syncResetDirectory(filepath.Dir(dir)); err != nil {
			return plan.report, err
		}
		return plan.report, filesFit(dbPath, snapshotPath, nil)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return plan.report, err
	}
	if err := filesFit(dbPath, snapshotPath, plan.files); err != nil {
		return plan.report, err
	}
	partial := dir + ".partial"
	if err := os.Mkdir(partial, 0o700); err != nil {
		return plan.report, err
	}
	done := false
	defer func() {
		if !done {
			_ = os.RemoveAll(partial)
		}
	}()
	manifest := filesManifest{Format: snapshotFilesFormat, ID: plan.id, Database: dbPath, Snapshot: snapshotPath, Dirs: plan.dirs, Files: plan.files, Missing: plan.report.Missing, Damaged: plan.report.Damaged, Links: plan.report.Links}
	for _, tree := range plan.dirs {
		if err := os.MkdirAll(filepath.Join(partial, tree.Store, filepath.FromSlash(tree.Path)), 0o700); err != nil {
			return plan.report, err
		}
	}
	for _, file := range plan.files {
		if err := stores.copy(file, partial); err != nil {
			return plan.report, fmt.Errorf("copy %s aside: %w", file.name(), err)
		}
	}
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return plan.report, err
	}
	if err := writeSynced(filepath.Join(partial, snapshotFilesManifest), append(data, '\n')); err != nil {
		return plan.report, err
	}
	if err := syncDirs(partial); err != nil {
		return plan.report, err
	}
	if err := checkFilesSet(partial, plan); err != nil {
		return plan.report, fmt.Errorf("check the copy of the files: %w", err)
	}
	if err := os.Rename(partial, dir); err != nil {
		return plan.report, err
	}
	done = true
	return plan.report, syncResetDirectory(filepath.Dir(dir))
}

// checkFilesSet reads a finished copy back and compares it with its list and
// with what this restore needs.
func checkFilesSet(dir string, plan snapshotFilesPlan) error {
	var manifest filesManifest
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	data, err := root.ReadFile(snapshotFilesManifest)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		return fmt.Errorf("%s: %w", snapshotFilesManifest, err)
	}
	if manifest.Format != snapshotFilesFormat || manifest.ID != plan.id || len(manifest.Files) != len(plan.files) {
		return errors.New("it belongs to another restore")
	}
	for i, file := range manifest.Files {
		if file.name() != plan.files[i].name() || file.Size != plan.files[i].Size || file.SHA256 != plan.files[i].SHA256 {
			return fmt.Errorf("%s is not in the list", plan.files[i].name())
		}
		size, sum, err := hashRootFile(root, file.name())
		if err != nil {
			return err
		}
		if size != file.Size || sum != file.SHA256 {
			return fmt.Errorf("%s has other content than was copied", file.name())
		}
	}
	for _, tree := range plan.dirs {
		if info, err := root.Lstat(tree.name()); err != nil || !info.IsDir() {
			return fmt.Errorf("directory %s is not there", tree.name())
		}
	}
	return nil
}

// filesFit counts the copies of the database that the restore makes later too.
func filesFit(dbPath, snapshotPath string, files []storedFile) error {
	const block = 4096
	need := int64(32 << 20)
	for _, file := range files {
		need += (file.Size/block + 2) * block
	}
	for _, name := range []string{dbPath, dbPath + "-wal", dbPath + "-wal", snapshotPath, snapshotPath} { // the -wal file goes into the database and into its copy
		if info, err := os.Stat(name); err == nil {
			need += info.Size()
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	free, err := freeBytes(filepath.Dir(dbPath))
	if err != nil {
		return fmt.Errorf("read the free space for the copy of the files: %w", err)
	}
	if free < need {
		return fmt.Errorf("not enough free space in %s for the copies of the database and of %d file(s): %s needed, %s free, %s missing",
			filepath.Dir(dbPath), len(files), megabytes(need), megabytes(free), megabytes(need-free))
	}
	return nil
}

// freeBytes is replaced by tests.
var freeBytes = func(dir string) (int64, error) {
	usage, err := diskusage.Usage(dir)
	return int64(usage.FreeBytes), err
}

func megabytes(n int64) string { return fmt.Sprintf("%.1f MB", float64(n)/(1<<20)) }

// globQuote makes a path match only itself.
func globQuote(name string) string {
	var b strings.Builder
	for _, c := range name {
		if strings.ContainsRune(`*?[`, c) {
			b.WriteString("[" + string(c) + "]")
		} else {
			b.WriteRune(c)
		}
	}
	return b.String()
}

// stores are the opened roots. A path in the database never leads out of them.
type stores struct {
	root map[string]*os.Root
	path map[string]string
}

func openStores(options SnapshotFileOptions) (*stores, error) {
	s := &stores{root: map[string]*os.Root{}, path: map[string]string{storeStorage: options.Storage, storeMemory: options.Memory, storePages: options.Pages}}
	for store, name := range s.path {
		if name == "" {
			continue
		}
		root, err := os.OpenRoot(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			s.close()
			return nil, fmt.Errorf("open %s: %w", name, err)
		}
		s.root[store] = root
	}
	return s, nil
}

func (s *stores) close() {
	for _, root := range s.root {
		_ = root.Close()
	}
}

func (s *stores) stat(file storedFile) (fs.FileInfo, error) {
	root := s.root[file.Store]
	if root == nil {
		return nil, fs.ErrNotExist
	}
	info, err := root.Lstat(filepath.FromSlash(file.Path))
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("it is not a regular file")
	}
	return info, nil
}

// walk lists a directory that is kept whole. It does not follow links and names
// everything that is neither a file nor a directory.
func (s *stores) walk(tree storedFile) (files, dirs []storedFile, links []string, err error) {
	root := s.root[tree.Store]
	if root == nil {
		return nil, nil, nil, fs.ErrNotExist
	}
	if info, err := root.Lstat(filepath.FromSlash(tree.Path)); err != nil {
		return nil, nil, nil, err
	} else if !info.IsDir() {
		return nil, nil, []string{tree.name()}, nil
	}
	err = fs.WalkDir(root.FS(), tree.Path, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			dirs = append(dirs, storedFile{Store: tree.Store, Path: name})
			return nil
		}
		if !entry.Type().IsRegular() {
			links = append(links, tree.Store+"/"+name)
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		files = append(files, storedFile{Store: tree.Store, Path: name, Size: info.Size(), Exec: info.Mode()&0o100 != 0})
		return nil
	})
	return files, dirs, links, err
}

// anyOf reports whether any file of a store that the database names is there.
func (s *stores) anyOf(store string, refs fileRefs) (bool, error) {
	there := func(file storedFile) (bool, error) {
		if file.Store != store {
			return false, nil
		}
		_, err := s.stat(file)
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return err == nil, err
	}
	for _, ref := range refs.refs {
		for _, file := range ref.files {
			if ok, err := there(file); ok || err != nil {
				return ok, err
			}
		}
	}
	for _, page := range refs.pages {
		for _, set := range []map[string]storedFile{page.sources, page.artifacts} {
			for _, file := range set {
				if ok, err := there(file); ok || err != nil {
					return ok, err
				}
			}
		}
	}
	return false, nil
}

// outside refuses a place that the older server cleans.
func (s *stores) outside(dbPath string) error {
	parent, err := filepath.EvalSymlinks(filepath.Dir(dbPath))
	if err != nil {
		return err
	}
	if parent, err = filepath.Abs(parent); err != nil {
		return err
	}
	for store, below := range map[string]string{storeStorage: "attachments", storeMemory: "versions", storePages: ""} {
		if s.path[store] == "" {
			continue
		}
		cleaned, err := filepath.EvalSymlinks(filepath.Join(s.path[store], below))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if cleaned, err = filepath.Abs(cleaned); err != nil {
			return err
		}
		if rel, err := filepath.Rel(cleaned, parent); err == nil && filepath.IsLocal(rel) {
			return fmt.Errorf("the database is in %s, where the older server deletes files, so the copy cannot be beside it", cleaned)
		}
	}
	return nil
}

// copy never changes the source, not even its mode.
func (s *stores) copy(file storedFile, dir string) error {
	before, err := s.stat(file)
	if err != nil {
		return err
	}
	source, err := s.root[file.Store].Open(filepath.FromSlash(file.Path))
	if err != nil {
		return err
	}
	defer source.Close()
	info, err := source.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(before, info) {
		return errors.New("it changed while it was read")
	}
	target := filepath.Join(dir, file.Store, filepath.FromSlash(file.Path))
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	mode := fs.FileMode(0o600)
	if file.Exec {
		mode = 0o700
	}
	out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	sum := sha256.New()
	size, err := io.Copy(io.MultiWriter(out, sum), source)
	if err := errors.Join(err, out.Sync(), out.Close()); err != nil {
		return err
	}
	if size != file.Size || hex.EncodeToString(sum.Sum(nil)) != file.SHA256 {
		return errors.New("it changed while it was read")
	}
	return nil
}

func hashRootFile(root *os.Root, name string) (int64, string, error) {
	file, err := root.Open(filepath.FromSlash(name))
	if err != nil {
		return 0, "", err
	}
	defer file.Close()
	sum := sha256.New()
	size, err := io.Copy(sum, file)
	return size, hex.EncodeToString(sum.Sum(nil)), err
}

func writeSynced(name string, data []byte) error {
	file, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = file.Write(data)
	return errors.Join(err, file.Sync(), file.Close())
}

func syncDirs(dir string) error {
	return filepath.WalkDir(dir, func(name string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.IsDir() {
			return err
		}
		return syncResetDirectory(name)
	})
}

const (
	kindAttachments = "attachments"
	kindRoutines    = "files of routine runs"
	kindArtifacts   = "files of artifacts"
	kindMemory      = "memory versions"
	kindChats       = "folders of chats that were not sent"
	kindPages       = "pages"
)

var fileKinds = []string{kindAttachments, kindRoutines, kindArtifacts, kindMemory, kindChats, kindPages}

// fileRef is one row that names files. It keeps them after the restore when
// the snapshot has the same thing in keep.
type fileRef struct {
	kind  string
	files []storedFile
	keep  string // key in fileRefs.keeps
	known string // when set, only a row that the snapshot has too can lose the file
}

func (r fileRef) kept(old fileRefs) bool {
	return old.keeps[r.keep] || r.known != "" && !old.keeps[r.known]
}

type pageFiles struct {
	ns                 string
	sources, artifacts map[string]storedFile
	commits            map[string]bool
}

type fileRefs struct {
	refs  []fileRef
	keeps map[string]bool

	pages map[string]pageFiles
	chats []storedFile // folders of chats that were started and never sent
}

func readFileRefs(db *sql.DB) (fileRefs, error) {
	out := fileRefs{keeps: map[string]bool{}, pages: map[string]pageFiles{}}
	for _, read := range []func(*sql.DB, *fileRefs) error{readAttachmentRefs, readMemoryRefs, readPageRefs, readUnsentChats} {
		if err := read(db, &out); err != nil {
			return out, err
		}
	}
	return out, nil
}

// readAttachmentRefs reads the rows that keep a file in attachments/, as the
// cleanup of v0.1.0-rc.5 counts them. An upload that was not finished keeps
// nothing: the same cleanup removes its row first and then the file. Neither
// does a chat that was started and never sent.
func readAttachmentRefs(db *sql.DB, out *fileRefs) error {
	columns, err := columnsOf(db, "attachments")
	if err != nil {
		return err
	}
	if len(columns) > 0 {
		column := func(name, missing string) string {
			if columns[name] {
				return name
			}
			return missing
		}
		unsent := `''`
		if ok, err := haveTables(db, "chat_start_requests", "conversation_messages"); err != nil {
			return err
		} else if ok {
			unsent = `COALESCE((SELECT s.chat_id FROM chat_start_requests s WHERE s.chat_id=attachments.chat_id AND s.message_id IS NULL
				AND NOT EXISTS (SELECT 1 FROM conversation_messages m WHERE m.session_id=s.chat_id) LIMIT 1),'')`
		}
		query := `SELECT id,workspace_id,sha256,storage_key,owner_type='chat',` + column("state", "'stored'") + `='stored',` + column("storage", "'output'") + `='blob',` + unsent + `<>'' FROM attachments`
		err := eachRow(db, query, func(scan func(...any) error) error { // nosemgrep: gosql-sqli — columns are constants
			var id, workspace, digest, key string
			var chat, stored, blob, unsent bool
			if err := scan(&id, &workspace, &digest, &key, &chat, &stored, &blob, &unsent); err != nil {
				return err
			}
			if chat && !stored {
				return nil
			}
			if file, ok := attachmentFile(workspace, digest); ok && (!chat || blob || key == file.Path) {
				out.add(fileRef{kind: kindAttachments, files: []storedFile{file}, keep: "attachment " + file.Path}, !unsent)
				return nil
			}
			if key == "" || !filepath.IsLocal(filepath.FromSlash(key)) {
				return nil
			}
			// In the folder of the agent only an unfinished upload or an unsent
			// chat of the snapshot is cleaned, so a row it does not have is safe.
			file := storedFile{Store: storeStorage, Path: path.Clean(key), digest: digest}
			out.add(fileRef{kind: kindAttachments, files: []storedFile{file}, keep: "attachment row " + id, known: "known row " + id}, !unsent)
			return nil
		})
		if err != nil {
			return err
		}
		if err := eachRow(db, `SELECT id FROM attachments WHERE owner_type='chat' AND `+column("storage", "'output'")+`<>'blob'`, func(scan func(...any) error) error { // nosemgrep: gosql-sqli — columns are constants
			var id string
			err := scan(&id)
			out.keeps["known row "+id] = true
			return err
		}); err != nil {
			return err
		}
	}
	for _, source := range []struct{ kind, tables, query string }{
		{kindRoutines, "pipeline_run_artifacts pipeline_runs", `SELECT r.workspace_id,a.sha256 FROM pipeline_run_artifacts a JOIN pipeline_runs r ON r.id=a.run_id WHERE a.sha256<>''`},
		{kindArtifacts, "artifact_file_blobs", `SELECT workspace_id,sha256 FROM artifact_file_blobs`},
	} {
		ok, err := haveTables(db, strings.Fields(source.tables)...)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if err := eachRow(db, source.query, func(scan func(...any) error) error {
			var workspace, digest string
			if err := scan(&workspace, &digest); err != nil {
				return err
			}
			if file, ok := attachmentFile(workspace, digest); ok {
				// v0.1.0-rc.5 does not know the files of artifacts.
				out.add(fileRef{kind: source.kind, files: []storedFile{file}, keep: "attachment " + file.Path}, source.kind != kindArtifacts)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// lines are the rows that decide what is copied, in a fixed order.
func (r fileRefs) lines(from string) []string {
	var out []string
	for _, ref := range r.refs {
		for _, file := range ref.files {
			out = append(out, fmt.Sprintf("%s %s %q %q %q", from, ref.kind, file.name(), ref.keep, ref.known))
		}
	}
	for key := range r.keeps {
		out = append(out, fmt.Sprintf("%s keeps %q", from, key))
	}
	for id, page := range r.pages {
		out = append(out, fmt.Sprintf("%s page %q %q %q %q", from, id, sortedKeys(page.sources), sortedKeys(page.artifacts), sortedKeys(page.commits)))
	}
	for _, chat := range r.chats {
		out = append(out, fmt.Sprintf("%s chat %q", from, chat.name()))
	}
	slices.Sort(out)
	return out
}

func (r *fileRefs) add(ref fileRef, keeps bool) {
	r.refs = append(r.refs, ref)
	if keeps {
		r.keeps[ref.keep] = true
	}
}

func attachmentFile(workspace, digest string) (storedFile, bool) {
	if _, err := safepath.ValidateComponent(workspace); err != nil || !isDigest(digest) {
		return storedFile{}, false
	}
	return storedFile{Store: storeStorage, Path: path.Join("attachments", workspace, digest[:2], digest), digest: digest}, true
}

// readMemoryRefs compares rows, not content: the older server removes old
// versions by age, so an old row with the same content does not keep it.
func readMemoryRefs(db *sql.DB, out *fileRefs) error {
	for _, source := range []struct{ table, query string }{
		{"memory_versions", `SELECT id,sha256 FROM memory_versions`},
		{"memory_mutations", `SELECT id,target_sha256 FROM memory_mutations WHERE state IN ('intent','renamed')`},
	} {
		ok, err := haveTables(db, source.table)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if err := eachRow(db, source.query, func(scan func(...any) error) error {
			var id, digest string
			if err := scan(&id, &digest); err != nil {
				return err
			}
			if isDigest(digest) {
				file := storedFile{Store: storeMemory, Path: path.Join("versions", digest[:2], digest), digest: digest}
				out.add(fileRef{kind: kindMemory, files: []storedFile{file}, keep: source.table + " " + id + " " + digest}, true)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

func readPageRefs(db *sql.DB, out *fileRefs) error {
	for _, source := range []struct{ table, artifact, commit string }{
		{"page_project_drafts", "''", "git_commit"},
		{"page_project_revisions", "''", "git_commit"},
		{"page_project_builds", "COALESCE(t.artifact_digest,'')", ""},
		{"page_project_publications", "t.artifact_digest", "git_commit"},
	} {
		columns, err := columnsOf(db, source.table)
		if err != nil {
			return err
		}
		if len(columns) == 0 {
			continue
		}
		commit := "''"
		if columns[source.commit] {
			commit = "t." + source.commit
		}
		query := `SELECT t.page_id,p.workspace_id,t.source_digest,` + source.artifact + `,` + commit + ` FROM ` + source.table + ` t JOIN pages p ON p.id=t.page_id`
		if err := eachRow(db, query, func(scan func(...any) error) error { // nosemgrep: gosql-sqli — names are constants
			var id, workspace, digest, artifact, commit string
			if err := scan(&id, &workspace, &digest, &artifact, &commit); err != nil {
				return err
			}
			page, ok := out.pages[id]
			if !ok {
				page = pageFiles{hexDigest(workspace), map[string]storedFile{}, map[string]storedFile{}, map[string]bool{}}
				out.pages[id] = page
			}
			if isDigest(digest) {
				file := storedFile{Store: storePages, Path: path.Join(page.ns, digest+".yaml")}
				page.sources[digest] = file
			}
			if isDigest(artifact) {
				file := storedFile{Store: storePages, Path: path.Join("artifacts", page.ns, artifact+".json")}
				page.artifacts[artifact] = file
			}
			if commit != "" {
				page.commits[commit] = true
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// readUnsentChats reads the folders of chats that were started and never sent.
// The older server deletes such a chat a week after it was started, with
// everything in its folder, also what no row names.
func readUnsentChats(db *sql.DB, out *fileRefs) error {
	ok, err := haveTables(db, "chat_start_requests", "conversation_messages", "chats", "agents")
	if err != nil || !ok {
		return err
	}
	return eachRow(db, `SELECT s.chat_id,a.crew_id,a.slug FROM chat_start_requests s JOIN chats c ON c.id=s.chat_id JOIN agents a ON a.id=c.agent_id
		WHERE s.message_id IS NULL AND a.crew_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM conversation_messages m WHERE m.session_id=s.chat_id)`, func(scan func(...any) error) error {
		var chat, crew, slug string
		if err := scan(&chat, &crew, &slug); err != nil {
			return err
		}
		for _, part := range []string{chat, crew, slug} {
			if _, err := safepath.ValidateComponent(part); err != nil {
				return nil // the older server skips it too
			}
		}
		out.chats = append(out.chats, storedFile{Store: storeStorage, Path: path.Join(crew, slug, "attachments", chat)})
		return nil
	})
}

func eachRow(db *sql.DB, query string, row func(scan func(...any) error) error) error {
	rows, err := db.Query(query)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := row(rows.Scan); err != nil {
			return err
		}
	}
	return rows.Err()
}

func columnsOf(db *sql.DB, table string) (map[string]bool, error) {
	columns := map[string]bool{}
	err := eachRow(db, `SELECT name FROM pragma_table_info('`+table+`')`, func(scan func(...any) error) error { // nosemgrep: gosql-sqli — table names are constants
		var name string
		err := scan(&name)
		columns[name] = true
		return err
	})
	return columns, err
}

func haveTables(db *sql.DB, tables ...string) (bool, error) {
	for _, table := range tables {
		columns, err := columnsOf(db, table)
		if err != nil || len(columns) == 0 {
			return false, err
		}
	}
	return true, nil
}

func isDigest(s string) bool {
	return len(s) == 64 && strings.Trim(s, "0123456789abcdef") == ""
}

func hexDigest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}
