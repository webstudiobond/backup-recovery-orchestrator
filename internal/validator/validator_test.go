package validator

import (
	"context"
	"path"
	"reflect"
	"strings"
	"testing"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
)

func TestLoadGlobal(t *testing.T) {
	origLoadGlobal := configLoadGlobal
	t.Cleanup(func() { configLoadGlobal = origLoadGlobal })

	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := LoadGlobal(canceledCtx); err == nil {
		t.Fatal("expected canceled context error from LoadGlobal")
	}

	configLoadGlobal = mockFailingLoadGlobal
	if _, err := LoadGlobal(ctx); err == nil || !strings.Contains(err.Error(), "load global config") {
		t.Fatalf("expected load global config error, got %v", err)
	}

	configLoadGlobal = mockValidLoadGlobal
	global, err := LoadGlobal(ctx)
	if err != nil {
		t.Fatalf("expected LoadGlobal success, got: %v", err)
	}
	if global.MaxArchiveGB != 300 {
		t.Fatalf("expected max_archive_gb 300, got %d", global.MaxArchiveGB)
	}

	configLoadGlobal = mockInvalidLoadGlobal
	if _, err := LoadGlobal(ctx); err == nil || !strings.Contains(err.Error(), "invalid global config") {
		t.Fatalf("expected invalid global config error, got %v", err)
	}
}

func TestLoadBundle(t *testing.T) {
	origLoadGlobal := configLoadGlobal
	origLoadBundle := configLoadBundle
	t.Cleanup(func() {
		configLoadGlobal = origLoadGlobal
		configLoadBundle = origLoadBundle
	})

	ctx := context.Background()

	configLoadGlobal = mockInvalidLoadGlobal
	if _, err := LoadBundle(ctx); err == nil || !strings.Contains(err.Error(), "invalid global config") {
		t.Fatalf("expected invalid global config error, got %v", err)
	}

	configLoadGlobal = mockValidLoadGlobal
	configLoadBundle = mockFailingLoadBundle
	if _, err := LoadBundle(ctx); err == nil || !strings.Contains(err.Error(), "load bundle") {
		t.Fatalf("expected load bundle error, got %v", err)
	}

	configLoadBundle = mockInvalidStackLoadBundle
	if _, err := LoadBundle(ctx); err == nil || !strings.Contains(err.Error(), `validate stack "service_stack"`) {
		t.Fatalf("expected stack validation error, got %v", err)
	}

	configLoadBundle = mockInvalidProxyLoadBundle
	if _, err := LoadBundle(ctx); err == nil || !strings.Contains(err.Error(), "reverse_proxy") {
		t.Fatalf("expected reverse_proxy validation error, got %v", err)
	}

	configLoadBundle = mockValidLoadBundle
	bundle, err := LoadBundle(ctx)
	if err != nil {
		t.Fatalf("expected bundle to validate cleanly, got: %v", err)
	}
	if len(bundle.Config().Stacks) != 1 {
		t.Fatalf("expected 1 stack in validated bundle, got %d", len(bundle.Config().Stacks))
	}
}

func TestValidateBundle(t *testing.T) {
	t.Parallel()

	if _, err := ValidateBundle(nil); err == nil {
		t.Fatal("expected nil bundle rejection")
	}

	badGlobal := validTestGlobalConfig()
	badGlobal.MaxArchiveGB = 0
	if _, err := ValidateBundle(&config.Bundle{Global: badGlobal}); err == nil || !strings.Contains(err.Error(), "invalid global config:") {
		t.Fatalf("expected invalid global config error, got %v", err)
	}

	badStackGlobal := validTestGlobalConfig()
	badStack := validTestStackConfig()
	badStack.Destinations = []string{"missing_dest"}
	if _, err := ValidateBundle(&config.Bundle{Global: badStackGlobal, Stacks: []config.StackConfig{badStack}}); err == nil || !strings.Contains(err.Error(), "validate stack") {
		t.Fatalf("expected stack validation error, got %v", err)
	}

	crossGlobal := validTestGlobalConfig()
	crossGlobal.ReverseProxyStack = "missing-proxy"
	if _, err := ValidateBundle(&config.Bundle{Global: crossGlobal}); err == nil || !strings.Contains(err.Error(), "validate reverse proxy bundle") {
		t.Fatalf("expected cross-stack reverse proxy error, got %v", err)
	}

	overlapGlobal := validTestGlobalConfig()
	overlapGlobal.ReverseProxyStack = ""
	overlapGlobal.RestoreWorkDir = "/var/bro-work"
	overlapGlobal.Destinations = []config.DestinationConfig{
		{Name: "overlap_store", Type: config.DestTypeDir, BackupDir: "/var/backups_dir"},
	}
	for _, hostPath := range []string{
		"/var/backups/stack/archive.tar",
		"/var/bro-work",
		"/var/bro-work/restore-1",
	} {
		overlapStack := validTestStackConfig()
		overlapStack.Destinations = []string{"overlap_store"}
		overlapStack.HostFiles = []config.HostFileConfig{{Path: hostPath, FileMode: "0600"}}
		if _, err := ValidateBundle(&config.Bundle{
			Global: overlapGlobal,
			Stacks: []config.StackConfig{overlapStack},
		}); err == nil || !strings.Contains(err.Error(), "overlaps protected") {
			t.Fatalf("expected overlap error for host path %q, got %v", hostPath, err)
		}
	}

	okGlobal := validTestGlobalConfig()
	okGlobal.Destinations = []config.DestinationConfig{
		{Name: "primary_store", Type: config.DestTypeDir, BackupDir: "/var/backups_dir"},
	}
	okStack := validTestStackConfig()
	okStack.Destinations = []string{"primary_store"}
	okStack.HostFiles = []config.HostFileConfig{{Path: "/etc/cron.d/ok_job", FileMode: "0400"}}
	validated, err := ValidateBundle(&config.Bundle{
		Global: okGlobal,
		Stacks: []config.StackConfig{okStack},
	})
	if err != nil {
		t.Fatalf("expected valid bundle, got: %v", err)
	}
	if len(validated.Config().Stacks) != 1 || validated.Config().Stacks[0].Name != okStack.Name {
		t.Fatalf("unexpected validated bundle contents: %+v", validated.Config())
	}
}

func TestValidateBundleRejectsEtcBroHostFile(t *testing.T) {
	t.Parallel()

	etcBroGlobal := validTestGlobalConfig()
	etcBroStack := validTestStackConfig()
	etcBroStack.Destinations = nil
	etcBroStack.HostFiles = []config.HostFileConfig{{Path: "/etc/bro/config.json", FileMode: "0600"}}
	if _, err := ValidateBundle(&config.Bundle{
		Global: etcBroGlobal,
		Stacks: []config.StackConfig{etcBroStack},
	}); err == nil || !strings.Contains(err.Error(), "protected system location") {
		t.Fatalf("expected protected system location error for /etc/bro/config.json, got %v", err)
	}
}

func TestBundleImmutabilityAndDuplicateStacks(t *testing.T) {
	t.Parallel()

	var nilBundle *Bundle
	if nilBundle.Config() != nil {
		t.Fatal("expected nil Bundle.Config() to return nil")
	}

	dupGlobal := validTestGlobalConfig()
	dupGlobal.Destinations = []config.DestinationConfig{
		{Name: "dup_store", Type: config.DestTypeDir, BackupDir: "/var/dup_backups"},
	}
	dupStack := validTestStackConfig()
	dupStack.Name = "dup_service"
	dupStack.Destinations = []string{"dup_store"}
	if _, err := ValidateBundle(&config.Bundle{
		Global: dupGlobal,
		Stacks: []config.StackConfig{dupStack, dupStack},
	}); err == nil || !strings.Contains(err.Error(), "duplicate stack name") {
		t.Fatalf("expected duplicate stack name error, got %v", err)
	}

	remoteCount := 8
	rawGlobal := validTestGlobalConfig()
	rawGlobal.BackupRoot = "/var/isolated-backups"
	rawGlobal.ReverseProxyStack = ""
	rawGlobal.Retention.RemoteOverrides = map[string]int{"isolated_override": 3}
	rawGlobal.Destinations = []config.DestinationConfig{
		{Name: "isolated_override", Type: config.DestTypeDir, BackupDir: "/var/iso_a", RemoteCount: &remoteCount},
		{Name: "isolated_dest", Type: config.DestTypeDir, BackupDir: "/var/iso_b"},
	}

	rawStack := validTestStackConfig()
	rawStack.Name = "isolated_app"
	rawStack.Destinations = []string{"isolated_dest"}
	rawStack.Databases = []config.DatabaseConfig{
		{
			ID:      "app_db",
			Driver:  "postgres",
			Service: "db",
			Secrets: &config.DBSecretsConfig{
				UserFile:     "/run/secrets/db_user",
				DBFile:       "/run/secrets/db_name",
				PasswordFile: path.Join("/run", "secrets", "db_password"),
			},
		},
	}

	raw := config.Bundle{
		Global: rawGlobal,
		Stacks: []config.StackConfig{rawStack},
	}
	expected := raw.Clone()

	validated, err := ValidateBundle(&raw)
	if err != nil {
		t.Fatalf("expected valid bundle, got: %v", err)
	}

	raw.Global.BackupRoot = "/mutated/backup_root"
	raw.Global.Destinations[0].Name = "mutated_edge_store"
	*raw.Global.Destinations[0].RemoteCount = 99
	clear(raw.Global.Retention.RemoteOverrides)
	raw.Stacks[0].Name = "mutated_isolated_app"
	raw.Stacks[0].Destinations[0] = "mutated_dest"
	raw.Stacks[0].Databases[0].Secrets.UserFile = "/mutated/db_user"

	snap1 := validated.Config()
	if !reflect.DeepEqual(*snap1, expected) {
		t.Fatalf("mutating caller input altered validated Bundle:\ngot:  %+v\nwant: %+v", snap1, expected)
	}

	snap1.Global.BackupRoot = "/caller/mutated"
	*snap1.Global.Destinations[0].RemoteCount = 123
	snap1.Stacks[0].Databases[0].Secrets.UserFile = "/caller/mutated_user"

	snap2 := validated.Config()
	if !reflect.DeepEqual(*snap2, expected) {
		t.Fatalf("mutating returned Config() altered validated Bundle:\ngot:  %+v\nwant: %+v", snap2, expected)
	}
}
