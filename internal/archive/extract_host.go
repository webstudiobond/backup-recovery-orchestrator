package archive

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

var hostExtractBaseDir = string(filepath.Separator)

// ValidateHostArchiveFile validates the structure of an open compressed host_files archive before touching host paths.
func (e *Engine) ValidateHostArchiveFile(
	ctx context.Context,
	hostFile *os.File,
	archiveLabel string,
	maxBytes int64,
) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("context canceled before validating host_files archive: %w", err)
	}
	if _, seekErr := fileSeekFn(hostFile, 0, io.SeekStart); seekErr != nil {
		return seekErr
	}
	if err := e.streamDecompressTarReader(ctx, archiveLabel, hostFile, maxBytes, func(tr *tar.Reader) error {
		return validateHostTarStream(ctx, tr)
	}); err != nil {
		return fmt.Errorf("pre-validate host_files archive %q: %w", archiveLabel, err)
	}
	return nil
}

// ExtractValidatedHostArchiveFile extracts allowlisted regular files from a pre-validated host_files archive while remapping stack IDs.
func (e *Engine) ExtractValidatedHostArchiveFile(
	ctx context.Context,
	hostFile *os.File,
	archiveLabel string,
	allowedRelPaths []string,
	maxBytes int64,
	remap OwnerRemap,
) error {
	if len(allowedRelPaths) == 0 {
		return nil
	}
	allowedSet, err := buildAllowedHostSet(allowedRelPaths)
	if err != nil {
		return err
	}
	if _, seekErr := fileSeekFn(hostFile, 0, io.SeekStart); seekErr != nil {
		return seekErr
	}

	return e.streamDecompressTarReader(ctx, archiveLabel, hostFile, maxBytes, func(tr *tar.Reader) error {
		return extractHostTarStream(ctx, tr, hostExtractBaseDir, allowedSet, remap)
	})
}

// ExtractHostFiles validates and extracts allowlisted regular host_files while remapping numeric stack ownership.
func (e *Engine) ExtractHostFiles(
	ctx context.Context,
	hostFilesTarZstPath string,
	allowedRelPaths []string,
	maxBytes int64,
	remap OwnerRemap,
) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("context canceled before extracting host_files: %w", err)
	}
	if len(allowedRelPaths) == 0 {
		return nil
	}
	if _, err := buildAllowedHostSet(allowedRelPaths); err != nil {
		return err
	}

	inFile, err := os.Open(filepath.Clean(hostFilesTarZstPath))
	if err != nil {
		return fmt.Errorf("open compressed host archive %q: %w", hostFilesTarZstPath, err)
	}

	if valErr := e.ValidateHostArchiveFile(ctx, inFile, hostFilesTarZstPath, maxBytes); valErr != nil {
		return errors.Join(valErr, archiveCloseFile(inFile))
	}
	extractErr := e.ExtractValidatedHostArchiveFile(ctx, inFile, hostFilesTarZstPath, allowedRelPaths, maxBytes, remap)
	return errors.Join(extractErr, archiveCloseFile(inFile))
}

func buildAllowedHostSet(allowedRelPaths []string) (map[string]struct{}, error) {
	allowedSet := make(map[string]struct{}, len(allowedRelPaths))
	for _, raw := range allowedRelPaths {
		cleanRel, err := sanitizeTarMemberPath(raw)
		if err != nil {
			return nil, err
		}
		allowedSet[cleanRel] = struct{}{}
	}
	return allowedSet, nil
}

func openHostParentRoot(hostBaseDir, relOS string) (*os.Root, string, error) {
	absTarget := filepath.Join(filepath.Clean(hostBaseDir), relOS)
	parentDir := filepath.Dir(absTarget)
	baseName := filepath.Base(absTarget)
	if mkErr := osMkdirAll(parentDir, 0o750); mkErr != nil {
		return nil, "", fmt.Errorf("create host parent directory for %q: %w", relOS, mkErr)
	}
	parentRoot, openErr := openRoot(parentDir)
	if openErr != nil {
		return nil, "", fmt.Errorf("open host parent directory %q: %w", parentDir, openErr)
	}
	return parentRoot, baseName, nil
}

func extractHostTarStream(ctx context.Context, tr *tar.Reader, hostBaseDir string, allowedSet map[string]struct{}, remap OwnerRemap) error {
	return iterateTarEntries(ctx, tr, "host_files extraction", "host_files", func(hdr *tar.Header, slashRel string) error {
		return extractHostEntry(hostBaseDir, hdr, slashRel, tr, allowedSet, remap)
	})
}

func extractHostEntry(
	hostBaseDir string,
	hdr *tar.Header,
	slashRel string,
	tr io.Reader,
	allowedSet map[string]struct{},
	remap OwnerRemap,
) error {
	mode := os.FileMode(hdr.Mode & 0o777)
	relOS := filepath.FromSlash(slashRel)
	uid, gid := remap.Apply(hdr.Uid, hdr.Gid)

	switch hdr.Typeflag {
	case tar.TypeDir:
		if _, ok := allowedSet[slashRel]; ok {
			return fmt.Errorf("expected regular file for host_file %q, got directory entry in archive", slashRel)
		}
		return nil
	case tar.TypeReg:
		if _, ok := allowedSet[slashRel]; !ok {
			return nil
		}
		parentRoot, baseName, openErr := openHostParentRoot(hostBaseDir, relOS)
		if openErr != nil {
			return openErr
		}
		writeErr := writeRegularRootEntryNoFollow(parentRoot, baseName, tr, mode, uid, gid)
		return errors.Join(writeErr, parentRoot.Close())
	default:
		return fmt.Errorf("unsupported host tar entry type %q for %q", hdr.Typeflag, hdr.Name)
	}
}
