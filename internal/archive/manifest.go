package archive

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
)

// Manifest constants define TAR container layout standards, schema versioning, and archive classifications for verification and restore orchestration.
const (
	ManifestFilename      = "manifest.json"
	ManifestSchemaVersion = 1
	SelfBackupKind        = "self_backup"
)

// ManifestDB records metadata needed to locate and stream-decompress a database dump from a backup container.
type ManifestDB struct {
	ID                string `json:"id"`
	Driver            string `json:"driver"`
	ArtifactPath      string `json:"artifact_path"`
	UncompressedBytes int64  `json:"uncompressed_bytes,omitempty"`
}

// ManifestHostFile records host-level files outside stack_dir and whether they were captured in the host-files archive.
type ManifestHostFile struct {
	Path    string `json:"path"`
	TarPath string `json:"tar_path"`
	Present bool   `json:"present"`
}

// Manifest captures container artifact inventory and SHA-256 digests inside each backup container.
type Manifest struct {
	Artifacts                  map[string]string              `json:"artifacts"`
	Kind                       string                         `json:"kind,omitempty"`
	CreatedAt                  string                         `json:"created_at"`
	StackName                  string                         `json:"stack_name"`
	FilesArchive               string                         `json:"files_archive"`
	HostFilesArchive           string                         `json:"host_files_archive,omitempty"`
	ReverseProxy               config.StackReverseProxyConfig `json:"reverse_proxy"`
	Databases                  []ManifestDB                   `json:"databases,omitempty"`
	HostFiles                  []ManifestHostFile             `json:"host_files,omitempty"`
	User                       config.UserConfig              `json:"user"`
	SchemaVersion              int                            `json:"schema_version"`
	FilesUncompressedBytes     int64                          `json:"files_uncompressed_bytes,omitempty"`
	HostFilesUncompressedBytes int64                          `json:"host_files_uncompressed_bytes,omitempty"`
}

var errArtifactDigestMissing = errors.New("missing from verified manifest digests")

// ValidateArtifactPath verifies that artPath is a clean local container member listed in the verified artifact digests.
func (m *Manifest) ValidateArtifactPath(artPath string) error {
	cleanName, err := sanitizeTarMemberPath(artPath)
	if err != nil {
		return fmt.Errorf("unsafe artifact path %q: %w", artPath, err)
	}
	if cleanName != artPath {
		return fmt.Errorf("unsafe artifact path %q", artPath)
	}
	if cleanName == ManifestFilename {
		return fmt.Errorf("artifact path %q cannot reference manifest file", artPath)
	}
	if m == nil {
		return errors.New("manifest must not be nil")
	}
	if _, ok := m.Artifacts[cleanName]; !ok {
		return fmt.Errorf("artifact %q: %w", artPath, errArtifactDigestMissing)
	}
	return nil
}

// StackFilesArchiveName returns the container member filename for compressed stack files.
func StackFilesArchiveName(stackName, stamp string) string {
	return fmt.Sprintf("%s_files_%s.tar.zst", stackName, stamp)
}

// StackHostFilesArchiveName returns the container member filename for compressed host_files.
func StackHostFilesArchiveName(stackName, stamp string) string {
	return fmt.Sprintf("%s_host_files_%s.tar.zst", stackName, stamp)
}

// StackDBArchiveName returns the database dump filename for the container, disambiguating multi-DB stacks.
func StackDBArchiveName(stackName, dbID, stamp string, totalDBs int) string {
	if totalDBs <= 1 || dbID == "" {
		return fmt.Sprintf("%s_db_%s.sql.zst", stackName, stamp)
	}
	return fmt.Sprintf("%s_db_%s_%s.sql.zst", stackName, dbID, stamp)
}

func sha256File(path string) (string, error) {
	file, err := os.Open(filepath.Clean(path))
	if err != nil {
		return "", fmt.Errorf("open %q for sha256: %w", path, err)
	}

	hasher := sha256.New()
	_, copyErr := io.Copy(hasher, file)
	closeErr := file.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		return "", fmt.Errorf("hash %q: %w", path, err)
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}
