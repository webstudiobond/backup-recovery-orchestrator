package orchestrator

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/archive"
	"github.com/webstudiobond/backup-recovery-orchestrator/internal/cmdexec"
	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
)

func TestSelfBackupAndRestoreRejection(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	stackName := "app-theta"
	bundle := buildTestBundle(t, root, stackName)
	pPath, gPath := writeFakeAccounts(t, root, stackName)
	runner := &fakeOrchRunner{snapMount: bundle.Global.LVM.MountPoint, stackName: stackName}
	orch := newTestOrchestrator(runner, pPath, gPath, nil)

	validated := mustValidateBundle(t, &bundle)
	if err := orch.Backup(ctx, validated, &BackupOptions{
		Stacks: []string{stackName},
		NoSync: true,
		Out:    io.Discard,
	}); err != nil {
		t.Fatalf("targeted stack Backup failed: %v", err)
	}
	selfDir := filepath.Join(bundle.Global.BackupRoot, config.ReservedSelfBackupName)
	if _, statErr := os.Stat(selfDir); !os.IsNotExist(statErr) {
		t.Fatalf("expected targeted stack backup not to create %q, got err=%v", selfDir, statErr)
	}

	var dryBuf bytes.Buffer
	if err := orch.SelfBackup(ctx, validated, &SelfBackupOptions{
		Out:    &dryBuf,
		DryRun: true,
	}); err != nil {
		t.Fatalf("SelfBackup dry-run failed: %v", err)
	}
	dryOut := dryBuf.String()
	assertContainsAll(t, dryOut, []string{config.ReservedSelfBackupName, archive.SelfBackupKind, orch.configDir, "bro.service", "bro.timer", "mnt-cloud.mount", "mnt-cloud.automount"})
	for _, excluded := range []string{"unrelated.service", "bro-link.service"} {
		if strings.Contains(dryOut, excluded) {
			t.Fatalf("expected %q excluded from selfbackup, got:\n%s", excluded, dryOut)
		}
	}

	if err := orch.SelfBackup(ctx, validated, &SelfBackupOptions{Out: io.Discard}); err != nil {
		t.Fatalf("SelfBackup failed: %v", err)
	}

	localSelfTar := filepath.Join(selfDir, config.ReservedSelfBackupName+"_2026-11-16_15-00-00.tar")
	verified, verifyErr := archive.VerifyContainer(ctx, localSelfTar)
	if verifyErr != nil {
		t.Fatalf("VerifyContainer on selfbackup failed: %v", verifyErr)
	}
	if verified.Kind != archive.SelfBackupKind || verified.StackName != config.ReservedSelfBackupName {
		t.Fatalf("unexpected selfbackup manifest metadata: kind=%q stack=%q", verified.Kind, verified.StackName)
	}

	remoteSelfTar := filepath.Join(bundle.Global.Destinations[0].BackupDir, config.ReservedSelfBackupName, filepath.Base(localSelfTar))
	if _, statErr := os.Stat(remoteSelfTar); statErr != nil {
		t.Fatalf("expected synced selfbackup at %q: %v", remoteSelfTar, statErr)
	}

	restoreErr := orch.Restore(ctx, validated, &RestoreOptions{
		ArchivePath: localSelfTar,
		DryRun:      true,
		Out:         io.Discard,
	})
	if restoreErr == nil || !strings.Contains(restoreErr.Error(), "cannot be restored") {
		t.Fatalf("expected selfbackup restore rejection, got %v", restoreErr)
	}
}

func TestDestinationUnitCandidates(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		unit     string
		expected []string
	}{
		{
			name:     "mount unit",
			unit:     "mnt-alpha.mount",
			expected: []string{"mnt-alpha.mount", "mnt-alpha.automount"},
		},
		{
			name:     "automount unit",
			unit:     "mnt-beta.automount",
			expected: []string{"mnt-beta.automount", "mnt-beta.mount"},
		},
		{
			name:     "service unit",
			unit:     "/etc/systemd/system/bro-custom.service",
			expected: []string{"bro-custom.service"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := destinationUnitCandidates(tc.unit)
			if !slices.Equal(got, tc.expected) {
				t.Fatalf("destinationUnitCandidates(%q) = %v, want %v", tc.unit, got, tc.expected)
			}
		})
	}
}

func TestCollectSelfBackupItems(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	pPath, gPath := writeFakeAccounts(t, root, "app-self-items")
	orch := newTestOrchestrator(&fakeOrchRunner{}, pPath, gPath, nil)
	bundle := buildTestBundle(t, root, "app-self-items")

	orch.systemdDir = filepath.Join(root, "file_as_systemd")
	if err := os.WriteFile(orch.systemdDir, []byte("x"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if _, err := orch.collectSelfBackupItems(&bundle); err == nil || !strings.Contains(err.Error(), "read systemd unit directory") {
		t.Fatalf("expected read systemd unit directory error, got %v", err)
	}

	sysDir := filepath.Join(root, "systemd")
	if err := os.MkdirAll(sysDir, 0o700); err != nil {
		t.Fatalf("mkdir systemd: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sysDir, "bro-one.service"), []byte("unit"), 0o600); err != nil {
		t.Fatalf("write bro-one: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sysDir, "other.service"), []byte("unit"), 0o600); err != nil {
		t.Fatalf("write other: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(sysDir, "bro-sub.d"), 0o700); err != nil {
		t.Fatalf("mkdir bro-sub.d: %v", err)
	}

	orch.systemdDir = sysDir
	orch.configDir = ""
	bundle.Global.Destinations = []config.DestinationConfig{
		{SystemdUnit: ""},
		{SystemdUnit: "mnt-target.automount"},
		{SystemdUnit: "mnt-target.mount"},
	}

	items, err := orch.collectSelfBackupItems(&bundle)
	if err != nil {
		t.Fatalf("expected success, got %v", err)
	}
	if len(items) == 0 {
		t.Fatal("expected non-empty items")
	}

	orch.systemdDir = ""
	emptySysItems, errEmpty := orch.collectSelfBackupItems(&bundle)
	if errEmpty != nil {
		t.Fatalf("expected success for empty systemdDir, got %v", errEmpty)
	}
	if len(emptySysItems) == 0 {
		t.Fatal("expected non-empty items for empty systemdDir")
	}
}

func TestBuildSelfBackupContainerErrors(t *testing.T) {
	root := t.TempDir()
	pPath, gPath := writeFakeAccounts(t, root, "app-self-build")
	orch := newTestOrchestrator(&fakeOrchRunner{}, pPath, gPath, nil)
	global := config.GlobalConfig{
		BackupRoot: root,
		ZstdLevel:  3,
	}
	now := time.Now()
	stamp := "2026-11-16_15-00-00"

	fileAsRoot := filepath.Join(root, "file_root")
	if err := os.WriteFile(fileAsRoot, []byte("x"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	badGlobal := global
	badGlobal.BackupRoot = fileAsRoot
	if _, _, err := orch.buildSelfBackupContainer(context.Background(), io.Discard, &badGlobal, nil, now, stamp); err == nil || !strings.Contains(err.Error(), "create local selfbackup directory") {
		t.Fatalf("expected create local directory error, got %v", err)
	}

	origRootMkdir := rootMkdir
	rootMkdir = mockFailingRootMkdir
	if _, _, err := orch.buildSelfBackupContainer(context.Background(), io.Discard, &global, nil, now, stamp); err == nil || !strings.Contains(err.Error(), "create selfbackup staging directory") {
		rootMkdir = origRootMkdir
		t.Fatalf("expected create staging directory error, got %v", err)
	}
	rootMkdir = origRootMkdir

	badItems := []config.HostFileConfig{
		{Path: filepath.Join(root, "nonexistent_file"), Optional: false},
	}
	if _, _, err := orch.buildSelfBackupContainer(context.Background(), io.Discard, &global, badItems, now, stamp); err == nil || !strings.Contains(err.Error(), "archive selfbackup paths") {
		t.Fatalf("expected archive selfbackup paths error, got %v", err)
	}

	brokenSelfSym := filepath.Join(root, "masked_unit.service")
	if symErr := os.Symlink("/dev/null", brokenSelfSym); symErr != nil {
		t.Fatalf("symlink brokenSelfSym: %v", symErr)
	}
	var selfWarnBuf bytes.Buffer
	warnItems := []config.HostFileConfig{{Path: brokenSelfSym, Optional: true}}
	if _, _, err := orch.buildSelfBackupContainer(context.Background(), &selfWarnBuf, &global, warnItems, now, "2026-11-16_15-00-01"); err != nil {
		t.Fatalf("expected broken optional selfbackup symlink to succeed with warn, got %v", err)
	}
	if !strings.Contains(selfWarnBuf.String(), "[backup-warn]") {
		t.Fatalf("expected [backup-warn] in selfbackup output, got %q", selfWarnBuf.String())
	}

	selfDir := filepath.Join(global.BackupRoot, config.ReservedSelfBackupName)
	if err := os.MkdirAll(selfDir, 0o700); err != nil {
		t.Fatalf("mkdir selfDir: %v", err)
	}
	conflictArchive := filepath.Join(selfDir, config.ReservedSelfBackupName+"_"+stamp+".tar")
	if err := os.MkdirAll(conflictArchive, 0o700); err != nil {
		t.Fatalf("mkdir conflictArchive: %v", err)
	}
	if _, _, err := orch.buildSelfBackupContainer(context.Background(), io.Discard, &global, nil, now, stamp); err == nil {
		t.Fatal("expected AssembleContainer error")
	}
}

func TestSelfBackupValidation(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	pPath, gPath := writeFakeAccounts(t, root, "app-self-val")
	orch := newTestOrchestrator(&fakeOrchRunner{}, pPath, gPath, nil)
	bundle := buildTestBundle(t, root, "app-self-val")

	validated := mustValidateBundle(t, &bundle)
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := orch.SelfBackup(canceledCtx, validated, nil); err == nil || !strings.Contains(err.Error(), "context canceled before selfbackup") {
		t.Fatalf("expected canceled context error, got %v", err)
	}

	if err := orch.SelfBackup(ctx, nil, nil); err == nil || !strings.Contains(err.Error(), "configuration bundle must not be nil") {
		t.Fatalf("expected nil bundle error, got %v", err)
	}

	orch.systemdDir = filepath.Join(root, "file_sys")
	if err := os.WriteFile(orch.systemdDir, []byte("x"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if err := orch.SelfBackup(ctx, validated, nil); err == nil || !strings.Contains(err.Error(), "read systemd unit directory") {
		t.Fatalf("expected collect items error, got %v", err)
	}
	orch.systemdDir = ""

	orch.LVM.AvailBytesFn = func(_ string) (uint64, error) {
		return 0, errors.New("simulated space check failure")
	}
	if err := orch.SelfBackup(ctx, validated, nil); err == nil || !strings.Contains(err.Error(), "check free space") {
		t.Fatalf("expected check free space error, got %v", err)
	}
	orch.LVM.AvailBytesFn = nil

	fileAsRoot := filepath.Join(root, "file_as_backup_root")
	if err := os.WriteFile(fileAsRoot, []byte("x"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	badBundle := bundle
	badBundle.Global.BackupRoot = fileAsRoot
	if err := orch.SelfBackup(ctx, mustValidateBundle(t, &badBundle), nil); err == nil || !strings.Contains(err.Error(), "prepare selfbackup work directory") {
		t.Fatalf("expected prepare selfbackup work directory error, got %v", err)
	}

	origRootMkdir := rootMkdir
	rootMkdir = mockFailingRootMkdir
	defer func() { rootMkdir = origRootMkdir }()
	if err := orch.SelfBackup(ctx, validated, nil); err == nil || !strings.Contains(err.Error(), "create selfbackup staging directory") {
		t.Fatalf("expected create selfbackup staging directory error, got %v", err)
	}
}

func TestSelfBackupExecutionAndPrune(t *testing.T) {
	root := t.TempDir()
	pPath, gPath := writeFakeAccounts(t, root, "app-self-exec")
	runner := &fakeOrchRunner{}
	orch := newTestOrchestrator(runner, pPath, gPath, nil)
	bundle := buildTestBundle(t, root, "app-self-exec")

	selfDir := filepath.Join(bundle.Global.BackupRoot, config.ReservedSelfBackupName)
	if err := os.MkdirAll(selfDir, 0o700); err != nil {
		t.Fatalf("mkdir selfDir: %v", err)
	}
	for i := 1; i <= 4; i++ {
		dummy := filepath.Join(selfDir, fmt.Sprintf("%s_2026-11-1%d_10-00-00.tar", config.ReservedSelfBackupName, i))
		if err := os.WriteFile(dummy, []byte("tar"), 0o600); err != nil {
			t.Fatalf("write dummy archive: %v", err)
		}
	}

	validated := mustValidateBundle(t, &bundle)
	orch.Now = nil
	var outBuf bytes.Buffer
	if err := orch.SelfBackup(context.Background(), validated, &SelfBackupOptions{
		Out:    &outBuf,
		NoSync: true,
	}); err != nil {
		t.Fatalf("expected SelfBackup success with pruning, got %v", err)
	}
	if !strings.Contains(outBuf.String(), "[prune]") {
		t.Fatalf("expected prune log in output, got:\n%s", outBuf.String())
	}

	failBundle := bundle
	failBundle.Global.Destinations = []config.DestinationConfig{
		{
			Name:        "cloud-fail",
			Type:        config.DestTypeFUSE,
			MountPoint:  bundle.Global.Destinations[0].MountPoint,
			BackupDir:   filepath.Join(root, "file_as_backup_dir"),
			SystemdUnit: "mnt-fail.mount",
		},
	}
	if err := os.WriteFile(failBundle.Global.Destinations[0].BackupDir, []byte("x"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if err := orch.SelfBackup(context.Background(), mustValidateBundle(t, &failBundle), &SelfBackupOptions{
		Out: io.Discard,
	}); err == nil || !strings.Contains(err.Error(), "create remote backup directory") {
		t.Fatalf("expected destination sync error, got %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancelRunner := &fakeOrchRunner{
		onRun: func(spec *cmdexec.Spec) error {
			if spec.Name == "systemctl" {
				cancel()
			}
			return nil
		},
	}
	cancelStatFn := func(_ string) (int64, error) { return 0, errors.New("simulated stat fail") }
	cancelOrch := newTestOrchestrator(cancelRunner, pPath, gPath, cancelStatFn)
	if err := cancelOrch.SelfBackup(ctx, validated, &SelfBackupOptions{
		Out: io.Discard,
	}); err == nil || !strings.Contains(err.Error(), "prune local selfbackups") {
		t.Fatalf("expected prune local selfbackups error, got %v", err)
	}
}

func TestSelfBackupPrunesStalePartsBeforeFreeSpace(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	pPath, gPath := writeFakeAccounts(t, root, "app-self-part")
	runner := &fakeOrchRunner{}
	orch := newTestOrchestrator(runner, pPath, gPath, nil)
	bundle := buildTestBundle(t, root, "app-self-part")

	selfDir := filepath.Join(bundle.Global.BackupRoot, config.ReservedSelfBackupName)
	if err := os.MkdirAll(selfDir, 0o700); err != nil {
		t.Fatalf("mkdir selfDir: %v", err)
	}
	stalePart := filepath.Join(selfDir, ".bro-selfstale.part")
	if err := os.WriteFile(stalePart, []byte("stale-self"), 0o600); err != nil {
		t.Fatalf("write stale part: %v", err)
	}

	checkedFreeSpace := false
	orch.LVM.AvailBytesFn = func(_ string) (uint64, error) {
		checkedFreeSpace = true
		if _, err := os.Stat(stalePart); !errors.Is(err, os.ErrNotExist) {
			return 0, errors.New("stale self part still present during CheckFreeSpace")
		}
		return 100 << 30, nil
	}

	if err := orch.SelfBackup(context.Background(), mustValidateBundle(t, &bundle), &SelfBackupOptions{
		Out:    io.Discard,
		NoSync: true,
	}); err != nil {
		t.Fatalf("SelfBackup failed: %v", err)
	}
	if !checkedFreeSpace {
		t.Fatal("expected CheckFreeSpace to run")
	}

	readOnlyPerm := os.FileMode(0o500)
	writablePerm := os.FileMode(0o700)
	roRoot := t.TempDir()
	roBundle := buildTestBundle(t, roRoot, "app-self-part")
	roSelfDir := filepath.Join(roBundle.Global.BackupRoot, config.ReservedSelfBackupName)
	if err := os.MkdirAll(roSelfDir, writablePerm); err != nil {
		t.Fatalf("mkdir roSelfDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(roSelfDir, ".bro-selfstuck.part"), []byte("stuck"), 0o600); err != nil {
		t.Fatalf("write stuck part: %v", err)
	}
	if err := os.Chmod(roSelfDir, readOnlyPerm); err != nil {
		t.Fatalf("chmod 0500: %v", err)
	}
	t.Cleanup(func() {
		if cErr := os.Chmod(roSelfDir, writablePerm); cErr != nil {
			t.Errorf("cleanup chmod: %v", cErr)
		}
	})

	roOrch := newTestOrchestrator(runner, pPath, gPath, nil)
	if err := roOrch.SelfBackup(context.Background(), mustValidateBundle(t, &roBundle), &SelfBackupOptions{
		Out:    io.Discard,
		NoSync: true,
	}); err == nil || !strings.Contains(err.Error(), "prune stale selfbackup partial archives") {
		t.Fatalf("expected prune stale selfbackup partial archives error, got %v", err)
	}
}
