package archive

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
)

const (
	maxManifestSize     = 8 << 20
	maxContainerEntries = 1024
	bytesPerGiB         = int64(1 << 30)
)

// ContainerLimits caps entry count, outer TAR bytes, and inner uncompressed payload bytes permitted when reading a backup container.
type ContainerLimits struct {
	MaxEntries           int
	MaxBytes             int64
	MaxUncompressedBytes int64
}

func gibToBytes(gb uint64) int64 {
	maxGB := uint64(math.MaxInt64 / bytesPerGiB)
	if gb > maxGB {
		return math.MaxInt64
	}
	return int64(gb) * bytesPerGiB
}

// ContainerLimitsFromGB converts a configured maximum archive size in GiB into enforceable container and uncompressed bounds.
func ContainerLimitsFromGB(maxArchiveGB uint64) ContainerLimits {
	return ContainerLimitsFromConfig(maxArchiveGB, 0)
}

// ContainerLimitsFromConfig converts outer max_archive_gb and optional max_uncompressed_gb into enforceable limits.
func ContainerLimitsFromConfig(maxArchiveGB, maxUncompressedGB uint64) ContainerLimits {
	if maxArchiveGB == 0 {
		maxArchiveGB = config.DefaultMaxArchiveGB
	}
	if maxUncompressedGB == 0 {
		maxUncompressedGB = max(uint64(config.DefaultMaxUncompressedGB), maxArchiveGB)
	}
	return ContainerLimits{
		MaxEntries:           maxContainerEntries,
		MaxBytes:             gibToBytes(maxArchiveGB),
		MaxUncompressedBytes: gibToBytes(maxUncompressedGB),
	}
}

func normalizeContainerLimits(limits ContainerLimits) ContainerLimits {
	if limits.MaxEntries <= 0 {
		limits.MaxEntries = maxContainerEntries
	}
	if limits.MaxBytes <= 0 {
		limits.MaxBytes = gibToBytes(config.DefaultMaxArchiveGB)
	}
	if limits.MaxUncompressedBytes <= 0 {
		limits.MaxUncompressedBytes = max(gibToBytes(config.DefaultMaxUncompressedGB), limits.MaxBytes)
	}
	return limits
}

func cappedReadLimit(remaining int64) int64 {
	if remaining == math.MaxInt64 {
		return math.MaxInt64
	}
	return remaining + 1
}

// VerifyContainer reads manifest.json and validates SHA-256 digests of every artifact inside tarPath using default bounds.
func VerifyContainer(ctx context.Context, tarPath string) (Manifest, error) {
	return VerifyContainerWithLimits(ctx, tarPath, ContainerLimits{})
}

// VerifyContainer reads manifest.json, validates SHA-256 digests, and structurally verifies inner compressed archives.
func (e *Engine) VerifyContainer(ctx context.Context, tarPath string) (Manifest, error) {
	return e.VerifyContainerWithLimits(ctx, tarPath, ContainerLimits{})
}

// VerifyContainerWithLimits reads manifest.json and validates SHA-256 digests of every artifact inside tarPath under limits.
func VerifyContainerWithLimits(ctx context.Context, tarPath string, limits ContainerLimits) (Manifest, error) {
	if err := ctx.Err(); err != nil {
		return Manifest{}, fmt.Errorf("context canceled before verifying container %q: %w", tarPath, err)
	}

	cleanTar := filepath.Clean(tarPath)
	file, err := os.Open(cleanTar)
	if err != nil {
		return Manifest{}, fmt.Errorf("open container %q: %w", cleanTar, err)
	}

	manifest, verifyErr := readAndVerifyTar(ctx, file, normalizeContainerLimits(limits))
	closeErr := file.Close()
	if combined := errors.Join(verifyErr, closeErr); combined != nil {
		return Manifest{}, combined
	}
	return manifest, nil
}

// VerifyContainerWithLimits reads manifest.json, validates SHA-256 digests, and structurally verifies inner compressed archives under limits.
func (e *Engine) VerifyContainerWithLimits(ctx context.Context, tarPath string, limits ContainerLimits) (Manifest, error) {
	if err := ctx.Err(); err != nil {
		return Manifest{}, fmt.Errorf("context canceled before verifying container %q: %w", tarPath, err)
	}

	cleanTar := filepath.Clean(tarPath)
	file, err := os.Open(cleanTar)
	if err != nil {
		return Manifest{}, fmt.Errorf("open container %q: %w", cleanTar, err)
	}

	normalized := normalizeContainerLimits(limits)
	manifest, verifyErr := readAndVerifyTar(ctx, file, normalized)
	if verifyErr == nil && (manifest.FilesArchive != "" || manifest.HostFilesArchive != "") {
		if _, seekErr := fileSeekFn(file, 0, io.SeekStart); seekErr != nil {
			verifyErr = fmt.Errorf("rewind container %q: %w", cleanTar, seekErr)
		} else {
			verifyErr = e.verifyInnerArchivesFromTar(ctx, file, &manifest, normalized)
		}
	}
	closeErr := file.Close()
	if combined := errors.Join(verifyErr, closeErr); combined != nil {
		return Manifest{}, combined
	}
	return manifest, nil
}

func (e *Engine) verifyInnerArchivesFromTar(
	ctx context.Context,
	r io.Reader,
	manifest *Manifest,
	limits ContainerLimits,
) error {
	if err := requireManifestArtifact(manifest, manifest.FilesArchive, "files_archive"); err != nil {
		return err
	}
	if err := requireManifestArtifact(manifest, manifest.HostFilesArchive, "host_files_archive"); err != nil {
		return err
	}

	tr := tar.NewReader(r)
	var (
		verifiedFiles bool
		verifiedHost  bool
	)

	for {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("context canceled during inner archive verification: %w", ctxErr)
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("re-read container tar header: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}

		cleanMember, pathErr := sanitizeTarMemberPath(hdr.Name)
		if pathErr != nil {
			return pathErr
		}
		if err := e.verifyMatchingInnerMember(ctx, tr, manifest, cleanMember, limits, &verifiedFiles, &verifiedHost); err != nil {
			return err
		}
	}

	return ensureInnerArchivesVerified(manifest, verifiedFiles, verifiedHost)
}

func requireManifestArtifact(manifest *Manifest, relName, field string) error {
	if relName == "" {
		return nil
	}
	err := manifest.ValidateArtifactPath(relName)
	if err == nil {
		return nil
	}
	if errors.Is(err, errArtifactDigestMissing) {
		return fmt.Errorf("manifest %s %q is missing from verified container artifacts", field, relName)
	}
	return fmt.Errorf("unsafe manifest %s %q: %w", field, relName, err)
}

func (e *Engine) verifyMatchingInnerMember(
	ctx context.Context,
	tr *tar.Reader,
	manifest *Manifest,
	cleanMember string,
	limits ContainerLimits,
	verifiedFiles *bool,
	verifiedHost *bool,
) error {
	switch cleanMember {
	case manifest.FilesArchive:
		innerLimit := EffectiveInnerLimit(manifest.FilesUncompressedBytes, limits.MaxUncompressedBytes)
		if err := e.streamDecompressTarReader(ctx, cleanMember, tr, innerLimit, func(inner *tar.Reader) error {
			_, valErr := validateStackTarStream(ctx, inner)
			return valErr
		}); err != nil {
			return fmt.Errorf("verify inner files archive %q: %w", cleanMember, err)
		}
		*verifiedFiles = true
	case manifest.HostFilesArchive:
		innerLimit := EffectiveInnerLimit(manifest.HostFilesUncompressedBytes, limits.MaxUncompressedBytes)
		if err := e.streamDecompressTarReader(ctx, cleanMember, tr, innerLimit, func(inner *tar.Reader) error {
			return validateHostTarStream(ctx, inner)
		}); err != nil {
			return fmt.Errorf("verify inner host_files archive %q: %w", cleanMember, err)
		}
		*verifiedHost = true
	}
	return nil
}

func ensureInnerArchivesVerified(manifest *Manifest, verifiedFiles, verifiedHost bool) error {
	if manifest.FilesArchive != "" && !verifiedFiles {
		return fmt.Errorf("manifest files_archive %q was not verified", manifest.FilesArchive)
	}
	if manifest.HostFilesArchive != "" && !verifiedHost {
		return fmt.Errorf("manifest host_files_archive %q was not verified", manifest.HostFilesArchive)
	}
	return nil
}

// EffectiveInnerLimit returns declaredBytes capped to fallbackMax when positive, or fallbackMax otherwise.
func EffectiveInnerLimit(declaredBytes, fallbackMax int64) int64 {
	if declaredBytes > 0 && declaredBytes < fallbackMax {
		return declaredBytes
	}
	return fallbackMax
}

func validateContainerEntryHeader(hdr *tar.Header, remaining int64, limits ContainerLimits) error {
	if hdr.Typeflag != tar.TypeReg {
		return fmt.Errorf("unsupported non-regular tar entry %q (type %c)", hdr.Name, hdr.Typeflag)
	}
	for k := range hdr.PAXRecords {
		if strings.HasPrefix(k, "GNU.sparse.") {
			return fmt.Errorf("unsupported sparse tar entry %q", hdr.Name)
		}
	}
	if hdr.Size < 0 {
		return fmt.Errorf("negative size %d for tar entry %q", hdr.Size, hdr.Name)
	}
	if hdr.Size > remaining {
		return fmt.Errorf("container payload exceeds maximum allowed size of %d bytes", limits.MaxBytes)
	}
	return nil
}

func readAndVerifyTar(ctx context.Context, r io.Reader, limits ContainerLimits) (Manifest, error) {
	tr := tar.NewReader(r)
	var (
		manifest   Manifest
		hasMan     bool
		entries    int
		totalBytes int64
		actualSums = make(map[string]string)
	)

	for {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return Manifest{}, fmt.Errorf("context canceled during container verification: %w", ctxErr)
		}

		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return Manifest{}, fmt.Errorf("read container tar header: %w", err)
		}

		entries++
		if entries > limits.MaxEntries {
			return Manifest{}, fmt.Errorf("container entry count exceeds limit %d", limits.MaxEntries)
		}

		if hdr.Typeflag == tar.TypeDir {
			continue
		}
		if err := processContainerEntry(tr, hdr, limits, &totalBytes, &manifest, &hasMan, actualSums); err != nil {
			return Manifest{}, err
		}
	}

	if !hasMan {
		return Manifest{}, errors.New("container missing manifest.json")
	}
	if err := compareChecksums(&manifest, actualSums); err != nil {
		return Manifest{}, err
	}
	return manifest, nil
}

func processContainerEntry(
	tr *tar.Reader,
	hdr *tar.Header,
	limits ContainerLimits,
	totalBytes *int64,
	manifest *Manifest,
	hasMan *bool,
	actualSums map[string]string,
) error {
	remaining := limits.MaxBytes - *totalBytes
	if valErr := validateContainerEntryHeader(hdr, remaining, limits); valErr != nil {
		return valErr
	}

	cleanMember, pathErr := sanitizeTarMemberPath(hdr.Name)
	if pathErr != nil {
		return pathErr
	}

	if cleanMember == ManifestFilename {
		if *hasMan {
			return errors.New("duplicate manifest.json in container")
		}
		parsed, readBytes, parseErr := decodeManifestEntry(tr, hdr.Size)
		if parseErr != nil {
			return parseErr
		}
		*totalBytes += readBytes
		*manifest = parsed
		*hasMan = true
		return nil
	}
	if _, exists := actualSums[cleanMember]; exists {
		return fmt.Errorf("duplicate container member %q", cleanMember)
	}

	digest, written, hashErr := hashContainerEntry(tr, cleanMember, hdr.Size, remaining, limits)
	if hashErr != nil {
		return hashErr
	}
	*totalBytes += written
	actualSums[cleanMember] = digest
	return nil
}

var hashReaderFn = hashReader

func hashContainerEntry(r io.Reader, name string, expectedSize, remaining int64, limits ContainerLimits) (digest string, written int64, err error) {
	digest, written, err = hashReaderFn(r, remaining)
	if err != nil {
		return "", written, fmt.Errorf("hash container entry %q: %w", name, err)
	}
	if written > remaining {
		return "", written, fmt.Errorf("container payload exceeds maximum allowed size of %d bytes", limits.MaxBytes)
	}
	if written != expectedSize {
		return "", written, fmt.Errorf("container entry %q size mismatch: header=%d read=%d", name, expectedSize, written)
	}
	return digest, written, nil
}

func decodeManifestEntry(r io.Reader, size int64) (Manifest, int64, error) {
	if size <= 0 || size > maxManifestSize {
		return Manifest{}, 0, fmt.Errorf("manifest.json size %d exceeds bounds", size)
	}

	data, err := io.ReadAll(io.LimitReader(r, maxManifestSize))
	if err != nil {
		return Manifest{}, 0, fmt.Errorf("read manifest.json: %w", err)
	}

	var manifest Manifest
	if decErr := json.Unmarshal(data, &manifest); decErr != nil {
		return Manifest{}, 0, fmt.Errorf("parse manifest.json: %w", decErr)
	}
	if manifest.SchemaVersion != ManifestSchemaVersion {
		return Manifest{}, 0, fmt.Errorf("unsupported manifest schema version %d", manifest.SchemaVersion)
	}
	return manifest, int64(len(data)), nil
}

func hashReader(r io.Reader, remaining int64) (digest string, written int64, err error) {
	hasher := sha256.New()
	written, err = io.Copy(hasher, io.LimitReader(r, cappedReadLimit(remaining)))
	if err != nil {
		return "", written, fmt.Errorf("stream tar payload: %w", err)
	}
	return hex.EncodeToString(hasher.Sum(nil)), written, nil
}

func compareChecksums(manifest *Manifest, actualSums map[string]string) error {
	for expectedPath, expectedHash := range manifest.Artifacts {
		actualHash, ok := actualSums[expectedPath]
		if !ok {
			return fmt.Errorf("manifest artifact %q is missing from container", expectedPath)
		}
		if actualHash != expectedHash {
			return fmt.Errorf("checksum mismatch for %q: expected %s, got %s", expectedPath, expectedHash, actualHash)
		}
	}

	for actualPath := range actualSums {
		if _, listed := manifest.Artifacts[actualPath]; !listed {
			return fmt.Errorf("unexpected unverified entry %q in container", actualPath)
		}
	}
	return nil
}
