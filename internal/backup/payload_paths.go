package backup

import (
	"archive/tar"
	"fmt"
	"path"
	"sort"
	"strings"
)

// IncompleteLinkSkipped: absolute symbolic links in a crew's /output or
// /crew tree that a restore left out. They point outside the backed-up
// tree, so nothing they named came with the bundle; every other file of
// the section was restored.
const IncompleteLinkSkipped = "link_skipped"

// safeEntryName reports whether a tar entry name stays inside the archive
// it belongs to: it is not absolute and no path segment is "..". Dots
// inside a segment ("[...slug]", "notes..md", "v1..v2.patch") are ordinary
// file names and pass. Every reader of an archive a bundle carries uses
// this one rule, so a bundle create and verify accept does not fail on a
// name at restore.
func safeEntryName(name string) bool {
	if path.IsAbs(name) {
		return false
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == ".." {
			return false
		}
	}
	return true
}

// linkSectionRoot returns the root of the section a strict payload entry
// lands under, as a payload path: memory/<crew> (the crew's /output),
// crew/<crew> (its /crew) or system/<crew>/<kind> (its /var/lib). ok is
// false for any other entry; those keep the literal link check.
func linkSectionRoot(name string) (root string, ok bool) {
	var depth int
	switch {
	case strings.HasPrefix(name, "memory/"), strings.HasPrefix(name, "crew/"):
		depth = 2
	case strings.HasPrefix(name, "system/"):
		depth = 3
	default:
		return "", false
	}
	parts := strings.SplitN(name, "/", depth+1)
	if len(parts) < depth+1 {
		return "", false
	}
	for _, seg := range parts[:depth] {
		if seg == "" || seg == "." || seg == ".." {
			return "", false
		}
	}
	return strings.Join(parts[:depth], "/"), true
}

// agentLinkSection reports whether an entry sits in a section an agent
// writes freely: memory/ (the crew's /output) or crew/ (its /crew, run
// homes included). Tools such as pipx or native CLI installers leave
// absolute links there in ordinary use.
func agentLinkSection(name string) bool {
	return strings.HasPrefix(name, "memory/") || strings.HasPrefix(name, "crew/")
}

// payloadLinkPolicy decides what ExtractPayload does with a link entry.
// It returns drop=true for a link to leave out of the section, and an
// error for a link that makes the bundle invalid.
//
// Section policy:
//
//	workspace/, volumes/, environments/ — user code, dotfiles and complete
//	    environments. Any target is allowed; Docker's CopyTo containment
//	    is the security boundary.
//	memory/<crew>/, crew/<crew>/ — agent output and the crew tree. A
//	    relative symlink is kept when it resolves inside the section (npm
//	    node_modules/.bin -> ../pkg/bin.js), and refused when it climbs
//	    out of it. An absolute symlink is dropped and reported as
//	    IncompleteLinkSkipped: one such link must not block the restore of
//	    the database and every other file. The run home's .memory link
//	    (isRunHomeMemoryLink) is the one absolute link that lands as is.
//	system/<crew>/<kind>/ — service data. A relative symlink must resolve
//	    inside the section; an absolute one is refused.
//	anything else — strict: absolute and parent-relative targets refused.
//
// Hard links name another archive path, not a path relative to the link,
// so they keep the literal check in every strict section.
func payloadLinkPolicy(hdr *tar.Header, name string) (drop bool, err error) {
	if hdr.Typeflag != tar.TypeLink && hdr.Typeflag != tar.TypeSymlink {
		return false, nil
	}
	if strings.ContainsRune(hdr.Linkname, 0) {
		return false, fmt.Errorf("%w: payload entry %q link target contains NUL", ErrInvalidManifest, hdr.Name)
	}
	if !symlinkSectionIsStrict(name) || isRunHomeMemoryLink(hdr, name) {
		return false, nil
	}
	clean := path.Clean(hdr.Linkname)
	if hdr.Typeflag == tar.TypeSymlink {
		if root, ok := linkSectionRoot(name); ok {
			if path.IsAbs(clean) {
				if agentLinkSection(name) {
					return true, nil
				}
				return false, fmt.Errorf("%w: payload entry %q link target is absolute (%q)", ErrInvalidManifest, hdr.Name, clean)
			}
			rel := strings.Trim(strings.TrimPrefix(name, root), "/")
			// A link at the section root itself resolves against the
			// root's parent, which is already outside the section.
			dir := ".."
			if rel != "" {
				dir = path.Dir(rel)
			}
			resolved := path.Join(dir, clean)
			if resolved == ".." || strings.HasPrefix(resolved, "../") {
				return false, fmt.Errorf("%w: payload entry %q link target escapes via parent reference (%q)", ErrInvalidManifest, hdr.Name, clean)
			}
			return false, nil
		}
	}
	if path.IsAbs(clean) {
		return false, fmt.Errorf("%w: payload entry %q link target is absolute (%q)", ErrInvalidManifest, hdr.Name, clean)
	}
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return false, fmt.Errorf("%w: payload entry %q link target escapes via parent reference (%q)", ErrInvalidManifest, hdr.Name, clean)
	}
	return false, nil
}

// skippedLinks counts the links payloadLinkPolicy dropped, per section.
type skippedLinks map[string]*skippedLinkSection

type skippedLinkSection struct {
	count          int
	sample, target string
}

func (s skippedLinks) add(name, target string) {
	root, ok := linkSectionRoot(name)
	if !ok {
		root = name
	}
	sec := s[root]
	if sec == nil {
		sec = &skippedLinkSection{sample: strings.TrimPrefix(strings.TrimPrefix(name, root), "/"), target: target}
		s[root] = sec
	}
	sec.count++
}

// items turns the counts into report items, one per crew section, in a
// stable order.
func (s skippedLinks) items(workspace string) []IncompleteItem {
	if len(s) == 0 {
		return nil
	}
	roots := make([]string, 0, len(s))
	for r := range s {
		roots = append(roots, r)
	}
	sort.Strings(roots)
	out := make([]IncompleteItem, 0, len(roots))
	for _, r := range roots {
		sec := s[r]
		section, crew, _ := strings.Cut(r, "/")
		dest := "/crew"
		if section == "memory" {
			dest = "/output"
		}
		out = append(out, IncompleteItem{
			Kind:      IncompleteLinkSkipped,
			Count:     sec.count,
			Workspace: workspace,
			Detail: fmt.Sprintf("Crew %s: left out %d absolute symbolic link(s) in %s, for example %s -> %s. They point outside the backed-up tree; recreate them if a tool needs them",
				crew, sec.count, dest, sec.sample, sec.target),
		})
	}
	return out
}

// sectionLinks remembers the symlinks ExtractPayload kept in the memory/,
// crew/ and system/ sections. A relative link there may climb inside its
// section, so a later entry written THROUGH such a link could land
// somewhere the literal check never saw ("a/b/up -> ..", then
// "a/b/up/l -> ../../x" really resolves above the section). A genuine
// archive never holds an entry below a symlink, because tar does not
// follow links, so any such entry is refused.
type sectionLinks map[string]struct{}

// checkParents refuses an entry whose parent directory chain, inside its
// section, passes through a symlink kept earlier.
func (s sectionLinks) checkParents(hdrName, name string) error {
	if len(s) == 0 {
		return nil
	}
	root, ok := linkSectionRoot(name)
	if !ok {
		return nil
	}
	for d := path.Dir(strings.TrimSuffix(name, "/")); len(d) > len(root); d = path.Dir(d) {
		if _, hit := s[d]; hit {
			return fmt.Errorf("%w: payload entry %q lies below the symbolic link %q", ErrInvalidManifest, hdrName, d)
		}
	}
	return nil
}

// remember records a kept symlink of a memory/, crew/ or system/ section.
func (s sectionLinks) remember(hdr *tar.Header, name string) {
	if hdr.Typeflag != tar.TypeSymlink {
		return
	}
	if _, ok := linkSectionRoot(name); !ok {
		return
	}
	s[strings.TrimSuffix(name, "/")] = struct{}{}
}
