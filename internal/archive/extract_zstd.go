package archive

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/cmdexec"
)

func defaultFileSeek(f *os.File, offset int64, whence int) (int64, error) {
	pos, err := f.Seek(offset, whence)
	if err != nil {
		return 0, fmt.Errorf("seek archive file %q: %w", f.Name(), err)
	}
	return pos, nil
}

func defaultRootLink(r *os.Root, oldname, newname string) error {
	if err := r.Link(oldname, newname); err != nil {
		return fmt.Errorf("create hardlink %q -> %q: %w", newname, oldname, err)
	}
	return nil
}

var (
	currentEuid = os.Geteuid
	rootLchown  = (*os.Root).Lchown
	rootMkdir   = (*os.Root).Mkdir
	rootLinkFn  = defaultRootLink
	fileSeekFn  = defaultFileSeek
)

type pendingDirMeta struct {
	relOS string
	mode  os.FileMode
	uid   int
	gid   int
}

type limitedByteReader struct {
	r         io.Reader
	remaining int64
	limit     int64
}

func (l *limitedByteReader) Read(p []byte) (int, error) {
	if l.remaining <= 0 {
		var probe [1]byte
		n, err := l.r.Read(probe[:])
		if n > 0 {
			return 0, fmt.Errorf("decompressed stream exceeds maximum allowed size of %d bytes", l.limit)
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return 0, fmt.Errorf("read decompressed tail: %w", err)
		}
		return 0, io.EOF
	}
	if int64(len(p)) > l.remaining {
		p = p[:l.remaining]
	}
	n, err := l.r.Read(p)
	l.remaining -= int64(n)
	if errors.Is(err, io.EOF) {
		return n, io.EOF
	}
	if err != nil {
		return n, fmt.Errorf("read decompressed stream: %w", err)
	}
	return n, nil
}

// ValidateStackArchiveFile streams Pass 1 structural and security checks on an open compressed stack archive.
func (e *Engine) ValidateStackArchiveFile(
	ctx context.Context,
	filesFile *os.File,
	archiveLabel string,
	maxBytes int64,
) (StackTarStats, error) {
	if err := ctx.Err(); err != nil {
		return StackTarStats{}, fmt.Errorf("context canceled before validating stack archive: %w", err)
	}
	if _, err := fileSeekFn(filesFile, 0, io.SeekStart); err != nil {
		return StackTarStats{}, err
	}

	var stats StackTarStats
	if err := e.streamDecompressTarReader(ctx, archiveLabel, filesFile, maxBytes, func(tr *tar.Reader) error {
		var valErr error
		stats, valErr = validateStackTarStream(ctx, tr)
		return valErr
	}); err != nil {
		return StackTarStats{}, fmt.Errorf("pre-validate stack archive %q: %w", archiveLabel, err)
	}
	return stats, nil
}

// ExtractValidatedStackArchiveFile verifies capacity, wipes stackDir, and extracts a pre-validated stack archive while remapping stack ownership.
func (e *Engine) ExtractValidatedStackArchiveFile(
	ctx context.Context,
	filesFile *os.File,
	archiveLabel string,
	stackDir string,
	maxBytes int64,
	stats StackTarStats,
	opts CapacityOptions,
	remap OwnerRemap,
) error {
	cleanStackDir := filepath.Clean(stackDir)
	if cleanStackDir == "" || cleanStackDir == string(filepath.Separator) || cleanStackDir == "." {
		return fmt.Errorf("refusing clean-slate wipe on unsafe stack_dir %q", stackDir)
	}
	if err := CheckExtractCapacity(ctx, cleanStackDir, stats, opts); err != nil {
		return err
	}
	if _, err := fileSeekFn(filesFile, 0, io.SeekStart); err != nil {
		return err
	}
	if err := clearDirectoryContents(cleanStackDir); err != nil {
		return err
	}
	if err := osMkdirAll(cleanStackDir, 0o750); err != nil {
		return fmt.Errorf("ensure stack_dir %q: %w", cleanStackDir, err)
	}

	root, err := openRoot(cleanStackDir)
	if err != nil {
		return fmt.Errorf("open stack_dir root %q: %w", cleanStackDir, err)
	}

	extractErr := e.streamDecompressTarReader(ctx, archiveLabel, filesFile, maxBytes, func(tr *tar.Reader) error {
		return extractStackTarStream(ctx, tr, root, remap)
	})
	return errors.Join(extractErr, root.Close())
}

// ExtractStackFilesCleanSlate validates filesTarZstPath and capacity, wipes stackDir, and extracts while remapping stack ownership.
func (e *Engine) ExtractStackFilesCleanSlate(
	ctx context.Context,
	filesTarZstPath string,
	stackDir string,
	maxBytes int64,
	remap OwnerRemap,
) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("context canceled before extracting stack files: %w", err)
	}

	cleanStackDir := filepath.Clean(stackDir)
	if cleanStackDir == "" || cleanStackDir == string(filepath.Separator) || cleanStackDir == "." {
		return fmt.Errorf("refusing clean-slate wipe on unsafe stack_dir %q", stackDir)
	}

	inFile, err := os.Open(filepath.Clean(filesTarZstPath))
	if err != nil {
		return fmt.Errorf("open compressed archive %q: %w", filesTarZstPath, err)
	}

	stats, valErr := e.ValidateStackArchiveFile(ctx, inFile, filesTarZstPath, maxBytes)
	if valErr != nil {
		return errors.Join(valErr, archiveCloseFile(inFile))
	}
	extractErr := e.ExtractValidatedStackArchiveFile(ctx, inFile, filesTarZstPath, cleanStackDir, maxBytes, stats, CapacityOptions{AllowReclaim: true}, remap)
	return errors.Join(extractErr, archiveCloseFile(inFile))
}

func effectiveStreamMaxBytes(maxBytes int64) int64 {
	if maxBytes > 0 {
		return maxBytes
	}
	return ContainerLimitsFromConfig(0, 0).MaxUncompressedBytes
}

func (e *Engine) streamDecompressTarReader(
	ctx context.Context,
	archiveLabel string,
	src io.Reader,
	maxBytes int64,
	consume func(*tar.Reader) error,
) error {
	pr, pw, pipeErr := archivePipe()
	if pipeErr != nil {
		return fmt.Errorf("create decompress pipe: %w", pipeErr)
	}

	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()

	zstdDone := make(chan error, 1)
	go func() {
		zstdErr := e.Runner.Run(streamCtx, &cmdexec.Spec{
			Name:   cmdexec.BinZstd,
			Args:   []string{"-dc"},
			Stdin:  src,
			Stdout: pw,
		})
		if zstdErr != nil {
			zstdErr = fmt.Errorf("decompress %q: %w", archiveLabel, zstdErr)
		}
		zstdDone <- errors.Join(zstdErr, archiveCloseFile(pw))
	}()

	limit := effectiveStreamMaxBytes(maxBytes)
	tr := tar.NewReader(&limitedByteReader{
		r:         pr,
		remaining: limit,
		limit:     limit,
	})
	consumeErr := consume(tr)
	if consumeErr != nil {
		cancelStream()
	}
	closePrErr := archiveCloseFile(pr)
	zstdErr := <-zstdDone

	if consumeErr != nil {
		return errors.Join(consumeErr, closePrErr)
	}
	return errors.Join(zstdErr, closePrErr)
}
