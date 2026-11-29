package archive

import (
	"archive/tar"
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestValidateStackTarStreamSuccessAndRejections(t *testing.T) {
	t.Parallel()

	validTar := makeCustomTarBytes(t, []customTarEntry{
		{header: &tar.Header{Name: ".", Typeflag: tar.TypeDir, Mode: 0o755}},
		{header: &tar.Header{Name: "a", Typeflag: tar.TypeDir, Mode: 0o750}},
		{header: &tar.Header{Name: "a", Typeflag: tar.TypeDir, Mode: 0o750}},
		{header: &tar.Header{Name: "a/b/c.txt", Typeflag: tar.TypeReg, Mode: 0o640, Size: 5}, body: []byte("hello")},
		{header: &tar.Header{Name: "a/b/c.txt", Typeflag: tar.TypeReg, Mode: 0o640, Size: 5000}, body: bytes.Repeat([]byte("z"), 5000)},
		{header: &tar.Header{Name: "a/b/link", Typeflag: tar.TypeSymlink, Linkname: "c.txt"}},
	})
	stats, err := validateStackTarStream(context.Background(), tar.NewReader(bytes.NewReader(validTar)))
	if err != nil {
		t.Fatalf("validateStackTarStream unexpected error: %v", err)
	}
	if stats.Inodes != 4 || stats.DiskBytes != 5*diskBlockSize {
		t.Fatalf("unexpected stackTarStats: %+v (want Inodes=4, DiskBytes=%d)", stats, 5*diskBlockSize)
	}

	hlTar := makeCustomTarBytes(t, []customTarEntry{
		{header: &tar.Header{Name: "linked_base.txt", Typeflag: tar.TypeReg, Mode: 0o640, Size: 5}, body: []byte("hello")},
		{header: &tar.Header{Name: "linked_copy.hl", Typeflag: tar.TypeLink, Linkname: "linked_base.txt"}},
	})
	if hlStats, hlErr := validateStackTarStream(context.Background(), tar.NewReader(bytes.NewReader(hlTar))); hlErr != nil || hlStats.Inodes != 1 {
		t.Fatalf("validateStackTarStream hardlink stats=%+v err=%v", hlStats, hlErr)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	truncatedReg := makeCustomTarBytes(t, []customTarEntry{
		{header: &tar.Header{Name: "part.bin", Typeflag: tar.TypeReg, Mode: 0o600, Size: 10}, body: []byte("0123456789")},
	})

	cases := []struct {
		ctx     context.Context
		reader  *bytes.Reader
		name    string
		wantErr string
	}{
		{
			ctx:     canceledCtx,
			reader:  bytes.NewReader(nil),
			name:    "val_canceled_ctx",
			wantErr: "context canceled during stack validation",
		},
		{
			ctx:     context.Background(),
			reader:  bytes.NewReader([]byte("corrupt")),
			name:    "val_corrupt_tar",
			wantErr: "read stack archive entry",
		},
		{
			ctx: context.Background(),
			reader: bytes.NewReader(makeCustomTarBytes(t, []customTarEntry{
				{header: &tar.Header{Name: "../stack_traversal.txt", Typeflag: tar.TypeReg, Size: 1}, body: []byte("x")},
			})),
			name:    "traversal_path",
			wantErr: "stack_traversal.txt",
		},
		{
			ctx: context.Background(),
			reader: bytes.NewReader(makeCustomTarBytes(t, []customTarEntry{
				{header: &tar.Header{Name: "sym", Typeflag: tar.TypeSymlink, Linkname: "target_dir"}},
				{header: &tar.Header{Name: "sym/child.txt", Typeflag: tar.TypeReg, Size: 1}, body: []byte("x")},
			})),
			name:    "symlink_parent_dir",
			wantErr: "refusing symlink directory component",
		},
		{
			ctx: context.Background(),
			reader: bytes.NewReader(makeCustomTarBytes(t, []customTarEntry{
				{header: &tar.Header{Name: "file_parent", Typeflag: tar.TypeReg, Size: 1}, body: []byte("x")},
				{header: &tar.Header{Name: "file_parent/child.txt", Typeflag: tar.TypeReg, Size: 1}, body: []byte("x")},
			})),
			name:    "file_as_parent_dir",
			wantErr: "path component \"file_parent\" is not a directory",
		},
		{
			ctx: context.Background(),
			reader: bytes.NewReader(makeCustomTarBytes(t, []customTarEntry{
				{header: &tar.Header{Name: "dir_conflict", Typeflag: tar.TypeReg, Size: 1}, body: []byte("x")},
				{header: &tar.Header{Name: "dir_conflict", Typeflag: tar.TypeDir, Mode: 0o750}},
			})),
			name:    "dir_conflicts_with_reg",
			wantErr: "path component \"dir_conflict\" is not a directory",
		},
		{
			ctx: context.Background(),
			reader: bytes.NewReader(makeCustomTarBytes(t, []customTarEntry{
				{header: &tar.Header{Name: "reg_conflict", Typeflag: tar.TypeDir, Mode: 0o750}},
				{header: &tar.Header{Name: "reg_conflict", Typeflag: tar.TypeReg, Size: 1}, body: []byte("x")},
			})),
			name:    "reg_conflicts_with_dir",
			wantErr: "conflicts with existing entry",
		},
		{
			ctx:     context.Background(),
			reader:  bytes.NewReader(truncatedReg[:517]),
			name:    "truncated_reg_payload",
			wantErr: "read stack archive payload",
		},
		{
			ctx: context.Background(),
			reader: bytes.NewReader(makeCustomTarBytes(t, []customTarEntry{
				{header: &tar.Header{Name: "esc", Typeflag: tar.TypeSymlink, Linkname: "/etc/group"}},
			})),
			name:    "unsafe_symlink_target",
			wantErr: "unsafe symlink target",
		},
		{
			ctx: context.Background(),
			reader: bytes.NewReader(makeCustomTarBytes(t, []customTarEntry{
				{header: &tar.Header{Name: "collision_entry", Typeflag: tar.TypeReg, Size: 1}, body: []byte("x")},
				{header: &tar.Header{Name: "collision_entry", Typeflag: tar.TypeSymlink, Linkname: "collision_other"}},
			})),
			name:    "duplicate_symlink_collision",
			wantErr: "duplicate symlink path",
		},
		{
			ctx: context.Background(),
			reader: bytes.NewReader(makeCustomTarBytes(t, []customTarEntry{
				{header: &tar.Header{Name: "chain_escape", Typeflag: tar.TypeSymlink, Linkname: "a/b/up/../../outside"}},
				{header: &tar.Header{Name: "a/b/up", Typeflag: tar.TypeSymlink, Linkname: "../.."}},
			})),
			name:    "chained_symlink_graph_escape",
			wantErr: "escapes stack directory",
		},
		{
			ctx: context.Background(),
			reader: bytes.NewReader(makeCustomTarBytes(t, []customTarEntry{
				{header: &tar.Header{Name: "hl_bad_target", Typeflag: tar.TypeLink, Linkname: "../bad_hl"}},
			})),
			name:    "hardlink_unsafe_target",
			wantErr: "unsafe hardlink target",
		},
		{
			ctx: context.Background(),
			reader: bytes.NewReader(makeCustomTarBytes(t, []customTarEntry{
				{header: &tar.Header{Name: "hl_dup_src", Typeflag: tar.TypeReg, Size: 1}, body: []byte("x")},
				{header: &tar.Header{Name: "hl_dup", Typeflag: tar.TypeLink, Linkname: "hl_dup_src"}},
				{header: &tar.Header{Name: "hl_dup", Typeflag: tar.TypeLink, Linkname: "hl_dup_other"}},
			})),
			name:    "hardlink_duplicate_path",
			wantErr: "duplicate hardlink path",
		},
		{
			ctx: context.Background(),
			reader: bytes.NewReader(makeCustomTarBytes(t, []customTarEntry{
				{header: &tar.Header{Name: "val_hardlink", Typeflag: tar.TypeLink, Linkname: "val_hard_target"}},
			})),
			name:    "hardlink_missing_target",
			wantErr: "missing or non-regular target",
		},
		{
			ctx: context.Background(),
			reader: bytes.NewReader(makeCustomTarBytes(t, []customTarEntry{
				{header: &tar.Header{Name: "run.pipe", Typeflag: tar.TypeFifo, Mode: 0o600}},
			})),
			name:    "fifo_rejected",
			wantErr: "unsupported stack tar entry type",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, gotErr := validateStackTarStream(tc.ctx, tar.NewReader(tc.reader))
			if gotErr == nil || !strings.Contains(gotErr.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, gotErr)
			}
		})
	}
}

func TestValidateHostTarStream(t *testing.T) {
	t.Parallel()

	validHostTar := makeCustomTarBytes(t, []customTarEntry{
		{header: &tar.Header{Name: ".", Typeflag: tar.TypeDir, Mode: 0o755}},
		{header: &tar.Header{Name: "etc/cron.d", Typeflag: tar.TypeDir, Mode: 0o755}},
		{header: &tar.Header{Name: "etc/cron.d", Typeflag: tar.TypeDir, Mode: 0o755}},
		{header: &tar.Header{Name: "etc/cron.d/job", Typeflag: tar.TypeReg, Mode: 0o644, Size: 3}, body: []byte("ok\n")},
	})
	if err := validateHostTarStream(context.Background(), tar.NewReader(bytes.NewReader(validHostTar))); err != nil {
		t.Fatalf("validateHostTarStream unexpected error: %v", err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	truncatedHost := makeCustomTarBytes(t, []customTarEntry{
		{header: &tar.Header{Name: "etc/cron.d/part", Typeflag: tar.TypeReg, Mode: 0o600, Size: 10}, body: []byte("0123456789")},
	})

	cases := []struct {
		ctx     context.Context
		reader  *bytes.Reader
		name    string
		wantErr string
	}{
		{
			ctx:     canceledCtx,
			reader:  bytes.NewReader(nil),
			name:    "host_canceled_ctx",
			wantErr: "context canceled during host_files validation",
		},
		{
			ctx:     context.Background(),
			reader:  bytes.NewReader([]byte("corrupt")),
			name:    "host_corrupt_tar",
			wantErr: "read host_files archive entry",
		},
		{
			ctx: context.Background(),
			reader: bytes.NewReader(makeCustomTarBytes(t, []customTarEntry{
				{header: &tar.Header{Name: "../host_shadow", Typeflag: tar.TypeReg, Size: 1}, body: []byte("x")},
			})),
			name:    "traversal_rejected",
			wantErr: "host_shadow",
		},
		{
			ctx: context.Background(),
			reader: bytes.NewReader(makeCustomTarBytes(t, []customTarEntry{
				{header: &tar.Header{Name: "etc/p_file", Typeflag: tar.TypeReg, Size: 1}, body: []byte("x")},
				{header: &tar.Header{Name: "etc/p_file/child", Typeflag: tar.TypeReg, Size: 1}, body: []byte("x")},
			})),
			name:    "parent_not_dir",
			wantErr: "is not a directory",
		},
		{
			ctx: context.Background(),
			reader: bytes.NewReader(makeCustomTarBytes(t, []customTarEntry{
				{header: &tar.Header{Name: "etc/dir_c", Typeflag: tar.TypeReg, Size: 1}, body: []byte("x")},
				{header: &tar.Header{Name: "etc/dir_c", Typeflag: tar.TypeDir, Mode: 0o750}},
			})),
			name:    "dir_conflict_reg",
			wantErr: "is not a directory",
		},
		{
			ctx: context.Background(),
			reader: bytes.NewReader(makeCustomTarBytes(t, []customTarEntry{
				{header: &tar.Header{Name: "etc/reg_c", Typeflag: tar.TypeDir, Mode: 0o750}},
				{header: &tar.Header{Name: "etc/reg_c", Typeflag: tar.TypeReg, Size: 1}, body: []byte("x")},
			})),
			name:    "reg_conflict_dir",
			wantErr: "conflicts with existing entry",
		},
		{
			ctx:     context.Background(),
			reader:  bytes.NewReader(truncatedHost[:517]),
			name:    "truncated_payload",
			wantErr: "read host_files archive payload",
		},
		{
			ctx: context.Background(),
			reader: bytes.NewReader(makeCustomTarBytes(t, []customTarEntry{
				{header: &tar.Header{Name: "etc/bad_link", Typeflag: tar.TypeSymlink, Linkname: "host_link_dest"}},
			})),
			name:    "symlink_rejected",
			wantErr: "unsupported host tar entry type",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := validateHostTarStream(tc.ctx, tar.NewReader(tc.reader))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestRoundUpDiskBlocks(t *testing.T) {
	t.Parallel()

	if got := roundUpDiskBlocks(0); got != 0 {
		t.Fatalf("roundUpDiskBlocks(0) = %d, want 0", got)
	}
	if got := roundUpDiskBlocks(1); got != diskBlockSize {
		t.Fatalf("roundUpDiskBlocks(1) = %d, want %d", got, diskBlockSize)
	}
	if got := roundUpDiskBlocks(int64(diskBlockSize) + 1); got != 2*diskBlockSize {
		t.Fatalf("roundUpDiskBlocks(4097) = %d, want %d", got, 2*diskBlockSize)
	}
}
