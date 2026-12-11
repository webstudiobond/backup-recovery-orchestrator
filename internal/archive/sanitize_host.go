package archive

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
)

// HostArchiveResult holds captured host metadata, uncompressed tar byte count, and sanitizer warnings.
type HostArchiveResult struct {
	Records           []ManifestHostFile
	Warnings          []string
	UncompressedBytes int64
}

func defaultHostFileStat(f *os.File) (fs.FileInfo, error) {
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat host file: %w", err)
	}
	return info, nil
}

func defaultHostOpenFile(target string, flag int, perm os.FileMode) (*os.File, error) {
	f, err := os.OpenFile(filepath.Clean(target), flag, perm)
	if err != nil {
		return nil, fmt.Errorf("open host file %q: %w", target, err)
	}
	return f, nil
}

var (
	hostSanitizeBaseDir = string(filepath.Separator)
	hostFileStatFn      = defaultHostFileStat
	hostOpenFileFn      = defaultHostOpenFile
	hostSameFile        = os.SameFile
	hostRootClose       = (*os.Root).Close
)

// HostPathToTarRel normalizes an absolute host filesystem path into its slash-separated archive member path.
func HostPathToTarRel(rawPath string) string {
	cleanPath := filepath.Clean(rawPath)
	return filepath.ToSlash(strings.TrimPrefix(cleanPath, string(filepath.Separator)))
}

func (e *Engine) archiveHostPaths(
	ctx context.Context,
	items []HostFileConfigItem,
	zstdLevel int,
	outPath string,
	maxBytes int64,
	selfBackup bool,
) (HostArchiveResult, error) {
	if err := ctx.Err(); err != nil {
		return HostArchiveResult{}, fmt.Errorf("context canceled before archiving host_files: %w", err)
	}
	if len(items) == 0 {
		return HostArchiveResult{}, nil
	}

	records := make([]ManifestHostFile, 0, len(items))
	var (
		existingRel []string
		warnings    []string
	)

	for i := range items {
		item := items[i]
		cleanPath := filepath.Clean(item.Path)
		tarRel := HostPathToTarRel(cleanPath)
		if err := validateHostRelPath(cleanPath, tarRel); err != nil {
			return HostArchiveResult{}, err
		}

		rec := ManifestHostFile{
			Path:    cleanPath,
			TarPath: tarRel,
		}

		include, warn, err := inspectHostArchiveTarget(cleanPath, item.Optional, selfBackup)
		if err != nil {
			return HostArchiveResult{}, err
		}
		if warn != "" {
			warnings = append(warnings, warn)
		}
		if !include {
			records = append(records, rec)
			continue
		}

		rec.Present = true
		records = append(records, rec)
		existingRel = append(existingRel, tarRel)
	}

	if len(existingRel) == 0 {
		return HostArchiveResult{Records: records, Warnings: warnings}, nil
	}
	if mkErr := os.MkdirAll(filepath.Dir(outPath), 0o700); mkErr != nil {
		return HostArchiveResult{}, fmt.Errorf("create host_files archive directory: %w", mkErr)
	}

	args := make([]string, 0, 7+len(existingRel))
	args = append(args, "-cpf", "-", "--numeric-owner", "-C", string(filepath.Separator), "--")
	args = append(args, existingRel...)

	res, runErr := e.streamFilteredTarToZstdFile(ctx, args, nil, zstdLevel, outPath, maxBytes, func(sCtx context.Context, r io.Reader, w io.Writer) ([]string, error) {
		return sanitizeHostTarStream(sCtx, hostSanitizeBaseDir, r, w, selfBackup)
	})
	if runErr != nil {
		return HostArchiveResult{}, fmt.Errorf("archive host_files: %w", runErr)
	}
	warnings = append(warnings, res.Warnings...)
	return HostArchiveResult{
		Records:           records,
		Warnings:          warnings,
		UncompressedBytes: res.UncompressedBytes,
	}, nil
}

// HostFileConfigItem describes a host-level path to archive along with optionality handling.
type HostFileConfigItem struct {
	Path     string
	Optional bool
}

func lstatHostParentEntry(cleanPath string, optional bool) (fs.FileInfo, bool, error) {
	parentDir := filepath.Dir(cleanPath)
	baseName := filepath.Base(cleanPath)
	parentRoot, openErr := openRoot(parentDir)
	if openErr != nil {
		if errors.Is(openErr, os.ErrNotExist) && optional {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("stat host_file %q: %w", cleanPath, openErr)
	}
	linfo, lstatErr := archiveRootLstat(parentRoot, baseName)
	closeErr := hostRootClose(parentRoot)
	if lstatErr != nil {
		if errors.Is(lstatErr, os.ErrNotExist) && optional {
			if closeErr != nil {
				return nil, false, fmt.Errorf("close parent directory %q: %w", parentDir, closeErr)
			}
			return nil, false, nil
		}
		return nil, false, errors.Join(fmt.Errorf("stat host_file %q: %w", cleanPath, lstatErr), closeErr)
	}
	if closeErr != nil {
		return nil, false, fmt.Errorf("close parent directory %q: %w", parentDir, closeErr)
	}
	return linfo, true, nil
}

func resolveAccessibleHostRegularTarget(target string) (fs.FileInfo, bool) {
	tInfo, statErr := archiveOSStat(target)
	if statErr != nil || !tInfo.Mode().IsRegular() {
		return nil, false
	}
	return tInfo, true
}

func inspectHostArchiveTarget(cleanPath string, optional, selfBackup bool) (include bool, warning string, err error) {
	linfo, found, err := lstatHostParentEntry(cleanPath, optional)
	if err != nil || !found {
		return false, "", err
	}

	if linfo.Mode()&os.ModeSymlink != 0 {
		if !selfBackup {
			return false, "", fmt.Errorf("host_file %q must not be a symlink", cleanPath)
		}
		if _, ok := resolveAccessibleHostRegularTarget(cleanPath); !ok {
			return false, fmt.Sprintf("skipped non-regular symlink %q", cleanPath), nil
		}
		return true, "", nil
	}

	if selfBackup {
		if !linfo.IsDir() && !linfo.Mode().IsRegular() {
			if optional {
				return false, fmt.Sprintf("skipped non-regular host path %q (%s)", cleanPath, linfo.Mode().Type()), nil
			}
			return false, "", fmt.Errorf("selfbackup path %q must be a regular file or directory", cleanPath)
		}
		return true, "", nil
	}

	if !linfo.Mode().IsRegular() {
		return false, "", fmt.Errorf("host_file %q must be a regular file", cleanPath)
	}
	return true, "", nil
}

func sanitizeHostTarStream(
	ctx context.Context,
	hostBaseDir string,
	r io.Reader,
	w io.Writer,
	selfBackup bool,
) ([]string, error) {
	tr := tar.NewReader(r)
	tw := tar.NewWriter(w)
	var warnings []string

	for {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("context canceled while sanitizing host tar stream: %w", ctxErr)
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read host tar entry for sanitization: %w", err)
		}
		if hdr.Typeflag == tar.TypeDir && path.Clean(hdr.Name) == "." {
			continue
		}

		slashRel, pathErr := sanitizeTarMemberPath(hdr.Name)
		if pathErr != nil {
			return nil, pathErr
		}

		warn, procErr := processSanitizedHostEntry(hostBaseDir, hdr, slashRel, tr, tw, selfBackup)
		if procErr != nil {
			return nil, procErr
		}
		if warn != "" {
			warnings = append(warnings, warn)
		}
	}

	if err := tw.Close(); err != nil {
		return nil, fmt.Errorf("finalize sanitized host tar stream: %w", err)
	}
	return warnings, nil
}

func processSanitizedHostEntry(
	hostBaseDir string,
	hdr *tar.Header,
	slashRel string,
	tr io.Reader,
	tw *tar.Writer,
	selfBackup bool,
) (string, error) {
	switch hdr.Typeflag {
	case tar.TypeDir:
		if !selfBackup {
			return "", nil
		}
		if err := tw.WriteHeader(sanitizedHeader(hdr, slashRel, tar.TypeDir, 0, "")); err != nil {
			return "", fmt.Errorf("write sanitized host directory %q: %w", slashRel, err)
		}
		return "", nil
	case tar.TypeReg:
		if err := tw.WriteHeader(sanitizedHeader(hdr, slashRel, tar.TypeReg, hdr.Size, "")); err != nil {
			return "", fmt.Errorf("write sanitized host file header %q: %w", slashRel, err)
		}
		if _, err := io.Copy(tw, tr); err != nil {
			return "", fmt.Errorf("copy sanitized host file %q: %w", slashRel, err)
		}
		return "", nil
	case tar.TypeSymlink:
		if !selfBackup {
			return fmt.Sprintf("skipped symlink %q in host_files", slashRel), nil
		}
		return derefHostRegularFile(hostBaseDir, hdr, slashRel, slashRel, tw)
	case tar.TypeLink:
		targetRel, targetErr := sanitizeTarMemberPath(hdr.Linkname)
		if targetErr != nil {
			return "", fmt.Errorf("unsafe host hardlink target %q for %q: %w", hdr.Linkname, slashRel, targetErr)
		}
		return derefHostRegularFile(hostBaseDir, hdr, slashRel, targetRel, tw)
	default:
		return fmt.Sprintf("skipped non-restorable host entry %q (type %s)", slashRel, tarTypeLabel(hdr.Typeflag)), nil
	}
}

func derefHostRegularFile(hostBaseDir string, hdr *tar.Header, slashRel, diskRel string, tw *tar.Writer) (string, error) {
	absTarget := filepath.Join(filepath.Clean(hostBaseDir), filepath.FromSlash(diskRel))
	tInfo, ok := resolveAccessibleHostRegularTarget(absTarget)
	if !ok {
		return fmt.Sprintf("skipped non-regular or dangling link %q -> %q", slashRel, diskRel), nil
	}

	f, openErr := hostOpenFileFn(absTarget, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if openErr != nil {
		return "", fmt.Errorf("open dereferenced host path %q for %q: %w", absTarget, slashRel, openErr)
	}

	fInfo, fStatErr := hostFileStatFn(f)
	if fStatErr != nil {
		return "", errors.Join(fStatErr, archiveCloseFile(f))
	}
	if !fInfo.Mode().IsRegular() || !hostSameFile(tInfo, fInfo) {
		return "", errors.Join(fmt.Errorf("concurrent host file replacement detected at %q", absTarget), archiveCloseFile(f))
	}

	size := fInfo.Size()
	if hdrErr := tw.WriteHeader(sanitizedDerefHostHeader(hdr, fInfo, slashRel)); hdrErr != nil {
		return "", errors.Join(fmt.Errorf("write dereferenced host header %q: %w", slashRel, hdrErr), archiveCloseFile(f))
	}

	_, copyErr := io.Copy(tw, io.LimitReader(f, size))
	closeErr := archiveCloseFile(f)
	if combined := errors.Join(copyErr, closeErr); combined != nil {
		return "", fmt.Errorf("copy dereferenced host file %q: %w", slashRel, combined)
	}
	return "", nil
}

func sanitizedDerefHostHeader(src *tar.Header, fInfo fs.FileInfo, slashRel string) *tar.Header {
	uid, gid := src.Uid, src.Gid
	if sys, ok := capStatSysFn(fInfo); ok && uint64(sys.Uid) <= uint64(math.MaxInt) && uint64(sys.Gid) <= uint64(math.MaxInt) {
		uid = int(sys.Uid)
		gid = int(sys.Gid)
	}
	return &tar.Header{
		Typeflag: tar.TypeReg,
		Name:     slashRel,
		Size:     fInfo.Size(),
		Mode:     int64(fInfo.Mode().Perm()),
		Uid:      uid,
		Gid:      gid,
		ModTime:  fInfo.ModTime(),
	}
}
