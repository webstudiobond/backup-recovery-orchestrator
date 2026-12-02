package orchestrator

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

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/archive"
	"github.com/webstudiobond/backup-recovery-orchestrator/internal/cmdexec"
	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
	"github.com/webstudiobond/backup-recovery-orchestrator/internal/validator"
)

func TestRestoreValidationAndErrors(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	stackName := "app-restore-val"
	bundle := buildTestBundle(t, root, stackName)
	validated := mustValidateBundle(t, &bundle)

	noProxyRaw := bundle
	noProxyRaw.Global.ReverseProxyStack = ""
	noProxyStack := bundle.Stacks[0]
	noProxyStack.ReverseProxy = config.StackReverseProxyConfig{}
	noProxyRaw.Stacks = []config.StackConfig{noProxyStack}
	validatedNoProxy := mustValidateBundle(t, &noProxyRaw)

	missingStackRaw := bundle
	missingStackRaw.Global.ReverseProxyStack = ""
	missingStackRaw.Stacks = nil
	validatedMissingStack := mustValidateBundle(t, &missingStackRaw)

	pPath, gPath := writeFakeAccounts(t, root, stackName)
	runner := &fakeOrchRunner{snapMount: bundle.Global.LVM.MountPoint, stackName: stackName}
	orch := newTestOrchestrator(runner, pPath, gPath, nil)

	if err := orch.Backup(ctx, validated, &BackupOptions{NoSync: true, Out: io.Discard}); err != nil {
		t.Fatalf("Backup failed: %v", err)
	}
	archivePath := filepath.Join(bundle.Global.BackupRoot, stackName, stackName+"_2026-11-16_15-00-00.tar")

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	cases := []struct {
		ctx     context.Context
		bundle  *validator.Bundle
		opts    *RestoreOptions
		name    string
		wantErr string
	}{
		{
			ctx:     canceledCtx,
			bundle:  validated,
			opts:    &RestoreOptions{ArchivePath: archivePath},
			name:    "canceled context",
			wantErr: "context canceled before restore",
		},
		{
			ctx:     ctx,
			bundle:  nil,
			opts:    &RestoreOptions{ArchivePath: archivePath},
			name:    "nil bundle config",
			wantErr: "configuration bundle must not be nil",
		},
		{
			ctx:     ctx,
			bundle:  validated,
			opts:    nil,
			name:    "nil options",
			wantErr: "archive path is required for restore",
		},
		{
			ctx:     ctx,
			bundle:  validated,
			opts:    &RestoreOptions{ArchivePath: "   "},
			name:    "empty archive path",
			wantErr: "archive path is required for restore",
		},
		{
			ctx:     ctx,
			bundle:  validated,
			opts:    &RestoreOptions{ArchivePath: filepath.Join(root, "missing.tar")},
			name:    "archive verification error",
			wantErr: "verify archive",
		},
		{
			ctx:     ctx,
			bundle:  validatedMissingStack,
			opts:    &RestoreOptions{ArchivePath: archivePath},
			name:    "unconfigured stack rejected",
			wantErr: "is not configured in conf_dir",
		},
		{
			ctx:     ctx,
			bundle:  validated,
			opts:    &RestoreOptions{ArchivePath: archivePath, ReverseProxyMode: "invalid-proxy-mode"},
			name:    "reverse-proxy selection error",
			wantErr: "unsupported reverse-proxy restore mode",
		},
		{
			ctx:     ctx,
			bundle:  validated,
			opts:    &RestoreOptions{ArchivePath: archivePath, HostFilesMode: "invalid-host-mode"},
			name:    "host files selection error",
			wantErr: "unsupported host-files mode",
		},
		{
			ctx:     ctx,
			bundle:  validated,
			opts:    &RestoreOptions{ArchivePath: archivePath, OnlySteps: []string{"unknown_step"}},
			name:    "no steps remaining after filtering",
			wantErr: "no restore steps selected after filtering",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := orch.Restore(tc.ctx, tc.bundle, tc.opts)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}

	if err := orch.Restore(ctx, validatedNoProxy, &RestoreOptions{
		ArchivePath:      archivePath,
		ReverseProxyMode: RestoreModeAll,
		DryRun:           true,
		Out:              io.Discard,
	}); err != nil {
		t.Fatalf("expected restore dry-run without reverse_proxy_stack to succeed when stack configures no reverse_proxy assets, got %v", err)
	}

	if _, prereqErr := buildRestorePlan(
		&config.StackConfig{
			ReverseProxy: config.StackReverseProxyConfig{DomainConfs: []string{"plan-prereq.example.com.conf"}},
		},
		&archive.Manifest{
			ReverseProxy: config.StackReverseProxyConfig{DomainConfs: []string{"plan-prereq.example.com.conf"}},
		},
		nil,
		&RestoreOptions{ReverseProxyMode: RestoreModeAll},
	); prereqErr == nil || !strings.Contains(prereqErr.Error(), "global reverse_proxy_stack provider is required") {
		t.Fatalf("expected reverse_proxy_stack provider prerequisite error, got %v", prereqErr)
	}
}

func TestRestoreUserAndMkdirTempErrors(t *testing.T) {
	root := t.TempDir()
	stackName := "app-restore-env"
	bundle := buildTestBundle(t, root, stackName)
	validated := mustValidateBundle(t, &bundle)
	pPath, gPath := writeFakeAccounts(t, root, stackName)
	runner := &fakeOrchRunner{snapMount: bundle.Global.LVM.MountPoint, stackName: stackName}
	orch := newTestOrchestrator(runner, pPath, gPath, nil)

	if err := orch.Backup(context.Background(), validated, &BackupOptions{NoSync: true, Out: io.Discard}); err != nil {
		t.Fatalf("Backup failed: %v", err)
	}
	archivePath := filepath.Join(bundle.Global.BackupRoot, stackName, stackName+"_2026-11-16_15-00-00.tar")

	origRootMkdir := rootMkdir
	rootMkdir = mockFailingRootMkdir
	err := orch.Restore(context.Background(), validated, &RestoreOptions{
		ArchivePath: archivePath,
	})
	rootMkdir = origRootMkdir
	if err == nil || !strings.Contains(err.Error(), "create restore unpack directory") {
		t.Fatalf("expected create restore unpack directory error, got %v", err)
	}

	failOrch := newTestOrchestrator(&fakeOrchRunner{failMatch: "useradd"}, pPath, gPath, nil)
	failOrch.SysUser.PasswdPath = filepath.Join(root, "nonexistent-passwd")
	errUser := failOrch.Restore(context.Background(), validated, &RestoreOptions{
		ArchivePath: archivePath,
		DryRun:      true,
	})
	if errUser == nil || !strings.Contains(errUser.Error(), "system user validation failed") {
		t.Fatalf("expected system user validation failed error, got %v", errUser)
	}
}

func TestRestoreDryRunAndSuccess(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	stackName := "app-restore-run"
	bundle := buildTestBundle(t, root, stackName)
	validated := mustValidateBundle(t, &bundle)
	pPath, gPath := writeFakeAccounts(t, root, stackName)
	runner := &fakeOrchRunner{
		snapMount: bundle.Global.LVM.MountPoint,
		stackName: stackName,
		psOutput:  []byte(`{"Service":"pg","State":"running","Health":"healthy"}`),
	}
	orch := newTestOrchestrator(runner, pPath, gPath, nil)

	if err := orch.Backup(ctx, validated, &BackupOptions{NoSync: true, Out: io.Discard}); err != nil {
		t.Fatalf("Backup failed: %v", err)
	}
	archivePath := filepath.Join(bundle.Global.BackupRoot, stackName, stackName+"_2026-11-16_15-00-00.tar")

	var dryBuf bytes.Buffer
	dryErr := orch.Restore(ctx, validated, &RestoreOptions{
		ArchivePath: archivePath,
		DryRun:      true,
		Out:         &dryBuf,
	})
	if dryErr != nil {
		t.Fatalf("expected dry-run restore success, got %v", dryErr)
	}
	if !strings.Contains(dryBuf.String(), "Dry-run restore plan for stack") {
		t.Fatalf("expected dry-run output, got:\n%s", dryBuf.String())
	}

	var runBuf bytes.Buffer
	runErr := orch.Restore(ctx, validated, &RestoreOptions{
		ArchivePath:      archivePath,
		ReverseProxyMode: RestoreModeAll,
		Out:              &runBuf,
	})
	if runErr != nil {
		t.Fatalf("expected restore success, got %v", runErr)
	}
}

func TestRestoreOwnerRemapAndConfigAuthority(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	stackName := "app-remap"
	bundle := buildTestBundle(t, root, stackName)
	bundle.Stacks[0].Databases = nil
	bundle.Stacks[0].HostFiles = nil
	bundle.Stacks[0].DAC = []config.DACRule{
		{Path: "data.txt", Owner: "stack:stack", FileMode: "0600"},
	}
	bundle.Stacks[0].RestoreSteps = []config.RestoreStep{
		{Action: config.RestoreActionExtractFiles},
		{Action: config.RestoreActionApplyDAC},
	}

	oldUser := config.UserConfig{Name: stackName, UID: 1001, GID: 1001}
	filesBytes := encodeSingleTarBytes(t, &tar.Header{
		Name:     "data.txt",
		Typeflag: tar.TypeReg,
		Mode:     0o600,
		Uid:      1001,
		Gid:      1001,
		Size:     4,
	}, []byte("ok\n!"))

	stagingDir := t.TempDir()
	filesArchive := archive.StackFilesArchiveName(stackName, "2026-11-16_15-00-00")
	if err := os.WriteFile(filepath.Join(stagingDir, filesArchive), filesBytes, 0o600); err != nil {
		t.Fatalf("write files archive: %v", err)
	}
	manifest := archive.Manifest{
		SchemaVersion:          archive.ManifestSchemaVersion,
		CreatedAt:              "2026-11-17T10:00:00Z",
		StackName:              stackName,
		FilesArchive:           filesArchive,
		FilesUncompressedBytes: int64(len(filesBytes)),
		User:                   oldUser,
		HostFiles: []archive.ManifestHostFile{
			{Path: "/etc/gshadow", TarPath: "etc/gshadow", Present: true},
		},
		ReverseProxy: config.StackReverseProxyConfig{
			DomainConfs: []string{"rogue-remap.example.com.conf"},
		},
	}
	tarPath := filepath.Join(root, "remap_restore.tar")
	if err := archive.NewEngine(&fakeOrchRunner{}).AssembleContainer(ctx, &manifest, stagingDir, tarPath); err != nil {
		t.Fatalf("AssembleContainer: %v", err)
	}

	pPath, gPath := writeFakeAccounts(t, root, stackName)
	runner := &fakeOrchRunner{}
	orch := newTestOrchestrator(runner, pPath, gPath, nil)
	validated := mustValidateBundle(t, &bundle)

	var dryBuf bytes.Buffer
	if err := orch.Restore(ctx, validated, &RestoreOptions{
		ArchivePath:      tarPath,
		ReverseProxyMode: RestoreModeAll,
		HostFilesMode:    RestoreModeAll,
		DryRun:           true,
		Out:              &dryBuf,
	}); err != nil {
		t.Fatalf("dry-run Restore with owner remap failed: %v", err)
	}
	assertContainsAll(t, dryBuf.String(), []string{
		"uid=1010, gid=1010",
		"owner_remap: uid 1001->1010, gid 1001->1010",
		"host_files: []",
		"reverse_proxy_domains: []",
	})

	var partialDry bytes.Buffer
	printRestoreDryRun(&partialDry, &bundle.Stacks[0], &archive.Manifest{
		CreatedAt: "2026-11-18T00:00:00Z",
		User:      config.UserConfig{UID: 0, GID: 1001},
	}, "existing", archive.NewOwnerRemap(config.UserConfig{UID: 0, GID: 1001}, config.UserConfig{UID: 1010, GID: 1020}), reverseProxySelection{}, nil, nil)
	if !strings.Contains(partialDry.String(), "owner_remap: gid 1001->1020") {
		t.Fatalf("expected partial gid-only remap log, got:\n%s", partialDry.String())
	}

	var runBuf bytes.Buffer
	if err := orch.Restore(ctx, validated, &RestoreOptions{
		ArchivePath: tarPath,
		Out:         &runBuf,
	}); err != nil {
		t.Fatalf("Restore with owner remap failed: %v", err)
	}
	if !strings.Contains(runBuf.String(), "remapping archive uid 1001->1010, gid 1001->1010") {
		t.Fatalf("expected remap log in output, got:\n%s", runBuf.String())
	}
}

func TestRunRestoreSequenceAndErrors(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	stackName := "app-restore-seq"
	bundle := buildTestBundle(t, root, stackName)
	pPath, gPath := writeFakeAccounts(t, root, stackName)
	runner := &fakeOrchRunner{snapMount: bundle.Global.LVM.MountPoint, stackName: stackName}
	orch := newTestOrchestrator(runner, pPath, gPath, nil)

	manifest := &archive.Manifest{
		StackName: stackName,
	}

	unpackErr := orch.runRestoreSequence(
		ctx,
		filepath.Join(root, "missing.tar"),
		&restoreExecutionContext{
			stack:     &bundle.Stacks[0],
			manifest:  manifest,
			global:    &bundle.Global,
			out:       io.Discard,
			unpackDir: t.TempDir(),
		},
		nil,
	)
	if unpackErr == nil || !strings.Contains(unpackErr.Error(), "unpack container") {
		t.Fatalf("expected unpack container error, got %v", unpackErr)
	}

	if err := orch.Backup(ctx, mustValidateBundle(t, &bundle), &BackupOptions{NoSync: true, Out: io.Discard}); err != nil {
		t.Fatalf("Backup failed: %v", err)
	}
	archivePath := filepath.Join(bundle.Global.BackupRoot, stackName, stackName+"_2026-11-16_15-00-00.tar")

	stepErr := orch.runRestoreSequence(
		ctx,
		archivePath,
		&restoreExecutionContext{
			stack:     &bundle.Stacks[0],
			manifest:  manifest,
			global:    &bundle.Global,
			out:       io.Discard,
			unpackDir: t.TempDir(),
		},
		[]config.RestoreStep{{Action: "unknown_step_action"}},
	)
	if stepErr == nil || !strings.Contains(stepErr.Error(), "restore step[0]") {
		t.Fatalf("expected restore step[0] error, got %v", stepErr)
	}
}

func buildCustomRestoreContainer(t *testing.T, root, archiveFileName, stackName string, bundle *config.Bundle, filesBytes, hostBytes []byte, hostFiles []archive.ManifestHostFile) string {
	t.Helper()

	stagingDir := t.TempDir()
	stack := &bundle.Stacks[0]
	manifest := archive.Manifest{
		SchemaVersion: archive.ManifestSchemaVersion,
		CreatedAt:     "2026-11-16T15:00:00Z",
		StackName:     stackName,
		User: config.UserConfig{
			Name: stack.User.Name,
			UID:  stack.User.UID,
			GID:  stack.User.GID,
		},
		HostFiles: hostFiles,
	}
	if filesBytes != nil {
		manifest.FilesArchive = archive.StackFilesArchiveName(stackName, "2026-11-16_15-00-00")
		manifest.FilesUncompressedBytes = int64(len(filesBytes))
		if err := os.WriteFile(filepath.Join(stagingDir, manifest.FilesArchive), filesBytes, 0o600); err != nil {
			t.Fatalf("write filesBytes: %v", err)
		}
	}
	if hostBytes != nil {
		manifest.HostFilesArchive = archive.StackHostFilesArchiveName(stackName, "2026-11-16_15-00-00")
		manifest.HostFilesUncompressedBytes = int64(len(hostBytes))
		if err := os.WriteFile(filepath.Join(stagingDir, manifest.HostFilesArchive), hostBytes, 0o600); err != nil {
			t.Fatalf("write hostBytes: %v", err)
		}
	}

	tarPath := filepath.Join(root, archiveFileName)
	engine := archive.NewEngine(&fakeOrchRunner{})
	if err := engine.AssembleContainer(context.Background(), &manifest, stagingDir, tarPath); err != nil {
		t.Fatalf("AssembleContainer: %v", err)
	}
	return tarPath
}

func encodeSingleTarBytes(t *testing.T, hdr *tar.Header, body []byte) []byte {
	t.Helper()

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatalf("write header %q: %v", hdr.Name, err)
	}
	if len(body) > 0 {
		if _, err := tw.Write(body); err != nil {
			t.Fatalf("write body %q: %v", hdr.Name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar writer: %v", err)
	}
	return buf.Bytes()
}

func TestRestorePreComposeDownRejectionAndSingleOpenPassCount(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	stackName := "app-precheck"
	bundle := buildTestBundle(t, root, stackName)
	validatedWithDB := mustValidateBundle(t, &bundle)
	bundle.Stacks[0].Databases = nil
	bundle.Stacks[0].RestoreSteps = []config.RestoreStep{
		{Action: config.RestoreActionComposeDown},
		{Action: config.RestoreActionExtractFiles},
		{Action: config.RestoreActionApplyDAC},
		{Action: config.RestoreActionExtractHostFiles},
	}
	validated := mustValidateBundle(t, &bundle)
	pPath, gPath := writeFakeAccounts(t, root, stackName)

	validFilesBytes := encodeSingleTarBytes(t, &tar.Header{
		Name:     "valid_stack_file.txt",
		Typeflag: tar.TypeReg,
		Mode:     0o600,
		Size:     4,
	}, []byte("good"))
	poisonFilesBytes := encodeSingleTarBytes(t, &tar.Header{
		Name:     "poison_hardlink",
		Typeflag: tar.TypeLink,
		Linkname: "missing_reg_target",
	}, nil)
	hostRelPath := strings.TrimPrefix(filepath.Clean(bundle.Stacks[0].HostFiles[0].Path), string(filepath.Separator))
	validHostBytes := encodeSingleTarBytes(t, &tar.Header{
		Name:     hostRelPath,
		Typeflag: tar.TypeReg,
		Mode:     0o600,
		Size:     2,
	}, []byte("hi"))
	poisonHostBytes := encodeSingleTarBytes(t, &tar.Header{
		Name:     filepath.Join(filepath.Dir(hostRelPath), "bad_sym"),
		Typeflag: tar.TypeSymlink,
		Linkname: "/etc/shadow",
	}, nil)
	hostRecords := []archive.ManifestHostFile{{
		Path:    bundle.Stacks[0].HostFiles[0].Path,
		TarPath: hostRelPath,
		Present: true,
	}}

	poisonFilesTar := buildCustomRestoreContainer(t, root, "poison_files.tar", stackName, &bundle, poisonFilesBytes, nil, nil)
	poisonHostTar := buildCustomRestoreContainer(t, root, "poison_host.tar", stackName, &bundle, validFilesBytes, poisonHostBytes, hostRecords)
	validTar := buildCustomRestoreContainer(t, root, "valid_all.tar", stackName, &bundle, validFilesBytes, validHostBytes, hostRecords)

	dryOrch := newTestOrchestrator(&fakeOrchRunner{}, pPath, gPath, nil)
	if err := dryOrch.Restore(ctx, validated, &RestoreOptions{ArchivePath: poisonFilesTar, DryRun: true, Out: io.Discard}); err == nil || !strings.Contains(err.Error(), "verify inner files archive") {
		t.Fatalf("expected dry-run deep verify failure on poisoned inner archive, got %v", err)
	}

	assertNoDockerCalls := func(r *fakeOrchRunner, stage string) {
		t.Helper()
		for _, call := range r.calls {
			if call.name == cmdexec.BinDocker {
				t.Fatalf("%s: expected 0 docker calls before validation passed, saw args %v", stage, call.args)
			}
		}
	}

	poisonRunner := &fakeOrchRunner{}
	poisonOrch := newTestOrchestrator(poisonRunner, pPath, gPath, nil)
	if err := poisonOrch.Restore(ctx, validated, &RestoreOptions{ArchivePath: poisonFilesTar, Out: io.Discard}); err == nil || !strings.Contains(err.Error(), "pre-validate stack files") {
		t.Fatalf("expected pre-validate stack files error, got %v", err)
	}
	assertNoDockerCalls(poisonRunner, "poison_files")

	poisonHostRunner := &fakeOrchRunner{}
	poisonHostOrch := newTestOrchestrator(poisonHostRunner, pPath, gPath, nil)
	if err := poisonHostOrch.Restore(ctx, validated, &RestoreOptions{
		ArchivePath:   poisonHostTar,
		HostFilesMode: RestoreModeAll,
		Out:           io.Discard,
	}); err == nil || !strings.Contains(err.Error(), "pre-validate host_files") {
		t.Fatalf("expected pre-validate host_files error, got %v", err)
	}
	assertNoDockerCalls(poisonHostRunner, "poison_host")

	origCheckCap := checkExtractCapacityFn
	checkExtractCapacityFn = func(context.Context, string, archive.StackTarStats, archive.CapacityOptions) error {
		return errors.New("insufficient disk capacity")
	}
	capRunner := &fakeOrchRunner{}
	capOrch := newTestOrchestrator(capRunner, pPath, gPath, nil)
	if err := capOrch.Restore(ctx, validated, &RestoreOptions{ArchivePath: validTar, Out: io.Discard}); err == nil || !strings.Contains(err.Error(), "pre-check stack extract capacity") {
		checkExtractCapacityFn = origCheckCap
		t.Fatalf("expected pre-check stack extract capacity error, got %v", err)
	}
	checkExtractCapacityFn = origCheckCap
	assertNoDockerCalls(capRunner, "capacity_check")

	dbDryRunner := &fakeOrchRunner{}
	dbDryOrch := newTestOrchestrator(dbDryRunner, pPath, gPath, nil)
	if err := dbDryOrch.Restore(ctx, validatedWithDB, &RestoreOptions{
		ArchivePath: validTar,
		DryRun:      true,
		Out:         io.Discard,
	}); err == nil || !strings.Contains(err.Error(), `database_id "primary" not found in manifest`) {
		t.Fatalf("expected dry-run early failure for missing manifest database, got %v", err)
	}
	assertNoDockerCalls(dbDryRunner, "db_dry_run_fail_fast")
}

func TestRestoreSingleOpenPassCountAndSkipExtract(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	stackName := "app-passcount"
	bundle := buildTestBundle(t, root, stackName)
	validated := mustValidateBundle(t, &bundle)
	pPath, gPath := writeFakeAccounts(t, root, stackName)

	validFilesBytes := encodeSingleTarBytes(t, &tar.Header{
		Name:     "valid_stack_file.txt",
		Typeflag: tar.TypeReg,
		Mode:     0o600,
		Size:     4,
	}, []byte("good"))
	hostRelPath := strings.TrimPrefix(filepath.Clean(bundle.Stacks[0].HostFiles[0].Path), string(filepath.Separator))
	validHostBytes := encodeSingleTarBytes(t, &tar.Header{
		Name:     hostRelPath,
		Typeflag: tar.TypeReg,
		Mode:     0o600,
		Size:     2,
	}, []byte("hi"))
	hostRecords := []archive.ManifestHostFile{{
		Path:    bundle.Stacks[0].HostFiles[0].Path,
		TarPath: hostRelPath,
		Present: true,
	}}
	validTar := buildCustomRestoreContainer(t, root, "valid_count.tar", stackName, &bundle, validFilesBytes, validHostBytes, hostRecords)

	zstdCount := 0
	countRunner := &fakeOrchRunner{
		onRun: func(spec *cmdexec.Spec) error {
			if spec.Name == cmdexec.BinZstd {
				zstdCount++
			}
			return nil
		},
	}
	zstdOrch := newTestOrchestrator(countRunner, pPath, gPath, nil)
	zstdOrch.Archive = archive.NewEngine(countRunner)
	if err := zstdOrch.Restore(ctx, validated, &RestoreOptions{
		ArchivePath: validTar,
		OnlySteps:   []string{config.RestoreActionComposeDown, config.RestoreActionExtractFiles},
		Out:         io.Discard,
	}); err != nil {
		t.Fatalf("valid Restore failed: %v", err)
	}
	if zstdCount != 2 {
		t.Fatalf("expected exactly 2 zstd passes (validate + extract) for files.tar.zst, got %d", zstdCount)
	}

	if err := zstdOrch.Restore(ctx, validated, &RestoreOptions{
		ArchivePath:   validTar,
		HostFilesMode: RestoreModeAll,
		OnlySteps:     []string{config.RestoreActionComposeDown},
		Out:           io.Discard,
	}); err != nil {
		t.Fatalf("valid Restore skipping extract steps failed: %v", err)
	}
}

func TestRestorePayloadPreparationAndCloseErrors(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	stackName := "app-prep-err"
	bundle := buildTestBundle(t, root, stackName)
	pPath, gPath := writeFakeAccounts(t, root, stackName)
	orch := newTestOrchestrator(&fakeOrchRunner{}, pPath, gPath, nil)

	emptyRctx := &restoreExecutionContext{
		stack:    &bundle.Stacks[0],
		manifest: &archive.Manifest{},
		global:   &bundle.Global,
		out:      io.Discard,
	}
	if err := orch.prepareValidatedRestorePayloads(ctx, emptyRctx, archive.ContainerLimits{}, nil); err != nil {
		t.Fatalf("expected nil when neither files nor host archives need prep, got %v", err)
	}
	if err := emptyRctx.closeFiles(); err != nil {
		t.Fatalf("expected nil closing empty rctx, got %v", err)
	}

	origOpenRoot := osOpenRoot
	osOpenRoot = func(string) (*os.Root, error) {
		return nil, errors.New("mock open unpack root failed")
	}
	needPrepRctx := &restoreExecutionContext{
		stack:     &bundle.Stacks[0],
		manifest:  &archive.Manifest{FilesArchive: "f.tar.zst"},
		global:    &bundle.Global,
		unpackDir: root,
		out:       io.Discard,
	}
	if err := orch.prepareValidatedRestorePayloads(ctx, needPrepRctx, archive.ContainerLimits{}, nil); err == nil || !strings.Contains(err.Error(), "open restore unpack directory") {
		osOpenRoot = origOpenRoot
		t.Fatalf("expected open restore unpack directory error, got %v", err)
	}
	osOpenRoot = origOpenRoot

	unpackDir := t.TempDir()
	unpackRoot, err := os.OpenRoot(unpackDir)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := unpackRoot.Close(); closeErr != nil {
			t.Errorf("close unpackRoot: %v", closeErr)
		}
	})

	missingFilesRctx := &restoreExecutionContext{
		stack: &bundle.Stacks[0],
		manifest: &archive.Manifest{
			FilesArchive: "missing_files_archive.tar.zst",
			Artifacts:    map[string]string{"missing_files_archive.tar.zst": "deadbeef"},
		},
		global:    &bundle.Global,
		unpackDir: unpackDir,
		out:       io.Discard,
	}
	if openFilesErr := orch.openAndValidateInnerArchives(ctx, unpackRoot, missingFilesRctx, archive.ContainerLimits{MaxUncompressedBytes: 1 << 20}, nil, true, false); openFilesErr == nil || !strings.Contains(openFilesErr.Error(), "open staged files archive") {
		t.Fatalf("expected open staged files archive error, got %v", openFilesErr)
	}

	unverifiedFilesRctx := &restoreExecutionContext{
		stack:     &bundle.Stacks[0],
		manifest:  &archive.Manifest{FilesArchive: "unverified_files_archive.tar.zst"},
		global:    &bundle.Global,
		unpackDir: unpackDir,
		out:       io.Discard,
	}
	if unverifiedFilesErr := orch.openAndValidateInnerArchives(ctx, unpackRoot, unverifiedFilesRctx, archive.ContainerLimits{MaxUncompressedBytes: 1 << 20}, nil, true, false); unverifiedFilesErr == nil || !strings.Contains(unverifiedFilesErr.Error(), "files_archive:") {
		t.Fatalf("expected files_archive artifact validation error, got %v", unverifiedFilesErr)
	}

	missingHostRctx := &restoreExecutionContext{
		stack: &bundle.Stacks[0],
		manifest: &archive.Manifest{
			HostFilesArchive: "missing_host_archive.tar.zst",
			Artifacts:        map[string]string{"missing_host_archive.tar.zst": "deadbeef"},
		},
		global:    &bundle.Global,
		hostFiles: []string{"etc/foo_missing"},
		unpackDir: unpackDir,
		out:       io.Discard,
	}
	if openHostErr := orch.openAndValidateInnerArchives(ctx, unpackRoot, missingHostRctx, archive.ContainerLimits{MaxUncompressedBytes: 1 << 20}, nil, false, true); openHostErr == nil || !strings.Contains(openHostErr.Error(), "open staged host_files archive") {
		t.Fatalf("expected open staged host_files archive error, got %v", openHostErr)
	}

	unverifiedHostRctx := &restoreExecutionContext{
		stack:     &bundle.Stacks[0],
		manifest:  &archive.Manifest{HostFilesArchive: "unverified_host_archive.tar.zst"},
		global:    &bundle.Global,
		hostFiles: []string{"etc/foo_unverified"},
		unpackDir: unpackDir,
		out:       io.Discard,
	}
	if unverifiedHostErr := orch.openAndValidateInnerArchives(ctx, unpackRoot, unverifiedHostRctx, archive.ContainerLimits{MaxUncompressedBytes: 1 << 20}, nil, false, true); unverifiedHostErr == nil || !strings.Contains(unverifiedHostErr.Error(), "host_files_archive:") {
		t.Fatalf("expected host_files_archive artifact validation error, got %v", unverifiedHostErr)
	}
}

func TestRestoreCloseAndDeferErrors(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	stackName := "app-close-err"
	bundle := buildTestBundle(t, root, stackName)
	pPath, gPath := writeFakeAccounts(t, root, stackName)
	orch := newTestOrchestrator(&fakeOrchRunner{}, pPath, gPath, nil)

	f1, err := os.CreateTemp(root, "closed_files_*")
	if err != nil {
		t.Fatalf("CreateTemp f1: %v", err)
	}
	if closeErr := f1.Close(); closeErr != nil {
		t.Fatalf("close f1: %v", closeErr)
	}
	f2, err := os.CreateTemp(root, "closed_host_*")
	if err != nil {
		t.Fatalf("CreateTemp f2: %v", err)
	}
	if closeErr := f2.Close(); closeErr != nil {
		t.Fatalf("close f2: %v", closeErr)
	}

	closeErrRctx := &restoreExecutionContext{
		stack: &bundle.Stacks[0],
		manifest: &archive.Manifest{
			FilesArchive:     "closed_f.tar.zst",
			HostFilesArchive: "closed_h.tar.zst",
			HostFiles:        []archive.ManifestHostFile{{Path: bundle.Stacks[0].HostFiles[0].Path, Present: true}},
		},
		global:    &bundle.Global,
		filesFile: f1,
		hostFile:  f2,
		hostFiles: []string{"etc/foo"},
		out:       io.Discard,
	}
	if handled, extErr := orch.executeDataOrInfraStep(ctx, closeErrRctx, &config.RestoreStep{Action: config.RestoreActionExtractFiles}); !handled || extErr == nil || !strings.Contains(extErr.Error(), "extract stack files") {
		t.Fatalf("expected extract stack files error on closed filesFile, got handled=%v err=%v", handled, extErr)
	}
	if hostErr := orch.restoreHostFiles(ctx, closeErrRctx); hostErr == nil || !strings.Contains(hostErr.Error(), "extract host_files") {
		t.Fatalf("expected extract host_files error on closed hostFile, got %v", hostErr)
	}
	if closeErr := closeErrRctx.closeFiles(); closeErr == nil || !strings.Contains(closeErr.Error(), "close validated files archive") || !strings.Contains(closeErr.Error(), "close validated host_files archive") {
		t.Fatalf("expected closeFiles to report both errors, got %v", closeErr)
	}
}

func TestRestoreSequenceDeferFileCloseError(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	stackName := "app-defer-close"
	bundle := buildTestBundle(t, root, stackName)
	pPath, gPath := writeFakeAccounts(t, root, stackName)
	orch := newTestOrchestrator(&fakeOrchRunner{}, pPath, gPath, nil)

	validBytes := encodeSingleTarBytes(t, &tar.Header{Name: "close_defer.txt", Typeflag: tar.TypeReg, Mode: 0o600, Size: 2}, []byte("ok"))
	validContainer := buildCustomRestoreContainer(t, root, "defer_close.tar", stackName, &bundle, validBytes, nil, nil)
	opened, verifyErr := archive.VerifyContainer(ctx, validContainer)
	if verifyErr != nil {
		t.Fatalf("VerifyContainer: %v", verifyErr)
	}

	origFileClose := fileClose
	fileClose = func(f *os.File) error {
		if closeErr := f.Close(); closeErr != nil {
			return closeErr
		}
		return errors.New("forced defer file close failure")
	}
	deferRctx := &restoreExecutionContext{
		stack:     &bundle.Stacks[0],
		manifest:  &opened,
		global:    &bundle.Global,
		unpackDir: t.TempDir(),
		out:       io.Discard,
	}
	if seqErr := orch.runRestoreSequence(ctx, validContainer, deferRctx, []config.RestoreStep{{Action: config.RestoreActionExtractFiles}}); seqErr == nil || !strings.Contains(seqErr.Error(), "forced defer file close failure") {
		fileClose = origFileClose
		t.Fatalf("expected defer fileClose error in runRestoreSequence, got %v", seqErr)
	}
	fileClose = origFileClose
}
