package archive

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestLimitedCountingWriter(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	w := &limitedCountingWriter{w: &buf, limit: 8}
	n, writeErr := w.Write([]byte("abcd"))
	if writeErr != nil || n != 4 || w.n != 4 {
		t.Fatalf("unexpected write result: n=%d w.n=%d err=%v", n, w.n, writeErr)
	}
	if _, overErr := w.Write([]byte("12345")); overErr == nil || !strings.Contains(overErr.Error(), "exceeds maximum allowed size") {
		t.Fatalf("expected size limit error, got %v", overErr)
	}

	failW := &limitedCountingWriter{
		w:     &failAfterBytesWriter{maxBytes: 2, err: errors.New("underlying write fail")},
		limit: 16,
	}
	if _, err := failW.Write([]byte("1234")); err == nil || !strings.Contains(err.Error(), "write sanitized tar stream") {
		t.Fatalf("expected wrapped write error, got %v", err)
	}
}

func TestStreamSanitizedStackTarToZstdFileErrors(t *testing.T) {
	tmp := t.TempDir()
	snapDir := filepath.Join(tmp, "snap")
	if err := os.MkdirAll(snapDir, 0o750); err != nil {
		t.Fatalf("mkdir snapDir: %v", err)
	}
	stackDir := openTestDirectory(t, snapDir)
	outPath := filepath.Join(tmp, "sanitized.tar.zst")

	origOpenRoot := openRoot
	origOpenStackDir := openStackDir
	origPipe := archivePipe
	origCreate := archiveCreateFile
	t.Cleanup(func() {
		openRoot = origOpenRoot
		openStackDir = origOpenStackDir
		archivePipe = origPipe
		archiveCreateFile = origCreate
	})

	cases := []struct {
		setup   func()
		runner  *fakeArchiveRunner
		name    string
		wantErr string
	}{
		{
			name: "open_root_failure",
			setup: func() {
				openRoot = func(string) (*os.Root, error) {
					return nil, errors.New("simulated open root failure")
				}
			},
			runner:  &fakeArchiveRunner{},
			wantErr: "open snapshot root",
		},
		{
			name:    "sanitizer_root_differs_from_tar_directory",
			setup:   func() { openRoot = mockParentOpenRoot },
			runner:  &fakeArchiveRunner{},
			wantErr: "differs from the directory passed to tar",
		},
		{
			name:    "sanitizer_root_cannot_be_statted",
			setup:   func() { openRoot = mockClosedOpenRoot },
			runner:  &fakeArchiveRunner{},
			wantErr: "stat sanitizer root",
		},
		{
			name: "first_pipe_failure",
			setup: func() {
				archivePipe = func() (*os.File, *os.File, error) {
					return nil, nil, errors.New("pipe 1 failed")
				}
			},
			runner:  &fakeArchiveRunner{},
			wantErr: "create tar stream pipe",
		},
		{
			name: "second_pipe_failure",
			setup: func() {
				var count int
				archivePipe = func() (*os.File, *os.File, error) {
					count++
					if count == 2 {
						return nil, nil, errors.New("pipe 2 failed")
					}
					return os.Pipe()
				}
			},
			runner:  &fakeArchiveRunner{},
			wantErr: "create zstd stream pipe",
		},
		{
			name: "create_out_file_failure",
			setup: func() {
				archiveCreateFile = func(string) (*os.File, error) {
					return nil, errors.New("create output failed")
				}
			},
			runner:  &fakeArchiveRunner{},
			wantErr: "create output failed",
		},
		{
			name:    "tar_runner_failure",
			runner:  &fakeArchiveRunner{runErr: errors.New("tar failed")},
			wantErr: "tar failed",
		},
		{
			name:    "zstd_runner_failure",
			runner:  &fakeArchiveRunner{zstdErr: errors.New("zstd failed")},
			wantErr: "zstd -3 -q",
		},
		{
			name:    "sanitizer_corrupt_tar_failure",
			runner:  &fakeArchiveRunner{tarPayload: []byte("not-a-valid-tar")},
			wantErr: "read stack tar entry for sanitization",
		},
		{
			name:    "empty_output_after_zstd",
			runner:  &fakeArchiveRunner{writeEmpty: true},
			wantErr: "unexpectedly empty",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			openRoot = origOpenRoot
			openStackDir = origOpenStackDir
			archivePipe = origPipe
			archiveCreateFile = origCreate
			if tc.setup != nil {
				tc.setup()
			}
			engine := NewEngine(tc.runner)
			_, err := engine.streamSanitizedStackTarToZstdFile(context.Background(), snapDir, stackDir, []string{"-cpf", "-", "."}, 3, outPath, 1<<20)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestSanitizeStackTarStreamValidHardlinksAndWarnings(t *testing.T) {
	t.Parallel()

	snapDir := t.TempDir()
	sharedBody := []byte("shared-file-payload")
	for _, sub := range []string{"data", "deep", "sub"} {
		if err := os.MkdirAll(filepath.Join(snapDir, sub), 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", sub, err)
		}
	}
	origPath := filepath.Join(snapDir, "data", "original.bin")
	if err := os.WriteFile(origPath, sharedBody, 0o600); err != nil {
		t.Fatalf("write original: %v", err)
	}
	if err := os.Link(origPath, filepath.Join(snapDir, "data", "hardlink.bin")); err != nil {
		t.Fatalf("link hardlink.bin: %v", err)
	}
	if err := syscall.Mkfifo(filepath.Join(snapDir, "sock.fifo"), 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	if err := os.Symlink("original.bin", filepath.Join(snapDir, "data", "safe.link")); err != nil {
		t.Fatalf("symlink safe.link: %v", err)
	}
	if err := os.Symlink("../escape_rel", filepath.Join(snapDir, "deep", "rel_up.link")); err != nil {
		t.Fatalf("symlink rel_up: %v", err)
	}

	snapRoot, err := os.OpenRoot(snapDir)
	if err != nil {
		t.Fatalf("open snapRoot: %v", err)
	}
	t.Cleanup(func() {
		if cErr := snapRoot.Close(); cErr != nil {
			t.Errorf("close snapRoot: %v", cErr)
		}
	})

	mod := time.Unix(1700000100, 0).UTC()
	raw := makeCustomTarBytes(t, []customTarEntry{
		{header: &tar.Header{Name: ".", Typeflag: tar.TypeDir, Mode: 0o755}},
		{header: &tar.Header{Name: "data", Typeflag: tar.TypeDir, Mode: 0o4750, Uid: 1001, Gid: 1002, ModTime: mod}},
		{header: &tar.Header{Name: "data/original.bin", Typeflag: tar.TypeReg, Mode: 0o2640, Uid: 1001, Gid: 1002, Size: int64(len(sharedBody)), ModTime: mod}, body: sharedBody},
		{header: &tar.Header{Name: "data/hardlink.bin", Typeflag: tar.TypeLink, Linkname: "data/original.bin"}},
		{header: &tar.Header{Name: "data/safe.link", Typeflag: tar.TypeSymlink, Linkname: "original.bin", Mode: 0o777, Uid: 1001, Gid: 1002, ModTime: mod}},
		{header: &tar.Header{Name: "sub/hl_sym_ok", Typeflag: tar.TypeLink, Linkname: "data/safe.link"}},
		{header: &tar.Header{Name: "hl_sym_escape", Typeflag: tar.TypeLink, Linkname: "deep/rel_up.link"}},
		{header: &tar.Header{Name: "hl_fifo", Typeflag: tar.TypeLink, Linkname: "sock.fifo"}},
		{header: &tar.Header{Name: "hl_dangling", Typeflag: tar.TypeLink, Linkname: "dangling_absent.txt"}},
		{header: &tar.Header{Name: "abs.link", Typeflag: tar.TypeSymlink, Linkname: "/etc/sudoers"}},
		{header: &tar.Header{Name: "esc.link", Typeflag: tar.TypeSymlink, Linkname: "../outside"}},
		{header: &tar.Header{Name: "sock.fifo", Typeflag: tar.TypeFifo, Mode: 0o600}},
		{header: &tar.Header{Name: "dev.chr", Typeflag: tar.TypeChar, Mode: 0o600}},
		{header: &tar.Header{Name: "dev.blk", Typeflag: tar.TypeBlock, Mode: 0o600}},
		{header: &tar.Header{Name: "other.ext", Typeflag: '9', Mode: 0o600}},
	})

	var out bytes.Buffer
	warnings, sanErr := sanitizeStackTarStream(context.Background(), snapRoot, bytes.NewReader(raw), &out)
	if sanErr != nil {
		t.Fatalf("sanitizeStackTarStream failed: %v", sanErr)
	}
	assertSanitizedStackResult(t, &out, warnings)
}

func assertSanitizedStackResult(t *testing.T, out *bytes.Buffer, warnings []string) {
	t.Helper()

	if len(warnings) != 9 {
		t.Fatalf("expected 9 sanitizer warnings, got %d: %+v", len(warnings), warnings)
	}
	for _, wantSub := range []string{
		"hl_sym_escape",
		"hl_fifo",
		"hl_dangling",
		"abs.link",
		"esc.link",
		"type fifo",
		"type char-device",
		"type block-device",
		"type 0x39",
	} {
		if !slicesContainsSubstring(warnings, wantSub) {
			t.Fatalf("expected warning mentioning %q in %+v", wantSub, warnings)
		}
	}

	outReader := tar.NewReader(out)
	gotTypes := make(map[string]byte)
	for {
		hdr, nextErr := outReader.Next()
		if errors.Is(nextErr, io.EOF) {
			break
		}
		if nextErr != nil {
			t.Fatalf("read sanitized tar: %v", nextErr)
		}
		if hdr.Mode&0o7000 != 0 {
			t.Fatalf("expected special mode bits stripped on %q, got %04o", hdr.Name, hdr.Mode)
		}
		gotTypes[hdr.Name] = hdr.Typeflag
	}
	if gotTypes["data/hardlink.bin"] != tar.TypeLink || gotTypes["sub/hl_sym_ok"] != tar.TypeSymlink || len(gotTypes) != 5 {
		t.Fatalf("unexpected sanitized entries: %+v", gotTypes)
	}
}

func TestSanitizeStackTarStreamGeneralAndHardlinkErrors(t *testing.T) {
	snapDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(snapDir, "unseen.txt"), []byte("12345"), 0o600); err != nil {
		t.Fatalf("write unseen: %v", err)
	}
	if err := os.WriteFile(filepath.Join(snapDir, "seen.txt"), []byte("12345"), 0o600); err != nil {
		t.Fatalf("write seen: %v", err)
	}
	if err := os.Symlink("seen.txt", filepath.Join(snapDir, "sym_src")); err != nil {
		t.Fatalf("symlink sym_src: %v", err)
	}

	snapRoot, err := os.OpenRoot(snapDir)
	if err != nil {
		t.Fatalf("open snapRoot: %v", err)
	}
	t.Cleanup(func() {
		if cErr := snapRoot.Close(); cErr != nil {
			t.Errorf("close snapRoot: %v", cErr)
		}
	})

	origLstat := archiveRootLstat
	origReadlink := archiveRootReadlink
	t.Cleanup(func() {
		archiveRootLstat = origLstat
		archiveRootReadlink = origReadlink
	})

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	truncatedReg := makeCustomTarBytes(t, []customTarEntry{
		{header: &tar.Header{Name: "trunc.txt", Typeflag: tar.TypeReg, Mode: 0o600, Size: 10}, body: []byte("0123456789")},
	})

	cases := []struct {
		ctx     context.Context
		setup   func()
		reader  io.Reader
		writer  func() io.Writer
		name    string
		wantErr string
	}{
		{
			ctx:     canceledCtx,
			reader:  bytes.NewReader(nil),
			writer:  func() io.Writer { return &bytes.Buffer{} },
			name:    "san_canceled_ctx",
			wantErr: "context canceled while sanitizing",
		},
		{
			ctx:     context.Background(),
			reader:  strings.NewReader("corrupt"),
			writer:  func() io.Writer { return &bytes.Buffer{} },
			name:    "san_corrupt_tar",
			wantErr: "read stack tar entry for sanitization",
		},
		{
			ctx: context.Background(),
			reader: bytes.NewReader(makeCustomTarBytes(t, []customTarEntry{
				{header: &tar.Header{Name: "../san_bad.txt", Typeflag: tar.TypeReg, Size: 1}, body: []byte("x")},
			})),
			writer:  func() io.Writer { return &bytes.Buffer{} },
			name:    "unsafe_member_path",
			wantErr: "san_bad.txt",
		},
		{
			ctx: context.Background(),
			reader: bytes.NewReader(makeCustomTarBytes(t, []customTarEntry{
				{header: &tar.Header{Name: "dir", Typeflag: tar.TypeDir, Mode: 0o750}},
			})),
			writer:  func() io.Writer { return &failAfterBytesWriter{maxBytes: 10, err: errors.New("dir write fail")} },
			name:    "dir_write_header_fail",
			wantErr: "write sanitized directory header",
		},
		{
			ctx: context.Background(),
			reader: bytes.NewReader(makeCustomTarBytes(t, []customTarEntry{
				{header: &tar.Header{Name: "f.txt", Typeflag: tar.TypeReg, Size: 1}, body: []byte("a")},
			})),
			writer:  func() io.Writer { return &failAfterBytesWriter{maxBytes: 10, err: errors.New("reg hdr fail")} },
			name:    "reg_write_header_fail",
			wantErr: "write sanitized file header",
		},
		{
			ctx:     context.Background(),
			reader:  bytes.NewReader(truncatedReg[:517]),
			writer:  func() io.Writer { return &bytes.Buffer{} },
			name:    "reg_copy_payload_fail",
			wantErr: "copy sanitized file",
		},
		{
			ctx: context.Background(),
			reader: bytes.NewReader(makeCustomTarBytes(t, []customTarEntry{
				{header: &tar.Header{Name: "rel.link", Typeflag: tar.TypeSymlink, Linkname: "rel_target"}},
			})),
			writer:  func() io.Writer { return &failAfterBytesWriter{maxBytes: 10, err: errors.New("sym write fail")} },
			name:    "symlink_write_header_fail",
			wantErr: "write sanitized symlink header",
		},
		{
			ctx: context.Background(),
			reader: bytes.NewReader(makeCustomTarBytes(t, []customTarEntry{
				{header: &tar.Header{Name: "hl_self", Typeflag: tar.TypeLink, Linkname: "hl_self"}},
			})),
			writer:  func() io.Writer { return &bytes.Buffer{} },
			name:    "hardlink_self_loop",
			wantErr: "unsafe hardlink target",
		},
		{
			ctx: context.Background(),
			setup: func() {
				archiveRootLstat = func(*os.Root, string) (fs.FileInfo, error) {
					return nil, errors.New("simulated snap lstat err")
				}
			},
			reader: bytes.NewReader(makeCustomTarBytes(t, []customTarEntry{
				{header: &tar.Header{Name: "hl_lstat", Typeflag: tar.TypeLink, Linkname: "lstat_target.txt"}},
			})),
			writer:  func() io.Writer { return &bytes.Buffer{} },
			name:    "hardlink_lstat_error",
			wantErr: "simulated snap lstat err",
		},
		{
			ctx: context.Background(),
			setup: func() {
				archiveRootReadlink = func(*os.Root, string) (string, error) {
					return "", errors.New("simulated snap readlink err")
				}
			},
			reader: bytes.NewReader(makeCustomTarBytes(t, []customTarEntry{
				{header: &tar.Header{Name: "hl_rl", Typeflag: tar.TypeLink, Linkname: "sym_src"}},
			})),
			writer:  func() io.Writer { return &bytes.Buffer{} },
			name:    "hardlink_readlink_error",
			wantErr: "simulated snap readlink err",
		},
		{
			ctx: context.Background(),
			reader: bytes.NewReader(makeCustomTarBytes(t, []customTarEntry{
				{header: &tar.Header{Name: "hl_sym_wfail", Typeflag: tar.TypeLink, Linkname: "sym_src"}},
			})),
			writer:  func() io.Writer { return &failAfterBytesWriter{maxBytes: 10, err: errors.New("hl sym write fail")} },
			name:    "hardlink_symlink_header_write_fail",
			wantErr: "write sanitized hard-linked symlink",
		},
		{
			ctx: context.Background(),
			reader: bytes.NewReader(makeCustomTarBytes(t, []customTarEntry{
				{header: &tar.Header{Name: "hl_unseen", Typeflag: tar.TypeLink, Linkname: "unseen.txt"}},
			})),
			writer:  func() io.Writer { return &bytes.Buffer{} },
			name:    "hardlink_unseen_regular",
			wantErr: "references unseen regular target",
		},
		{
			ctx: context.Background(),
			reader: bytes.NewReader(makeCustomTarBytes(t, []customTarEntry{
				{header: &tar.Header{Name: "seen.txt", Typeflag: tar.TypeReg, Size: 5}, body: []byte("12345")},
				{header: &tar.Header{Name: "hl_reg_wfail", Typeflag: tar.TypeLink, Linkname: "seen.txt"}},
			})),
			writer:  func() io.Writer { return &failAfterBytesWriter{maxBytes: 1024, err: errors.New("hl reg write fail")} },
			name:    "hardlink_regular_header_write_fail",
			wantErr: "write sanitized hardlink header",
		},
		{
			ctx:     context.Background(),
			reader:  bytes.NewReader(makeDefaultFakeTarBytes()),
			writer:  func() io.Writer { return &failAfterBytesWriter{maxBytes: 1024, err: errors.New("trailer write fail")} },
			name:    "finalize_writer_close_fail",
			wantErr: "finalize sanitized tar stream",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			archiveRootLstat = origLstat
			archiveRootReadlink = origReadlink
			if tc.setup != nil {
				tc.setup()
			}
			_, gotErr := sanitizeStackTarStream(tc.ctx, snapRoot, tc.reader, tc.writer())
			if gotErr == nil || !strings.Contains(gotErr.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, gotErr)
			}
		})
	}
}

func slicesContainsSubstring(items []string, sub string) bool {
	for _, item := range items {
		if strings.Contains(item, sub) {
			return true
		}
	}
	return false
}
