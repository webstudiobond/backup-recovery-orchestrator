package main

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/cmdexec"
	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
	"github.com/webstudiobond/backup-recovery-orchestrator/internal/lock"
	"github.com/webstudiobond/backup-recovery-orchestrator/internal/orchestrator"
	"github.com/webstudiobond/backup-recovery-orchestrator/internal/validator"
)

type fakeCLIRunner struct{}

func writeFakeCLITar(w io.Writer) error {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	body := []byte("archive-content")
	if err := tw.WriteHeader(&tar.Header{
		Name:     "etc/bro/config.yaml",
		Typeflag: tar.TypeReg,
		Mode:     0o600,
		Size:     int64(len(body)),
	}); err != nil {
		return err
	}
	if _, err := tw.Write(body); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	_, err := w.Write(buf.Bytes())
	return err
}

func (fakeCLIRunner) Run(_ context.Context, spec *cmdexec.Spec) error {
	if spec.Name == "tar" {
		if spec.Stdout != nil {
			return writeFakeCLITar(spec.Stdout)
		}
		for i := range spec.Args {
			if strings.HasSuffix(spec.Args[i], ".tar") || strings.HasSuffix(spec.Args[i], ".tar.zst") {
				if err := os.WriteFile(spec.Args[i], []byte("archive-content"), 0o600); err != nil {
					return err
				}
			}
		}
	}
	if spec.Name == "zstd" && spec.Stdin != nil && spec.Stdout != nil {
		_, err := io.Copy(spec.Stdout, spec.Stdin)
		return err
	}
	return nil
}

func (fakeCLIRunner) Output(_ context.Context, _ *cmdexec.Spec) ([]byte, error) {
	return nil, nil
}

type failingWriter struct{}

func (failingWriter) Write(_ []byte) (int, error) {
	return 0, errors.New("write failure")
}

type fakeLockHandle struct {
	releaseErr error
}

func (f fakeLockHandle) Release() error {
	return f.releaseErr
}

func mockJSONMarshalIndentFail(_ any, _, _ string) ([]byte, error) {
	return nil, errors.New("marshal failure")
}

var (
	testPasswdPath string
	testGroupPath  string
)

func mockLockAcquireOK(_ context.Context) (lockHandle, error) {
	return fakeLockHandle{}, nil
}

func mockRawLockAcquireOK(_ context.Context) (*lock.FileLock, error) {
	return &lock.FileLock{}, nil
}

func mockNewOrchestrator(runner cmdexec.Runner) commandOrchestrator {
	orch := orchestrator.New(runner)
	if testPasswdPath != "" {
		orch.SysUser.PasswdPath = testPasswdPath
	}
	if testGroupPath != "" {
		orch.SysUser.GroupPath = testGroupPath
	}
	return orch
}

type fakeSelfBackupOrchestrator struct {
	*orchestrator.Orchestrator
	execErr error
}

func (f fakeSelfBackupOrchestrator) SelfBackup(ctx context.Context, bundle *validator.Bundle, opts *orchestrator.SelfBackupOptions) error {
	if opts != nil && opts.DryRun {
		return f.Orchestrator.SelfBackup(ctx, bundle, opts)
	}
	if f.execErr != nil {
		return f.execErr
	}
	if opts != nil && opts.Out != nil {
		writeFormatted(opts.Out, "[backup] stack=bro-self\n")
	}
	return nil
}

type mockSelfBackupOrchFactory struct {
	execErr error
}

func (m mockSelfBackupOrchFactory) build(runner cmdexec.Runner) commandOrchestrator {
	return fakeSelfBackupOrchestrator{
		Orchestrator: orchestrator.New(runner),
		execErr:      m.execErr,
	}
}

func writeAccountFixtures(t *testing.T, root string) (accountPath, groupPath string) {
	t.Helper()

	accountPath = filepath.Join(root, "accounts")
	groupPath = filepath.Join(root, "groups")
	usersLines := "root:x:0:0:root:/root:/bin/bash\napp-user:x:1011:1011::/home/app-user:/usr/sbin/nologin\ngamma-user:x:1013:1013::/home/gamma-user:/usr/sbin/nologin\n"
	groupsLines := "root:x:0:\napp-user:x:1011:\ngamma-user:x:1013:\n"
	if err := os.WriteFile(accountPath, []byte(usersLines), 0o600); err != nil {
		t.Fatalf("write test accounts: %v", err)
	}
	if err := os.WriteFile(groupPath, []byte(groupsLines), 0o600); err != nil {
		t.Fatalf("write test group: %v", err)
	}
	return accountPath, groupPath
}

func mockLoadBundleFail(_ context.Context) (*validator.Bundle, error) {
	return nil, errors.New("simulated bundle load failure")
}

func mockLoadGlobalNotExist(_ context.Context) (config.GlobalConfig, error) {
	return config.GlobalConfig{}, os.ErrNotExist
}

func mockLoadGlobalPermErr(_ context.Context) (config.GlobalConfig, error) {
	return config.GlobalConfig{}, os.ErrPermission
}

type mockBundleLoader struct {
	bundle *validator.Bundle
}

func (m mockBundleLoader) load(_ context.Context) (*validator.Bundle, error) {
	return m.bundle, nil
}

type mockGlobalLoader struct {
	global config.GlobalConfig
}

func (m *mockGlobalLoader) load(_ context.Context) (config.GlobalConfig, error) {
	return m.global, nil
}

func setupCLIFixture(t *testing.T, root string) *validator.Bundle {
	t.Helper()

	validated := buildValidatedCLIBundle(t, root, filepath.Join(root, "backups"))
	origLock := lockAcquire
	origLoadBundle := loadBundle
	origLoadGlobal := loadGlobal
	lockAcquire = mockLockAcquireOK
	loadBundle = (mockBundleLoader{bundle: validated}).load
	loadGlobal = (&mockGlobalLoader{global: validated.Config().Global}).load
	t.Cleanup(func() {
		lockAcquire = origLock
		loadBundle = origLoadBundle
		loadGlobal = origLoadGlobal
	})
	return validated
}

func buildValidatedCLIBundle(t *testing.T, root, backupRoot string) *validator.Bundle {
	t.Helper()

	homeDir := filepath.Join(root, "home")
	rpHome := filepath.Join(homeDir, "rp")
	if err := os.MkdirAll(rpHome, 0o750); err != nil {
		t.Fatalf("mkdir reverse proxy home: %v", err)
	}

	baseLVM := config.LVMConfig{
		VGName:       "ubuntu-vg",
		LVName:       "lv_home",
		SnapshotName: "home_snap",
		SnapshotSize: "35G",
		MountPoint:   filepath.Join(root, "mnt", "snap"),
	}
	baseRetention := config.RetentionConfig{
		LocalCount:  config.DefaultLocalRetention,
		RemoteCount: config.DefaultRemoteRetain,
	}

	appSpecs := []struct {
		name       string
		userName   string
		domainConf string
		uid        uint32
	}{
		{name: "app-alpha", userName: "alpha-acct", domainConf: "status.example.com.conf", uid: 1012},
		{name: "app-beta", userName: "app-user", domainConf: "beta.example.com.conf", uid: 1011},
		{name: "app-gamma", userName: "gamma-user", domainConf: "gamma.example.com.conf", uid: 1013},
		{name: "app-delta", userName: "delta-acct", domainConf: "delta.example.org.conf", uid: 1014},
		{name: "app-epsilon", userName: "epsilon-acct", domainConf: "epsilon.example.net.conf", uid: 1015},
	}

	stacks := make([]config.StackConfig, 0, len(appSpecs)+1)
	stacks = append(stacks, config.StackConfig{
		Name:        "edge-rp",
		Enabled:     false,
		User:        config.UserConfig{Name: "rp-acct", UID: 1001, GID: 1001},
		StackDir:    rpHome,
		ComposeFile: filepath.Join(rpHome, config.DefaultComposeName),
		LVM:         baseLVM,
		ZstdLevel:   config.DefaultZstdLevel,
		MinFreeGB:   config.DefaultMinFreeGB,
		Retention:   baseRetention,
		ReverseProxyProvider: &config.ReverseProxyProviderConfig{
			Type:        "angie",
			ServiceName: "proxy-svc",
			CertsDir:    "data/certs",
			DomainsDir:  "data/conf.d/domains",
			StreamDir:   "data/conf.d/stream",
		},
	})

	for _, spec := range appSpecs {
		stackDir := filepath.Join(homeDir, spec.name)
		if err := os.MkdirAll(stackDir, 0o750); err != nil {
			t.Fatalf("mkdir home: %v", err)
		}
		bDir := filepath.Join(root, "backups", spec.name)
		if err := os.MkdirAll(bDir, 0o750); err != nil {
			t.Fatalf("mkdir backup: %v", err)
		}
		if err := os.WriteFile(filepath.Join(bDir, spec.name+"_2026-11-22_10-00-00.tar"), []byte("tar"), 0o600); err != nil {
			t.Fatalf("write tar: %v", err)
		}
		stacks = append(stacks, config.StackConfig{
			Name:        spec.name,
			Enabled:     true,
			User:        config.UserConfig{Name: spec.userName, UID: spec.uid, GID: spec.uid},
			StackDir:    stackDir,
			ComposeFile: filepath.Join(stackDir, config.DefaultComposeName),
			LVM:         baseLVM,
			ZstdLevel:   config.DefaultZstdLevel,
			MinFreeGB:   config.DefaultMinFreeGB,
			Retention:   baseRetention,
			Files:       config.FilesConfig{Excludes: []string{"*.tmp"}},
			ReverseProxy: config.StackReverseProxyConfig{
				DomainConfs: []string{spec.domainConf},
			},
		})
	}

	raw := config.Bundle{
		Global: config.GlobalConfig{
			BackupRoot:        backupRoot,
			ReverseProxyStack: "edge-rp",
			Timezone:          config.DefaultTimezone,
			ZstdLevel:         config.DefaultZstdLevel,
			MinFreeGB:         config.DefaultMinFreeGB,
			MaxArchiveGB:      config.DefaultMaxArchiveGB,
			MaxUncompressedGB: config.DefaultMaxUncompressedGB,
			Retention:         baseRetention,
			Destinations: []config.DestinationConfig{
				{
					Name:           "remote-drive",
					Type:           config.DestTypeRclone,
					Remote:         "remote:bucket/backups",
					WaitTimeoutSec: config.DefaultWaitTimeoutSec,
				},
			},
			LVM: baseLVM,
		},
		Stacks: stacks,
	}

	validated, err := validator.ValidateBundle(&raw)
	if err != nil {
		t.Fatalf("ValidateBundle fixture failed: %v", err)
	}
	return validated
}
