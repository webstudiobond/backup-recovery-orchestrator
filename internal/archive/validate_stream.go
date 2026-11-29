package archive

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
)

const diskBlockSize uint64 = 4096

// StackTarStats holds estimated disk bytes and inode count required to materialize a stack archive.
type StackTarStats struct {
	DiskBytes uint64
	Inodes    uint64
}

func validateStackTarStream(ctx context.Context, tr *tar.Reader) (StackTarStats, error) {
	seen := make(map[string]byte)
	regBlocks := make(map[string]uint64)
	symlinks := make(map[string]string)
	var stats StackTarStats

	for {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return StackTarStats{}, fmt.Errorf("context canceled during stack validation: %w", ctxErr)
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return StackTarStats{}, fmt.Errorf("read stack archive entry: %w", err)
		}
		if hdr.Typeflag == tar.TypeDir && path.Clean(hdr.Name) == "." {
			continue
		}

		slashRel, pathErr := sanitizeTarMemberPath(hdr.Name)
		if pathErr != nil {
			return StackTarStats{}, pathErr
		}
		if err := validateStackTarEntry(hdr, tr, slashRel, seen, regBlocks, symlinks, &stats); err != nil {
			return StackTarStats{}, err
		}
	}

	if err := validateArchiveSymlinkGraph(symlinks); err != nil {
		return StackTarStats{}, err
	}
	return stats, nil
}

func validateStackTarEntry(
	hdr *tar.Header,
	tr io.Reader,
	slashRel string,
	seen map[string]byte,
	regBlocks map[string]uint64,
	symlinks map[string]string,
	stats *StackTarStats,
) error {
	if err := recordImplicitParentDirs(slashRel, seen, stats); err != nil {
		return err
	}

	switch hdr.Typeflag {
	case tar.TypeDir:
		return validateStackDirEntry(slashRel, seen, stats)
	case tar.TypeReg:
		return validateStackRegEntry(hdr, tr, slashRel, seen, regBlocks, stats)
	case tar.TypeSymlink:
		return validateStackSymlinkEntry(hdr, slashRel, seen, symlinks, stats)
	case tar.TypeLink:
		return validateStackLinkEntry(hdr, slashRel, seen)
	default:
		return fmt.Errorf("unsupported stack tar entry type %q for %q", hdr.Typeflag, hdr.Name)
	}
}

func validateStackDirEntry(slashRel string, seen map[string]byte, stats *StackTarStats) error {
	prev, ok := seen[slashRel]
	if ok && prev != tar.TypeDir {
		return fmt.Errorf("path component %q is not a directory", slashRel)
	}
	if !ok {
		seen[slashRel] = tar.TypeDir
		stats.Inodes++
		stats.DiskBytes += diskBlockSize
	}
	return nil
}

func validateStackRegEntry(
	hdr *tar.Header,
	tr io.Reader,
	slashRel string,
	seen map[string]byte,
	regBlocks map[string]uint64,
	stats *StackTarStats,
) error {
	prev, ok := seen[slashRel]
	if ok && prev != tar.TypeReg {
		return fmt.Errorf("path component %q conflicts with existing entry", slashRel)
	}
	if !ok {
		seen[slashRel] = tar.TypeReg
		stats.Inodes++
	}
	nb := roundUpDiskBlocks(hdr.Size)
	if prevBlocks := regBlocks[slashRel]; nb > prevBlocks {
		stats.DiskBytes += nb - prevBlocks
		regBlocks[slashRel] = nb
	}
	if _, err := io.Copy(io.Discard, tr); err != nil {
		return fmt.Errorf("read stack archive payload %q: %w", slashRel, err)
	}
	return nil
}

func validateStackSymlinkEntry(
	hdr *tar.Header,
	slashRel string,
	seen map[string]byte,
	symlinks map[string]string,
	stats *StackTarStats,
) error {
	if err := validateSymlinkSyntax(slashRel, hdr.Linkname); err != nil {
		return err
	}
	if _, ok := seen[slashRel]; ok {
		return fmt.Errorf("duplicate symlink path %q", slashRel)
	}
	seen[slashRel] = tar.TypeSymlink
	symlinks[slashRel] = hdr.Linkname
	stats.Inodes++
	stats.DiskBytes += diskBlockSize
	return nil
}

func validateStackLinkEntry(hdr *tar.Header, slashRel string, seen map[string]byte) error {
	targetRel, targetErr := sanitizeTarMemberPath(hdr.Linkname)
	if targetErr != nil {
		return fmt.Errorf("unsafe hardlink target %q for %q: %w", hdr.Linkname, slashRel, targetErr)
	}
	if _, exists := seen[slashRel]; exists {
		return fmt.Errorf("duplicate hardlink path %q", slashRel)
	}
	if seen[targetRel] != tar.TypeReg {
		return fmt.Errorf("hardlink %q references missing or non-regular target %q", slashRel, targetRel)
	}
	seen[slashRel] = tar.TypeReg
	return nil
}

func recordImplicitParentDirs(slashRel string, seen map[string]byte, stats *StackTarStats) error {
	parent := path.Dir(slashRel)
	if parent == "." {
		return nil
	}

	var cur string
	for part := range strings.SplitSeq(parent, "/") {
		if cur == "" {
			cur = part
		} else {
			cur = cur + "/" + part
		}
		prev, ok := seen[cur]
		if !ok {
			seen[cur] = tar.TypeDir
			stats.Inodes++
			stats.DiskBytes += diskBlockSize
			continue
		}
		if prev == tar.TypeSymlink {
			return fmt.Errorf("refusing symlink directory component %q", cur)
		}
		if prev != tar.TypeDir {
			return fmt.Errorf("path component %q is not a directory", cur)
		}
	}
	return nil
}

func validateHostTarStream(ctx context.Context, tr *tar.Reader) error {
	seen := make(map[string]byte)
	var dummyStats StackTarStats

	for {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("context canceled during host_files validation: %w", ctxErr)
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read host_files archive entry: %w", err)
		}
		if hdr.Typeflag == tar.TypeDir && path.Clean(hdr.Name) == "." {
			continue
		}

		slashRel, pathErr := sanitizeTarMemberPath(hdr.Name)
		if pathErr != nil {
			return pathErr
		}
		if err := validateHostTarEntry(hdr, tr, slashRel, seen, &dummyStats); err != nil {
			return err
		}
	}
}

func validateHostTarEntry(
	hdr *tar.Header,
	tr io.Reader,
	slashRel string,
	seen map[string]byte,
	dummyStats *StackTarStats,
) error {
	if err := recordImplicitParentDirs(slashRel, seen, dummyStats); err != nil {
		return err
	}

	switch hdr.Typeflag {
	case tar.TypeDir:
		if prev, ok := seen[slashRel]; ok && prev != tar.TypeDir {
			return fmt.Errorf("host path component %q is not a directory", slashRel)
		}
		seen[slashRel] = tar.TypeDir
		return nil
	case tar.TypeReg:
		if prev, ok := seen[slashRel]; ok && prev != tar.TypeReg {
			return fmt.Errorf("host path component %q conflicts with existing entry", slashRel)
		}
		seen[slashRel] = tar.TypeReg
		if _, err := io.Copy(io.Discard, tr); err != nil {
			return fmt.Errorf("read host_files archive payload %q: %w", slashRel, err)
		}
		return nil
	default:
		return fmt.Errorf("unsupported host tar entry type %q for %q", hdr.Typeflag, hdr.Name)
	}
}

func roundUpDiskBlocks(size int64) uint64 {
	if size <= 0 {
		return 0
	}
	return ((uint64(size) + diskBlockSize - 1) / diskBlockSize) * diskBlockSize
}
