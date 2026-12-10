package config

import (
	"path/filepath"
	"slices"
	"testing"
)

func TestApplyBasicLayer(t *testing.T) {
	t.Parallel()

	minFree := uint64(25)
	zstd := 7
	enabled := false
	user := UserConfig{Name: "custom_user"}

	out := StackConfig{}
	layer := StackLayer{
		Enabled:      &enabled,
		User:         &user,
		ZstdLevel:    &zstd,
		MinFreeGB:    &minFree,
		Retention:    &RetentionOverride{LocalCount: &zstd},
		Destinations: []string{"dest_a"},
	}

	applyBasicLayer(&out, &layer)

	if out.Enabled != enabled {
		t.Fatalf("expected enabled %v, got %v", enabled, out.Enabled)
	}
	if out.User.Name != "custom_user" {
		t.Fatalf("expected user custom_user, got %q", out.User.Name)
	}
	if out.ZstdLevel != zstd {
		t.Fatalf("expected zstd level %d, got %d", zstd, out.ZstdLevel)
	}
	if out.MinFreeGB != minFree {
		t.Fatalf("expected min free %d, got %d", minFree, out.MinFreeGB)
	}
	if out.Retention.LocalCount != zstd {
		t.Fatalf("expected retention local count %d, got %d", zstd, out.Retention.LocalCount)
	}
	if len(out.Destinations) != 1 || out.Destinations[0] != "dest_a" {
		t.Fatalf("unexpected destinations: %v", out.Destinations)
	}
}

func TestApplyRetentionOverride(t *testing.T) {
	t.Parallel()

	localCount := 10
	remoteCount := 20

	cases := []struct {
		dst              *RetentionConfig
		src              *RetentionOverride
		name             string
		wantLocal        int
		wantRemote       int
		wantOverridesLen int
	}{
		{
			dst: &RetentionConfig{
				LocalCount:  1,
				RemoteCount: 2,
			},
			src: &RetentionOverride{
				RemoteOverrides: map[string]int{"dest_primary": 3},
			},
			name:             "initialize nil map and apply remote overrides",
			wantLocal:        1,
			wantRemote:       2,
			wantOverridesLen: 1,
		},
		{
			dst: &RetentionConfig{
				LocalCount:      1,
				RemoteCount:     2,
				RemoteOverrides: map[string]int{"dest_first": 5},
			},
			src: &RetentionOverride{
				LocalCount:      &localCount,
				RemoteCount:     &remoteCount,
				RemoteOverrides: map[string]int{"dest_second": 7},
			},
			name:             "override counts and merge into existing map",
			wantLocal:        10,
			wantRemote:       20,
			wantOverridesLen: 2,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dstCopy := *tc.dst
			applyRetentionOverride(&dstCopy, tc.src)

			if dstCopy.LocalCount != tc.wantLocal {
				t.Fatalf("expected local count %d, got %d", tc.wantLocal, dstCopy.LocalCount)
			}
			if dstCopy.RemoteCount != tc.wantRemote {
				t.Fatalf("expected remote count %d, got %d", tc.wantRemote, dstCopy.RemoteCount)
			}
			if len(dstCopy.RemoteOverrides) != tc.wantOverridesLen {
				t.Fatalf("expected overrides len %d, got %d", tc.wantOverridesLen, len(dstCopy.RemoteOverrides))
			}
		})
	}
}

func TestResolveStackDerivesHomeLayout(t *testing.T) {
	t.Parallel()

	global := &GlobalConfig{
		ZstdLevel: 6,
		LVM: LVMConfig{
			VGName:       "vg_home",
			LVName:       "lv_home",
			SnapshotName: "home_snap",
			SnapshotSize: "10G",
			MountPoint:   "/mnt/home_snap",
		},
	}
	profiles := map[string]StackLayer{
		"base-docker": {Files: &FilesConfig{Excludes: []string{"*.cache"}}},
	}

	cases := []struct {
		name         string
		stack        StackLayer
		wantExcludes []string
	}{
		{
			name:         "stack without profile",
			stack:        StackLayer{Name: "portal"},
			wantExcludes: nil,
		},
		{
			name:         "stack extending a profile",
			stack:        StackLayer{Name: "vault", Extends: "base-docker"},
			wantExcludes: []string{"*.cache"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			out, err := resolveStack(global, profiles, &tc.stack)
			if err != nil {
				t.Fatalf("resolveStack unexpected error: %v", err)
			}

			wantDir := filepath.Join(DefaultHomeBaseDir, tc.stack.Name)
			if out.StackDir != wantDir || out.ComposeFile != filepath.Join(wantDir, DefaultComposeName) {
				t.Fatalf("expected stack directory derived from name (dir=%q compose=%q), got dir=%q compose=%q",
					wantDir, filepath.Join(wantDir, DefaultComposeName), out.StackDir, out.ComposeFile)
			}
			if out.LVM != global.LVM {
				t.Fatalf("expected stack to inherit global lvm %+v, got %+v", global.LVM, out.LVM)
			}
			if out.ZstdLevel != global.ZstdLevel {
				t.Fatalf("expected stack to inherit global zstd level %d, got %d", global.ZstdLevel, out.ZstdLevel)
			}
			if !slices.Equal(out.Files.Excludes, tc.wantExcludes) {
				t.Fatalf("expected excludes %v, got %v", tc.wantExcludes, out.Files.Excludes)
			}
		})
	}
}

func TestApplyFilesLayer(t *testing.T) {
	t.Parallel()

	cases := []struct {
		dst                  *FilesConfig
		src                  *FilesConfig
		name                 string
		wantExcludesFile     string
		wantExcludesCount    int
		wantNoWildcardsSlash bool
	}{
		{
			dst: &FilesConfig{
				Excludes: []string{"*.tmp"},
			},
			src: &FilesConfig{
				Excludes:              []string{"*.log"},
				ExcludesFile:          ".gitignore_excludes",
				NoWildcardsMatchSlash: true,
			},
			name:                 "append excludes and set excludes file",
			wantExcludesFile:     ".gitignore_excludes",
			wantExcludesCount:    2,
			wantNoWildcardsSlash: true,
		},
		{
			dst: &FilesConfig{
				Excludes:     []string{"*.bak"},
				ExcludesFile: ".default_excludes",
			},
			src:                  &FilesConfig{},
			name:                 "empty source preserves destination unchanged",
			wantExcludesFile:     ".default_excludes",
			wantExcludesCount:    1,
			wantNoWildcardsSlash: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dstCopy := *tc.dst
			applyFilesLayer(&dstCopy, tc.src)

			if len(dstCopy.Excludes) != tc.wantExcludesCount {
				t.Fatalf("expected excludes count %d, got %d", tc.wantExcludesCount, len(dstCopy.Excludes))
			}
			if dstCopy.ExcludesFile != tc.wantExcludesFile {
				t.Fatalf("expected excludes file %q, got %q", tc.wantExcludesFile, dstCopy.ExcludesFile)
			}
			if dstCopy.NoWildcardsMatchSlash != tc.wantNoWildcardsSlash {
				t.Fatalf("expected no_wildcards_match_slash %v, got %v", tc.wantNoWildcardsSlash, dstCopy.NoWildcardsMatchSlash)
			}
		})
	}
}

func TestApplyHooksLayer(t *testing.T) {
	t.Parallel()

	dst := HooksConfig{}
	src := HooksConfig{
		PreDump: []HookStep{
			{Action: "pre_dump_action", Command: []string{"sh", "-c", "dump"}},
		},
		PreSnapshot: []HookStep{
			{Action: "pre_snap_action", Command: []string{"bash", "-c", "snap"}},
		},
		PostSnapshot: []HookStep{
			{Action: "post_snap_action", Command: []string{"zsh", "-c", "post"}},
		},
	}

	applyHooksLayer(&dst, &src)

	if len(dst.PreDump) != 1 || len(dst.PreDump[0].Command) != 3 {
		t.Fatalf("unexpected pre_dump: %+v", dst.PreDump)
	}
	if len(dst.PreSnapshot) != 1 || len(dst.PreSnapshot[0].Command) != 3 {
		t.Fatalf("unexpected pre_snapshot: %+v", dst.PreSnapshot)
	}
	if len(dst.PostSnapshot) != 1 || len(dst.PostSnapshot[0].Command) != 3 {
		t.Fatalf("unexpected post_snapshot: %+v", dst.PostSnapshot)
	}
}
