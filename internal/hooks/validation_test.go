package hooks

import (
	"strings"
	"testing"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
)

func TestValidateHooks(t *testing.T) {
	t.Parallel()

	stackDir := "/home/example_stack"
	cases := []struct {
		hooks   *config.HooksConfig
		name    string
		wantErr string
	}{
		{
			name:  "nil hooks config returns nil",
			hooks: nil,
		},
		{
			name:    "invalid pre_dump hook step",
			hooks:   &config.HooksConfig{PreDump: []config.HookStep{{Action: "bad_action_predump"}}},
			wantErr: "pre_dump hook has unsupported action",
		},
		{
			name:    "invalid pre_snapshot hook step",
			hooks:   &config.HooksConfig{PreSnapshot: []config.HookStep{{Action: "bad_action_presnap"}}},
			wantErr: "pre_snapshot hook has unsupported action",
		},
		{
			name:    "invalid post_snapshot hook step",
			hooks:   &config.HooksConfig{PostSnapshot: []config.HookStep{{Action: "bad_action_postsnap"}}},
			wantErr: "post_snapshot hook has unsupported action",
		},
		{
			name: "remove_path outside stack_dir",
			hooks: &config.HooksConfig{
				PreDump: []config.HookStep{{Action: hookActionRemovePath, Path: "/run/daemon.sock"}},
			},
			wantErr: "pre_dump remove_path hook: refusing remove_path",
		},
		{
			name: "wait_for_file outside stack_dir",
			hooks: &config.HooksConfig{
				PreSnapshot: []config.HookStep{{Action: hookActionWaitForFile, Path: "/run/daemon/ready", TimeoutSec: 10}},
			},
			wantErr: "pre_snapshot wait_for_file hook: refusing wait_for_file",
		},
		{
			name: "hook path equal to stack_dir",
			hooks: &config.HooksConfig{
				PostSnapshot: []config.HookStep{{Action: hookActionRemovePath, Path: stackDir}},
			},
			wantErr: "post_snapshot remove_path hook: refusing remove_path",
		},
		{
			name: "valid hooks in all phases",
			hooks: &config.HooksConfig{
				PreDump: []config.HookStep{{Action: hookActionRemovePath, Path: stackDir + "/run/daemon.sock"}},
				PreSnapshot: []config.HookStep{
					{Action: hookActionWaitForFile, Path: stackDir + "/data/backup_checkpoint/CURRENT", TimeoutSec: 60},
				},
				PostSnapshot: []config.HookStep{{Action: hookActionComposeKill, Service: "signal-relay", Signal: "SIGUSR1"}},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			err := ValidateHooks(stackDir, tc.hooks)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestValidateHookStep(t *testing.T) {
	t.Parallel()

	stackDir := "/home/example_stack"
	cases := []struct {
		name    string
		wantErr string
		step    config.HookStep
	}{
		{
			name:    "remove_path with relative path",
			step:    config.HookStep{Action: hookActionRemovePath, Path: "rel/socket.sock"},
			wantErr: "must be an absolute path",
		},
		{
			name:    "remove_path with empty path",
			step:    config.HookStep{Action: hookActionRemovePath},
			wantErr: "path must not be empty",
		},
		{
			name:    "remove_path with non-canonical path",
			step:    config.HookStep{Action: hookActionRemovePath, Path: stackDir + "//socket.sock"},
			wantErr: "must be a clean canonical path",
		},
		{
			name:    "remove_path with path traversal",
			step:    config.HookStep{Action: hookActionRemovePath, Path: stackDir + "/../socket.sock"},
			wantErr: "must be a clean canonical path",
		},
		{
			name:    "remove_path with control character",
			step:    config.HookStep{Action: hookActionRemovePath, Path: stackDir + "/sock\x00et"},
			wantErr: "contains control character",
		},
		{
			name:    "remove_path outside stack_dir",
			step:    config.HookStep{Action: hookActionRemovePath, Path: "/home/other_stack/socket.sock"},
			wantErr: "remove_path hook: refusing remove_path",
		},
		{
			name:    "remove_path equal to stack_dir",
			step:    config.HookStep{Action: hookActionRemovePath, Path: stackDir},
			wantErr: "remove_path hook: refusing remove_path \"/home/example_stack\" outside",
		},
		{
			name:    "wait_for_file outside stack_dir",
			step:    config.HookStep{Action: hookActionWaitForFile, Path: "/run/relay/ready", TimeoutSec: 30},
			wantErr: "wait_for_file hook: refusing wait_for_file",
		},
		{
			name:    "wait_for_file inside sibling with shared prefix",
			step:    config.HookStep{Action: hookActionWaitForFile, Path: "/home/example_stack_extra/ready", TimeoutSec: 30},
			wantErr: "wait_for_file hook: refusing wait_for_file",
		},
		{
			name:    "wait_for_file with zero timeout",
			step:    config.HookStep{Action: hookActionWaitForFile, Path: stackDir + "/data/ready", TimeoutSec: 0},
			wantErr: "wait_for_file hook requires positive timeout_sec",
		},
		{
			name:    "wait_for_file with negative timeout",
			step:    config.HookStep{Action: hookActionWaitForFile, Path: stackDir + "/data/ready", TimeoutSec: -5},
			wantErr: "wait_for_file hook requires positive timeout_sec",
		},
		{
			name: "remove_path ignores timeout",
			step: config.HookStep{Action: hookActionRemovePath, Path: stackDir + "/run/relay.sock", TimeoutSec: -5},
		},
		{
			name:    "compose_kill missing service",
			step:    config.HookStep{Action: hookActionComposeKill, Signal: "HUP"},
			wantErr: "compose_kill hook: service must not be empty",
		},
		{
			name:    "compose_kill service with leading dash",
			step:    config.HookStep{Action: hookActionComposeKill, Service: "-db_primary", Signal: "INT"},
			wantErr: "compose_kill hook: service \"-db_primary\" must not start",
		},
		{
			name:    "compose_kill service with invalid character",
			step:    config.HookStep{Action: hookActionComposeKill, Service: "db primary", Signal: "QUIT"},
			wantErr: "contains invalid character",
		},
		{
			name:    "compose_kill missing signal",
			step:    config.HookStep{Action: hookActionComposeKill, Service: "cache_node"},
			wantErr: "compose_kill hook: signal \"\" must be a standard Linux signal",
		},
		{
			name:    "compose_kill with unknown signal",
			step:    config.HookStep{Action: hookActionComposeKill, Service: "queue_worker", Signal: "USR9"},
			wantErr: "compose_kill hook: signal \"USR9\" must be",
		},
		{
			name:    "compose_kill with numeric signal",
			step:    config.HookStep{Action: hookActionComposeKill, Service: "mail_relay", Signal: "9"},
			wantErr: "compose_kill hook: signal \"9\" must be",
		},
		{
			name:    "compose_kill with child signal",
			step:    config.HookStep{Action: hookActionComposeKill, Service: "metrics_agent", Signal: "CHLD"},
			wantErr: "compose_kill hook: signal \"CHLD\" must be",
		},
		{
			name:    "compose_kill with padded signal",
			step:    config.HookStep{Action: hookActionComposeKill, Service: "log_shipper", Signal: "TERM "},
			wantErr: "compose_kill hook: signal \"TERM \" must be",
		},
		{
			name: "valid compose_kill with bare signal",
			step: config.HookStep{Action: hookActionComposeKill, Service: "web_gateway", Signal: "TERM"},
		},
		{
			name: "valid compose_kill with SIG prefix",
			step: config.HookStep{Action: hookActionComposeKill, Service: "api_gateway", Signal: "SIGUSR2"},
		},
		{
			name: "valid compose_kill with lowercase signal",
			step: config.HookStep{Action: hookActionComposeKill, Service: "auth_proxy", Signal: "sigusr1"},
		},
		{
			name:    "compose_exec missing service",
			step:    config.HookStep{Action: hookActionComposeExec, Command: []string{"sync"}},
			wantErr: "compose_exec hook: service must not be empty",
		},
		{
			name:    "compose_exec service with flag-like name",
			step:    config.HookStep{Action: hookActionComposeExec, Service: "--privileged", Command: []string{"sync"}},
			wantErr: "compose_exec hook: service \"--privileged\" must not start",
		},
		{
			name:    "compose_exec missing command",
			step:    config.HookStep{Action: hookActionComposeExec, Service: "search_index"},
			wantErr: "compose_exec hook requires command",
		},
		{
			name: "valid compose_exec step",
			step: config.HookStep{Action: hookActionComposeExec, Service: "session_store", Command: []string{"migrate"}},
		},
		{
			name:    "compose_run missing service",
			step:    config.HookStep{Action: hookActionComposeRun, Command: []string{"check"}},
			wantErr: "compose_run hook: service must not be empty",
		},
		{
			name:    "compose_run missing command",
			step:    config.HookStep{Action: hookActionComposeRun, Service: "file_parser"},
			wantErr: "compose_run hook requires command",
		},
		{
			name:    "compose_run service with traversal",
			step:    config.HookStep{Action: hookActionComposeRun, Service: "report..generator", Command: []string{"flush"}},
			wantErr: "compose_run hook: service \"report..generator\" must not start",
		},
		{
			name: "valid compose_run step",
			step: config.HookStep{Action: hookActionComposeRun, Service: "image_resizer", Command: []string{"verify"}},
		},
		{
			name:    "unsupported hook action name",
			step:    config.HookStep{Action: "unknown_hook_op"},
			wantErr: "hook has unsupported action",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			step := tc.step
			err := validateHookStep("pre_dump", stackDir, &step)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestIsStandardLinuxSignal(t *testing.T) {
	t.Parallel()

	for name := range strings.FieldsSeq("HUP INT QUIT ILL TRAP ABRT BUS FPE KILL USR1 SEGV USR2 PIPE ALRM TERM STKFLT " +
		"CONT STOP TSTP TTIN TTOU URG XCPU XFSZ VTALRM PROF WINCH IO PWR SYS") {
		for _, form := range []string{name, "SIG" + name, strings.ToLower(name)} {
			if !isStandardLinuxSignal(form) {
				t.Errorf("expected %q to be accepted as a standard Linux signal", form)
			}
		}
	}

	rejected := []string{
		"", "9", "USR9", "CHLD", "SIG", "SIGTERMX", " TERM", "-TERM", "RTMIN", "SIGSIGTERM", "usr 2", "ıo", "sıgterm",
	}
	for _, signal := range rejected {
		if isStandardLinuxSignal(signal) {
			t.Errorf("expected %q to be rejected", signal)
		}
	}
}
