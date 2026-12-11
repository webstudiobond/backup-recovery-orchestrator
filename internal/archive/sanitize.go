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
	"strings"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/cmdexec"
)

// StackArchiveResult holds the sanitized uncompressed tar size and warnings produced while archiving stack files.
type StackArchiveResult struct {
	Warnings          []string
	UncompressedBytes int64
}

type sanitizeOutcome struct {
	err      error
	warnings []string
}

type sanitizePipelineFiles struct {
	tarPR   *os.File
	tarPW   *os.File
	zstdPR  *os.File
	zstdPW  *os.File
	outFile *os.File
}

type tarStreamFilterFunc func(ctx context.Context, r io.Reader, w io.Writer) ([]string, error)

type limitedCountingWriter struct {
	w     io.Writer
	n     int64
	limit int64
}

func (w *limitedCountingWriter) Write(p []byte) (int, error) {
	if w.limit > 0 && int64(len(p)) > w.limit-w.n {
		return 0, fmt.Errorf("sanitized tar stream exceeds maximum allowed size of %d bytes", w.limit)
	}
	written, err := w.w.Write(p)
	w.n += int64(written)
	if err != nil {
		return written, fmt.Errorf("write sanitized tar stream: %w", err)
	}
	return written, nil
}

func openSanitizePipeline(outPath string) (*sanitizePipelineFiles, error) {
	tarPR, tarPW, tarPipeErr := archivePipe()
	if tarPipeErr != nil {
		return nil, fmt.Errorf("create tar stream pipe: %w", tarPipeErr)
	}

	zstdPR, zstdPW, zstdPipeErr := archivePipe()
	if zstdPipeErr != nil {
		return nil, errors.Join(
			fmt.Errorf("create zstd stream pipe: %w", zstdPipeErr),
			archiveCloseFile(tarPR),
			archiveCloseFile(tarPW),
		)
	}

	outFile, outErr := archiveCreateFile(outPath)
	if outErr != nil {
		return nil, errors.Join(
			outErr,
			archiveCloseFile(tarPR),
			archiveCloseFile(tarPW),
			archiveCloseFile(zstdPR),
			archiveCloseFile(zstdPW),
		)
	}

	return &sanitizePipelineFiles{
		tarPR:   tarPR,
		tarPW:   tarPW,
		zstdPR:  zstdPR,
		zstdPW:  zstdPW,
		outFile: outFile,
	}, nil
}

func (e *Engine) streamFilteredTarToZstdFile(
	ctx context.Context,
	tarArgs []string,
	dirFD *os.File,
	zstdLevel int,
	outPath string,
	maxBytes int64,
	filterFn tarStreamFilterFunc,
) (StackArchiveResult, error) {
	pf, err := openSanitizePipeline(outPath)
	if err != nil {
		return StackArchiveResult{}, err
	}

	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()

	tarDone := make(chan error, 1)
	go func() {
		tarErr := e.Runner.Run(streamCtx, &cmdexec.Spec{
			Name:   cmdexec.BinTar,
			Args:   tarArgs,
			Stdout: pf.tarPW,
			DirFD:  dirFD,
		})
		if tarErr != nil {
			cancelStream()
			tarErr = fmt.Errorf("tar %s: %w", strings.Join(tarArgs, " "), tarErr)
		}
		tarDone <- errors.Join(tarErr, archiveCloseFile(pf.tarPW))
	}()

	limit := effectiveStreamMaxBytes(maxBytes)
	lr := &limitedByteReader{r: pf.tarPR, remaining: limit, limit: limit}
	outW := &limitedCountingWriter{w: pf.zstdPW, limit: limit}

	sanitizeDone := make(chan sanitizeOutcome, 1)
	go func() {
		warnings, sanErr := filterFn(streamCtx, lr, outW)
		if sanErr != nil {
			cancelStream()
		}
		closeErr := errors.Join(archiveCloseFile(pf.tarPR), archiveCloseFile(pf.zstdPW))
		sanitizeDone <- sanitizeOutcome{warnings: warnings, err: errors.Join(sanErr, closeErr)}
	}()

	zstdErr := e.Runner.Run(streamCtx, &cmdexec.Spec{
		Name:   cmdexec.BinZstd,
		Args:   []string{fmt.Sprintf("-%d", zstdLevel), "-q"},
		Stdin:  pf.zstdPR,
		Stdout: pf.outFile,
	})
	closeZstdPRErr := archiveCloseFile(pf.zstdPR)
	if zstdErr != nil {
		cancelStream()
		zstdErr = fmt.Errorf("zstd -%d -q: %w", zstdLevel, zstdErr)
	}

	sanitized := <-sanitizeDone
	tarErr := <-tarDone
	closeOutErr := archiveCloseFile(pf.outFile)

	if combinedErr := errors.Join(sanitized.err, tarErr, zstdErr, closeZstdPRErr, closeOutErr); combinedErr != nil {
		return StackArchiveResult{}, combinedErr
	}
	if err := ensureNonEmptyFile(outPath); err != nil {
		return StackArchiveResult{}, err
	}
	return StackArchiveResult{
		Warnings:          sanitized.warnings,
		UncompressedBytes: outW.n,
	}, nil
}

func (e *Engine) streamSanitizedStackTarToZstdFile(
	ctx context.Context,
	snapSourceDir string,
	stackDir *os.File,
	tarArgs []string,
	zstdLevel int,
	outPath string,
	maxBytes int64,
) (StackArchiveResult, error) {
	snapRoot, rootErr := openRoot(snapSourceDir)
	if rootErr != nil {
		return StackArchiveResult{}, fmt.Errorf("open snapshot root %q: %w", snapSourceDir, rootErr)
	}
	matches, matchErr := sameOpenDirectory(stackDir, snapRoot)
	if matchErr != nil || !matches {
		closeRootErr := snapRoot.Close()
		if matchErr != nil {
			return StackArchiveResult{}, errors.Join(matchErr, closeRootErr)
		}
		return StackArchiveResult{}, errors.Join(
			fmt.Errorf("sanitizer root %q differs from the directory passed to tar", snapSourceDir),
			closeRootErr,
		)
	}

	res, streamErr := e.streamFilteredTarToZstdFile(ctx, tarArgs, stackDir, zstdLevel, outPath, maxBytes, func(sCtx context.Context, r io.Reader, w io.Writer) ([]string, error) {
		return sanitizeStackTarStream(sCtx, snapRoot, r, w)
	})
	closeRootErr := snapRoot.Close()
	if combined := errors.Join(streamErr, closeRootErr); combined != nil {
		return StackArchiveResult{}, combined
	}
	return res, nil
}

func sanitizeStackTarStream(ctx context.Context, snapRoot *os.Root, r io.Reader, w io.Writer) ([]string, error) {
	tr := tar.NewReader(r)
	tw := tar.NewWriter(w)
	seenRegular := make(map[string]struct{})
	var warnings []string

	for {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("context canceled while sanitizing stack tar stream: %w", ctxErr)
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read stack tar entry for sanitization: %w", err)
		}
		if hdr.Typeflag == tar.TypeDir && path.Clean(hdr.Name) == "." {
			continue
		}

		slashRel, pathErr := sanitizeTarMemberPath(hdr.Name)
		if pathErr != nil {
			return nil, pathErr
		}

		warn, procErr := processSanitizedStackEntry(snapRoot, hdr, slashRel, tr, tw, seenRegular)
		if procErr != nil {
			return nil, procErr
		}
		if warn != "" {
			warnings = append(warnings, warn)
		}
	}

	if err := tw.Close(); err != nil {
		return nil, fmt.Errorf("finalize sanitized tar stream: %w", err)
	}
	return warnings, nil
}

func processSanitizedStackEntry(
	snapRoot *os.Root,
	hdr *tar.Header,
	slashRel string,
	tr io.Reader,
	tw *tar.Writer,
	seenRegular map[string]struct{},
) (string, error) {
	switch hdr.Typeflag {
	case tar.TypeDir:
		if err := tw.WriteHeader(sanitizedHeader(hdr, slashRel, tar.TypeDir, 0, "")); err != nil {
			return "", fmt.Errorf("write sanitized directory header %q: %w", slashRel, err)
		}
		return "", nil
	case tar.TypeReg:
		if err := tw.WriteHeader(sanitizedHeader(hdr, slashRel, tar.TypeReg, hdr.Size, "")); err != nil {
			return "", fmt.Errorf("write sanitized file header %q: %w", slashRel, err)
		}
		if _, err := io.Copy(tw, tr); err != nil {
			return "", fmt.Errorf("copy sanitized file %q: %w", slashRel, err)
		}
		seenRegular[slashRel] = struct{}{}
		return "", nil
	case tar.TypeSymlink:
		if err := validateSnapshotSymlink(snapRoot, slashRel, hdr.Linkname); err != nil {
			return fmt.Sprintf("skipped unsafe symlink %q -> %q: %v", slashRel, hdr.Linkname, err), nil
		}
		if err := tw.WriteHeader(sanitizedHeader(hdr, slashRel, tar.TypeSymlink, 0, hdr.Linkname)); err != nil {
			return "", fmt.Errorf("write sanitized symlink header %q: %w", slashRel, err)
		}
		return "", nil
	case tar.TypeLink:
		return processSanitizedStackHardlink(snapRoot, hdr, slashRel, tw, seenRegular)
	default:
		return fmt.Sprintf("skipped non-restorable entry %q (type %s)", slashRel, tarTypeLabel(hdr.Typeflag)), nil
	}
}

func processSanitizedStackHardlink(
	snapRoot *os.Root,
	hdr *tar.Header,
	slashRel string,
	tw *tar.Writer,
	seenRegular map[string]struct{},
) (string, error) {
	targetRel, targetErr := sanitizeTarMemberPath(hdr.Linkname)
	if targetErr != nil || targetRel == slashRel {
		return "", fmt.Errorf("unsafe hardlink target %q for %q", hdr.Linkname, slashRel)
	}

	relTargetOS := filepath.FromSlash(targetRel)
	linfo, lstatErr := archiveRootLstat(snapRoot, relTargetOS)
	if lstatErr != nil {
		if errors.Is(lstatErr, os.ErrNotExist) {
			return fmt.Sprintf("skipped dangling hardlink %q -> %q", slashRel, targetRel), nil
		}
		return "", lstatErr
	}

	if linfo.Mode()&os.ModeSymlink != 0 {
		symTarget, rlErr := archiveRootReadlink(snapRoot, relTargetOS)
		if rlErr != nil {
			return "", rlErr
		}
		if valErr := validateSnapshotSymlink(snapRoot, slashRel, symTarget); valErr != nil {
			return fmt.Sprintf("skipped unsafe hard-linked symlink %q -> %q: %v", slashRel, symTarget, valErr), nil
		}
		if hdrErr := tw.WriteHeader(sanitizedHeader(hdr, slashRel, tar.TypeSymlink, 0, symTarget)); hdrErr != nil {
			return "", fmt.Errorf("write sanitized hard-linked symlink %q: %w", slashRel, hdrErr)
		}
		return "", nil
	}

	if !linfo.Mode().IsRegular() {
		return fmt.Sprintf("skipped hardlink %q to non-regular target %q (%s)", slashRel, targetRel, linfo.Mode().Type()), nil
	}
	if _, ok := seenRegular[targetRel]; !ok {
		return "", fmt.Errorf("hardlink %q references unseen regular target %q", slashRel, targetRel)
	}
	if hdrErr := tw.WriteHeader(sanitizedHeader(hdr, slashRel, tar.TypeLink, 0, targetRel)); hdrErr != nil {
		return "", fmt.Errorf("write sanitized hardlink header %q: %w", slashRel, hdrErr)
	}
	return "", nil
}

func sanitizedHeader(src *tar.Header, slashRel string, typeflag byte, size int64, linkname string) *tar.Header {
	return &tar.Header{
		Typeflag: typeflag,
		Name:     slashRel,
		Linkname: linkname,
		Size:     size,
		Mode:     src.Mode & 0o777,
		Uid:      src.Uid,
		Gid:      src.Gid,
		ModTime:  src.ModTime,
	}
}

func tarTypeLabel(flag byte) string {
	switch flag {
	case tar.TypeFifo:
		return "fifo"
	case tar.TypeChar:
		return "char-device"
	case tar.TypeBlock:
		return "block-device"
	default:
		return fmt.Sprintf("0x%02x", flag)
	}
}
