package validator

import (
	"strings"
	"testing"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
)

func TestValidateCrossStackIdentities(t *testing.T) {
	t.Parallel()

	makeStack := func(name, userName string, uid, gid uint32, enabled bool) config.StackConfig {
		st := validTestStackConfig()
		st.Name = name
		st.Enabled = enabled
		st.Destinations = nil
		st.User = config.UserConfig{Name: userName, UID: uid, GID: gid}
		return st
	}

	cases := []struct {
		name     string
		stacks   []config.StackConfig
		wantErrs []string
	}{
		{
			name: "all distinct identities accepted",
			stacks: []config.StackConfig{
				makeStack("distinct_one", "user_one", 1001, 1001, true),
				makeStack("distinct_two", "user_two", 1002, 1002, true),
			},
		},
		{
			name: "same number as uid in one stack and gid in another accepted",
			stacks: []config.StackConfig{
				makeStack("cross_ns_one", "cross_user_a", 1011, 1012, true),
				makeStack("cross_ns_two", "cross_user_b", 1012, 1011, true),
			},
		},
		{
			name: "duplicate user name rejected",
			stacks: []config.StackConfig{
				makeStack("dupname_one", "shared_user", 1021, 1021, true),
				makeStack("dupname_two", "shared_user", 1022, 1022, true),
			},
			wantErrs: []string{"duplicate user name", "shared_user", "dupname_one", "dupname_two"},
		},
		{
			name: "duplicate uid rejected",
			stacks: []config.StackConfig{
				makeStack("dupuid_one", "uid_user_a", 1031, 1031, true),
				makeStack("dupuid_two", "uid_user_b", 1031, 1032, true),
			},
			wantErrs: []string{"duplicate user uid", "1031", "dupuid_one", "dupuid_two"},
		},
		{
			name: "duplicate gid rejected",
			stacks: []config.StackConfig{
				makeStack("dupgid_one", "gid_user_a", 1041, 1045, true),
				makeStack("dupgid_two", "gid_user_b", 1042, 1045, true),
			},
			wantErrs: []string{"duplicate user gid", "1045", "dupgid_one", "dupgid_two"},
		},
		{
			name: "duplicate identity in disabled stack rejected",
			stacks: []config.StackConfig{
				makeStack("enabled_stack", "enabled_user", 1051, 1051, true),
				makeStack("disabled_stack", "disabled_user", 1051, 1052, false),
			},
			wantErrs: []string{"duplicate user uid", "1051", "enabled_stack", "disabled_stack"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			global := validTestGlobalConfig()
			_, err := ValidateBundle(&config.Bundle{
				Global: global,
				Stacks: tc.stacks,
			})
			if len(tc.wantErrs) == 0 {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %v, got nil", tc.wantErrs)
			}
			for _, sub := range tc.wantErrs {
				if !strings.Contains(err.Error(), sub) {
					t.Fatalf("expected error %q to contain %q", err.Error(), sub)
				}
			}
		})
	}
}
