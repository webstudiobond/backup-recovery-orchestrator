package archive

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"syscall"
)

// CapacityOptions controls filesystem reserve deduction and clean-slate space reclamation during extraction checks.
type CapacityOptions struct {
	ReserveBytes uint64
	AllowReclaim bool
}

func defaultExtractStatfs(targetPath string, stat *syscall.Statfs_t) error {
	if err := syscall.Statfs(targetPath, stat); err != nil {
		return fmt.Errorf("statfs: %w", err)
	}
	return nil
}

func defaultStatSys(info fs.FileInfo) (*syscall.Stat_t, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return stat, ok && stat != nil
}

func defaultCapRootStat(root *os.Root, name string) (fs.FileInfo, error) {
	info, err := root.Stat(name)
	if err != nil {
		return nil, fmt.Errorf("stat rooted %q: %w", name, err)
	}
	return info, nil
}

func defaultCapRootOpen(root *os.Root, name string) (*os.File, error) {
	f, err := root.Open(name)
	if err != nil {
		return nil, fmt.Errorf("open rooted dir %q: %w", name, err)
	}
	return f, nil
}

func defaultCapReadDir(f *os.File) ([]fs.DirEntry, error) {
	entries, err := f.ReadDir(-1)
	if err != nil {
		return nil, fmt.Errorf("readdir: %w", err)
	}
	return entries, nil
}

var (
	extractStatfsFn = defaultExtractStatfs
	archiveOSStat   = os.Stat
	archiveOSLstat  = os.Lstat
	archiveSameFile = os.SameFile
	capStatSysFn    = defaultStatSys
	capRootStatFn   = defaultCapRootStat
	capRootOpenFn   = defaultCapRootOpen
	capReadDirFn    = defaultCapReadDir
)

// CheckExtractCapacity verifies that stackDir has enough blocks and inodes for stats after accounting for reserved and reclaimable usage.
func CheckExtractCapacity(ctx context.Context, stackDir string, stats StackTarStats, opts CapacityOptions) error {
	if stats.DiskBytes == 0 && stats.Inodes == 0 {
		return nil
	}

	cleanStackDir := filepath.Clean(stackDir)
	probePath := existingArchiveAncestor(cleanStackDir)
	var stat syscall.Statfs_t
	if err := extractStatfsFn(probePath, &stat); err != nil {
		return fmt.Errorf("statfs %q: %w", probePath, err)
	}
	if stat.Bsize <= 0 {
		return fmt.Errorf("invalid filesystem block size %d on %q", stat.Bsize, probePath)
	}

	availBytes := stat.Bavail * uint64(stat.Bsize)
	if availBytes > opts.ReserveBytes {
		availBytes -= opts.ReserveBytes
	} else {
		availBytes = 0
	}

	freeInodes := stat.Ffree
	if opts.AllowReclaim {
		reclaim, err := MeasureReclaimableStackUsage(ctx, cleanStackDir)
		if err != nil {
			return err
		}
		availBytes = saturatingAddUint64(availBytes, reclaim.DiskBytes)
		freeInodes = saturatingAddUint64(freeInodes, reclaim.Inodes)
	}

	if availBytes < stats.DiskBytes {
		return fmt.Errorf("insufficient free space at %q: %d bytes available, %d bytes required", probePath, availBytes, stats.DiskBytes)
	}
	if stat.Files > 0 && freeInodes < stats.Inodes {
		return fmt.Errorf("insufficient free inodes at %q: %d available, %d required", probePath, freeInodes, stats.Inodes)
	}
	return nil
}

// MeasureReclaimableStackUsage computes actual 512B-block disk usage and inodes that clearDirectoryContents will free inside stackDir.
func MeasureReclaimableStackUsage(ctx context.Context, stackDir string) (StackTarStats, error) {
	if err := ctx.Err(); err != nil {
		return StackTarStats{}, fmt.Errorf("context canceled while measuring reclaimable usage: %w", err)
	}

	cleanDir := filepath.Clean(stackDir)
	linfo, statErr := archiveOSLstat(cleanDir)
	if statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			return StackTarStats{}, nil
		}
		return StackTarStats{}, fmt.Errorf("lstat stack_dir %q: %w", cleanDir, statErr)
	}
	if linfo.Mode()&os.ModeSymlink != 0 || !linfo.IsDir() {
		return StackTarStats{}, nil
	}

	rootSys, ok := capStatSysFn(linfo)
	if !ok {
		return StackTarStats{}, fmt.Errorf("missing filesystem metadata for %q", cleanDir)
	}

	root, openErr := openRoot(cleanDir)
	if openErr != nil {
		if errors.Is(openErr, os.ErrNotExist) {
			return StackTarStats{}, nil
		}
		return StackTarStats{}, fmt.Errorf("open stack_dir %q for capacity check: %w", cleanDir, openErr)
	}

	stats, walkErr := measureOpenedStackRoot(ctx, root, cleanDir, linfo, rootSys)
	closeErr := root.Close()
	if combined := errors.Join(walkErr, closeErr); combined != nil {
		return StackTarStats{}, combined
	}
	return stats, nil
}

func measureOpenedStackRoot(
	ctx context.Context,
	root *os.Root,
	cleanDir string,
	linfo fs.FileInfo,
	rootSys *syscall.Stat_t,
) (StackTarStats, error) {
	dotInfo, dotErr := capRootStatFn(root, ".")
	if dotErr != nil {
		if errors.Is(dotErr, os.ErrNotExist) {
			return StackTarStats{}, nil
		}
		return StackTarStats{}, fmt.Errorf("stat opened stack_dir %q: %w", cleanDir, dotErr)
	}
	if !dotInfo.IsDir() || !archiveSameFile(linfo, dotInfo) {
		return StackTarStats{}, nil
	}

	var stats StackTarStats
	seenInodes := make(map[uint64]uint64)
	if err := walkReclaimableDir(ctx, root, ".", rootSys, seenInodes, &stats); err != nil {
		return StackTarStats{}, err
	}
	return stats, nil
}

func walkReclaimableDir(
	ctx context.Context,
	root *os.Root,
	relDir string,
	rootSys *syscall.Stat_t,
	seenInodes map[uint64]uint64,
	stats *StackTarStats,
) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("context canceled while walking %q: %w", relDir, ctxErr)
	}

	dirFile, openErr := capRootOpenFn(root, relDir)
	if openErr != nil {
		if errors.Is(openErr, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("open directory %q: %w", relDir, openErr)
	}

	entries, readErr := capReadDirFn(dirFile)
	closeErr := archiveCloseFile(dirFile)
	if combined := errors.Join(readErr, closeErr); combined != nil {
		return fmt.Errorf("read directory %q: %w", relDir, combined)
	}

	for _, entry := range entries {
		childRel := entry.Name()
		if relDir != "." {
			childRel = filepath.Join(relDir, entry.Name())
		}
		if err := accountReclaimableEntry(ctx, root, childRel, rootSys, seenInodes, stats); err != nil {
			return err
		}
	}
	return nil
}

func accountReclaimableEntry(
	ctx context.Context,
	root *os.Root,
	childRel string,
	rootSys *syscall.Stat_t,
	seenInodes map[uint64]uint64,
	stats *StackTarStats,
) error {
	info, statErr := archiveRootLstat(root, childRel)
	if statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			return nil
		}
		return statErr
	}

	sys, ok := capStatSysFn(info)
	if !ok {
		return fmt.Errorf("missing filesystem metadata for %q", childRel)
	}
	if !sameStatDevice(sys.Dev, rootSys.Dev) {
		return nil
	}

	alloc := allocatedDiskBytes(sys.Blocks)
	if info.IsDir() {
		stats.Inodes++
		stats.DiskBytes += alloc
		return walkReclaimableDir(ctx, root, childRel, rootSys, seenInodes, stats)
	}

	if incrementSeenInode(seenInodes, sys.Ino, sys.Nlink) {
		stats.Inodes++
		stats.DiskBytes += alloc
	}
	return nil
}

func sameStatDevice[D ~int32 | ~uint32 | ~int64 | ~uint64](a, b D) bool {
	return a == b
}

func allocatedDiskBytes(blocks int64) uint64 {
	if blocks <= 0 {
		return 0
	}
	return uint64(blocks) * 512
}

func incrementSeenInode[N ~uint16 | ~uint32 | ~uint64](seen map[uint64]uint64, ino uint64, nlink N) bool {
	if nlink <= 1 {
		return true
	}
	seen[ino]++
	return seen[ino] == uint64(nlink)
}

func saturatingAddUint64(a, b uint64) uint64 {
	if a > math.MaxUint64-b {
		return math.MaxUint64
	}
	return a + b
}

func existingArchiveAncestor(cleanPath string) string {
	curr := cleanPath
	for {
		if _, err := archiveOSStat(curr); err == nil {
			return curr
		}
		parent := filepath.Dir(curr)
		if parent == curr {
			return curr
		}
		curr = parent
	}
}
