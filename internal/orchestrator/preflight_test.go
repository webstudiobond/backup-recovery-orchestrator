package orchestrator

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
)

func TestBackupHostAccountDriftWarnings(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	t.Run("matching host account emits no drift warning", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		stackName := "app-drift-ok"
		bundle := buildTestBundle(t, root, stackName)
		pPath, gPath := writeFakeAccounts(t, root, stackName)
		runner := &fakeOrchRunner{snapMount: bundle.Global.LVM.MountPoint, stackName: stackName}
		orch := newTestOrchestrator(runner, pPath, gPath, nil)

		var outBuf bytes.Buffer
		if err := orch.Backup(ctx, mustValidateBundle(t, &bundle), &BackupOptions{NoSync: true, Out: &outBuf}); err != nil {
			t.Fatalf("Backup failed: %v", err)
		}
		if strings.Contains(outBuf.String(), "host_account=") {
			t.Fatalf("expected no host_account warning, got:\n%s", outBuf.String())
		}
	})

	driftCases := []struct {
		name         string
		accountsData string
		groupsData   string
		accountsPath string
		wantSubstrs  []string
		dryRun       bool
	}{
		{
			name:         "missing host account warns and still creates archive",
			accountsData: "proxyuser:x:1001:1001::/home/edge-proxy:/usr/sbin/nologin\n",
			groupsData:   "proxyuser:x:1001:\n",
			wantSubstrs:  []string{"system user", "uid=1010, gid=1010", "bro dac"},
		},
		{
			name:         "mismatched host account warns and still creates archive",
			accountsData: "app-drift-case:x:1999:1010::/home/app-drift-case:/usr/sbin/nologin\n",
			groupsData:   "app-drift-case:x:1010:\n",
			wantSubstrs:  []string{"found uid=1999 gid=1010", "configured uid=1010 gid=1010"},
		},
		{
			name:         "account file read error warns and still creates archive",
			accountsPath: "/nonexistent/accounts",
			wantSubstrs:  []string{"open passwd file"},
		},
		{
			name:         "dry-run mismatch prints warning creates no archive and succeeds",
			accountsData: "app-drift-case:x:1999:1010::/home/app-drift-case:/usr/sbin/nologin\n",
			groupsData:   "app-drift-case:x:1010:\n",
			wantSubstrs:  []string{"Dry-run backup plan", "found uid=1999 gid=1010"},
			dryRun:       true,
		},
	}

	for _, tc := range driftCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			stackName := "app-drift-case"
			bundle := buildTestBundle(t, root, stackName)
			pPath, gPath := writeFakeAccounts(t, root, stackName)
			if tc.accountsPath != "" {
				pPath = tc.accountsPath
			} else {
				if err := os.WriteFile(pPath, []byte(tc.accountsData), 0o600); err != nil {
					t.Fatalf("write accounts: %v", err)
				}
				if err := os.WriteFile(gPath, []byte(tc.groupsData), 0o600); err != nil {
					t.Fatalf("write groups: %v", err)
				}
			}

			runner := &fakeOrchRunner{snapMount: bundle.Global.LVM.MountPoint, stackName: stackName}
			orch := newTestOrchestrator(runner, pPath, gPath, nil)

			var outBuf bytes.Buffer
			if err := orch.Backup(ctx, mustValidateBundle(t, &bundle), &BackupOptions{
				Stacks: []string{stackName},
				NoSync: true,
				DryRun: tc.dryRun,
				Out:    &outBuf,
			}); err != nil {
				t.Fatalf("expected non-fatal backup, got error: %v", err)
			}

			expected := append([]string{"stack=" + stackName + " host_account="}, tc.wantSubstrs...)
			assertContainsAll(t, outBuf.String(), expected)

			archivePath := filepath.Join(bundle.Global.BackupRoot, stackName, stackName+"_2026-11-16_15-00-00.tar")
			_, statErr := os.Stat(archivePath)
			if tc.dryRun {
				if !os.IsNotExist(statErr) {
					t.Fatalf("expected no archive on dry-run, stat err=%v", statErr)
				}
				return
			}
			if statErr != nil {
				t.Fatalf("expected archive created despite drift warning: %v", statErr)
			}
		})
	}
}

func newPreflightProviderStack(t *testing.T, root, name string) *config.StackConfig {
	t.Helper()
	stackDir := filepath.Join(root, name)
	if err := os.MkdirAll(stackDir, 0o750); err != nil {
		t.Fatalf("mkdir %q: %v", stackDir, err)
	}
	compose := filepath.Join(stackDir, "docker-compose.yaml")
	if err := os.WriteFile(compose, []byte("services: {}\n"), 0o600); err != nil {
		t.Fatalf("write %q: %v", compose, err)
	}
	return &config.StackConfig{
		Name:                 name,
		StackDir:             stackDir,
		ComposeFile:          compose,
		User:                 config.UserConfig{Name: "proxyuser", UID: 1001, GID: 1001},
		ReverseProxyProvider: newTestReverseProxyProvider("angie", "d", "s", "c"),
	}
}

func TestVerifyReverseProxyHostPrereqs(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	t.Run("skipped when selection empty or deploy step filtered out", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		pPath, gPath := writeFakeAccounts(t, root, "app-skip")
		orch := newTestOrchestrator(&fakeOrchRunner{}, pPath, gPath, nil)

		if err := orch.verifyReverseProxyHostPrereqs(ctx, []config.RestoreStep{{Action: config.RestoreActionDeployReverseProxy}}, reverseProxySelection{}, nil); err != nil {
			t.Fatalf("expected nil when selection empty, got %v", err)
		}
		if err := orch.verifyReverseProxyHostPrereqs(ctx, []config.RestoreStep{{Action: config.RestoreActionComposeUp}}, reverseProxySelection{Domains: []string{"a.example.com.conf"}}, nil); err != nil {
			t.Fatalf("expected nil when deploy_reverse_proxy filtered out, got %v", err)
		}
	})

	cases := []struct {
		setup    func(t *testing.T, root string) *config.StackConfig
		name     string
		wantErrs []string
	}{
		{
			name:     "defensive nil reverseProxyStack returns error",
			setup:    func(_ *testing.T, _ string) *config.StackConfig { return nil },
			wantErrs: []string{"reverse-proxy preflight failed"},
		},
		{
			name: "defensive nil ReverseProxyProvider returns error",
			setup: func(t *testing.T, root string) *config.StackConfig {
				st := newPreflightProviderStack(t, root, "edge-nil-prov")
				st.ReverseProxyProvider = nil
				return st
			},
			wantErrs: []string{"reverse_proxy_stack provider is required"},
		},
		{
			name: "missing StackDir returns error",
			setup: func(t *testing.T, root string) *config.StackConfig {
				st := newPreflightProviderStack(t, root, "edge-missing-dir")
				st.StackDir = filepath.Join(root, "does-not-exist")
				return st
			},
			wantErrs: []string{"edge-missing-dir", "stack_dir"},
		},
		{
			name: "StackDir is regular file returns error",
			setup: func(t *testing.T, root string) *config.StackConfig {
				st := newPreflightProviderStack(t, root, "edge-file-dir")
				notDir := filepath.Join(root, "not-a-dir")
				if err := os.WriteFile(notDir, []byte("file"), 0o600); err != nil {
					t.Fatalf("write file: %v", err)
				}
				st.StackDir = notDir
				return st
			},
			wantErrs: []string{"edge-file-dir", "is not a directory"},
		},
		{
			name: "empty ComposeFile returns error",
			setup: func(t *testing.T, root string) *config.StackConfig {
				st := newPreflightProviderStack(t, root, "edge-empty-compose")
				st.ComposeFile = "  \t  "
				return st
			},
			wantErrs: []string{"edge-empty-compose", "compose_file is required"},
		},
		{
			name: "missing ComposeFile returns error",
			setup: func(t *testing.T, root string) *config.StackConfig {
				st := newPreflightProviderStack(t, root, "edge-missing-compose")
				st.ComposeFile = filepath.Join(st.StackDir, "missing.yaml")
				return st
			},
			wantErrs: []string{"edge-missing-compose", "compose_file"},
		},
		{
			name: "ComposeFile is directory returns error",
			setup: func(t *testing.T, root string) *config.StackConfig {
				st := newPreflightProviderStack(t, root, "edge-dir-compose")
				dirCompose := filepath.Join(st.StackDir, "compose-dir")
				if err := os.MkdirAll(dirCompose, 0o750); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
				st.ComposeFile = dirCompose
				return st
			},
			wantErrs: []string{"edge-dir-compose", "is not a regular file"},
		},
		{
			name: "missing host account returns error",
			setup: func(t *testing.T, root string) *config.StackConfig {
				st := newPreflightProviderStack(t, root, "edge-missing-acct")
				st.User = config.UserConfig{Name: "absentproxy", UID: 1088, GID: 1088}
				return st
			},
			wantErrs: []string{"edge-missing-acct", "uid=1088, gid=1088"},
		},
		{
			name: "mismatched host account returns error",
			setup: func(t *testing.T, root string) *config.StackConfig {
				st := newPreflightProviderStack(t, root, "edge-mismatch-acct")
				st.User.UID = 1088
				return st
			},
			wantErrs: []string{"edge-mismatch-acct", "configured uid=1088 gid=1001"},
		},
		{
			name: "matching provider prerequisites succeed",
			setup: func(t *testing.T, root string) *config.StackConfig {
				return newPreflightProviderStack(t, root, "edge-valid")
			},
		},
	}

	steps := []config.RestoreStep{{Action: config.RestoreActionDeployReverseProxy}}
	sel := reverseProxySelection{Domains: []string{"site.example.com.conf"}}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			pPath, gPath := writeFakeAccounts(t, root, "app-preflight")
			orch := newTestOrchestrator(&fakeOrchRunner{}, pPath, gPath, nil)
			providerStack := tc.setup(t, root)

			err := orch.verifyReverseProxyHostPrereqs(ctx, steps, sel, providerStack)
			if len(tc.wantErrs) == 0 {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %v, got nil", tc.wantErrs)
			}
			assertContainsAll(t, err.Error(), tc.wantErrs)
		})
	}
}

func TestRestoreDryRunFailsOnReverseProxyPreflight(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	stackName := "app-rp-dryrun"
	bundle := buildTestBundle(t, root, stackName)
	pPath, gPath := writeFakeAccounts(t, root, stackName)

	runner := &fakeOrchRunner{snapMount: bundle.Global.LVM.MountPoint, stackName: stackName}
	orch := newTestOrchestrator(runner, pPath, gPath, nil)

	if err := orch.Backup(ctx, mustValidateBundle(t, &bundle), &BackupOptions{NoSync: true, Stacks: []string{stackName}, Out: io.Discard}); err != nil {
		t.Fatalf("Backup failed: %v", err)
	}
	archivePath := filepath.Join(bundle.Global.BackupRoot, stackName, stackName+"_2026-11-16_15-00-00.tar")

	if err := os.WriteFile(pPath, []byte(stackName+":x:1010:1010::/home/"+stackName+":/usr/sbin/nologin\n"), 0o600); err != nil {
		t.Fatalf("rewrite accounts without proxyuser: %v", err)
	}

	err := orch.Restore(ctx, mustValidateBundle(t, &bundle), &RestoreOptions{
		ArchivePath:      archivePath,
		ReverseProxyMode: RestoreModeAll,
		DryRun:           true,
	})
	if err == nil {
		t.Fatal("expected dry-run restore to fail when reverse-proxy provider host account is missing")
	}
	assertContainsAll(t, err.Error(), []string{bundle.Global.ReverseProxyStack, "host account check failed"})
}
