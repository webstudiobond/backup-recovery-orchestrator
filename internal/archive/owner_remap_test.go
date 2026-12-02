package archive

import (
	"testing"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
)

func TestOwnerRemap(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		wantString string
		from       config.UserConfig
		to         config.UserConfig
		inUID      int
		inGID      int
		wantUID    int
		wantGID    int
		wantActive bool
	}{
		{
			name:       "matching ids keep remap inactive",
			from:       config.UserConfig{UID: 1001, GID: 1001},
			to:         config.UserConfig{UID: 1001, GID: 1001},
			inUID:      1001,
			inGID:      1001,
			wantUID:    1001,
			wantGID:    1001,
			wantActive: false,
		},
		{
			name:       "zero source ids keep remap inactive",
			from:       config.UserConfig{UID: 0, GID: 0},
			to:         config.UserConfig{UID: 1010, GID: 1010},
			inUID:      0,
			inGID:      0,
			wantUID:    0,
			wantGID:    0,
			wantActive: false,
		},
		{
			name:       "zero target ids keep remap inactive",
			from:       config.UserConfig{UID: 1001, GID: 1001},
			to:         config.UserConfig{UID: 0, GID: 0},
			inUID:      1001,
			inGID:      1001,
			wantUID:    1001,
			wantGID:    1001,
			wantActive: false,
		},
		{
			name:       "different uid and gid remap matching stack entry",
			wantString: "uid 1001->1010, gid 1001->1010",
			from:       config.UserConfig{UID: 1001, GID: 1001},
			to:         config.UserConfig{UID: 1010, GID: 1010},
			inUID:      1001,
			inGID:      1001,
			wantUID:    1010,
			wantGID:    1010,
			wantActive: true,
		},
		{
			name:       "root entry preserved when remap active",
			wantString: "uid 1001->1010, gid 1001->1010",
			from:       config.UserConfig{UID: 1001, GID: 1001},
			to:         config.UserConfig{UID: 1010, GID: 1010},
			inUID:      0,
			inGID:      0,
			wantUID:    0,
			wantGID:    0,
			wantActive: true,
		},
		{
			name:       "partial gid-only remap leaves uid untouched",
			wantString: "gid 1001->1020",
			from:       config.UserConfig{UID: 0, GID: 1001},
			to:         config.UserConfig{UID: 1010, GID: 1020},
			inUID:      1001,
			inGID:      1001,
			wantUID:    1001,
			wantGID:    1020,
			wantActive: true,
		},
		{
			name:       "partial uid-only remap leaves gid untouched",
			wantString: "uid 1001->1010",
			from:       config.UserConfig{UID: 1001, GID: 1001},
			to:         config.UserConfig{UID: 1010, GID: 1001},
			inUID:      1001,
			inGID:      1001,
			wantUID:    1010,
			wantGID:    1001,
			wantActive: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			remap := NewOwnerRemap(tc.from, tc.to)
			if remap.Active() != tc.wantActive {
				t.Fatalf("Active() = %v, want %v", remap.Active(), tc.wantActive)
			}
			if remap.String() != tc.wantString {
				t.Fatalf("String() = %q, want %q", remap.String(), tc.wantString)
			}
			gotUID, gotGID := remap.Apply(tc.inUID, tc.inGID)
			if gotUID != tc.wantUID || gotGID != tc.wantGID {
				t.Fatalf("Apply(%d, %d) = (%d, %d), want (%d, %d)", tc.inUID, tc.inGID, gotUID, gotGID, tc.wantUID, tc.wantGID)
			}
		})
	}
}
