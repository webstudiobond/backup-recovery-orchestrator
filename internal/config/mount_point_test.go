package config

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateSnapshotMountPoint(t *testing.T) {
	t.Parallel()

	cases := []struct {
		wantErrText string
		inputs      []string
	}{
		{
			inputs: []string{"/mnt/home_snap", "/mnt/bro/home_snap", "/mnt/my snap", ""},
		},
		{
			wantErrText: "must not start or end with whitespace",
			inputs:      []string{" /mnt/weekly_snap", "/mnt/weekly_snap ", "\t/mnt/weekly_snap", "/mnt/weekly_snap\u00a0", "   "},
		},
		{
			wantErrText: "contains control character",
			inputs:      []string{"/mnt/home_\x00snap", "/mnt/home\nsnap"},
		},
		{
			wantErrText: "must be an absolute path",
			inputs:      []string{"mnt/weekly_snap", "./mnt/weekly_snap"},
		},
		{
			wantErrText: "must not be filesystem root",
			inputs:      []string{"/"},
		},
		{
			wantErrText: "must be a clean canonical path",
			inputs:      []string{"/mnt/weekly_snap/", "/mnt/./weekly_snap", "/mnt/bro/../weekly_snap", "//mnt/weekly_snap"},
		},
		{
			wantErrText: "must be a directory strictly inside",
			inputs:      []string{"/mnt", "/home", "/srv/snap", "/mnt2/weekly_snap", "/mn"},
		},
	}

	for _, tc := range cases {
		for _, mountPoint := range tc.inputs {
			t.Run(fmt.Sprintf("%q", mountPoint), func(t *testing.T) {
				t.Parallel()

				err := validateSnapshotMountPoint(mountPoint)

				if tc.wantErrText == "" {
					if err != nil {
						t.Fatalf("unexpected error for %q: %v", mountPoint, err)
					}
					return
				}
				if err == nil || !strings.Contains(err.Error(), tc.wantErrText) || !strings.Contains(err.Error(), "lvm.mount_point") {
					t.Fatalf("expected error containing %q and naming lvm.mount_point for %q, got %v", tc.wantErrText, mountPoint, err)
				}
			})
		}
	}
}

func TestLoadGlobalConfigRejectsUnsafeSnapshotMountPoint(t *testing.T) {
	t.Parallel()

	cases := []struct {
		wantErrText string
		mountPoint  string
	}{
		{wantErrText: "must be a directory strictly inside", mountPoint: "/mnt"},
		{wantErrText: "must be a clean canonical path", mountPoint: "/mnt/weekly_snap/"},
		{wantErrText: "must not start or end with whitespace", mountPoint: "/mnt/weekly_snap "},
		{mountPoint: "/mnt/weekly_snap"},
	}

	for _, tc := range cases {
		t.Run(fmt.Sprintf("%q", tc.mountPoint), func(t *testing.T) {
			t.Parallel()

			cfgPath := filepath.Join(newConfigDir(t), configFileName)
			writeTestFile(t, cfgPath, fmt.Sprintf(`{"lvm":{"vg_name":"vg","lv_name":"lv","snapshot_name":"snap","snapshot_size":"5G","mount_point":%q}}`, tc.mountPoint))

			global, err := loadGlobalConfig(cfgPath)

			if tc.wantErrText == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if global.LVM.MountPoint != tc.mountPoint {
					t.Fatalf("expected mount point %q, got %q", tc.mountPoint, global.LVM.MountPoint)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErrText) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErrText, err)
			}
		})
	}
}
