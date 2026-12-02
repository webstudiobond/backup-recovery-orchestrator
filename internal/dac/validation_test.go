package dac

import (
	"testing"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
)

func TestValidateRules(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		rules   []config.DACRule
		wantErr bool
	}{
		{
			name: "empty rule path rejected",
			rules: []config.DACRule{
				{Path: "\t \t", Owner: "app_one:app_one", FileMode: "0644"},
			},
			wantErr: true,
		},
		{
			name: "absolute rule path rejected",
			rules: []config.DACRule{
				{Path: "/var/www/html", Owner: "app_two:app_two", FileMode: "0644"},
			},
			wantErr: true,
		},
		{
			name: "path traversal escaping stack dir",
			rules: []config.DACRule{
				{Path: "../outside_tree", Owner: "app_three:app_three", FileMode: "0644"},
			},
			wantErr: true,
		},
		{
			name: "invalid attribute in dac rule",
			rules: []config.DACRule{
				{Path: "data/logs", Owner: "bad_owner_format"},
			},
			wantErr: true,
		},
		{
			name: "valid dac rules collection",
			rules: []config.DACRule{
				{Path: "data/storage", Owner: "deploy:deploy", DirMode: "0750", FileMode: "0640"},
			},
			wantErr: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateRules(tc.rules)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ValidateRules() error = %v, wantErr = %v", err, tc.wantErr)
			}
		})
	}
}

func TestValidateHostFiles(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		items   []config.HostFileConfig
		wantErr bool
	}{
		{
			name: "relative host file path rejected",
			items: []config.HostFileConfig{
				{Path: "relative/path/file.txt", Owner: "sysop:sysop"},
			},
			wantErr: true,
		},
		{
			name: "protected system location path rejected",
			items: []config.HostFileConfig{
				{Path: "/etc/passwd", Owner: "sys:sys"},
			},
			wantErr: true,
		},
		{
			name: "protected sudoers dropin rejected",
			items: []config.HostFileConfig{
				{Path: "/etc/sudoers.d/custom", Owner: "secops:secops"},
			},
			wantErr: true,
		},
		{
			name: "duplicate cleaned path rejected",
			items: []config.HostFileConfig{
				{Path: "/opt/app/config.ini", Owner: "bin:bin"},
				{Path: "/opt/app/./config.ini", Owner: "bin:bin"},
			},
			wantErr: true,
		},
		{
			name: "invalid dac attributes in host file",
			items: []config.HostFileConfig{
				{Path: "/opt/app/server.crt", Owner: "invalid_no_colon"},
			},
			wantErr: true,
		},
		{
			name: "valid distinct host files",
			items: []config.HostFileConfig{
				{Path: "/opt/app/conf_a.env", Owner: "infra:infra", FileMode: "0600"},
				{Path: "/opt/app/conf_b.env", FileMode: "0400"},
			},
			wantErr: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateHostFiles(tc.items)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ValidateHostFiles() error = %v, wantErr = %v", err, tc.wantErr)
			}
		})
	}

	pathCases := []struct {
		path    string
		wantErr bool
	}{
		{path: "/proc/sys/kernel/core_pattern", wantErr: true},
		{path: "/sys/fs/cgroup", wantErr: true},
		{path: "/dev/sda", wantErr: true},
		{path: "/run/lock/bro.lock", wantErr: true},
		{path: "/var/run/docker.sock", wantErr: true},
		{path: "/boot/grub/grub.cfg", wantErr: true},
		{path: "/root/.ssh/authorized_keys", wantErr: true},
		{path: "/etc/bro/config.json", wantErr: true},
		{path: "/usr/bin/bro", wantErr: true},
		{path: "/bin/sh", wantErr: true},
		{path: "/lib/x86_64-linux-gnu/libc.so.6", wantErr: true},
		{path: "/etc/systemd/system", wantErr: true},
		{path: "/etc/cron.d", wantErr: true},
		{path: "/usr/local/bin", wantErr: true},
		{path: "/var", wantErr: true},
		{path: "/etc/shadow-", wantErr: true},
		{path: "/etc/ld.so.preload", wantErr: true},
		{path: "/etc/ld.so.conf.d/custom.conf", wantErr: true},
		{path: "/etc/systemd/system/bro-full.service", wantErr: true},
		{path: "/etc/systemd/system/bro-full.service.d/override.conf", wantErr: true},
		{path: "/etc/systemd/system/bro-full.timer.d/override.conf", wantErr: true},
		{path: "/etc/pam.d/common-auth", wantErr: true},
		{path: "/etc/ssh/sshd_config", wantErr: true},
		{path: "/etc/cron.daily/logrotate", wantErr: true},
		{path: "/var/spool/cron/crontabs/root", wantErr: true},
		{path: "/usr/local/bin/angie", wantErr: false},
		{path: "/usr/local/bin/update-cf-ips.sh", wantErr: false},
		{path: "/etc/cron.d/wordpress-site1", wantErr: false},
		{path: "/etc/logrotate.d/angie", wantErr: false},
		{path: "/etc/systemd/system/angie-cert-sync.service", wantErr: false},
		{path: "/etc/default/angie-cert-sync", wantErr: false},
		{path: "/etc/sysctl.d/99-net-buffers.conf", wantErr: false},
		{path: "/devops/app.conf", wantErr: false},
		{path: "/runner/state.json", wantErr: false},
		{path: "/var/folders/temp/file.conf", wantErr: false},
	}

	for _, tc := range pathCases {
		t.Run(tc.path, func(t *testing.T) {
			t.Parallel()
			err := ValidateHostFiles([]config.HostFileConfig{{Path: tc.path, FileMode: "0600"}})
			if (err != nil) != tc.wantErr {
				t.Fatalf("ValidateHostFiles(%q) error = %v, wantErr = %v", tc.path, err, tc.wantErr)
			}
		})
	}
}

func TestValidateDACAttributes(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		owner      string
		dirMode    string
		fileMode   string
		requireOne bool
		wantErr    bool
	}{
		{
			name:       "require one true with all empty attributes",
			requireOne: true,
			wantErr:    true,
		},
		{
			name:       "invalid owner format",
			owner:      "broken_owner",
			requireOne: true,
			wantErr:    true,
		},
		{
			name:       "invalid dir mode non octal",
			dirMode:    "0888",
			requireOne: true,
			wantErr:    true,
		},
		{
			name:       "invalid file mode non octal",
			fileMode:   "0988",
			requireOne: true,
			wantErr:    true,
		},
		{
			name:       "require one false with all empty attributes",
			requireOne: false,
			wantErr:    false,
		},
		{
			name:       "valid complete attributes set",
			owner:      "daemon:daemon",
			dirMode:    "0755",
			fileMode:   "0644",
			requireOne: true,
			wantErr:    false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := validateDACAttributes("dac_label", tc.owner, tc.dirMode, tc.fileMode, tc.requireOne)
			if (err != nil) != tc.wantErr {
				t.Fatalf("validateDACAttributes() error = %v, wantErr = %v", err, tc.wantErr)
			}
		})
	}
}

func TestSplitOwnerSpec(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		spec    string
		wantErr bool
	}{
		{name: "missing colon single part", spec: "onlyuser", wantErr: true},
		{name: "too many colons three parts", spec: "u:g:extra", wantErr: true},
		{name: "empty user part", spec: ":groupname", wantErr: true},
		{name: "empty group part", spec: "username:", wantErr: true},
		{name: "whitespace only parts", spec: "   :   ", wantErr: true},
		{name: "valid user and group", spec: "adm:sysadmin", wantErr: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, _, err := splitOwnerSpec(tc.spec)
			if (err != nil) != tc.wantErr {
				t.Fatalf("splitOwnerSpec(%q) error = %v, wantErr = %v", tc.spec, err, tc.wantErr)
			}
		})
	}
}

func TestParseOctalMode(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		mode    string
		wantErr bool
	}{
		{name: "unparseable string digits", mode: "xyz", wantErr: true},
		{name: "invalid octal digits", mode: "0789", wantErr: true},
		{name: "exceeds maximum allowed octal bits", mode: "10000", wantErr: true},
		{name: "setuid bit rejected", mode: "4755", wantErr: true},
		{name: "setgid bit rejected", mode: "2750", wantErr: true},
		{name: "sticky bit rejected", mode: "1777", wantErr: true},
		{name: "special bits base rejected", mode: "1000", wantErr: true},
		{name: "four digit special octal rejected", mode: "7777", wantErr: true},
		{name: "maximum valid permission bits", mode: "0777", wantErr: false},
		{name: "standard directory octal mode", mode: "0755", wantErr: false},
		{name: "standard file octal mode", mode: "0644", wantErr: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := parseOctalMode(tc.mode)
			if (err != nil) != tc.wantErr {
				t.Fatalf("parseOctalMode(%q) error = %v, wantErr = %v", tc.mode, err, tc.wantErr)
			}
		})
	}
}
