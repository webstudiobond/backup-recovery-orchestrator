package archive

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVerifyContainer(t *testing.T) {
	t.Parallel()

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	validPayload := []byte("sample container content")
	validDigest := sha256.Sum256(validPayload)
	validManifest := fmt.Sprintf(`{"schema_version":1,"artifacts":{"sample.txt":%q}}`, hex.EncodeToString(validDigest[:]))

	cases := []struct {
		entries     map[string]string
		ctx         context.Context
		name        string
		errContains string
		skipWrite   bool
	}{
		{
			ctx:         canceledCtx,
			name:        "canceled context",
			errContains: "context canceled before verifying container",
			skipWrite:   true,
		},
		{
			ctx:         context.Background(),
			name:        "nonexistent tar file",
			errContains: "open container",
			skipWrite:   true,
		},
		{
			entries:     map[string]string{"site1_files_2026-11-16_10-00-00.tar.zst": "abc"},
			ctx:         context.Background(),
			name:        "missing manifest",
			errContains: "missing manifest.json",
		},
		{
			entries: map[string]string{
				ManifestFilename:                        `{"schema_version":1,"artifacts":{"app_files_2026-11-16_11-00-00.tar.zst":"0000"}}`,
				"app_files_2026-11-16_11-00-00.tar.zst": "corrupted",
			},
			ctx:         context.Background(),
			name:        "checksum mismatch container entry",
			errContains: "checksum mismatch",
		},
		{
			entries: map[string]string{
				ManifestFilename: `{"schema_version":1,"artifacts":{}}`,
				"rogue.txt":      "payload",
			},
			ctx:         context.Background(),
			name:        "unexpected unverified file",
			errContains: "unverified entry",
		},
		{
			entries: map[string]string{
				"../escape.txt": "bad",
			},
			ctx:         context.Background(),
			name:        "path traversal member",
			errContains: "unsafe archive member path",
		},
		{
			entries: map[string]string{
				ManifestFilename: `{"schema_version":1,"artifacts":{"expected_absent.tar.zst":"abcd"}}`,
			},
			ctx:         context.Background(),
			name:        "missing artifact from container",
			errContains: "is missing from container",
		},
		{
			entries: map[string]string{
				ManifestFilename: validManifest,
				"sample.txt":     string(validPayload),
			},
			ctx:  context.Background(),
			name: "valid container success",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tarPath := filepath.Join(t.TempDir(), "target.tar")
			if !tc.skipWrite {
				writeRawTar(t, tarPath, tc.entries)
			}

			manifest, err := VerifyContainer(tc.ctx, tarPath)
			if tc.errContains != "" {
				if err == nil || !strings.Contains(err.Error(), tc.errContains) {
					t.Fatalf("expected error containing %q, got %v", tc.errContains, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if manifest.SchemaVersion != ManifestSchemaVersion {
				t.Fatalf("unexpected schema version: %d", manifest.SchemaVersion)
			}
		})
	}
}

func TestReadAndVerifyTarStreamErrors(t *testing.T) {
	t.Parallel()

	t.Run("canceled context during verification", func(t *testing.T) {
		t.Parallel()

		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		manBytes := []byte(`{"schema_version":1,"artifacts":{}}`)
		hdrMan := &tar.Header{Name: ManifestFilename, Mode: 0o600, Size: int64(len(manBytes)), Typeflag: tar.TypeReg}
		if err := tw.WriteHeader(hdrMan); err != nil {
			t.Fatalf("write man header: %v", err)
		}
		if _, err := tw.Write(manBytes); err != nil {
			t.Fatalf("write man: %v", err)
		}
		nextBytes := []byte("next")
		hdrFile := &tar.Header{Name: "next.txt", Mode: 0o600, Size: int64(len(nextBytes)), Typeflag: tar.TypeReg}
		if err := tw.WriteHeader(hdrFile); err != nil {
			t.Fatalf("write next header: %v", err)
		}
		if _, err := tw.Write(nextBytes); err != nil {
			t.Fatalf("write next: %v", err)
		}
		if err := tw.Close(); err != nil {
			t.Fatalf("close tar: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		r := &cancelAfterBytesReader{
			r:      bytes.NewReader(buf.Bytes()),
			cancel: cancel,
			remain: len(buf.Bytes()) / 2,
		}

		_, err := readAndVerifyTar(ctx, r, normalizeContainerLimits(ContainerLimits{}))
		if err == nil || !strings.Contains(err.Error(), "context canceled during container verification") {
			t.Fatalf("expected context canceled error, got %v", err)
		}
	})

	t.Run("read container tar header error", func(t *testing.T) {
		t.Parallel()

		_, err := readAndVerifyTar(context.Background(), &failingReader{err: errors.New("read header fail")}, normalizeContainerLimits(ContainerLimits{}))
		if err == nil || !strings.Contains(err.Error(), "read container tar header") {
			t.Fatalf("expected header error, got %v", err)
		}
	})

	t.Run("hash entry error on stream failure", func(t *testing.T) {
		t.Parallel()

		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		if err := tw.WriteHeader(&tar.Header{Name: "data.bin", Mode: 0o600, Size: 1024, Typeflag: tar.TypeReg}); err != nil {
			t.Fatalf("write header: %v", err)
		}

		r := io.MultiReader(bytes.NewReader(buf.Bytes()), &failingReader{err: errors.New("stream fault")})
		_, err := readAndVerifyTar(context.Background(), r, normalizeContainerLimits(ContainerLimits{}))
		if err == nil || !strings.Contains(err.Error(), "hash container entry") {
			t.Fatalf("expected hash error, got %v", err)
		}
	})
}

func TestReadAndVerifyTarEntries(t *testing.T) {
	t.Parallel()

	t.Run("directory entry is skipped and non regular entry rejected", func(t *testing.T) {
		t.Parallel()

		data := []byte("payload")
		digest := sha256.Sum256(data)
		manBody := fmt.Sprintf(`{"schema_version":1,"artifacts":{"sub/item.txt":%q}}`, hex.EncodeToString(digest[:]))

		rawTar := makeCustomTarBytes(t, []customTarEntry{
			{header: &tar.Header{Name: "sub/", Mode: 0o755, Typeflag: tar.TypeDir}},
			{header: &tar.Header{Name: ManifestFilename, Mode: 0o600, Size: int64(len(manBody)), Typeflag: tar.TypeReg}, body: []byte(manBody)},
			{header: &tar.Header{Name: "sub/item.txt", Mode: 0o600, Size: int64(len(data)), Typeflag: tar.TypeReg}, body: data},
		})

		manifest, err := readAndVerifyTar(context.Background(), bytes.NewReader(rawTar), normalizeContainerLimits(ContainerLimits{}))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if manifest.SchemaVersion != ManifestSchemaVersion {
			t.Fatalf("expected schema version 1, got %d", manifest.SchemaVersion)
		}
	})

	t.Run("unsupported non regular entry rejected", func(t *testing.T) {
		t.Parallel()

		rawTar := makeCustomTarBytes(t, []customTarEntry{
			{header: &tar.Header{Name: "symlink.txt", Mode: 0o600, Typeflag: tar.TypeSymlink, Linkname: "target"}},
		})

		_, err := readAndVerifyTar(context.Background(), bytes.NewReader(rawTar), normalizeContainerLimits(ContainerLimits{}))
		if err == nil || !strings.Contains(err.Error(), "unsupported non-regular tar entry") {
			t.Fatalf("expected unsupported non-regular error, got %v", err)
		}
	})

	t.Run("duplicate manifest rejected", func(t *testing.T) {
		t.Parallel()

		manBody := []byte(`{"schema_version":1,"artifacts":{}}`)
		rawTar := makeCustomTarBytes(t, []customTarEntry{
			{header: &tar.Header{Name: ManifestFilename, Mode: 0o600, Size: int64(len(manBody)), Typeflag: tar.TypeReg}, body: manBody},
			{header: &tar.Header{Name: ManifestFilename, Mode: 0o600, Size: int64(len(manBody)), Typeflag: tar.TypeReg}, body: manBody},
		})

		_, err := readAndVerifyTar(context.Background(), bytes.NewReader(rawTar), normalizeContainerLimits(ContainerLimits{}))
		if err == nil || !strings.Contains(err.Error(), "duplicate manifest.json in container") {
			t.Fatalf("expected duplicate manifest error, got %v", err)
		}
	})

	t.Run("decode manifest error", func(t *testing.T) {
		t.Parallel()

		badJSON := []byte("{bad-json")
		rawTar := makeCustomTarBytes(t, []customTarEntry{
			{header: &tar.Header{Name: ManifestFilename, Mode: 0o600, Size: int64(len(badJSON)), Typeflag: tar.TypeReg}, body: badJSON},
		})

		_, err := readAndVerifyTar(context.Background(), bytes.NewReader(rawTar), normalizeContainerLimits(ContainerLimits{}))
		if err == nil || !strings.Contains(err.Error(), "parse manifest.json") {
			t.Fatalf("expected parse manifest error, got %v", err)
		}
	})
}

func TestDecodeManifestEntry(t *testing.T) {
	t.Parallel()

	cases := []struct {
		r           io.Reader
		name        string
		errContains string
		size        int64
		expectErr   bool
	}{
		{
			r:         strings.NewReader(""),
			name:      "size zero exceeds bounds",
			size:      0,
			expectErr: true,
		},
		{
			r:         strings.NewReader(""),
			name:      "negative size exceeds bounds",
			size:      -1,
			expectErr: true,
		},
		{
			r:         strings.NewReader(""),
			name:      "size larger than maximum limit",
			size:      maxManifestSize + 1,
			expectErr: true,
		},
		{
			r:           &failingReader{err: errors.New("read failed")},
			name:        "failing reader returns read error",
			errContains: "read manifest.json",
			size:        100,
			expectErr:   true,
		},
		{
			r:           strings.NewReader("{invalid-json"),
			name:        "invalid json returns parse error",
			errContains: "parse manifest.json",
			size:        13,
			expectErr:   true,
		},
		{
			r:           strings.NewReader(`{"schema_version":999}`),
			name:        "unsupported schema version",
			errContains: "unsupported manifest schema version 999",
			size:        22,
			expectErr:   true,
		},
		{
			r:         strings.NewReader(`{"schema_version":1,"created_at":"2026-11-16T10:00:00Z"}`),
			name:      "valid manifest decoded successfully",
			size:      54,
			expectErr: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			expectedErr := tc.errContains
			if expectedErr == "" && tc.expectErr {
				expectedErr = "exceeds bounds"
			}

			manifest, _, err := decodeManifestEntry(tc.r, tc.size)
			if tc.expectErr {
				if err == nil || !strings.Contains(err.Error(), expectedErr) {
					t.Fatalf("expected error containing %q, got %v", expectedErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if manifest.SchemaVersion != ManifestSchemaVersion {
				t.Fatalf("expected schema version %d, got %d", ManifestSchemaVersion, manifest.SchemaVersion)
			}
		})
	}
}

func TestHashReader(t *testing.T) {
	t.Parallel()

	cases := []struct {
		r           io.Reader
		name        string
		expected    string
		errContains string
		expectErr   bool
	}{
		{
			r:           &failingReader{err: errors.New("stream failure")},
			name:        "failing reader returns stream error",
			errContains: "stream tar payload",
			expectErr:   true,
		},
		{
			r:         strings.NewReader("hello-world"),
			name:      "valid data returns correct hex digest",
			expected:  "afa27b44d43b02a9fea41d13cedc2e4016cfcf87c5dbf990e593669aa8ce286d",
			expectErr: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			digest, _, err := hashReader(tc.r, 1024)
			if tc.expectErr {
				if err == nil || !strings.Contains(err.Error(), tc.errContains) {
					t.Fatalf("expected error containing %q, got %v", tc.errContains, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if digest != tc.expected {
				t.Fatalf("expected digest %s, got %s", tc.expected, digest)
			}
		})
	}
}

func TestCompareChecksums(t *testing.T) {
	t.Parallel()

	cases := []struct {
		manifest    *Manifest
		actualSums  map[string]string
		name        string
		errContains string
		expectErr   bool
	}{
		{
			manifest: &Manifest{
				Artifacts: map[string]string{"db_backup_alpha.sql.zst": "hash1"},
			},
			actualSums:  map[string]string{},
			name:        "missing artifact from actual sums",
			errContains: "is missing from container",
			expectErr:   true,
		},
		{
			manifest: &Manifest{
				Artifacts: map[string]string{"db_backup_beta.sql.zst": "hash1"},
			},
			actualSums:  map[string]string{"db_backup_beta.sql.zst": "hash2"},
			name:        "checksum mismatch between actual and manifest",
			errContains: "checksum mismatch for",
			expectErr:   true,
		},
		{
			manifest: &Manifest{
				Artifacts: map[string]string{},
			},
			actualSums:  map[string]string{"extra_file.txt": "hash3"},
			name:        "unexpected unverified entry",
			errContains: "unexpected unverified entry",
			expectErr:   true,
		},
		{
			manifest: &Manifest{
				Artifacts: map[string]string{"file.txt": "hash4"},
			},
			actualSums: map[string]string{"file.txt": "hash4"},
			name:       "all checksums match exactly",
			expectErr:  false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			err := compareChecksums(tc.manifest, tc.actualSums)
			if tc.expectErr {
				if err == nil || !strings.Contains(err.Error(), tc.errContains) {
					t.Fatalf("expected error containing %q, got %v", tc.errContains, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestVerifyContainerLimits(t *testing.T) {
	t.Parallel()

	defaultLim := ContainerLimitsFromGB(0)
	if defaultLim.MaxEntries != maxContainerEntries || defaultLim.MaxBytes <= 0 {
		t.Fatalf("unexpected default limits: %+v", defaultLim)
	}
	overflowLim := ContainerLimitsFromGB(^uint64(0))
	if overflowLim.MaxBytes <= 0 {
		t.Fatalf("expected saturated positive MaxBytes, got %+v", overflowLim)
	}
	if cappedReadLimit(overflowLim.MaxBytes) != overflowLim.MaxBytes {
		t.Fatalf("expected cappedReadLimit to saturate at MaxInt64")
	}
	if err := validateContainerEntryHeader(&tar.Header{Name: "neg", Typeflag: tar.TypeReg, Size: -1}, 10, defaultLim); err == nil || !strings.Contains(err.Error(), "negative size") {
		t.Fatalf("expected negative size header error, got %v", err)
	}

	data := []byte("payload-bytes")
	digest := sha256.Sum256(data)
	manBody := fmt.Sprintf(`{"schema_version":1,"artifacts":{"a.txt":%q}}`, hex.EncodeToString(digest[:]))
	rawTar := makeCustomTarBytes(t, []customTarEntry{
		{header: &tar.Header{Name: "dir/", Mode: 0o750, Typeflag: tar.TypeDir}},
		{header: &tar.Header{Name: ManifestFilename, Mode: 0o600, Size: int64(len(manBody)), Typeflag: tar.TypeReg}, body: []byte(manBody)},
		{header: &tar.Header{Name: "a.txt", Mode: 0o600, Size: int64(len(data)), Typeflag: tar.TypeReg}, body: data},
	})

	tarPath := filepath.Join(t.TempDir(), "bounded.tar")
	if err := os.WriteFile(tarPath, rawTar, 0o600); err != nil {
		t.Fatalf("write tar: %v", err)
	}

	if _, err := VerifyContainerWithLimits(context.Background(), tarPath, ContainerLimits{MaxEntries: 2, MaxBytes: 1 << 20}); err == nil || !strings.Contains(err.Error(), "entry count exceeds limit") {
		t.Fatalf("expected entry count limit error, got %v", err)
	}
	if _, err := VerifyContainerWithLimits(context.Background(), tarPath, ContainerLimits{MaxEntries: 10, MaxBytes: int64(len(manBody)) + 4}); err == nil || !strings.Contains(err.Error(), "exceeds maximum allowed size") {
		t.Fatalf("expected payload byte limit error, got %v", err)
	}
	if _, err := VerifyContainerWithLimits(context.Background(), tarPath, ContainerLimits{MaxEntries: 10, MaxBytes: 1 << 20}); err != nil {
		t.Fatalf("expected verification within limits to succeed, got %v", err)
	}
}

func mockOversizedHashReader(_ io.Reader, remaining int64) (digest string, written int64, err error) {
	return "0000", remaining + 1, nil
}

func TestVerifyContainerStreamOverflowMock(t *testing.T) {
	origHashReader := hashReaderFn
	hashReaderFn = mockOversizedHashReader
	t.Cleanup(func() {
		hashReaderFn = origHashReader
	})

	if _, _, err := hashContainerEntry(strings.NewReader("x"), "overflow.txt", 1, 10, ContainerLimits{MaxBytes: 10}); err == nil || !strings.Contains(err.Error(), "exceeds maximum allowed size") {
		t.Fatalf("expected stream overflow error from hashContainerEntry, got %v", err)
	}
	hashReaderFn = origHashReader
	if _, _, err := hashContainerEntry(strings.NewReader("x"), "short.txt", 10, 100, ContainerLimits{MaxBytes: 100}); err == nil || !strings.Contains(err.Error(), "size mismatch") {
		t.Fatalf("expected size mismatch error from hashContainerEntry, got %v", err)
	}
}

func buildDeepVerifyContainer(
	t *testing.T,
	filesName, hostName string,
	filesPayload, hostPayload []byte,
	filesUncompressed, hostUncompressed int64,
) string {
	t.Helper()

	tarPath := filepath.Join(t.TempDir(), "container.tar")
	artifacts := make(map[string]string)
	var entries []customTarEntry
	if filesName != "" {
		sum := sha256.Sum256(filesPayload)
		artifacts[filesName] = hex.EncodeToString(sum[:])
		entries = append(entries, customTarEntry{
			header: &tar.Header{Name: filesName, Mode: 0o600, Typeflag: tar.TypeReg, Size: int64(len(filesPayload))},
			body:   filesPayload,
		})
	}
	if hostName != "" {
		sum := sha256.Sum256(hostPayload)
		artifacts[hostName] = hex.EncodeToString(sum[:])
		entries = append(entries, customTarEntry{
			header: &tar.Header{Name: hostName, Mode: 0o600, Typeflag: tar.TypeReg, Size: int64(len(hostPayload))},
			body:   hostPayload,
		})
	}

	var manBuf strings.Builder
	manBuf.WriteString(`{"schema_version":1`)
	if filesName != "" {
		fmt.Fprintf(&manBuf, `,"files_archive":%q,"files_uncompressed_bytes":%d`, filesName, filesUncompressed)
	}
	if hostName != "" {
		fmt.Fprintf(&manBuf, `,"host_files_archive":%q,"host_files_uncompressed_bytes":%d`, hostName, hostUncompressed)
	}
	manBuf.WriteString(`,"artifacts":{`)
	first := true
	for k, v := range artifacts {
		if !first {
			manBuf.WriteByte(',')
		}
		first = false
		fmt.Fprintf(&manBuf, `%q:%q`, k, v)
	}
	manBuf.WriteString(`}}`)
	manBytes := []byte(manBuf.String())

	allEntries := append([]customTarEntry{
		{header: &tar.Header{Name: ManifestFilename, Mode: 0o600, Typeflag: tar.TypeReg, Size: int64(len(manBytes))}, body: manBytes},
	}, entries...)
	if err := os.WriteFile(tarPath, makeCustomTarBytes(t, allEntries), 0o600); err != nil {
		t.Fatalf("write container tar: %v", err)
	}
	return tarPath
}

func TestEngineVerifyContainerDeepChecks(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	validFilesTar := makeDefaultFakeTarBytes()
	validHostTar := makeCustomTarBytes(t, []customTarEntry{
		{header: &tar.Header{Name: "etc/cron.d/ok", Typeflag: tar.TypeReg, Mode: 0o600, Size: 2}, body: []byte("ok")},
	})
	poisonFiles := makeCustomTarBytes(t, []customTarEntry{
		{header: &tar.Header{Name: "verify_hardlink", Typeflag: tar.TypeLink, Linkname: "verify_hard_target"}},
	})
	poisonHost := makeCustomTarBytes(t, []customTarEntry{
		{header: &tar.Header{Name: "etc/sym", Typeflag: tar.TypeSymlink, Linkname: "/etc/hosts"}},
	})

	cases := []struct {
		ctx     context.Context
		tarPath string
		name    string
		wantErr string
	}{
		{
			ctx:     canceledCtx,
			tarPath: filepath.Join(t.TempDir(), "unused.tar"),
			name:    "canceled_context",
			wantErr: "context canceled",
		},
		{
			ctx:     ctx,
			tarPath: filepath.Join(t.TempDir(), "missing_container.tar"),
			name:    "missing_container",
			wantErr: "open container",
		},
		{
			ctx:     ctx,
			tarPath: buildDeepVerifyContainer(t, "site_files.tar.zst", "site_host.tar.zst", validFilesTar, validHostTar, int64(len(validFilesTar)), int64(len(validHostTar))),
			name:    "valid_container",
		},
		{
			ctx:     ctx,
			tarPath: buildDeepVerifyContainer(t, "poison_files.tar.zst", "", poisonFiles, nil, int64(len(poisonFiles)), 0),
			name:    "poison_inner_files",
			wantErr: "verify inner files archive",
		},
		{
			ctx:     ctx,
			tarPath: buildDeepVerifyContainer(t, "ok_files.tar.zst", "poison_host.tar.zst", validFilesTar, poisonHost, int64(len(validFilesTar)), int64(len(poisonHost))),
			name:    "poison_inner_host",
			wantErr: "verify inner host_files archive",
		},
	}

	engine := NewEngine(&fakeArchiveRunner{})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := engine.VerifyContainer(tc.ctx, tc.tarPath)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestVerifyLimitsSparseDupAndInnerErrors(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	if got := ContainerLimitsFromConfig(0, 0); got.MaxBytes != 100*bytesPerGiB || got.MaxUncompressedBytes != 200*bytesPerGiB {
		t.Fatalf("unexpected default ContainerLimitsFromConfig: %+v", got)
	}
	if got := ContainerLimitsFromConfig(250, 0); got.MaxUncompressedBytes != 250*bytesPerGiB {
		t.Fatalf("expected max_uncompressed_gb fallback to match 250 GiB, got %+v", got)
	}
	if got := ContainerLimitsFromConfig(10, 50); got.MaxBytes != 10*bytesPerGiB || got.MaxUncompressedBytes != 50*bytesPerGiB {
		t.Fatalf("unexpected explicit ContainerLimitsFromConfig: %+v", got)
	}

	if got := effectiveInnerVerifyLimit(100, 1024); got != 100 {
		t.Fatalf("expected declared limit 100, got %d", got)
	}
	if got := effectiveInnerVerifyLimit(0, 1024); got != 1024 {
		t.Fatalf("expected fallback limit 1024, got %d", got)
	}
	if got := effectiveInnerVerifyLimit(2048, 1024); got != 1024 {
		t.Fatalf("expected clamped limit 1024, got %d", got)
	}

	sparseHdr := &tar.Header{
		Name:       "sparse.bin",
		Typeflag:   tar.TypeReg,
		Size:       4,
		PAXRecords: map[string]string{"GNU.sparse.size": "4096"},
	}
	if err := validateContainerEntryHeader(sparseHdr, 1024, ContainerLimits{MaxBytes: 1024}); err == nil || !strings.Contains(err.Error(), "sparse tar entry") {
		t.Fatalf("expected sparse entry error, got %v", err)
	}

	dupTarBytes := makeCustomTarBytes(t, []customTarEntry{
		{header: &tar.Header{Name: "dup_member.bin", Typeflag: tar.TypeReg, Mode: 0o600, Size: 1}, body: []byte("a")},
		{header: &tar.Header{Name: "./dup_member.bin", Typeflag: tar.TypeReg, Mode: 0o600, Size: 1}, body: []byte("b")},
	})
	if _, err := readAndVerifyTar(ctx, bytes.NewReader(dupTarBytes), normalizeContainerLimits(ContainerLimits{})); err == nil || !strings.Contains(err.Error(), "duplicate container member") {
		t.Fatalf("expected duplicate container member error, got %v", err)
	}
}

func TestVerifyInnerArchivesFromTarErrors(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	engine := NewEngine(&fakeArchiveRunner{})

	innerCases := []struct {
		ctx      context.Context
		manifest *Manifest
		stream   io.Reader
		name     string
		wantErr  string
	}{
		{
			ctx:      ctx,
			manifest: &Manifest{FilesArchive: "../escape.tar.zst"},
			stream:   bytes.NewReader(nil),
			name:     "unsafe_manifest_files_archive",
			wantErr:  "unsafe manifest",
		},
		{
			ctx:      ctx,
			manifest: &Manifest{FilesArchive: "absent_files.tar.zst"},
			stream:   bytes.NewReader(nil),
			name:     "missing_files_artifact_sum",
			wantErr:  "missing from verified container artifacts",
		},
		{
			ctx:      ctx,
			manifest: &Manifest{HostFilesArchive: "absent_host.tar.zst"},
			stream:   bytes.NewReader(nil),
			name:     "missing_host_artifact_sum",
			wantErr:  "missing from verified container artifacts",
		},
		{
			ctx:      canceledCtx,
			manifest: &Manifest{},
			stream:   bytes.NewReader(nil),
			name:     "canceled_during_reverify",
			wantErr:  "context canceled",
		},
		{
			ctx:      ctx,
			manifest: &Manifest{},
			stream:   &failingReader{err: errors.New("corrupt second pass")},
			name:     "corrupt_tar_stream",
			wantErr:  "re-read container tar header",
		},
		{
			ctx:      ctx,
			manifest: &Manifest{},
			stream: bytes.NewReader(makeCustomTarBytes(t, []customTarEntry{
				{header: &tar.Header{Name: "../bad_second_pass", Typeflag: tar.TypeReg, Mode: 0o600, Size: 1}, body: []byte("x")},
			})),
			name:    "unsafe_member_on_second_pass",
			wantErr: "unsafe",
		},
		{
			ctx:      ctx,
			manifest: &Manifest{FilesArchive: "unmatched_files.tar.zst", Artifacts: map[string]string{"unmatched_files.tar.zst": "deadbeef1"}},
			stream: bytes.NewReader(makeCustomTarBytes(t, []customTarEntry{
				{header: &tar.Header{Name: "nested_dir", Typeflag: tar.TypeDir, Mode: 0o750}},
			})),
			name:    "files_archive_not_verified",
			wantErr: "was not verified",
		},
		{
			ctx:      ctx,
			manifest: &Manifest{HostFilesArchive: "unmatched_host.tar.zst", Artifacts: map[string]string{"unmatched_host.tar.zst": "deadbeef2"}},
			stream:   bytes.NewReader(nil),
			name:     "host_archive_not_verified",
			wantErr:  "was not verified",
		},
	}
	for _, tc := range innerCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if err := engine.verifyInnerArchivesFromTar(tc.ctx, tc.stream, tc.manifest, ContainerLimits{MaxBytes: 1 << 20}); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestVerifyContainerSeekError(t *testing.T) {
	origSeek := fileSeekFn
	fileSeekFn = func(*os.File, int64, int) (int64, error) {
		return 0, errors.New("seek unsupported")
	}
	t.Cleanup(func() {
		fileSeekFn = origSeek
	})

	validFilesTar := makeDefaultFakeTarBytes()
	tarPath := buildDeepVerifyContainer(t, "seek_files.tar.zst", "", validFilesTar, nil, int64(len(validFilesTar)), 0)
	engine := NewEngine(&fakeArchiveRunner{})
	if _, err := engine.VerifyContainer(context.Background(), tarPath); err == nil || !strings.Contains(err.Error(), "rewind container") {
		t.Fatalf("expected rewind container error, got %v", err)
	}
}
