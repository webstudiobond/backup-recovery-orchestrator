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
	"github.com/webstudiobond/backup-recovery-orchestrator/internal/dac"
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
		{
			ctx:     ctx,
			bundle:  validatedNoProxy,
			opts:    &RestoreOptions{ArchivePath: archivePath, ReverseProxyMode: RestoreModeAll},
			name:    "missing reverse_proxy_stack fails fast before restore",
			wantErr: "global reverse_proxy_stack provider is required to deploy reverse-proxy assets",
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
		OnlySteps:        []string{bundle.Stacks[0].RestoreSteps[0].Action},
		DryRun:           true,
		Out:              io.Discard,
	}); err != nil {
		t.Fatalf("expected restore dry-run without reverse_proxy_stack to succeed when deploy_reverse_proxy is skipped, got %v", err)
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
		StackDir:  bundle.Stacks[0].StackDir,
	}

	unpackErr := orch.runRestoreSequence(
		ctx,
		filepath.Join(root, "missing.tar"),
		&restoreExecutionContext{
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

func TestExecuteComposeLifecycleDown(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	composeFile := filepath.Join(root, "docker-compose.yaml")
	if err := os.WriteFile(composeFile, []byte("services: {}\n"), 0o600); err != nil {
		t.Fatalf("write compose file: %v", err)
	}

	pPath, gPath := writeFakeAccounts(t, root, "app-comp-down")
	runner := &fakeOrchRunner{failMatch: "down"}
	failOrch := newTestOrchestrator(runner, pPath, gPath, nil)

	for idx, path := range []string{filepath.Join(root, "absent.yaml"), composeFile} {
		step := config.RestoreStep{Action: "compose_down"}
		handled, err := failOrch.executeComposeLifecycleStep(ctx, path, &step)
		if !handled {
			t.Fatal("expected handled=true")
		}
		if idx == 0 && err != nil {
			t.Fatalf("expected nil err for absent compose file, got %v", err)
		}
		if idx == 1 && (err == nil || !strings.Contains(err.Error(), "compose down")) {
			t.Fatalf("expected compose down error, got %v", err)
		}
	}
}

func TestExecuteComposeLifecycleRestart(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	composeFile := filepath.Join(root, "docker-compose.yaml")
	if err := os.WriteFile(composeFile, []byte("services: {}\n"), 0o600); err != nil {
		t.Fatalf("write compose file: %v", err)
	}

	pPath, gPath := writeFakeAccounts(t, root, "app-comp-restart")
	failOrch := newTestOrchestrator(&fakeOrchRunner{failMatch: "compose "}, pPath, gPath, nil)
	okOrch := newTestOrchestrator(&fakeOrchRunner{}, pPath, gPath, nil)

	for idx, orch := range []*Orchestrator{failOrch, okOrch} {
		step := config.RestoreStep{Action: "compose_restart", Services: []string{"web_gamma"}}
		handled, err := orch.executeComposeLifecycleStep(ctx, composeFile, &step)
		if !handled {
			t.Fatal("expected handled=true")
		}
		if idx == 0 && (err == nil || !strings.Contains(err.Error(), "compose restart")) {
			t.Fatalf("expected restart error, got %v", err)
		}
		if idx == 1 && err != nil {
			t.Fatalf("expected restart success, got %v", err)
		}
	}
}

func TestExecuteComposeLifecycleOther(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	composeFile := filepath.Join(root, "docker-compose.yaml")
	if err := os.WriteFile(composeFile, []byte("services: {}\n"), 0o600); err != nil {
		t.Fatalf("write compose file: %v", err)
	}

	pPath, gPath := writeFakeAccounts(t, root, "app-comp-other")
	failOrch := newTestOrchestrator(&fakeOrchRunner{failMatch: "compose "}, pPath, gPath, nil)

	cases := []struct {
		composePath string
		wantErr     string
		name        string
		step        config.RestoreStep
		wantHandled bool
	}{
		{
			step:        config.RestoreStep{Action: "compose_up", Services: []string{"web_alpha"}},
			composePath: composeFile,
			wantErr:     "compose up",
			name:        "compose up error",
			wantHandled: true,
		},
		{
			step:        config.RestoreStep{Action: "wait_healthy", Services: []string{"web_beta"}, TimeoutSec: 1},
			composePath: composeFile,
			wantErr:     "wait healthy",
			name:        "wait healthy error",
			wantHandled: true,
		},
		{
			step:        config.RestoreStep{Action: "compose_run", Service: "web_delta", Command: []string{"true"}},
			composePath: composeFile,
			wantErr:     "compose run",
			name:        "compose run delegate",
			wantHandled: true,
		},
		{
			step:        config.RestoreStep{Action: "unsupported_lifecycle"},
			composePath: composeFile,
			name:        "unsupported lifecycle action",
			wantHandled: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gotHandled, gotErr := failOrch.executeComposeLifecycleStep(ctx, tc.composePath, &tc.step)
			if gotHandled != tc.wantHandled {
				t.Fatalf("expected handled=%v, got %v", tc.wantHandled, gotHandled)
			}
			if tc.wantErr != "" && (gotErr == nil || !strings.Contains(gotErr.Error(), tc.wantErr)) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, gotErr)
			}
			if tc.wantErr == "" && gotErr != nil {
				t.Fatalf("unexpected error: %v", gotErr)
			}
		})
	}
}

func TestExecuteComposeRestoreCommand(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	pPath, gPath := writeFakeAccounts(t, root, "app-cmd")

	okOrch := newTestOrchestrator(&fakeOrchRunner{}, pPath, gPath, nil)
	failOrch := newTestOrchestrator(&fakeOrchRunner{failMatch: "-T"}, pPath, gPath, nil)
	composeFile := filepath.Join(root, "docker-compose.yaml")

	for _, tc := range []struct {
		action  string
		service string
	}{
		{action: "compose_exec", service: "app"},
		{action: "compose_run", service: "worker"},
	} {
		step := config.RestoreStep{Action: tc.action, Service: tc.service, Command: []string{"ls"}}
		if err := okOrch.executeComposeRestoreCommand(ctx, composeFile, &step); err != nil {
			t.Fatalf("expected %s success, got %v", tc.action, err)
		}

		errStep := config.RestoreStep{Action: tc.action, Service: tc.service, Args: []string{"ls"}}
		if err := failOrch.executeComposeRestoreCommand(ctx, composeFile, &errStep); err == nil {
			t.Fatalf("expected %s error, got nil", tc.action)
		}
	}
}

func TestExecuteDataExtractFiles(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	stackName := "app-data-extract"
	bundle := buildTestBundle(t, root, stackName)
	pPath, gPath := writeFakeAccounts(t, root, stackName)

	runner := &fakeOrchRunner{snapMount: bundle.Global.LVM.MountPoint, stackName: stackName}
	okOrch := newTestOrchestrator(runner, pPath, gPath, nil)
	failOrch := newTestOrchestrator(&fakeOrchRunner{failMatch: "zstd -dc"}, pPath, gPath, nil)

	unpackDir := t.TempDir()
	tarBytes, tarErr := makeFakeOrchTarBytes()
	if tarErr != nil {
		t.Fatalf("makeFakeOrchTarBytes: %v", tarErr)
	}

	rctx := &restoreExecutionContext{
		manifest: &archive.Manifest{
			StackName:              stackName,
			StackDir:               bundle.Stacks[0].StackDir,
			User:                   bundle.Stacks[0].User,
			FilesUncompressedBytes: int64(len(tarBytes)),
		},
		global:    &bundle.Global,
		out:       io.Discard,
		unpackDir: unpackDir,
	}

	extractCases := []struct {
		orch        *Orchestrator
		archiveName string
		wantErr     string
		name        string
		limit       int64
	}{
		{
			orch:    okOrch,
			wantErr: "manifest missing files_archive",
			name:    "missing archive",
		},
		{
			orch:        failOrch,
			archiveName: "files_zstd_err.tar.zst",
			wantErr:     "extract stack files",
			name:        "zstd error",
			limit:       int64(len(tarBytes)),
		},
		{
			orch:        okOrch,
			archiveName: "files_limit.tar.zst",
			wantErr:     "exceeds maximum allowed size",
			name:        "declared uncompressed limit exceeded",
			limit:       64,
		},
		{
			orch:        okOrch,
			archiveName: "files_ok.tar.zst",
			name:        "extract success",
			limit:       int64(len(tarBytes)),
		},
	}
	for _, tc := range extractCases {
		if tc.archiveName != "" {
			if err := os.WriteFile(filepath.Join(unpackDir, tc.archiveName), tarBytes, 0o600); err != nil {
				t.Fatalf("write %s: %v", tc.archiveName, err)
			}
		}
		rctx.manifest.FilesArchive = tc.archiveName
		rctx.manifest.FilesUncompressedBytes = tc.limit
		handled, err := tc.orch.executeDataOrInfraStep(ctx, rctx, &config.RestoreStep{Action: "extract_files"})
		if !handled {
			t.Fatalf("expected handled=true for %s", tc.name)
		}
		if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
			t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
		}
		if tc.wantErr == "" && err != nil {
			t.Fatalf("unexpected error for %s: %v", tc.name, err)
		}
	}
}

func TestExecuteDataMoveAndUnhandled(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	stackName := "app-data-move"
	bundle := buildTestBundle(t, root, stackName)
	pPath, gPath := writeFakeAccounts(t, root, stackName)
	okOrch := newTestOrchestrator(&fakeOrchRunner{}, pPath, gPath, nil)
	rctx := &restoreExecutionContext{
		manifest: &archive.Manifest{
			StackName: stackName,
			StackDir:  bundle.Stacks[0].StackDir,
			User:      bundle.Stacks[0].User,
		},
		global: &bundle.Global,
		out:    io.Discard,
	}

	handled, errMove := okOrch.executeDataOrInfraStep(ctx, rctx, &config.RestoreStep{Action: "move_contents", From: "nonexistent", To: "dst"})
	if !handled || errMove == nil || !strings.Contains(errMove.Error(), "stat source directory") {
		t.Fatalf("expected move_contents error, got handled=%v err=%v", handled, errMove)
	}

	handled, errDefault := okOrch.executeDataOrInfraStep(ctx, rctx, &config.RestoreStep{Action: "unhandled_data_action"})
	if handled || errDefault != nil {
		t.Fatalf("expected unhandled action returning false and nil err, got handled=%v err=%v", handled, errDefault)
	}
	if got := effectiveInnerExtractLimit(0, 2<<30); got != 2<<30 {
		t.Fatalf("expected fallback limit 2 GiB, got %d", got)
	}
	if got := effectiveInnerExtractLimit(100, 2<<30); got != 100 {
		t.Fatalf("expected declared limit 100, got %d", got)
	}
	if got := effectiveInnerExtractLimit(4<<30, 2<<30); got != 2<<30 {
		t.Fatalf("expected clamped limit 2 GiB, got %d", got)
	}
	if got := globalMaxUncompressedBytes(nil); got <= 0 {
		t.Fatalf("expected positive default globalMaxUncompressedBytes, got %d", got)
	}
	if got := globalMaxUncompressedBytes(&config.GlobalConfig{MaxArchiveGB: 2}); got != int64(config.DefaultMaxUncompressedGB)<<30 {
		t.Fatalf("unexpected globalMaxUncompressedBytes: %d", got)
	}
}

func TestExecuteDataApplyDAC(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	stackName := "app-data-dac"
	bundle := buildTestBundle(t, root, stackName)
	pPath, gPath := writeFakeAccounts(t, root, stackName)

	runner := &fakeOrchRunner{snapMount: bundle.Global.LVM.MountPoint, stackName: stackName}
	okOrch := newTestOrchestrator(runner, pPath, gPath, nil)
	dacErrOrch := newTestOrchestrator(runner, pPath, gPath, nil)
	dacErrOrch.DAC = &dac.Applier{
		LookupUser: func(_ string) (int, error) { return 0, os.ErrNotExist },
	}

	rctx := &restoreExecutionContext{
		manifest: &archive.Manifest{
			StackName: stackName,
			StackDir:  bundle.Stacks[0].StackDir,
			User:      bundle.Stacks[0].User,
		},
		global:    &bundle.Global,
		out:       io.Discard,
		unpackDir: t.TempDir(),
	}

	dacCases := []struct {
		orch    *Orchestrator
		wantErr string
		name    string
		rules   []config.DACRule
	}{
		{
			orch: okOrch,
			name: "empty rules",
		},
		{
			orch:    dacErrOrch,
			rules:   []config.DACRule{{Path: "absent-dac-file", Owner: bundle.Stacks[0].DAC[0].Owner, FileMode: "0600"}},
			wantErr: "apply stack DAC",
			name:    "apply error",
		},
		{
			orch:  okOrch,
			rules: bundle.Stacks[0].DAC,
			name:  "apply success",
		},
	}
	for _, tc := range dacCases {
		rctx.manifest.DAC = tc.rules
		handled, err := tc.orch.executeDataOrInfraStep(ctx, rctx, &config.RestoreStep{Action: "apply_dac"})
		if !handled {
			t.Fatalf("expected handled=true for %s", tc.name)
		}
		if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
			t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
		}
		if tc.wantErr == "" && err != nil {
			t.Fatalf("unexpected error for %s: %v", tc.name, err)
		}
	}
}

func TestExecuteRestoreStepUnsupported(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	pPath, gPath := writeFakeAccounts(t, root, "app-step")
	orch := newTestOrchestrator(&fakeOrchRunner{}, pPath, gPath, nil)

	rctx := &restoreExecutionContext{
		manifest: &archive.Manifest{
			ComposeFile: filepath.Join(root, "docker-compose.yaml"),
		},
	}
	err := orch.executeRestoreStep(context.Background(), rctx, &config.RestoreStep{Action: "not_a_real_action"})
	if err == nil || !strings.Contains(err.Error(), "unsupported restore step action") {
		t.Fatalf("expected unsupported restore step action error, got %v", err)
	}
}

func TestEffectiveAndFilterRestoreSteps(t *testing.T) {
	t.Parallel()

	customManifest := &archive.Manifest{
		RestoreSteps: []config.RestoreStep{{Action: "custom_step"}},
	}
	steps := effectiveRestoreSteps(customManifest)
	if len(steps) != 1 || steps[0].Action != "custom_step" {
		t.Fatalf("expected 1 custom step, got %+v", steps)
	}

	defaultSteps := effectiveRestoreSteps(&archive.Manifest{})
	if len(defaultSteps) != 7 {
		t.Fatalf("expected 7 default steps, got %d", len(defaultSteps))
	}

	inputSteps := []config.RestoreStep{
		{Action: "filter_s1"},
		{Action: "filter_s2"},
		{Action: "filter_s3"},
		{Action: "filter_s4"},
		{Action: "filter_s5"},
		{Action: "filter_s6"},
		{Action: "filter_s7"},
	}

	filterCases := []struct {
		name      string
		only      []string
		skip      []string
		wantCount int
	}{
		{
			only:      []string{"filter_s1", "filter_s2"},
			name:      "only filter",
			wantCount: 2,
		},
		{
			skip:      []string{"filter_s3"},
			name:      "skip filter",
			wantCount: 6,
		},
		{
			only:      []string{"filter_s5", "filter_s6"},
			skip:      []string{"filter_s7"},
			name:      "both filters",
			wantCount: 2,
		},
	}

	for _, tc := range filterCases {
		filtered := filterRestoreSteps(inputSteps, tc.only, tc.skip)
		if len(filtered) != tc.wantCount {
			t.Fatalf("%s: expected %d steps, got %d", tc.name, tc.wantCount, len(filtered))
		}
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
		StackDir:      stack.StackDir,
		ComposeFile:   filepath.Join(stack.StackDir, "docker-compose.yaml"),
		User: config.UserConfig{
			Name: stack.User.Name,
			UID:  stack.User.UID,
			GID:  stack.User.GID,
		},
		RestoreSteps: stack.RestoreSteps,
		HostFiles:    hostFiles,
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
		Path:     bundle.Stacks[0].HostFiles[0].Path,
		TarPath:  hostRelPath,
		Owner:    bundle.Stacks[0].HostFiles[0].Owner,
		FileMode: "0600",
		Present:  true,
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
		Path:     bundle.Stacks[0].HostFiles[0].Path,
		TarPath:  hostRelPath,
		Owner:    bundle.Stacks[0].HostFiles[0].Owner,
		FileMode: "0600",
		Present:  true,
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
		manifest:  &archive.Manifest{FilesArchive: "missing_files.tar.zst"},
		global:    &bundle.Global,
		unpackDir: unpackDir,
		out:       io.Discard,
	}
	if openFilesErr := orch.openAndValidateInnerArchives(ctx, unpackRoot, missingFilesRctx, archive.ContainerLimits{MaxUncompressedBytes: 1 << 20}, nil, true, false); openFilesErr == nil || !strings.Contains(openFilesErr.Error(), "open staged files archive") {
		t.Fatalf("expected open staged files archive error, got %v", openFilesErr)
	}

	missingHostRctx := &restoreExecutionContext{
		manifest:  &archive.Manifest{HostFilesArchive: "missing_host.tar.zst"},
		global:    &bundle.Global,
		hostFiles: []string{"etc/foo"},
		unpackDir: unpackDir,
		out:       io.Discard,
	}
	if openHostErr := orch.openAndValidateInnerArchives(ctx, unpackRoot, missingHostRctx, archive.ContainerLimits{MaxUncompressedBytes: 1 << 20}, nil, false, true); openHostErr == nil || !strings.Contains(openHostErr.Error(), "open staged host_files archive") {
		t.Fatalf("expected open staged host_files archive error, got %v", openHostErr)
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
		manifest: &archive.Manifest{
			FilesArchive:     "closed_f.tar.zst",
			HostFilesArchive: "closed_h.tar.zst",
			StackDir:         bundle.Stacks[0].StackDir,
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
	var opened archive.Manifest
	opened.StackDir = bundle.Stacks[0].StackDir
	opened.StackName = stackName
	opened.User = config.UserConfig{Name: bundle.Stacks[0].User.Name, UID: bundle.Stacks[0].User.UID, GID: bundle.Stacks[0].User.GID}
	opened.FilesArchive = archive.StackFilesArchiveName(stackName, "2026-11-16_15-00-00")
	opened.FilesUncompressedBytes = int64(len(validBytes))

	origFileClose := fileClose
	fileClose = func(f *os.File) error {
		if closeErr := f.Close(); closeErr != nil {
			return closeErr
		}
		return errors.New("forced defer file close failure")
	}
	deferRctx := &restoreExecutionContext{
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
