package dac

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
)

// ValidateRules verifies that every DAC rule targets a stack-relative path and declares valid ownership or mode bits.
func ValidateRules(rules []config.DACRule) error {
	for idx := range rules {
		rule := &rules[idx]
		if strings.TrimSpace(rule.Path) == "" {
			return fmt.Errorf("dac[%d] path must not be empty", idx)
		}
		if filepath.IsAbs(rule.Path) {
			return fmt.Errorf("dac[%d] path %q must be relative to stack_dir", idx, rule.Path)
		}
		cleaned := filepath.Clean(rule.Path)
		if cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
			return fmt.Errorf("dac[%d] path %q escapes stack_dir", idx, rule.Path)
		}
		if err := validateDACAttributes(fmt.Sprintf("dac[%d]", idx), rule.Owner, rule.DirMode, rule.FileMode, true); err != nil {
			return err
		}
	}
	return nil
}

// ValidateHostFiles verifies unique absolute host file paths, protected location exclusions, and optional DAC attributes.
func ValidateHostFiles(items []config.HostFileConfig) error {
	seen := make(map[string]struct{}, len(items))
	for idx := range items {
		item := &items[idx]
		if !filepath.IsAbs(item.Path) {
			return fmt.Errorf("host_files[%d] path %q must be absolute", idx, item.Path)
		}
		cleaned := filepath.Clean(item.Path)
		if isProtectedHostPath(cleaned) {
			return fmt.Errorf("host_files[%d] path %q targets a protected system location", idx, item.Path)
		}
		if _, dup := seen[cleaned]; dup {
			return fmt.Errorf("host_files[%d] duplicate path %q", idx, cleaned)
		}
		seen[cleaned] = struct{}{}

		if err := validateDACAttributes(fmt.Sprintf("host_files[%d]", idx), item.Owner, "", item.FileMode, false); err != nil {
			return err
		}
	}
	return nil
}

var protectedHostSubtrees = []string{
	"/proc",
	"/sys",
	"/dev",
	"/run",
	"/var/run",
	"/var/lock",
	"/boot",
	"/root",
	"/etc/sudoers.d",
	"/etc/bro",
	"/etc/ld.so.conf.d",
	"/etc/systemd/system/bro-full.service.d",
	"/etc/systemd/system/bro-full.timer.d",
	"/etc/pam.d",
	"/etc/ssh",
	"/etc/cron.hourly",
	"/etc/cron.daily",
	"/etc/cron.weekly",
	"/etc/cron.monthly",
	"/var/spool/cron",
	"/bin",
	"/sbin",
	"/lib",
	"/lib32",
	"/lib64",
	"/libx32",
	"/usr/bin",
	"/usr/sbin",
	"/usr/lib",
	"/usr/lib32",
	"/usr/lib64",
	"/usr/libx32",
	"/usr/libexec",
}

func isProtectedHostPath(cleanPath string) bool {
	return isProtectedHostContainerDir(cleanPath) || isProtectedHostExactFile(cleanPath) || isProtectedHostSubtree(cleanPath)
}

func isProtectedHostContainerDir(cleanPath string) bool {
	switch cleanPath {
	case "/", "/etc", "/etc/cron.d", "/etc/logrotate.d", "/etc/systemd", "/etc/systemd/system",
		"/etc/default", "/etc/sysctl.d", "/usr", "/usr/local", "/usr/local/bin", "/usr/local/sbin",
		"/var", "/opt", "/home", "/srv", "/mnt", "/media":
		return true
	default:
		return false
	}
}

func isProtectedHostExactFile(cleanPath string) bool {
	switch cleanPath {
	case "/etc/passwd", "/etc/passwd-", "/etc/shadow", "/etc/shadow-",
		"/etc/group", "/etc/group-", "/etc/gshadow", "/etc/gshadow-",
		"/etc/subuid", "/etc/subgid", "/etc/subuid-", "/etc/subgid-",
		"/etc/sudoers", "/etc/ld.so.preload", "/etc/ld.so.conf",
		"/etc/nsswitch.conf", "/etc/crontab", "/etc/fstab", "/etc/crypttab",
		"/etc/systemd/system/bro-full.service", "/etc/systemd/system/bro-full.timer":
		return true
	default:
		return false
	}
}

func isProtectedHostSubtree(cleanPath string) bool {
	for _, prefix := range protectedHostSubtrees {
		if cleanPath == prefix || strings.HasPrefix(cleanPath, prefix+"/") {
			return true
		}
	}
	return false
}

func validateDACAttributes(label, owner, dirMode, fileMode string, requireOne bool) error {
	if requireOne && owner == "" && dirMode == "" && fileMode == "" {
		return fmt.Errorf("%s must specify owner, dir_mode, or file_mode", label)
	}
	if owner != "" {
		if _, _, err := splitOwnerSpec(owner); err != nil {
			return fmt.Errorf("%s invalid owner %q: %w", label, owner, err)
		}
	}
	if dirMode != "" {
		if _, err := parseOctalMode(dirMode); err != nil {
			return fmt.Errorf("%s invalid dir_mode %q: %w", label, dirMode, err)
		}
	}
	if fileMode != "" {
		if _, err := parseOctalMode(fileMode); err != nil {
			return fmt.Errorf("%s invalid file_mode %q: %w", label, fileMode, err)
		}
	}
	return nil
}
