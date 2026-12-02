package orchestrator

import (
	"context"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/archive"
	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
	"github.com/webstudiobond/backup-recovery-orchestrator/internal/dac"
)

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
	unpackRoot, openRootErr := os.OpenRoot(unpackDir)
	if openRootErr != nil {
		t.Fatalf("OpenRoot: %v", openRootErr)
	}
	t.Cleanup(func() {
		if cErr := unpackRoot.Close(); cErr != nil {
			t.Errorf("close unpackRoot: %v", cErr)
		}
	})

	rctx := &restoreExecutionContext{
		stack: &bundle.Stacks[0],
		manifest: &archive.Manifest{
			StackName:              stackName,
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
		skipOpen    bool
	}{
		{
			orch:    okOrch,
			wantErr: "manifest missing files_archive",
			name:    "missing archive",
		},
		{
			orch:        okOrch,
			archiveName: "unprepared_files.tar.zst",
			wantErr:     "staged files archive was not prepared",
			name:        "unprepared files archive rejected",
			limit:       int64(len(tarBytes)),
			skipOpen:    true,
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
		rctx.filesFile = openStagedTestArchive(t, unpackRoot, unpackDir, tc.archiveName, tarBytes, tc.skipOpen)
		rctx.manifest.FilesArchive = tc.archiveName
		rctx.filesLimit = tc.limit
		handled, err := tc.orch.executeDataOrInfraStep(ctx, rctx, &config.RestoreStep{Action: "extract_files"})
		closeTestArchiveFile(t, rctx.filesFile)
		rctx.filesFile = nil
		if !handled {
			t.Fatalf("expected handled=true for %s", tc.name)
		}
		assertRestoreStepErr(t, err, tc.wantErr, tc.name)
	}
}

func openStagedTestArchive(t *testing.T, unpackRoot *os.Root, unpackDir, archiveName string, tarBytes []byte, skipOpen bool) *os.File {
	t.Helper()
	if archiveName == "" || skipOpen {
		return nil
	}
	if err := os.WriteFile(filepath.Join(unpackDir, archiveName), tarBytes, 0o600); err != nil {
		t.Fatalf("write %s: %v", archiveName, err)
	}
	f, err := unpackRoot.Open(archiveName)
	if err != nil {
		t.Fatalf("open %s: %v", archiveName, err)
	}
	return f
}

func closeTestArchiveFile(t *testing.T, f *os.File) {
	t.Helper()
	if f != nil {
		if err := f.Close(); err != nil {
			t.Fatalf("close archive file: %v", err)
		}
	}
}

func assertRestoreStepErr(t *testing.T, err error, wantErr, name string) {
	t.Helper()
	if wantErr != "" && (err == nil || !strings.Contains(err.Error(), wantErr)) {
		t.Fatalf("%s: expected error containing %q, got %v", name, wantErr, err)
	}
	if wantErr == "" && err != nil {
		t.Fatalf("%s: unexpected error: %v", name, err)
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
		stack: &bundle.Stacks[0],
		manifest: &archive.Manifest{
			StackName: stackName,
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

	stackCopy := bundle.Stacks[0]
	rctx := &restoreExecutionContext{
		stack: &stackCopy,
		manifest: &archive.Manifest{
			StackName: stackName,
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
		stackCopy.DAC = tc.rules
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
		stack: &config.StackConfig{
			ComposeFile: filepath.Join(root, "docker-compose.yaml"),
		},
		manifest: &archive.Manifest{},
	}
	err := orch.executeRestoreStep(context.Background(), rctx, &config.RestoreStep{Action: "not_a_real_action"})
	if err == nil || !strings.Contains(err.Error(), "unsupported restore step action") {
		t.Fatalf("expected unsupported restore step action error, got %v", err)
	}
}

func TestEffectiveAndFilterRestoreSteps(t *testing.T) {
	t.Parallel()

	customStack := &config.StackConfig{
		RestoreSteps: []config.RestoreStep{{Action: "custom_step"}},
	}
	steps := effectiveRestoreSteps(customStack)
	if len(steps) != 1 || steps[0].Action != "custom_step" {
		t.Fatalf("expected 1 custom step, got %+v", steps)
	}

	defaultSteps := effectiveRestoreSteps(&config.StackConfig{})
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

func TestValidateReverseProxyRestorePrereqs(t *testing.T) {
	t.Parallel()

	deploySteps := []config.RestoreStep{{Action: config.RestoreActionDeployReverseProxy}}
	nonDeploySteps := []config.RestoreStep{{Action: config.RestoreActionComposeDown}}
	nonEmptySel := reverseProxySelection{Domains: []string{"prereq.example.com.conf"}}
	validProviderStack := &config.StackConfig{
		ReverseProxyProvider: &config.ReverseProxyProviderConfig{Type: "angie"},
	}

	cases := []struct {
		rpStack *config.StackConfig
		name    string
		wantErr string
		steps   []config.RestoreStep
		sel     reverseProxySelection
	}{
		{
			name:  "empty selection succeeds without provider",
			steps: deploySteps,
		},
		{
			name:    "non-empty selection without provider fails",
			steps:   deploySteps,
			sel:     nonEmptySel,
			wantErr: "global reverse_proxy_stack provider is required",
		},
		{
			name:  "non-empty selection without deploy step succeeds",
			steps: nonDeploySteps,
			sel:   nonEmptySel,
		},
		{
			name:    "non-empty selection with valid provider succeeds",
			steps:   deploySteps,
			sel:     nonEmptySel,
			rpStack: validProviderStack,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := validateReverseProxyRestorePrereqs(tc.steps, tc.sel, tc.rpStack)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestValidateRestorePlanArtifacts(t *testing.T) {
	t.Parallel()

	stack := &config.StackConfig{
		Databases: []config.DatabaseConfig{
			{ID: "plan_db", Driver: "custom_drv"},
		},
	}
	baseArtifacts := map[string]string{
		"plan_files.tar.zst":            "h1",
		"hf.tar.zst":                    "h2",
		"db.sql.zst":                    "h3",
		"domains/plan.example.com.conf": "h4",
		"stream/plan.example.com.inc":   "h5",
		"certs/plan-acme/fullchain.pem": "h6",
	}
	validManifest := &archive.Manifest{
		FilesArchive:     "plan_files.tar.zst",
		HostFilesArchive: "hf.tar.zst",
		Databases: []archive.ManifestDB{
			{ID: "plan_db", Driver: "custom_drv", ArtifactPath: "db.sql.zst"},
		},
		Artifacts: baseArtifacts,
	}

	cases := []struct {
		modify  func(m *archive.Manifest)
		name    string
		wantErr string
	}{
		{name: "valid plan succeeds"},
		{name: "missing files_archive", modify: func(m *archive.Manifest) { m.FilesArchive = "" }, wantErr: "manifest missing files_archive"},
		{name: "files_archive missing digest", modify: func(m *archive.Manifest) { delete(m.Artifacts, m.FilesArchive) }, wantErr: "files_archive:"},
		{name: "missing host_files_archive", modify: func(m *archive.Manifest) { m.HostFilesArchive = "" }, wantErr: "manifest missing host_files_archive"},
		{name: "host_files_archive missing digest", modify: func(m *archive.Manifest) { delete(m.Artifacts, m.HostFilesArchive) }, wantErr: "host_files_archive:"},
		{name: "missing reverse proxy domain digest", modify: func(m *archive.Manifest) { delete(m.Artifacts, "domains/plan.example.com.conf") }, wantErr: "reverse-proxy domain"},
		{name: "missing reverse proxy stream digest", modify: func(m *archive.Manifest) { delete(m.Artifacts, "stream/plan.example.com.inc") }, wantErr: "reverse-proxy stream"},
		{name: "missing reverse proxy cert digest", modify: func(m *archive.Manifest) { delete(m.Artifacts, "certs/plan-acme/fullchain.pem") }, wantErr: "reverse-proxy cert"},
		{name: "empty manifest db driver rejected", modify: func(m *archive.Manifest) { m.Databases[0].Driver = "" }, wantErr: "configured="},
		{name: "db artifact digest missing", modify: func(m *archive.Manifest) { delete(m.Artifacts, m.Databases[0].ArtifactPath) }, wantErr: "artifact"},
	}

	steps := []config.RestoreStep{
		{Action: config.RestoreActionExtractFiles},
		{Action: config.RestoreActionExtractHostFiles},
		{Action: config.RestoreActionDeployReverseProxy},
		{Action: config.RestoreActionDBImport},
	}
	hostFiles := []string{"etc/plan.conf"}
	sel := reverseProxySelection{
		Domains: []string{"plan.example.com.conf"},
		Streams: []string{"plan.example.com.inc"},
		Certs:   []string{"plan-acme"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m := *validManifest
			m.Artifacts = make(map[string]string, len(baseArtifacts))
			maps.Copy(m.Artifacts, baseArtifacts)
			m.Databases = append([]archive.ManifestDB(nil), validManifest.Databases...)
			if tc.modify != nil {
				tc.modify(&m)
			}
			assertRestoreStepErr(t, validateRestorePlanArtifacts(stack, &m, steps, hostFiles, sel), tc.wantErr, tc.name)
		})
	}
}
