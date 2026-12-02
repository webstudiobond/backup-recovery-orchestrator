package archive

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

func extractStackTarStream(ctx context.Context, tr *tar.Reader, root *os.Root, remap OwnerRemap) error {
	var dirs []pendingDirMeta
	symlinks := make(map[string]string)

	if err := iterateTarEntries(ctx, tr, "stack extraction", "stack", func(hdr *tar.Header, slashRel string) error {
		return extractStackEntry(root, hdr, tr, slashRel, &dirs, symlinks, remap)
	}); err != nil {
		return err
	}
	if err := validateArchiveSymlinkGraph(symlinks); err != nil {
		return err
	}
	return applyPendingDirMetadata(root, dirs)
}

func extractStackEntry(
	root *os.Root,
	hdr *tar.Header,
	tr io.Reader,
	slashRel string,
	dirs *[]pendingDirMeta,
	symlinks map[string]string,
	remap OwnerRemap,
) error {
	mode := os.FileMode(hdr.Mode & 0o777)
	relOS := filepath.FromSlash(slashRel)
	uid, gid := remap.Apply(hdr.Uid, hdr.Gid)

	switch hdr.Typeflag {
	case tar.TypeDir:
		if err := ensureRootDirNoSymlink(root, slashRel); err != nil {
			return err
		}
		*dirs = append(*dirs, pendingDirMeta{relOS: relOS, mode: mode, uid: uid, gid: gid})
		return nil
	case tar.TypeReg:
		if err := ensureParentDirNoSymlink(root, slashRel); err != nil {
			return err
		}
		return writeRegularRootEntryNoFollow(root, relOS, tr, mode, uid, gid)
	case tar.TypeSymlink:
		if err := validateSymlinkSyntax(slashRel, hdr.Linkname); err != nil {
			return err
		}
		if err := ensureParentDirNoSymlink(root, slashRel); err != nil {
			return err
		}
		if err := root.Symlink(hdr.Linkname, relOS); err != nil {
			return fmt.Errorf("create symlink %q: %w", relOS, err)
		}
		symlinks[slashRel] = hdr.Linkname
		return applyNumericOwner(root, relOS, uid, gid)
	case tar.TypeLink:
		return extractStackHardlink(root, slashRel, hdr.Linkname, relOS)
	default:
		return fmt.Errorf("unsupported stack tar entry type %q for %q", hdr.Typeflag, hdr.Name)
	}
}

func extractStackHardlink(root *os.Root, slashRel, rawLinkname, relOS string) error {
	targetRel, targetErr := sanitizeTarMemberPath(rawLinkname)
	if targetErr != nil {
		return fmt.Errorf("unsafe hardlink target %q for %q: %w", rawLinkname, slashRel, targetErr)
	}
	oldOS := filepath.FromSlash(targetRel)
	targetInfo, statErr := archiveRootLstat(root, oldOS)
	if statErr != nil || !targetInfo.Mode().IsRegular() {
		return fmt.Errorf("hardlink target %q for %q is not a regular file", targetRel, slashRel)
	}
	if err := ensureParentDirNoSymlink(root, slashRel); err != nil {
		return err
	}
	return rootLinkFn(root, oldOS, relOS)
}

func ensureParentDirNoSymlink(root *os.Root, slashRel string) error {
	parent := path.Dir(slashRel)
	if parent == "." {
		return nil
	}
	return ensureRootDirNoSymlink(root, parent)
}

func ensureRootDirNoSymlink(root *os.Root, slashDir string) error {
	var cur string
	for part := range strings.SplitSeq(slashDir, "/") {
		if cur == "" {
			cur = part
		} else {
			cur = filepath.Join(cur, part)
		}
		info, err := root.Lstat(cur)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("stat directory %q: %w", cur, err)
			}
			if mkErr := rootMkdir(root, cur, 0o750); mkErr != nil {
				return fmt.Errorf("create directory %q: %w", cur, mkErr)
			}
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing symlink directory component %q", cur)
		}
		if !info.IsDir() {
			return fmt.Errorf("path component %q is not a directory", cur)
		}
	}
	return nil
}

func writeRegularRootEntryNoFollow(root *os.Root, relOS string, src io.Reader, mode os.FileMode, uid, gid int) error {
	out, err := root.OpenFile(relOS, os.O_CREATE|os.O_WRONLY|os.O_TRUNC|syscall.O_NOFOLLOW, mode)
	if err != nil {
		return fmt.Errorf("open output file %q: %w", relOS, err)
	}
	_, copyErr := io.Copy(out, src)
	chmodErr := out.Chmod(mode)
	closeErr := out.Close()
	if err := errors.Join(copyErr, chmodErr, closeErr); err != nil {
		return fmt.Errorf("write output file %q: %w", relOS, err)
	}
	return applyNumericOwner(root, relOS, uid, gid)
}

func applyPendingDirMetadata(root *os.Root, dirs []pendingDirMeta) error {
	slices.SortStableFunc(dirs, func(a, b pendingDirMeta) int {
		da := strings.Count(a.relOS, string(filepath.Separator))
		db := strings.Count(b.relOS, string(filepath.Separator))
		return db - da
	})
	for _, d := range dirs {
		if err := root.Chmod(d.relOS, d.mode); err != nil {
			return fmt.Errorf("chmod directory %q: %w", d.relOS, err)
		}
		if err := applyNumericOwner(root, d.relOS, d.uid, d.gid); err != nil {
			return err
		}
	}
	return nil
}

func applyNumericOwner(root *os.Root, relPath string, uid, gid int) error {
	if currentEuid() != 0 {
		return nil
	}
	if err := rootLchown(root, relPath, uid, gid); err != nil {
		return fmt.Errorf("set numeric owner (%d:%d) on %q: %w", uid, gid, relPath, err)
	}
	return nil
}
