package archive

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateSymlinkSyntaxAndHelpers(t *testing.T) {
	t.Parallel()

	if got := joinSlashRel("", "leaf"); got != "leaf" {
		t.Fatalf("joinSlashRel empty = %q, want leaf", got)
	}
	if got := joinSlashRel("parent", "leaf"); got != "parent/leaf" {
		t.Fatalf("joinSlashRel = %q, want parent/leaf", got)
	}
	if prev, ok := stepUpDir(""); ok || prev != "" {
		t.Fatalf("stepUpDir empty = (%q, %v), want (\"\", false)", prev, ok)
	}
	if prev, ok := stepUpDir("single"); !ok || prev != "" {
		t.Fatalf("stepUpDir single = (%q, %v), want (\"\", true)", prev, ok)
	}

	cases := []struct {
		name     string
		slashRel string
		linkname string
		wantErr  bool
	}{
		{name: "empty", slashRel: "a", linkname: "", wantErr: true},
		{name: "nul_byte", slashRel: "a", linkname: "x\x00y", wantErr: true},
		{name: "absolute", slashRel: "a", linkname: "/etc/hosts", wantErr: true},
		{name: "escapes", slashRel: "sub/a", linkname: "../../outside", wantErr: true},
		{name: "valid_relative", slashRel: "sub/a", linkname: "../shared/file", wantErr: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := validateSymlinkSyntax(tc.slashRel, tc.linkname)
			if (err != nil) != tc.wantErr {
				t.Fatalf("validateSymlinkSyntax(%q, %q) err = %v, wantErr=%v", tc.slashRel, tc.linkname, err, tc.wantErr)
			}
		})
	}
}

func TestResolveSymlinkChainAndGraph(t *testing.T) {
	t.Parallel()

	if err := validateArchiveSymlinkGraph(nil); err != nil {
		t.Fatalf("nil graph unexpected err: %v", err)
	}

	validGraph := map[string]string{
		"a/link":     "./../b/sub/final",
		"b/sub":      "../real_b",
		"b/up_stays": "..",
	}
	if err := validateArchiveSymlinkGraph(validGraph); err != nil {
		t.Fatalf("valid graph rejected: %v", err)
	}

	loopGraph := map[string]string{
		"cycle_a": "cycle_b",
		"cycle_b": "cycle_a",
	}
	if err := validateArchiveSymlinkGraph(loopGraph); err == nil || !strings.Contains(err.Error(), "maximum link depth") {
		t.Fatalf("expected max depth error on symlink cycle, got %v", err)
	}

	chainedEscapeReverseOrder := map[string]string{
		"a/b/c/d/up": "../../../..",
		"aa_escape":  "a/b/c/d/up/../../etc/shadow",
	}
	if err := validateArchiveSymlinkGraph(chainedEscapeReverseOrder); err == nil || !strings.Contains(err.Error(), "escapes stack directory") {
		t.Fatalf("expected chained escape rejection, got %v", err)
	}

	badChildTarget := map[string]string{
		"sym_entry": "child_dir/inner_link",
		"child_dir": "/abs_evil",
	}
	if err := validateArchiveSymlinkGraph(badChildTarget); err == nil || !strings.Contains(err.Error(), "unsafe symlink target") {
		t.Fatalf("expected unsafe intermediate target rejection, got %v", err)
	}
}

func TestResolveSymlinkChainLimits(t *testing.T) {
	t.Parallel()

	tooManyInitial := strings.Repeat("d/", maxSymlinkComponents+1) + "leaf"
	if err := resolveSymlinkChain("x", tooManyInitial, func(string) (string, bool, error) { return "", false, nil }); err == nil || !strings.Contains(err.Error(), "component limit") {
		t.Fatalf("expected component limit on initial path, got %v", err)
	}

	expandTooMany := strings.Repeat("e/", maxSymlinkComponents)
	if err := resolveSymlinkChain("x", "hopper/tail", func(cand string) (string, bool, error) {
		if cand == "hopper" {
			return expandTooMany, true, nil
		}
		return "", false, nil
	}); err == nil || !strings.Contains(err.Error(), "component limit") {
		t.Fatalf("expected component limit after symlink expansion, got %v", err)
	}

	if err := resolveSymlinkChain("x", "empty_hop", func(cand string) (string, bool, error) {
		if cand == "empty_hop" {
			return "", true, nil
		}
		return "", false, nil
	}); err == nil || !strings.Contains(err.Error(), "unsafe symlink target") {
		t.Fatalf("expected unsafe symlink target error during chain hop, got %v", err)
	}
}

func TestValidateSnapshotSymlinkAndHooks(t *testing.T) {
	snapDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(snapDir, "a", "b"), 0o750); err != nil {
		t.Fatalf("mkdir snap: %v", err)
	}
	if err := os.WriteFile(filepath.Join(snapDir, "plain.txt"), []byte("ok"), 0o600); err != nil {
		t.Fatalf("write plain: %v", err)
	}
	if err := os.Symlink("../..", filepath.Join(snapDir, "a", "b", "up")); err != nil {
		t.Fatalf("symlink up: %v", err)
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

	if _, lstatErr := defaultArchiveRootLstat(snapRoot, "no_such_snap_path"); lstatErr == nil {
		t.Fatal("expected error from defaultArchiveRootLstat on missing path")
	}
	if _, rlErr := defaultArchiveRootReadlink(snapRoot, "plain.txt"); rlErr == nil {
		t.Fatal("expected error from defaultArchiveRootReadlink on regular file")
	}

	if err := validateSnapshotSymlink(snapRoot, "dangling", "excluded_dir/file.txt"); err != nil {
		t.Fatalf("expected excluded dangling intra-stack symlink allowed, got %v", err)
	}
	if err := validateSnapshotSymlink(snapRoot, "enotdir", "plain.txt/sub"); err != nil {
		t.Fatalf("expected ENOTDIR intra-stack path allowed, got %v", err)
	}
	if err := validateSnapshotSymlink(snapRoot, "escape", "a/b/up/../outside"); err == nil || !strings.Contains(err.Error(), "escapes stack directory") {
		t.Fatalf("expected snapshot chained escape rejection, got %v", err)
	}
}

func TestValidateSnapshotSymlinkHooks(t *testing.T) {
	snapDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(snapDir, "a", "b"), 0o750); err != nil {
		t.Fatalf("mkdir snap: %v", err)
	}
	if err := os.WriteFile(filepath.Join(snapDir, "plain.txt"), []byte("ok"), 0o600); err != nil {
		t.Fatalf("write plain: %v", err)
	}
	if err := os.Symlink("../..", filepath.Join(snapDir, "a", "b", "up")); err != nil {
		t.Fatalf("symlink up: %v", err)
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

	archiveRootLstat = func(*os.Root, string) (fs.FileInfo, error) {
		return nil, errors.New("simulated lstat io err")
	}
	if err := validateSnapshotSymlink(snapRoot, "io_err", "plain.txt"); err == nil || !strings.Contains(err.Error(), "simulated lstat io err") {
		t.Fatalf("expected lstat error propagation, got %v", err)
	}

	archiveRootLstat = origLstat
	archiveRootReadlink = func(*os.Root, string) (string, error) {
		return "", errors.New("simulated readlink err")
	}
	if err := validateSnapshotSymlink(snapRoot, "rl_err", "a/b/up/x"); err == nil || !strings.Contains(err.Error(), "simulated readlink err") {
		t.Fatalf("expected readlink error propagation, got %v", err)
	}
}
