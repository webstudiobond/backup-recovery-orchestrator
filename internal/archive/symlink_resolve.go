package archive

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

const (
	maxSymlinkHops       = 40
	maxSymlinkComponents = 1024
)

func defaultArchiveRootLstat(r *os.Root, name string) (fs.FileInfo, error) {
	info, err := r.Lstat(name)
	if err != nil {
		return nil, fmt.Errorf("lstat rooted path %q: %w", name, err)
	}
	return info, nil
}

func defaultArchiveRootReadlink(r *os.Root, name string) (string, error) {
	target, err := r.Readlink(name)
	if err != nil {
		return "", fmt.Errorf("readlink rooted path %q: %w", name, err)
	}
	return target, nil
}

var (
	archiveRootLstat    = defaultArchiveRootLstat
	archiveRootReadlink = defaultArchiveRootReadlink
)

type symlinkLookupFn func(candidateRel string) (target string, isSymlink bool, err error)

func validateSymlinkSyntax(slashRel, linkname string) error {
	slashLink := filepath.ToSlash(linkname)
	if slashLink == "" || strings.Contains(slashLink, "\x00") || strings.HasPrefix(slashLink, "/") {
		return fmt.Errorf("unsafe symlink target %q for %q", linkname, slashRel)
	}
	resolved := path.Clean(path.Join(path.Dir(slashRel), slashLink))
	if resolved == ".." || strings.HasPrefix(resolved, "../") || strings.HasPrefix(resolved, "/") {
		return fmt.Errorf("symlink target %q for %q escapes stack directory", linkname, slashRel)
	}
	return nil
}

func splitSlashComponents(raw string) []string {
	parts := strings.Split(filepath.ToSlash(raw), "/")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func stepUpDir(cur string) (string, bool) {
	if cur == "" {
		return "", false
	}
	parent := path.Dir(cur)
	if parent == "." {
		return "", true
	}
	return parent, true
}

func joinSlashRel(dir, seg string) string {
	if dir == "" {
		return seg
	}
	return dir + "/" + seg
}

func resolveSymlinkChain(slashRel, linkname string, lookup symlinkLookupFn) error {
	if err := validateSymlinkSyntax(slashRel, linkname); err != nil {
		return err
	}

	cur := path.Dir(slashRel)
	if cur == "." {
		cur = ""
	}
	queue := splitSlashComponents(linkname)
	if len(queue) > maxSymlinkComponents {
		return fmt.Errorf("symlink %q -> %q exceeds path component limit (%d)", slashRel, linkname, maxSymlinkComponents)
	}

	hops := 0
	for len(queue) > 0 {
		seg := queue[0]
		queue = queue[1:]
		if seg == "." {
			continue
		}
		if seg == ".." {
			prev, ok := stepUpDir(cur)
			if !ok {
				return fmt.Errorf("symlink chain %q -> %q escapes stack directory", slashRel, linkname)
			}
			cur = prev
			continue
		}

		next := joinSlashRel(cur, seg)
		target, isSym, err := lookup(next)
		if err != nil {
			return err
		}
		if !isSym {
			cur = next
			continue
		}

		hops++
		if hops > maxSymlinkHops {
			return fmt.Errorf("symlink chain %q -> %q exceeds maximum link depth (%d)", slashRel, linkname, maxSymlinkHops)
		}
		if err := validateSymlinkSyntax(next, target); err != nil {
			return err
		}

		cur, _ = stepUpDir(next)
		targetParts := splitSlashComponents(target)
		if len(targetParts)+len(queue) > maxSymlinkComponents {
			return fmt.Errorf("symlink chain %q -> %q exceeds path component limit (%d)", slashRel, linkname, maxSymlinkComponents)
		}
		queue = append(targetParts, queue...)
	}
	return nil
}

func validateArchiveSymlinkGraph(symlinks map[string]string) error {
	if len(symlinks) == 0 {
		return nil
	}
	lookup := func(candidateRel string) (string, bool, error) {
		target, ok := symlinks[candidateRel]
		return target, ok, nil
	}
	for _, slashRel := range slices.Sorted(maps.Keys(symlinks)) {
		if err := resolveSymlinkChain(slashRel, symlinks[slashRel], lookup); err != nil {
			return err
		}
	}
	return nil
}

func validateSnapshotSymlink(snapRoot *os.Root, slashRel, linkname string) error {
	lookup := func(candidateRel string) (string, bool, error) {
		relOS := filepath.FromSlash(candidateRel)
		info, err := archiveRootLstat(snapRoot, relOS)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
				return "", false, nil
			}
			return "", false, err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			return "", false, nil
		}
		target, rlErr := archiveRootReadlink(snapRoot, relOS)
		if rlErr != nil {
			return "", false, rlErr
		}
		return target, true, nil
	}
	return resolveSymlinkChain(slashRel, linkname, lookup)
}
