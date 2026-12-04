package main

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/archive"
	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
)

type commandTestCase struct {
	setup   func()
	name    string
	wantOut string
	wantErr string
	args    []string
	allFlag bool
	dryRun  bool
}

func runSubcommandSuite(ctx context.Context, t *testing.T, subcmd string, cases []commandTestCase) {
	t.Helper()

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			origLoadBundle := loadBundle
			origOrch := newOrchestrator
			t.Cleanup(func() {
				loadBundle = origLoadBundle
				newOrchestrator = origOrch
			})
			if tc.setup != nil {
				tc.setup()
			}

			args := []string{subcmd}
			if tc.allFlag {
				args = append(args, "--all")
			}
			args = append(args, tc.args...)
			if tc.dryRun {
				args = append(args, "--dry-run")
			}

			var outBuf, errBuf bytes.Buffer
			err := run(ctx, args, &outBuf, &errBuf, fakeCLIRunner{})

			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v (stderr=%s)", err, errBuf.String())
			}
			if tc.wantOut != "" && !strings.Contains(outBuf.String(), tc.wantOut) {
				t.Fatalf("expected stdout containing %q, got %q", tc.wantOut, outBuf.String())
			}
		})
	}
}

func runConfigSuite(ctx context.Context, t *testing.T, action string, cases []commandTestCase) {
	t.Helper()

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			origLoadBundle := loadBundle
			origOrch := newOrchestrator
			t.Cleanup(func() {
				loadBundle = origLoadBundle
				newOrchestrator = origOrch
			})
			if tc.setup != nil {
				tc.setup()
			}

			args := []string{"config"}
			if action != "" {
				args = append(args, action)
			}
			args = append(args, tc.args...)

			var outBuf, errBuf bytes.Buffer
			err := run(ctx, args, &outBuf, &errBuf, fakeCLIRunner{})

			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v (stderr=%s)", err, errBuf.String())
			}
			if tc.wantOut != "" && !strings.Contains(outBuf.String(), tc.wantOut) {
				t.Fatalf("expected stdout containing %q, got %q", tc.wantOut, outBuf.String())
			}
		})
	}
}

func TestGeneralCLICommands(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	cases := []struct {
		name    string
		wantOut string
		wantErr string
		args    []string
	}{
		{
			name:    "help output",
			args:    []string{"help"},
			wantOut: "Usage: bro",
		},
		{
			name:    "help short flag",
			args:    []string{"-h"},
			wantOut: "Subcommands:",
		},
		{
			name:    "help long flag",
			args:    []string{"--help"},
			wantOut: "backup      [--all | STACK...]",
		},
		{
			name:    "version subcommand",
			args:    []string{"version"},
			wantOut: "bro version " + AppVersion,
		},
		{
			name:    "version flag",
			args:    []string{"--version"},
			wantOut: "bro version " + AppVersion,
		},
		{
			name:    "short version flag",
			args:    []string{"-v"},
			wantOut: "bro version " + AppVersion,
		},
		{
			name:    "missing subcommand fails",
			wantErr: "subcommand is required",
		},
		{
			name:    "unknown subcommand fails",
			args:    []string{"bogus"},
			wantErr: "unknown subcommand",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var outBuf, errBuf bytes.Buffer
			err := run(ctx, tc.args, &outBuf, &errBuf, fakeCLIRunner{})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !strings.Contains(outBuf.String(), tc.wantOut) {
				t.Fatalf("expected stdout containing %q, got %q", tc.wantOut, outBuf.String())
			}
		})
	}
}

func TestBackupCommand(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	setupCLIFixture(t, root)

	runSubcommandSuite(ctx, t, "backup", []commandTestCase{
		{
			name:    "backup dry-run with all",
			allFlag: true,
			dryRun:  true,
			wantOut: "stack=app-alpha",
		},
		{
			name:    "backup missing all or stack name",
			wantErr: "specify --all",
		},
		{
			name:    "backup rejects unknown flag",
			args:    []string{"--config", "/etc/bro/config.json", "--all"},
			wantErr: "parse backup flags",
		},
		{
			name:    "backup rejects all with explicit stack name",
			args:    []string{"extra-stack"},
			allFlag: true,
			wantErr: "cannot combine --all",
		},
		{
			name:    "backup load configuration failure",
			setup:   func() { loadBundle = mockLoadBundleFail },
			args:    []string{"extra-stack"},
			wantErr: "simulated bundle load failure",
		},
		{
			name:    "backup unknown stack dry-run failure",
			args:    []string{"missing-stack"},
			dryRun:  true,
			wantErr: "execute backup",
		},
		{
			name:    "backup unknown stack non-dry-run locking execution",
			args:    []string{"absent-stack"},
			wantErr: "absent-stack",
		},
	})
}

func TestSelfBackupCommand(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	setupCLIFixture(t, root)

	origOrch := newOrchestrator
	newOrchestrator = (mockSelfBackupOrchFactory{}).build
	t.Cleanup(func() { newOrchestrator = origOrch })

	runSubcommandSuite(ctx, t, "selfbackup", []commandTestCase{
		{
			name:    "selfbackup dry-run",
			dryRun:  true,
			wantOut: "kind=self_backup",
		},
		{
			name:    "selfbackup rejects positional args",
			args:    []string{"extra"},
			wantErr: "does not accept positional arguments",
		},
		{
			name:    "selfbackup rejects unknown flag",
			args:    []string{"--bad-self-flag"},
			wantErr: "parse selfbackup flags",
		},
		{
			name:    "selfbackup load configuration failure",
			setup:   func() { loadBundle = mockLoadBundleFail },
			wantErr: "load configuration",
		},
		{
			name:    "selfbackup execution success",
			args:    []string{"--no-sync"},
			wantOut: "stack=bro-self",
		},
		{
			name:    "selfbackup execution failure",
			setup:   func() { newOrchestrator = (mockSelfBackupOrchFactory{execErr: errors.New("disk full")}).build },
			args:    []string{"--no-sync"},
			wantErr: "execute selfbackup",
		},
	})
}

func TestSyncCommand(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	setupCLIFixture(t, root)

	runSubcommandSuite(ctx, t, "sync", []commandTestCase{
		{
			name:    "sync missing all or stack name",
			wantErr: "specify --all",
		},
		{
			name:    "sync rejects unknown flag",
			args:    []string{"--bad-sync-flag"},
			wantErr: "parse sync flags",
		},
		{
			name:    "sync rejects all with explicit stack name",
			args:    []string{"sync-alpha"},
			allFlag: true,
			wantErr: "cannot combine --all",
		},
		{
			name:    "sync load configuration failure",
			setup:   func() { loadBundle = mockLoadBundleFail },
			args:    []string{"sync-beta"},
			wantErr: "bundle load failure",
		},
		{
			name:    "sync execution success",
			allFlag: true,
		},
		{
			name:    "sync missing destination failure",
			args:    []string{"--destination", "missing-remote", "sync-delta"},
			wantErr: "execute sync",
		},
	})
}

func TestRestoreCommand(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	setupCLIFixture(t, root)
	pPath, gPath := writeAccountFixtures(t, root)

	testPasswdPath = pPath
	testGroupPath = gPath
	orig := newOrchestrator
	newOrchestrator = mockNewOrchestrator
	t.Cleanup(func() {
		newOrchestrator = orig
		testPasswdPath = ""
		testGroupPath = ""
	})

	tarPath := createTestArchive(ctx, t, root, "app-beta", "")

	runSubcommandSuite(ctx, t, "restore", []commandTestCase{
		{
			name:    "restore missing archive argument",
			wantErr: "requires exactly one <archive.tar>",
		},
		{
			name:    "restore rejects unknown flag",
			args:    []string{"--bad-restore-flag"},
			wantErr: "parse restore flags",
		},
		{
			name:    "restore load configuration failure",
			setup:   func() { loadBundle = mockLoadBundleFail },
			args:    []string{"-f", tarPath},
			wantErr: "load configuration",
		},
		{
			name:    "restore dry-run success",
			args:    []string{"-f", tarPath},
			dryRun:  true,
			wantOut: "Dry-run restore plan",
		},
		{
			name:    "restore bogus reverse-proxy mode non-dry-run",
			args:    []string{"-f", tarPath, "--reverse-proxy=bogus"},
			wantErr: "unsupported reverse-proxy restore mode",
		},
		{
			name:    "restore rejects unknown reverse-proxy stream",
			args:    []string{"-f", tarPath, "--reverse-proxy-streams=missing.inc"},
			dryRun:  true,
			wantErr: "is not present in archive manifest",
		},
	})
}

func TestDACCommand(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	setupCLIFixture(t, root)
	pPath, gPath := writeAccountFixtures(t, root)

	testPasswdPath = pPath
	testGroupPath = gPath
	orig := newOrchestrator
	newOrchestrator = mockNewOrchestrator
	t.Cleanup(func() {
		newOrchestrator = orig
		testPasswdPath = ""
		testGroupPath = ""
	})

	runSubcommandSuite(ctx, t, "dac", []commandTestCase{
		{
			name:    "dac missing stack argument",
			wantErr: "dac requires exactly one <stack> argument",
		},
		{
			name:    "dac rejects multiple stack arguments",
			args:    []string{"stack-one", "stack-two"},
			wantErr: "dac requires exactly one <stack> argument",
		},
		{
			name:    "dac rejects unknown flag",
			args:    []string{"--bad-dac-flag"},
			wantErr: "parse dac flags",
		},
		{
			name:    "dac load configuration failure",
			setup:   func() { loadBundle = mockLoadBundleFail },
			args:    []string{"dac-dummy"},
			wantErr: "bundle load failure",
		},
		{
			name:    "dac unknown stack in config",
			args:    []string{"nonexistent"},
			dryRun:  true,
			wantErr: "not found in configuration",
		},
		{
			name:    "dac host user check failure",
			args:    []string{"app-alpha"},
			wantErr: "user check failed",
		},
		{
			name:    "dac dry-run success",
			args:    []string{"app-gamma"},
			dryRun:  true,
			wantOut: "Dry-run DAC plan",
		},
	})
}

func TestVerifyCommand(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	validated := setupCLIFixture(t, root)
	origLoadGlobal := loadGlobal
	loadGlobal = mockLoadGlobalNotExist
	t.Cleanup(func() { loadGlobal = origLoadGlobal })

	tarPath := createTestArchive(ctx, t, root, "verify-app", "")
	selfTarPath := createTestArchive(ctx, t, root, "self_backup", archive.SelfBackupKind)
	poisonedTar := createPoisonedInnerArchive(ctx, t, root)

	cases := []commandTestCase{
		{
			name:    "verify missing archive",
			wantErr: "(or -f <archive.tar>)",
		},
		{
			name:    "verify rejects unknown flag",
			args:    []string{"--bad-verify-flag"},
			wantErr: "parse verify flags",
		},
		{
			name:    "verify rejects removed config flag",
			args:    []string{"--config", "/etc/bro/config.json", tarPath},
			wantErr: "parse verify flags",
		},
		{
			name:    "verify nonexistent archive",
			args:    []string{"/no-archive.tar"},
			wantErr: "verify container",
		},
		{
			name:    "verify poisoned inner archive rejected",
			args:    []string{poisonedTar},
			wantErr: "verify container",
		},
		{
			name:    "verify valid archive positional",
			args:    []string{tarPath},
			wantOut: "verified archive",
		},
		{
			name:    "verify valid archive flag",
			args:    []string{"-f", tarPath},
			wantOut: "reverse_proxy_streams=[]",
		},
		{
			name:    "verify self backup container",
			args:    []string{selfTarPath},
			wantOut: "kind=self_backup",
		},
	}

	runSubcommandSuite(ctx, t, "verify", cases)

	standaloneGlobal := validated.Config().Global
	standaloneGlobal.MaxArchiveGB = 250

	defaultCases := []struct {
		loader  func(context.Context) (config.GlobalConfig, error)
		wantErr string
		args    []string
	}{
		{
			loader: (&mockGlobalLoader{global: validated.Config().Global}).load,
			args:   []string{tarPath},
		},
		{
			loader: (&mockGlobalLoader{global: standaloneGlobal}).load,
			args:   []string{tarPath},
		},
		{
			loader: mockLoadGlobalNotExist,
			args:   []string{tarPath},
		},
		{
			loader:  mockLoadGlobalPermErr,
			args:    []string{tarPath},
			wantErr: "permission denied",
		},
	}
	for _, tc := range defaultCases {
		loadGlobal = tc.loader
		var outBuf, errBuf strings.Builder
		err := run(ctx, append([]string{"verify"}, tc.args...), &outBuf, &errBuf, fakeCLIRunner{})
		if tc.wantErr == "" && err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
			t.Fatalf("expected error containing %q, got: %v", tc.wantErr, err)
		}
	}
}

func TestConfigCommand(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	setupCLIFixture(t, root)

	runConfigSuite(ctx, t, "", []commandTestCase{
		{
			name:    "config missing subcommand",
			wantErr: "config subcommand requires 'validate' or 'show'",
		},
		{
			name:    "config unknown subcommand",
			args:    []string{"bogus"},
			wantErr: "unknown config subcommand",
		},
	})

	runConfigSuite(ctx, t, "validate", []commandTestCase{
		{
			name:    "config validate success",
			wantOut: "configuration valid:",
		},
		{
			name:    "config validate rejects unknown flag",
			args:    []string{"--bad-validate-flag"},
			wantErr: "parse config validate flags",
		},
		{
			name:    "config validate rejects positional arguments",
			args:    []string{"extra"},
			wantErr: "does not accept positional arguments",
		},
		{
			name:    "config validate failure",
			setup:   func() { loadBundle = mockLoadBundleFail },
			wantErr: "config validation failed",
		},
	})

	runConfigSuite(ctx, t, "show", []commandTestCase{
		{
			name:    "config show success",
			args:    []string{"app-delta"},
			wantOut: `"name": "app-delta"`,
		},
		{
			name:    "config show rejects unknown flag",
			args:    []string{"--bad-show-flag"},
			wantErr: "parse config show flags",
		},
		{
			name:    "config show requires stack argument",
			wantErr: "config show requires exactly one <stack> argument",
		},
		{
			name:    "config show load failure",
			setup:   func() { loadBundle = mockLoadBundleFail },
			args:    []string{"cfg-dummy"},
			wantErr: "simulated bundle",
		},
		{
			name:    "config show unknown stack",
			args:    []string{"unknown-stack"},
			wantErr: "stack \"unknown-stack\" not found",
		},
	})
}

func TestConfigShowMarshalError(t *testing.T) {
	orig := jsonMarshalIndent
	jsonMarshalIndent = mockJSONMarshalIndentFail
	t.Cleanup(func() { jsonMarshalIndent = orig })

	root := t.TempDir()
	setupCLIFixture(t, root)
	var outBuf, errBuf bytes.Buffer
	err := run(context.Background(), []string{"config", "show", "app-epsilon"}, &outBuf, &errBuf, fakeCLIRunner{})
	if err == nil || !strings.Contains(err.Error(), "marshal resolved config") {
		t.Fatalf("expected marshal error, got %v", err)
	}
}

func createTestArchive(ctx context.Context, t *testing.T, root, stackName, kind string) string {
	t.Helper()

	return writeCustomTestContainer(ctx, t, root, stackName, kind, makeMinimalTarPayload(t, &tar.Header{
		Name:     "app.txt",
		Mode:     0o640,
		Typeflag: tar.TypeReg,
		Size:     5,
	}, []byte("files")))
}

func createPoisonedInnerArchive(ctx context.Context, t *testing.T, root string) string {
	t.Helper()

	return writeCustomTestContainer(ctx, t, root, "app-poison", "", makeMinimalTarPayload(t, &tar.Header{
		Name:     "escape_sym",
		Typeflag: tar.TypeSymlink,
		Linkname: "/etc/passwd",
	}, nil))
}

func writeCustomTestContainer(ctx context.Context, t *testing.T, root, stackName, kind string, filesPayload []byte) string {
	t.Helper()

	stageDir := filepath.Join(root, "stage-"+stackName)
	if err := os.MkdirAll(stageDir, 0o700); err != nil {
		t.Fatalf("mkdir stage: %v", err)
	}
	filesName := archive.StackFilesArchiveName(stackName, "2026-11-16_10-00-00")
	if err := os.WriteFile(filepath.Join(stageDir, filesName), filesPayload, 0o600); err != nil {
		t.Fatalf("write staged files: %v", err)
	}
	tarPath := filepath.Join(root, stackName+".tar")
	archEngine := &archive.Engine{Now: func() time.Time { return time.Date(2026, 11, 16, 10, 0, 0, 0, time.UTC) }}
	if err := archEngine.AssembleContainer(ctx, &archive.Manifest{
		SchemaVersion: archive.ManifestSchemaVersion,
		Kind:          kind,
		StackName:     stackName,
		FilesArchive:  filesName,
		User:          config.UserConfig{Name: "app-user", UID: 1011, GID: 1011},
	}, stageDir, tarPath); err != nil {
		t.Fatalf("AssembleContainer error: %v", err)
	}
	return tarPath
}

func makeMinimalTarPayload(t *testing.T, hdr *tar.Header, body []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatalf("write tar header: %v", err)
	}
	if len(body) > 0 {
		if _, err := tw.Write(body); err != nil {
			t.Fatalf("write tar body: %v", err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar writer: %v", err)
	}
	return buf.Bytes()
}
