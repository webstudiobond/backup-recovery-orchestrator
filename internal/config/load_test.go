package config

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadBundleWithProfilesAndOverrides(t *testing.T) {
	t.Parallel()

	root := newConfigDir(t)
	globalPath := filepath.Join(root, "config.json")

	writeTestFile(t, globalPath, `{
  "backup_root": "/backups",
  "zstd_level": 6,
  "min_free_gb": 15,
  "lvm": {
    "vg_name": "ubuntu-vg",
    "lv_name": "lv_home",
    "snapshot_name": "home_snap",
    "snapshot_size": "35G",
    "mount_point": "/mnt/home_snap"
  },
  "reverse_proxy_stack": "edge-proxy",
  "retention": {
    "local_count": 3,
    "remote_count": 7
  },
  "destinations": [
    {
      "name": "cloud-primary",
      "type": "fuse",
      "mount_point": "/mnt/cloud-primary",
      "backup_dir": "/mnt/cloud-primary/backups",
      "systemd_unit": "mnt-cloud-primary.mount",
      "remote_count": 14,
      "rclone_cleanup_remote": "cloud-primary-enc"
    },
    {
      "name": "s3-archive",
      "type": "rclone",
      "remote": "s3crypt:bucket/bro",
      "remote_count": 30
    }
  ]
}`)

	writeTestFile(t, filepath.Join(root, "profiles", "base-docker.json"), `{
  "files": {
    "excludes": ["*.tmp"]
  },
  "dac": [
    { "path": "docker-compose.yaml", "owner": "root:root", "file_mode": "0600" }
  ],
  "restore_steps": [
    { "action": "compose_down" },
    { "action": "extract_files" },
    { "action": "apply_dac" },
    { "action": "deploy_reverse_proxy" },
    { "action": "compose_up" },
    { "action": "wait_healthy" }
  ]
}`)

	writeTestFile(t, filepath.Join(root, "profiles", "postgres-secrets.json"), `{
  "extends": "base-docker",
  "files": {
    "excludes": ["postgres/*"]
  },
  "dac": [
    { "path": "secrets", "owner": "root:stack", "dir_mode": "0750", "file_mode": "0440", "recursive": true, "optional": true }
  ],
  "host_files": [
    { "path": "/etc/cron.d/svc-{stack}", "owner": "root:root", "file_mode": "0644", "optional": true }
  ],
  "databases": [
    {
      "driver": "postgres",
      "service": "postgres",
      "secrets": {
        "user_file": "/run/secrets/db_user",
        "db_file": "/run/secrets/db_name",
        "password_file": "/run/secrets/db_password"
      }
    }
  ],
  "restore_steps": [
    { "action": "compose_down" },
    { "action": "extract_files" },
    { "action": "apply_dac" },
    { "action": "deploy_reverse_proxy" },
    { "action": "compose_up", "services": ["postgres"] },
    { "action": "wait_healthy", "services": ["postgres"] },
    { "action": "db_import" },
    { "action": "compose_up" },
    { "action": "wait_healthy" }
  ]
}`)

	writeTestFile(t, filepath.Join(root, "conf.d", "app-alpha.json"), `{
  "extends": "postgres-secrets",
  "user": { "name": "app-alpha", "uid": 1010, "gid": 1010 },
  "zstd_level": 1,
  "destinations": ["cloud-primary", "s3-archive"],
  "retention": {
    "local_count": 1,
    "remote_count": 5,
    "remote_overrides": { "s3-archive": 2 }
  },
  "files": { "excludes": ["logs/*"] },
  "dac": [
    { "path": "upload", "owner": "app-alpha:app-alpha", "dir_mode": "0700", "file_mode": "0600", "recursive": true }
  ],
  "host_files": [
    { "path": "/etc/logrotate.d/app-alpha", "owner": "root:root", "file_mode": "0400", "optional": true }
  ],
  "reverse_proxy": {
    "acme_names": ["app-alpha"],
    "domain_confs": ["alpha.example.com.conf"]
  }
}`)

	writeTestFile(t, filepath.Join(root, "conf.d", "app-beta.json"), `{
  "enabled": false,
  "extends": "base-docker",
  "user": { "name": "app-beta", "uid": 1015, "gid": 1015 },
  "files": {
    "no_wildcards_match_slash": true,
    "excludes": ["./daemon/data/*.sst"]
  },
  "hooks": {
    "pre_snapshot": [
      { "action": "remove_path", "path": "/home/app-beta/daemon/data/backup_checkpoint" },
      { "action": "compose_kill", "service": "daemon", "signal": "USR2" },
      { "action": "wait_for_file", "path": "/home/app-beta/daemon/data/backup_checkpoint/CURRENT", "timeout_sec": 60 }
    ],
    "post_snapshot": [
      { "action": "remove_path", "path": "/home/app-beta/daemon/data/backup_checkpoint" }
    ]
  },
  "reverse_proxy": {
    "acme_names": ["beta", "webui"],
    "domain_confs": ["beta.example.net.conf", "webui.example.org.conf"],
    "stream_confs": ["beta-turn.inc"]
  }
}`)

	writeTestFile(t, filepath.Join(root, "conf.d", "edge-proxy.json"), `{
  "user": { "name": "edge", "uid": 1020, "gid": 1020 },
  "reverse_proxy_provider": {
    "type": "angie",
    "service_name": "angie-edge",
    "certs_dir": "data/certs",
    "domains_dir": "data/conf.d/domains",
    "stream_dir": "data/conf.d/stream"
  }
}`)

	bundle, err := loadTestBundle(context.Background(), t, root)
	if err != nil {
		t.Fatalf("unexpected error loading bundle: %v", err)
	}

	if bundle.Global.ReverseProxyStack != "edge-proxy" {
		t.Fatalf("expected reverse_proxy_stack edge-proxy, got %q", bundle.Global.ReverseProxyStack)
	}
	reverseProxyStack := bundle.ReverseProxyStack()
	if reverseProxyStack == nil || reverseProxyStack.ReverseProxyProvider == nil || reverseProxyStack.ReverseProxyProvider.ServiceName != "angie-edge" {
		t.Fatalf("expected resolved reverse proxy provider, got %+v", reverseProxyStack)
	}
	if bundle.Global.Timezone != DefaultTimezone {
		t.Fatalf("expected default timezone %q, got %q", DefaultTimezone, bundle.Global.Timezone)
	}
	if len(bundle.Global.Destinations) != 2 || bundle.Global.Destinations[0].WaitTimeoutSec != DefaultWaitTimeoutSec {
		t.Fatalf("unexpected destination defaults: %+v", bundle.Global.Destinations)
	}
	if len(bundle.Stacks) != 3 {
		t.Fatalf("expected 3 stacks, got %d", len(bundle.Stacks))
	}

	assertAlphaStack(t, &bundle, &bundle.Stacks[0])
	assertBetaStack(t, &bundle.Stacks[1])

	edgeProxy, ok := bundle.StackByName("edge-proxy")
	if !ok || edgeProxy.ComposeFile != "/home/edge-proxy/docker-compose.yaml" {
		t.Fatalf("expected stack paths derived from the stack name, got %+v", edgeProxy)
	}

	found, ok := bundle.StackByName("app-alpha")
	if !ok || found.Name != "app-alpha" {
		t.Fatalf("expected StackByName to locate app-alpha")
	}
	if _, missing := bundle.StackByName("nonexistent"); missing {
		t.Fatalf("expected StackByName to return false for missing stack")
	}
}

func TestMaxUncompressedGBDefaultsAndExplicit(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	cases := []struct {
		name             string
		jsonBody         string
		wantArchiveGB    uint64
		wantUncompressed uint64
	}{
		{
			name:             "omitted defaults to 200 when max_archive_gb is 100",
			jsonBody:         `{"max_archive_gb": 100}`,
			wantArchiveGB:    100,
			wantUncompressed: DefaultMaxUncompressedGB,
		},
		{
			name:             "omitted scales to large max_archive_gb",
			jsonBody:         `{"max_archive_gb": 350}`,
			wantArchiveGB:    350,
			wantUncompressed: 350,
		},
		{
			name:             "explicit max_uncompressed_gb preserved",
			jsonBody:         `{"max_archive_gb": 50, "max_uncompressed_gb": 400}`,
			wantArchiveGB:    50,
			wantUncompressed: 400,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			baseDir := newConfigDir(t)
			writeTestFile(t, filepath.Join(baseDir, configFileName), tc.jsonBody)
			got, err := loadGlobalFromDir(ctx, baseDir)
			if err != nil {
				t.Fatalf("LoadGlobal unexpected error: %v", err)
			}
			if got.MaxArchiveGB != tc.wantArchiveGB || got.MaxUncompressedGB != tc.wantUncompressed {
				t.Fatalf("got (archive=%d, uncompressed=%d), want (%d, %d)", got.MaxArchiveGB, got.MaxUncompressedGB, tc.wantArchiveGB, tc.wantUncompressed)
			}
			if eff := got.EffectiveMaxUncompressedGB(); eff != tc.wantUncompressed {
				t.Fatalf("EffectiveMaxUncompressedGB = %d, want %d", eff, tc.wantUncompressed)
			}
		})
	}

	var nilCfg *GlobalConfig
	if got := nilCfg.EffectiveMaxUncompressedGB(); got != DefaultMaxUncompressedGB {
		t.Fatalf("nil GlobalConfig EffectiveMaxUncompressedGB = %d, want %d", got, DefaultMaxUncompressedGB)
	}
	highArchiveOnly := &GlobalConfig{MaxArchiveGB: 320}
	if got := highArchiveOnly.EffectiveMaxUncompressedGB(); got != 320 {
		t.Fatalf("high MaxArchiveGB EffectiveMaxUncompressedGB = %d, want 320", got)
	}
}

func TestLoadBundleContextCanceled(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := loadBundleFromDir(ctx, t.TempDir(), &GlobalConfig{})
	if err == nil {
		t.Fatalf("expected error for canceled context, got nil")
	}
	if _, nilErr := loadBundleFromDir(context.Background(), t.TempDir(), nil); nilErr == nil {
		t.Fatalf("expected error for nil global config, got nil")
	}
}

func TestLoadProfilesErrorsAndFiltering(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	filePath := filepath.Join(root, "regular_file.txt")
	writeTestFile(t, filePath, "not a dir")

	if _, err := loadProfiles(filePath); err == nil {
		t.Fatalf("expected error loading profiles from regular file, got nil")
	}

	profilesDir := filepath.Join(root, "profiles")
	writeTestFile(t, filepath.Join(profilesDir, "sub", "ignored.json"), "{}")
	writeTestFile(t, filepath.Join(profilesDir, "readme.txt"), "documentation")
	writeTestFile(t, filepath.Join(profilesDir, "valid.json"), `{"vars":{"env":"prod"}}`)

	profiles, err := loadProfiles(profilesDir)
	if err != nil {
		t.Fatalf("unexpected error loading profiles: %v", err)
	}
	if len(profiles) != 1 || profiles["valid"].Vars["env"] != "prod" {
		t.Fatalf("unexpected loaded profiles: %+v", profiles)
	}

	badProfilesDir := filepath.Join(root, "bad_profiles")
	writeTestFile(t, filepath.Join(badProfilesDir, "corrupted.json"), "{broken")
	if _, err := loadProfiles(badProfilesDir); err == nil {
		t.Fatalf("expected error for corrupted profile, got nil")
	}
}

func TestLoadStacksErrorsAndFiltering(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	global := GlobalConfig{
		ZstdLevel: 3,
		MinFreeGB: 5,
		Retention: RetentionConfig{
			LocalCount:  1,
			RemoteCount: 1,
		},
		LVM: LVMConfig{
			VGName:       "vg_test",
			LVName:       "lv_test",
			SnapshotName: "snap_test",
			SnapshotSize: "5G",
			MountPoint:   "/mnt/test",
		},
	}

	if _, err := loadStacks(filepath.Join(root, "absent_conf_d"), &global, nil); err == nil {
		t.Fatalf("expected error for missing conf_dir, got nil")
	}

	confFile := filepath.Join(root, "file_as_conf_dir.txt")
	writeTestFile(t, confFile, "file")
	if _, err := loadStacks(confFile, &global, nil); err == nil {
		t.Fatalf("expected error for regular file as conf_dir, got nil")
	}

	validConfDir := filepath.Join(root, "conf_valid")
	writeTestFile(t, filepath.Join(validConfDir, "sub", "ignored.json"), "{}")
	writeTestFile(t, filepath.Join(validConfDir, "ignore.txt"), "text")
	writeTestFile(t, filepath.Join(validConfDir, "app.json"), "{}")

	stacks, err := loadStacks(validConfDir, &global, nil)
	if err != nil {
		t.Fatalf("unexpected error loading valid stacks: %v", err)
	}
	if len(stacks) != 1 || stacks[0].Name != "app" {
		t.Fatalf("expected 1 stack named app, got %+v", stacks)
	}

	badConfDir := filepath.Join(root, "conf_bad")
	writeTestFile(t, filepath.Join(badConfDir, "bad name.json"), "{}")
	if _, err := loadStacks(badConfDir, &global, nil); err == nil {
		t.Fatalf("expected validation error for invalid stack file name, got nil")
	}
}

func TestDecodeStrictJSONFileAndGlobalConfig(t *testing.T) {
	t.Parallel()

	var dummy any
	if err := decodeStrictJSONFile(filepath.Join(t.TempDir(), "nonexistent.json"), &dummy); err == nil {
		t.Fatalf("expected error reading nonexistent file, got nil")
	}

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")

	writeTestFile(t, cfgPath, `{
		"lvm": {
			"vg_name": "vg_main",
			"lv_name": "lv_main",
			"snapshot_name": "snap_main",
			"snapshot_size": "10G",
			"mount_point": "/mnt/main"
		}
	}`)

	global, err := loadGlobalConfig(cfgPath)
	if err != nil {
		t.Fatalf("unexpected error loading global config: %v", err)
	}
	if global.MaxArchiveGB != DefaultMaxArchiveGB || global.RestoreWorkDir != "" {
		t.Fatalf("expected default max_archive_gb=%d and empty restore_work_dir, got %d and %q", DefaultMaxArchiveGB, global.MaxArchiveGB, global.RestoreWorkDir)
	}

	customCfgPath := filepath.Join(dir, "custom.json")
	writeTestFile(t, customCfgPath, `{
		"restore_work_dir": " /home/.bro-work/ ",
		"max_archive_gb": 250,
		"lvm": {
			"vg_name": "vg_main",
			"lv_name": "lv_main",
			"snapshot_name": "snap_main",
			"snapshot_size": "10G",
			"mount_point": "/mnt/main"
		}
	}`)
	customGlobal, err := loadGlobalConfig(customCfgPath)
	if err != nil {
		t.Fatalf("unexpected error loading custom global config: %v", err)
	}
	if customGlobal.RestoreWorkDir != "/home/.bro-work" || customGlobal.MaxArchiveGB != 250 {
		t.Fatalf("unexpected custom fields: restore_work_dir=%q max_archive_gb=%d", customGlobal.RestoreWorkDir, customGlobal.MaxArchiveGB)
	}
}

func TestLoadBundleWithProfilesError(t *testing.T) {
	t.Parallel()

	dir := newConfigDir(t)
	badProfilesDir := filepath.Join(dir, "profiles")
	writeTestFile(t, filepath.Join(badProfilesDir, "bad.json"), "{corrupted")
	cfgPath := filepath.Join(dir, "config.json")
	writeTestFile(t, cfgPath, `{
		"lvm": {
			"vg_name": "vg",
			"lv_name": "lv",
			"snapshot_name": "snap",
			"snapshot_size": "5G",
			"mount_point": "/mnt/snap"
		}
	}`)

	if _, err := loadTestBundle(context.Background(), t, dir); err == nil {
		t.Fatalf("expected LoadBundle to fail when profile decoding fails, got nil")
	}
}

func TestLoadBundleIntegrityErrors(t *testing.T) {
	t.Parallel()

	baseGlobal := `{"lvm":{"vg_name":"vg","lv_name":"lv","snapshot_name":"snap","snapshot_size":"5G","mount_point":"/mnt/snap"}}`
	cases := []struct {
		profiles    map[string]string
		extraStacks map[string]string
		name        string
		globalJSON  string
		singleStack string
		errContains string
	}{
		{
			name:        "unknown field in global config",
			globalJSON:  `{"unknown_key": true}`,
			errContains: "unknown field",
		},
		{
			name:        "removed lock_file field rejected in global config",
			globalJSON:  `{"lock_file": "/run/bro/bro.lock"}`,
			errContains: `unknown field "lock_file"`,
		},
		{
			name:        "removed profiles_dir field rejected in global config",
			globalJSON:  `{"profiles_dir": "/tmp/profiles"}`,
			errContains: `unknown field "profiles_dir"`,
		},
		{
			name:        "removed conf_dir field rejected in global config",
			globalJSON:  `{"conf_dir": "/tmp/conf.d"}`,
			errContains: `unknown field "conf_dir"`,
		},
		{
			name:        "removed db_user field rejected in stack config",
			globalJSON:  baseGlobal,
			singleStack: `{"databases": [{"driver": "postgres", "service": "postgres", "db_user": "app_user"}]}`,
			errContains: `unknown field "db_user"`,
		},
		{
			name:        "removed compose_file field rejected in stack config",
			globalJSON:  baseGlobal,
			singleStack: `{"compose_file": "/etc/docker-compose.yaml"}`,
			errContains: `unknown field "compose_file"`,
		},
		{
			name:        "removed stack_dir field rejected in stack config",
			globalJSON:  baseGlobal,
			singleStack: `{"stack_dir": "/srv/edge-proxy"}`,
			errContains: `unknown field "stack_dir"`,
		},
		{
			name:        "removed lvm block rejected in stack config",
			globalJSON:  baseGlobal,
			singleStack: `{"lvm": {"vg_name": "vg_other", "lv_name": "lv_other", "snapshot_name": "other_snap", "snapshot_size": "5G", "mount_point": "/mnt/other"}}`,
			errContains: `unknown field "lvm"`,
		},
		{
			name:        "removed stack_dir field rejected in profile",
			globalJSON:  baseGlobal,
			profiles:    map[string]string{"base.json": `{"stack_dir": "/srv/edge-proxy"}`},
			singleStack: `{"extends": "base"}`,
			errContains: `unknown field "stack_dir"`,
		},
		{
			name:        "removed lvm block rejected in profile",
			globalJSON:  baseGlobal,
			profiles:    map[string]string{"base.json": `{"lvm": {"snapshot_size": "5G"}}`},
			singleStack: `{"extends": "base"}`,
			errContains: `unknown field "lvm"`,
		},
		{
			name:        "removed rclone_config field rejected in global config",
			globalJSON:  `{"destinations": [{"name": "offsite", "type": "rclone", "remote": "s3crypt:bucket", "rclone_config": "/etc/rclone/rclone.conf"}]}`,
			errContains: `unknown field "rclone_config"`,
		},
		{
			name:        "missing profile",
			globalJSON:  baseGlobal,
			singleStack: `{"extends": "does-not-exist"}`,
			errContains: "not found",
		},
		{
			name:       "cyclic profile inheritance",
			globalJSON: baseGlobal,
			profiles: map[string]string{
				"a.json": `{"extends": "b"}`,
				"b.json": `{"extends": "a"}`,
			},
			singleStack: `{"extends": "a"}`,
			errContains: "cyclic profile inheritance",
		},
		{
			name:       "duplicate stack name across files",
			globalJSON: baseGlobal,
			extraStacks: map[string]string{
				"one.json": `{"name": "shared"}`,
				"two.json": `{"name": "shared"}`,
			},
			errContains: "duplicate stack name",
		},
		{
			name:        "trailing json payload",
			globalJSON:  baseGlobal,
			singleStack: `{"enabled": true}{"extra": true}`,
			errContains: "unexpected trailing data",
		},
		{
			name:        "vars reserved stack key",
			globalJSON:  baseGlobal,
			singleStack: `{"vars": {"stack": "other"}}`,
			errContains: `vars key "stack" is reserved`,
		},
		{
			name:        "vars absolute value rejected",
			globalJSON:  baseGlobal,
			singleStack: `{"vars": {"data_dir": "/etc/evil"}}`,
			errContains: "must be relative",
		},
		{
			name:        "vars parent traversal rejected",
			globalJSON:  baseGlobal,
			singleStack: `{"vars": {"data_dir": "../escape"}}`,
			errContains: "escapes base path",
		},
		{
			name:        "unresolved placeholder rejected",
			globalJSON:  baseGlobal,
			singleStack: `{"files": {"excludes": ["./{missing_dir}/*"]}}`,
			errContains: "unresolved variable placeholder",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := newConfigDir(t)
			cfgPath := filepath.Join(dir, "config.json")
			writeTestFile(t, cfgPath, tc.globalJSON)

			for name, body := range tc.profiles {
				writeTestFile(t, filepath.Join(dir, "profiles", name), body)
			}
			if tc.singleStack != "" {
				writeTestFile(t, filepath.Join(dir, "conf.d", "app.json"), tc.singleStack)
			}
			for name, body := range tc.extraStacks {
				writeTestFile(t, filepath.Join(dir, "conf.d", name), body)
			}
			if tc.singleStack == "" && len(tc.extraStacks) == 0 {
				if err := os.MkdirAll(filepath.Join(dir, "conf.d"), 0o700); err != nil {
					t.Fatalf("mkdir conf.d: %v", err)
				}
			}

			_, err := loadTestBundle(context.Background(), t, dir)
			if err == nil || !strings.Contains(err.Error(), tc.errContains) {
				t.Fatalf("expected error containing %q, got %v", tc.errContains, err)
			}
		})
	}
}

func TestLoadBundleRejectsUntrustedConfigPaths(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		chmodPath string
		linkTo    string
		mode      fs.FileMode
	}{
		{name: "world readable base directory", chmodPath: ".", mode: 0o755},
		{name: "group readable conf.d", chmodPath: "conf.d", mode: 0o750},
		{name: "symlinked profiles directory", linkTo: "real_profiles"},
		{name: "world executable stack config", chmodPath: "conf.d/app.json", mode: 0o644},
		{name: "world readable global config", chmodPath: "config.json", mode: 0o604},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := newConfigDir(t)
			writeTestFile(t, filepath.Join(dir, configFileName), `{}`)
			writeTestFile(t, filepath.Join(dir, confDirName, "app.json"), `{}`)
			wantText := fmt.Sprintf("%04o", tc.mode)
			if tc.linkTo != "" {
				profilesPath := filepath.Join(dir, profilesDirName)
				writeTestFile(t, filepath.Join(dir, tc.linkTo, "base.json"), `{}`)
				prepareConfigSymlink(t, profilesPath, filepath.Join(dir, tc.linkTo))
				wantText = profilesPath
			} else {
				chmodConfigEntry(t, filepath.Join(dir, tc.chmodPath), tc.mode)
			}

			_, err := loadTestBundle(context.Background(), t, dir)
			if err == nil || !strings.Contains(err.Error(), wantText) {
				t.Fatalf("expected error containing %q, got %v", wantText, err)
			}
		})
	}
}

func TestLoadGlobalStandalone(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := loadGlobalFromDir(canceledCtx, "/nonexistent"); err == nil {
		t.Fatal("expected canceled context error from LoadGlobal")
	}

	dir := newConfigDir(t)
	writeTestFile(t, filepath.Join(dir, configFileName), `{
		"max_archive_gb": 300,
		"lvm": {
			"vg_name": "vg_dr",
			"lv_name": "lv_dr",
			"snapshot_name": "snap_dr",
			"snapshot_size": "5G",
			"mount_point": "/mnt/dr"
		}
	}`)

	global, err := loadGlobalFromDir(ctx, dir)
	if err != nil {
		t.Fatalf("expected LoadGlobal to succeed without conf.d, got: %v", err)
	}
	if global.MaxArchiveGB != 300 || global.MinFreeGB != DefaultMinFreeGB {
		t.Fatalf("unexpected global config limits: max_archive_gb=%d min_free_gb=%d", global.MaxArchiveGB, global.MinFreeGB)
	}
}

func TestLoadExampleConfigs(t *testing.T) {
	if defaultConfigDir != "/etc/bro" {
		t.Fatalf("expected defaultConfigDir /etc/bro, got %q", defaultConfigDir)
	}

	exampleDir := filepath.Join("..", "..", "examples", "etc", "bro")
	stagedDir := newConfigDir(t)
	copyConfigTree(t, exampleDir, stagedDir)

	origConfigDir := configDir
	configDir = stagedDir
	t.Cleanup(func() { configDir = origConfigDir })

	ctx := context.Background()
	global, err := LoadGlobal(ctx)
	if err != nil {
		t.Fatalf("expected example global config to load cleanly, got: %v", err)
	}
	bundle, err := LoadBundle(ctx, &global)
	if err != nil {
		t.Fatalf("expected example bundle to load cleanly, got: %v", err)
	}
	if bundle.ReverseProxyStack() == nil {
		t.Fatal("expected example bundle to define a reverse_proxy_stack")
	}
}
