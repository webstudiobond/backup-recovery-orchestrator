package account

import (
	"strings"
	"testing"
)

func TestValidate(t *testing.T) {
	t.Parallel()

	validCases := []struct {
		name     string
		userName string
		uid      uint32
		gid      uint32
	}{
		{
			name:     "valid lower bounds",
			userName: "a",
			uid:      1000,
			gid:      1000,
		},
		{
			name:     "valid upper bounds and unequal ids",
			userName: "app_user-01",
			uid:      59999,
			gid:      1001,
		},
		{
			name:     "valid max length 32 runes",
			userName: strings.Repeat("a", 32),
			uid:      1500,
			gid:      2500,
		},
	}

	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if err := Validate(tc.userName, tc.uid, tc.gid); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}

	type invalidInput struct {
		name     string
		userName string
		uid      uint32
		gid      uint32
	}

	invalidGroups := []struct {
		wantErr string
		inputs  []invalidInput
	}{
		{
			wantErr: "must not be empty",
			inputs: []invalidInput{
				{name: "empty name rejected", userName: "", uid: 1000, gid: 1000},
			},
		},
		{
			wantErr: "exceeds 32 characters",
			inputs: []invalidInput{
				{name: "too long 33 runes rejected", userName: strings.Repeat("a", 33), uid: 1500, gid: 1500},
			},
		},
		{
			wantErr: "must start with a lowercase ASCII letter",
			inputs: []invalidInput{
				{name: "leading uppercase rejected", userName: "AppUser", uid: 1000, gid: 1000},
				{name: "leading digit rejected", userName: "1app", uid: 1000, gid: 1000},
				{name: "leading underscore rejected", userName: "_app", uid: 1000, gid: 1000},
				{name: "leading hyphen rejected", userName: "-app", uid: 1000, gid: 1000},
			},
		},
		{
			wantErr: "disallowed character",
			inputs: []invalidInput{
				{name: "uppercase after first rune rejected", userName: "appUser", uid: 1000, gid: 1000},
				{name: "dot rejected", userName: "app.user", uid: 1000, gid: 1000},
				{name: "non-ASCII rune rejected", userName: "app\u00e9", uid: 1000, gid: 1000},
				{name: "control character rejected", userName: "app\nuser", uid: 1000, gid: 1000},
			},
		},
		{
			wantErr: "is reserved",
			inputs: []invalidInput{
				{name: "reserved root rejected", userName: "root", uid: 1000, gid: 1000},
				{name: "reserved stack rejected", userName: "stack", uid: 1000, gid: 1000},
			},
		},
	}

	for _, grp := range invalidGroups {
		for _, tc := range grp.inputs {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				err := Validate(tc.userName, tc.uid, tc.gid)
				if err == nil || !strings.Contains(err.Error(), grp.wantErr) {
					t.Fatalf("expected error containing %q, got %v", grp.wantErr, err)
				}
			})
		}
	}

	idBoundsCases := []struct {
		name    string
		wantErr string
		uid     uint32
		gid     uint32
	}{
		{name: "uid zero rejected", uid: 0, gid: 1000, wantErr: "user uid 0 must be between 1000 and 59999"},
		{name: "uid below range rejected", uid: 999, gid: 1000, wantErr: "user uid 999 must be between 1000 and 59999"},
		{name: "uid above range rejected", uid: 60000, gid: 1000, wantErr: "user uid 60000 must be between 1000 and 59999"},
		{name: "uid overflow range rejected", uid: 65534, gid: 1000, wantErr: "user uid 65534 must be between 1000 and 59999"},
		{name: "gid zero rejected", uid: 1000, gid: 0, wantErr: "user gid 0 must be between 1000 and 59999"},
		{name: "gid below range rejected", uid: 1000, gid: 999, wantErr: "user gid 999 must be between 1000 and 59999"},
		{name: "gid above range rejected", uid: 1000, gid: 60000, wantErr: "user gid 60000 must be between 1000 and 59999"},
		{name: "gid overflow range rejected", uid: 1000, gid: 65534, wantErr: "user gid 65534 must be between 1000 and 59999"},
	}

	for _, tc := range idBoundsCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := Validate("app", tc.uid, tc.gid)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}
