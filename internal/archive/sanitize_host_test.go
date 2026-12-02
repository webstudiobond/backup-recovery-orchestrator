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

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
)

func TestArchiveHostAndSelfBackupModes(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	realUnit := filepath.Join(root, "real-bro.service")
	if err := os.WriteFile(realUnit, []byte("[Unit]\nDescription=bro\n"), 0o600); err != nil {
		t.Fatalf("write realUnit: %v", err)
	}
	fixedMtime := time.Unix(1700000123, 0).UTC()
	if err := os.Chtimes(realUnit, fixedMtime, fixedMtime); err != nil {
		t.Fatalf("chtimes realUnit: %v", err)
	}
	symToUnit := filepath.Join(root, "bro-link.service")
	if err := os.Symlink(realUnit, symToUnit); err != nil {
		t.Fatalf("symlink symToUnit: %v", err)
	}
	brokenSym := filepath.Join(root, "broken.service")
	if err := os.Symlink(filepath.Join(root, "no-such-unit"), brokenSym); err != nil {
		t.Fatalf("symlink brokenSym: %v", err)
	}
	fifoPath := filepath.Join(root, "host.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	runner := &fakeArchiveRunner{
		tarPayload: makeCustomTarBytes(t, []customTarEntry{
			{header: &tar.Header{Name: strings.TrimPrefix(symToUnit, string(filepath.Separator)), Typeflag: tar.TypeSymlink, Linkname: realUnit}},
		}),
	}
	engine := NewEngine(runner)

	hostOut := filepath.Join(root, "host-strict.tar.zst")
	if _, strictErr := engine.ArchiveHostFilesWithLimits(ctx, []config.HostFileConfig{
		{Path: symToUnit},
	}, 6, hostOut, 1<<20); strictErr == nil || !strings.Contains(strictErr.Error(), "must not be a symlink") {
		t.Fatalf("expected strict host_files symlink rejection, got %v", strictErr)
	}

	if _, fifoErr := engine.ArchiveHostFilesWithLimits(ctx, []config.HostFileConfig{
		{Path: fifoPath},
	}, 6, hostOut, 1<<20); fifoErr == nil || !strings.Contains(fifoErr.Error(), "must be a regular file") {
		t.Fatalf("expected host_files fifo rejection, got %v", fifoErr)
	}

	if _, optParentMissing := engine.ArchiveHostFilesWithLimits(ctx, []config.HostFileConfig{
		{Path: filepath.Join(root, "absent_parent", "opt.conf"), Optional: true},
	}, 6, hostOut, 1<<20); optParentMissing != nil {
		t.Fatalf("expected optional missing parent allowed, got %v", optParentMissing)
	}
}

func TestArchiveHostFilesNonRegularAndSelfBackupFIFO(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	subDir := filepath.Join(root, "host_dir")
	if err := os.Mkdir(subDir, 0o750); err != nil {
		t.Fatalf("mkdir host_dir: %v", err)
	}
	fifoPath := filepath.Join(root, "self.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	engine := NewEngine(&fakeArchiveRunner{})
	hostOut := filepath.Join(root, "host-nonreg.tar.zst")
	if _, dirErr := engine.ArchiveHostFilesWithLimits(ctx, []config.HostFileConfig{
		{Path: subDir},
	}, 6, hostOut, 1<<20); dirErr == nil || !strings.Contains(dirErr.Error(), "must be a regular file") {
		t.Fatalf("expected host_files directory rejection, got %v", dirErr)
	}
	if _, selfFifoErr := engine.ArchiveSelfBackupFilesWithLimits(ctx, []config.HostFileConfig{
		{Path: fifoPath},
	}, 6, hostOut, 1<<20); selfFifoErr == nil || !strings.Contains(selfFifoErr.Error(), "must be a regular file or directory") {
		t.Fatalf("expected selfbackup required fifo rejection, got %v", selfFifoErr)
	}

	dirTar := makeCustomTarBytes(t, []customTarEntry{
		{header: &tar.Header{Name: "etc/bro", Mode: 0o4750, Typeflag: tar.TypeDir}},
	})
	var sanitizedBuf bytes.Buffer
	if warnings, sanErr := sanitizeHostTarStream(ctx, root, bytes.NewReader(dirTar), &sanitizedBuf, true); sanErr != nil || len(warnings) != 0 {
		t.Fatalf("expected selfbackup TypeDir preserved without warnings, got warnings=%v err=%v", warnings, sanErr)
	}
}

func TestArchiveSelfBackupMode(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	realUnit := filepath.Join(root, "real-bro.service")
	if err := os.WriteFile(realUnit, []byte("[Unit]\nDescription=bro\n"), 0o600); err != nil {
		t.Fatalf("write realUnit: %v", err)
	}
	fixedMtime := time.Unix(1700000123, 0).UTC()
	if err := os.Chtimes(realUnit, fixedMtime, fixedMtime); err != nil {
		t.Fatalf("chtimes realUnit: %v", err)
	}
	symToUnit := filepath.Join(root, "bro-link.service")
	if err := os.Symlink(realUnit, symToUnit); err != nil {
		t.Fatalf("symlink symToUnit: %v", err)
	}
	brokenSym := filepath.Join(root, "broken.service")
	if err := os.Symlink(filepath.Join(root, "no-such-unit"), brokenSym); err != nil {
		t.Fatalf("symlink brokenSym: %v", err)
	}
	fifoPath := filepath.Join(root, "host.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	realInfo, statErr := os.Stat(realUnit)
	if statErr != nil {
		t.Fatalf("stat realUnit: %v", statErr)
	}
	realStat, ok := realInfo.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("expected *syscall.Stat_t for realUnit, got %T", realInfo.Sys())
	}

	runner := &fakeArchiveRunner{
		tarPayload: makeCustomTarBytes(t, []customTarEntry{
			{header: &tar.Header{
				Name:     strings.TrimPrefix(symToUnit, string(filepath.Separator)),
				Typeflag: tar.TypeSymlink,
				Linkname: realUnit,
				Mode:     0o777,
				Uid:      99999,
				Gid:      99999,
				ModTime:  time.Unix(100, 0),
			}},
		}),
	}
	engine := NewEngine(runner)

	selfOut := filepath.Join(root, "selfbackup.tar.zst")
	selfRes, selfErr := engine.ArchiveSelfBackupFilesWithLimits(ctx, []config.HostFileConfig{
		{Path: symToUnit},
		{Path: brokenSym, Optional: true},
		{Path: fifoPath, Optional: true},
		{Path: filepath.Join(root, "missing_opt.conf"), Optional: true},
	}, 6, selfOut, 1<<20)
	if selfErr != nil {
		t.Fatalf("ArchiveSelfBackupFilesWithLimits unexpected error: %v", selfErr)
	}
	if !selfRes.Records[0].Present || selfRes.Records[1].Present || selfRes.Records[2].Present {
		t.Fatalf("unexpected selfbackup record presence: %+v", selfRes.Records)
	}
	if len(selfRes.Warnings) != 2 {
		t.Fatalf("expected 2 selfbackup warnings, got %+v", selfRes.Warnings)
	}
	assertSelfBackupDerefArchive(t, selfOut, realInfo, realStat)
}

func assertSelfBackupDerefArchive(t *testing.T, selfOut string, realInfo fs.FileInfo, realStat *syscall.Stat_t) {
	t.Helper()

	rawOut, readErr := readFileInDir(t, filepath.Dir(selfOut), filepath.Base(selfOut))
	if readErr != nil {
		t.Fatalf("read selfOut: %v", readErr)
	}
	tr := tar.NewReader(bytes.NewReader(rawOut))
	hdr, nextErr := tr.Next()
	if nextErr != nil || hdr.Typeflag != tar.TypeReg {
		t.Fatalf("expected dereferenced TypeReg in selfbackup archive, hdr=%+v err=%v", hdr, nextErr)
	}
	if hdr.Mode != 0o600 || hdr.Uid != int(realStat.Uid) || hdr.Gid != int(realStat.Gid) || hdr.ModTime.Unix() != realInfo.ModTime().Unix() {
		t.Fatalf("expected target file metadata (mode=0600 uid=%d gid=%d mtime=%d), got mode=%#o uid=%d gid=%d mtime=%d",
			realStat.Uid, realStat.Gid, realInfo.ModTime().Unix(), hdr.Mode, hdr.Uid, hdr.Gid, hdr.ModTime.Unix())
	}
}

type fakeHostTargetInfo struct {
	modTime time.Time
	name    string
	size    int64
	mode    fs.FileMode
}

func (f fakeHostTargetInfo) Name() string       { return f.name }
func (f fakeHostTargetInfo) Size() int64        { return f.size }
func (f fakeHostTargetInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeHostTargetInfo) ModTime() time.Time { return f.modTime }
func (f fakeHostTargetInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeHostTargetInfo) Sys() any           { return nil }

func TestSanitizedDerefHostHeaderFallback(t *testing.T) {
	t.Parallel()

	src := &tar.Header{Uid: 1234, Gid: 5678, Mode: 0o777}
	mod := time.Unix(1700000500, 0).UTC()
	hdr := sanitizedDerefHostHeader(src, fakeHostTargetInfo{
		name:    "secret.conf",
		size:    42,
		mode:    0o640,
		modTime: mod,
	}, "etc/bro/secret.conf")
	if hdr.Mode != 0o640 || hdr.Uid != 1234 || hdr.Gid != 5678 || hdr.Size != 42 || !hdr.ModTime.Equal(mod) {
		t.Fatalf("unexpected fallback header: %+v", hdr)
	}
}

func TestInspectHostArchiveTargetCloseAndRootErrors(t *testing.T) {
	origRootLstat := archiveRootLstat
	origOpenRoot := openRoot
	t.Cleanup(func() {
		archiveRootLstat = origRootLstat
		openRoot = origOpenRoot
	})

	tmp := t.TempDir()
	openRoot = func(string) (*os.Root, error) {
		return nil, os.ErrPermission
	}
	if _, _, err := inspectHostArchiveTarget(filepath.Join(tmp, "file.conf"), false, false); err == nil || !strings.Contains(err.Error(), "stat host_file") {
		t.Fatalf("expected openRoot permission error, got %v", err)
	}
	openRoot = origOpenRoot

	archiveRootLstat = func(*os.Root, string) (fs.FileInfo, error) {
		return nil, os.ErrNotExist
	}
	inc, warn, optErr := inspectHostArchiveTarget(filepath.Join(tmp, "opt.conf"), true, false)
	if optErr != nil || inc || warn != "" {
		t.Fatalf("expected optional ENOENT lstat to return (false, \"\", nil), got (%v, %q, %v)", inc, warn, optErr)
	}

	archiveRootLstat = func(*os.Root, string) (fs.FileInfo, error) {
		return nil, errors.New("lstat fault")
	}
	if _, _, err := inspectHostArchiveTarget(filepath.Join(tmp, "req.conf"), true, false); err == nil || !strings.Contains(err.Error(), "lstat fault") {
		t.Fatalf("expected lstat fault error, got %v", err)
	}
}

func TestSanitizeHostTarStreamDerefDanglingWarning(t *testing.T) {
	t.Parallel()

	hostBase := t.TempDir()
	tarBytes := makeCustomTarBytes(t, []customTarEntry{
		{header: &tar.Header{Name: "etc/systemd/dangling_sym.service", Typeflag: tar.TypeSymlink, Linkname: "missing_target.service"}},
	})
	var out bytes.Buffer
	warnings, err := sanitizeHostTarStream(context.Background(), hostBase, bytes.NewReader(tarBytes), &out, true)
	if err != nil {
		t.Fatalf("sanitizeHostTarStream failed on dangling symlink: %v", err)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "skipped non-regular or dangling link") {
		t.Fatalf("expected skipped non-regular or dangling link warning, got %+v", warnings)
	}
}

func TestInspectHostArchiveTargetCloseErrors(t *testing.T) {
	origRootLstat := archiveRootLstat
	origRootClose := hostRootClose
	t.Cleanup(func() {
		archiveRootLstat = origRootLstat
		hostRootClose = origRootClose
	})

	tmp := t.TempDir()
	optPath := filepath.Join(tmp, "close_opt_root.conf")
	hostRootClose = func(r *os.Root) error {
		if err := r.Close(); err != nil {
			return err
		}
		return errors.New("simulated parent root close err")
	}
	archiveRootLstat = func(*os.Root, string) (fs.FileInfo, error) {
		return nil, os.ErrNotExist
	}
	if _, _, err := inspectHostArchiveTarget(optPath, true, false); err == nil || !strings.Contains(err.Error(), "close parent directory") {
		t.Fatalf("expected close parent directory error on optional ENOENT, got %v", err)
	}

	if writeErr := os.WriteFile(optPath, []byte("ok"), 0o600); writeErr != nil {
		t.Fatalf("write close_opt_root.conf: %v", writeErr)
	}
	info, statErr := os.Lstat(optPath)
	if statErr != nil {
		t.Fatalf("lstat close_opt_root.conf: %v", statErr)
	}
	archiveRootLstat = func(*os.Root, string) (fs.FileInfo, error) {
		return info, nil
	}
	if _, _, err := inspectHostArchiveTarget(optPath, false, false); err == nil || !strings.Contains(err.Error(), "close parent directory") {
		t.Fatalf("expected close parent directory error on success lstat, got %v", err)
	}
}

func TestSanitizeHostTarStreamBranchesAndErrors(t *testing.T) {
	hostBase := t.TempDir()
	subDir := filepath.Join(hostBase, "etc", "systemd")
	if err := os.MkdirAll(subDir, 0o750); err != nil {
		t.Fatalf("mkdir host subDir: %v", err)
	}
	diskFile := filepath.Join(subDir, "unit.conf")
	if err := os.WriteFile(diskFile, []byte("unit-data"), 0o600); err != nil {
		t.Fatalf("write diskFile: %v", err)
	}
	targetFile := filepath.Join(subDir, "target.conf")
	if err := os.WriteFile(targetFile, []byte("target-data"), 0o600); err != nil {
		t.Fatalf("write targetFile: %v", err)
	}

	validHostTar := makeCustomTarBytes(t, []customTarEntry{
		{header: &tar.Header{Name: ".", Typeflag: tar.TypeDir, Mode: 0o755}},
		{header: &tar.Header{Name: "etc/systemd", Typeflag: tar.TypeDir, Mode: 0o4755}},
		{header: &tar.Header{Name: "etc/systemd/unit.conf", Typeflag: tar.TypeReg, Mode: 0o4640, Size: 9}, body: []byte("unit-data")},
		{header: &tar.Header{Name: "etc/systemd/unit.hl", Typeflag: tar.TypeLink, Linkname: "etc/systemd/unit.conf"}},
		{header: &tar.Header{Name: "etc/systemd/sym.skip", Typeflag: tar.TypeSymlink, Linkname: "unit.conf"}},
		{header: &tar.Header{Name: "etc/systemd/bad.fifo", Typeflag: tar.TypeFifo, Mode: 0o600}},
	})
	var strictOut bytes.Buffer
	warnings, err := sanitizeHostTarStream(context.Background(), hostBase, bytes.NewReader(validHostTar), &strictOut, false)
	if err != nil {
		t.Fatalf("sanitizeHostTarStream strict failed: %v", err)
	}
	if len(warnings) != 2 {
		t.Fatalf("expected 2 strict warnings (symlink + fifo), got %+v", warnings)
	}

	origOpen := hostOpenFileFn
	origStat := hostFileStatFn
	origSame := hostSameFile
	origClose := archiveCloseFile
	t.Cleanup(func() {
		hostOpenFileFn = origOpen
		hostFileStatFn = origStat
		hostSameFile = origSame
		archiveCloseFile = origClose
	})

	if _, openErr := defaultHostOpenFile(filepath.Join(hostBase, "absent_host_file"), os.O_RDONLY, 0); openErr == nil {
		t.Fatal("expected defaultHostOpenFile error on absent file")
	}
	fTmp, tmpErr := os.CreateTemp(t.TempDir(), "host-stat")
	if tmpErr != nil {
		t.Fatalf("create temp: %v", tmpErr)
	}
	if closeErr := fTmp.Close(); closeErr != nil {
		t.Fatalf("close temp: %v", closeErr)
	}
	if _, statErr := defaultHostFileStat(fTmp); statErr == nil {
		t.Fatal("expected defaultHostFileStat error on closed file")
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	truncHost := makeCustomTarBytes(t, []customTarEntry{
		{header: &tar.Header{Name: "etc/trunc.conf", Typeflag: tar.TypeReg, Size: 10}, body: []byte("0123456789")},
	})

	cases := []struct {
		ctx        context.Context
		setup      func()
		reader     io.Reader
		writer     func() io.Writer
		name       string
		wantErr    string
		derefEntry string
	}{
		{
			ctx:     canceledCtx,
			reader:  bytes.NewReader(nil),
			writer:  func() io.Writer { return &bytes.Buffer{} },
			name:    "host_san_canceled",
			wantErr: "context canceled while sanitizing host tar",
		},
		{
			ctx:     context.Background(),
			reader:  strings.NewReader("corrupt"),
			writer:  func() io.Writer { return &bytes.Buffer{} },
			name:    "host_san_corrupt",
			wantErr: "read host tar entry for sanitization",
		},
		{
			ctx: context.Background(),
			reader: bytes.NewReader(makeCustomTarBytes(t, []customTarEntry{
				{header: &tar.Header{Name: "../host_escape", Typeflag: tar.TypeReg, Size: 1}, body: []byte("x")},
			})),
			writer:  func() io.Writer { return &bytes.Buffer{} },
			name:    "host_san_traversal",
			wantErr: "host_escape",
		},
		{
			ctx: context.Background(),
			reader: bytes.NewReader(makeCustomTarBytes(t, []customTarEntry{
				{header: &tar.Header{Name: "etc/dir", Typeflag: tar.TypeDir, Mode: 0o750}},
			})),
			writer:  func() io.Writer { return &failAfterBytesWriter{maxBytes: 10, err: errors.New("dir fail")} },
			name:    "host_dir_write_fail",
			wantErr: "write sanitized host directory",
		},
		{
			ctx: context.Background(),
			reader: bytes.NewReader(makeCustomTarBytes(t, []customTarEntry{
				{header: &tar.Header{Name: "etc/reg", Typeflag: tar.TypeReg, Size: 1}, body: []byte("x")},
			})),
			writer:  func() io.Writer { return &failAfterBytesWriter{maxBytes: 10, err: errors.New("reg fail")} },
			name:    "host_reg_hdr_fail",
			wantErr: "write sanitized host file header",
		},
		{
			ctx:     context.Background(),
			reader:  bytes.NewReader(truncHost[:517]),
			writer:  func() io.Writer { return &bytes.Buffer{} },
			name:    "host_reg_copy_fail",
			wantErr: "copy sanitized host file",
		},
		{
			ctx: context.Background(),
			reader: bytes.NewReader(makeCustomTarBytes(t, []customTarEntry{
				{header: &tar.Header{Name: "etc/hl", Typeflag: tar.TypeLink, Linkname: "../outside"}},
			})),
			writer:  func() io.Writer { return &bytes.Buffer{} },
			name:    "host_unsafe_hardlink",
			wantErr: "unsafe host hardlink target",
		},
		{
			ctx: context.Background(),
			setup: func() {
				hostOpenFileFn = func(string, int, os.FileMode) (*os.File, error) {
					return nil, errors.New("simulated host open err")
				}
			},
			derefEntry: "etc/systemd/hl_open",
			writer:     func() io.Writer { return &bytes.Buffer{} },
			name:       "deref_open_err",
			wantErr:    "simulated host open err",
		},
		{
			ctx: context.Background(),
			setup: func() {
				hostFileStatFn = func(*os.File) (fs.FileInfo, error) {
					return nil, errors.New("simulated host fstat err")
				}
			},
			derefEntry: "etc/systemd/hl_fstat",
			writer:     func() io.Writer { return &bytes.Buffer{} },
			name:       "deref_fstat_err",
			wantErr:    "simulated host fstat err",
		},
		{
			ctx: context.Background(),
			setup: func() {
				hostSameFile = func(fs.FileInfo, fs.FileInfo) bool { return false }
			},
			derefEntry: "etc/systemd/hl_swap",
			writer:     func() io.Writer { return &bytes.Buffer{} },
			name:       "deref_concurrent_swap",
			wantErr:    "concurrent host file replacement",
		},
		{
			ctx:        context.Background(),
			derefEntry: "etc/systemd/hl_hdr",
			writer:     func() io.Writer { return &failAfterBytesWriter{maxBytes: 10, err: errors.New("hl hdr err")} },
			name:       "deref_hdr_write_fail",
			wantErr:    "write dereferenced host header",
		},
		{
			ctx: context.Background(),
			setup: func() {
				archiveCloseFile = func(f *os.File) error {
					return errors.Join(f.Close(), errors.New("deref close fail"))
				}
			},
			derefEntry: "etc/systemd/hl_copy",
			writer:     func() io.Writer { return &bytes.Buffer{} },
			name:       "deref_copy_close_fail",
			wantErr:    "copy dereferenced host file",
		},
		{
			ctx:     context.Background(),
			reader:  bytes.NewReader(makeDefaultFakeTarBytes()),
			writer:  func() io.Writer { return &failAfterBytesWriter{maxBytes: 1024, err: errors.New("host close fail")} },
			name:    "host_trailer_close_fail",
			wantErr: "finalize sanitized host tar stream",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hostOpenFileFn = origOpen
			hostFileStatFn = origStat
			hostSameFile = origSame
			archiveCloseFile = origClose
			if tc.setup != nil {
				tc.setup()
			}
			reader := tc.reader
			if tc.derefEntry != "" {
				reader = bytes.NewReader(makeCustomTarBytes(t, []customTarEntry{
					{header: &tar.Header{Name: tc.derefEntry, Typeflag: tar.TypeLink, Linkname: "etc/systemd/target.conf"}},
				}))
			}
			_, gotErr := sanitizeHostTarStream(tc.ctx, hostBase, reader, tc.writer(), true)
			if gotErr == nil || !strings.Contains(gotErr.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, gotErr)
			}
		})
	}
}
