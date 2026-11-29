package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/archive"
	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
	"github.com/webstudiobond/backup-recovery-orchestrator/internal/validator"
)

// Restore mode constants control auxiliary asset deployment strategies for reverse-proxy and host-level files during recovery.
const (
	RestoreModeNone = "none"
	RestoreModeAll  = "all"
)

// RestoreOptions configures single-stack point-in-time disaster recovery and explicit reverse-proxy/host asset selection.
type RestoreOptions struct {
	Out                 io.Writer
	ArchivePath         string
	ReverseProxyMode    string
	HostFilesMode       string
	ReverseProxyDomains []string
	ReverseProxyStreams []string
	ReverseProxyCerts   []string
	SkipSteps           []string
	OnlySteps           []string
	DryRun              bool
}

type restoreExecutionContext struct {
	manifest          *archive.Manifest
	global            *config.GlobalConfig
	reverseProxyStack *config.StackConfig
	out               io.Writer
	filesFile         *os.File
	hostFile          *os.File
	unpackDir         string
	hostFiles         []string
	reverseProxySel   reverseProxySelection
	filesLimit        int64
	hostLimit         int64
	filesStats        archive.StackTarStats
	reserveBytes      uint64
}

var checkExtractCapacityFn = archive.CheckExtractCapacity

func (r *restoreExecutionContext) closeFiles() error {
	var errs []error
	if r.filesFile != nil {
		if err := fileClose(r.filesFile); err != nil {
			errs = append(errs, fmt.Errorf("close validated files archive: %w", err))
		}
		r.filesFile = nil
	}
	if r.hostFile != nil {
		if err := fileClose(r.hostFile); err != nil {
			errs = append(errs, fmt.Errorf("close validated host_files archive: %w", err))
		}
		r.hostFile = nil
	}
	return errors.Join(errs...)
}

// Restore verifies a single TAR backup container, checks UID/GID safety, and executes declarative restore_steps.
func (o *Orchestrator) Restore(ctx context.Context, bundle *validator.Bundle, opts *RestoreOptions) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("context canceled before restore: %w", err)
	}
	if bundle == nil {
		return errors.New("configuration bundle must not be nil")
	}
	if opts == nil || strings.TrimSpace(opts.ArchivePath) == "" {
		return errors.New("archive path is required for restore")
	}
	out := resolveWriter(opts.Out)
	rawBundle := bundle.Config()
	global := &rawBundle.Global
	reverseProxyStack := rawBundle.ReverseProxyStack()

	limits := archive.ContainerLimitsFromConfig(global.MaxArchiveGB, global.EffectiveMaxUncompressedGB())
	manifest, verifyErr := o.verifyRestoreContainer(ctx, opts.ArchivePath, limits, opts.DryRun)
	if verifyErr != nil {
		return verifyErr
	}
	if manifest.Kind == archive.SelfBackupKind {
		return errors.New("self-backup archives are reference-only and cannot be restored via 'bro restore'")
	}

	reverseProxySel, selErr := resolveReverseProxySelection(&manifest.ReverseProxy, opts.ReverseProxyMode, opts.ReverseProxyDomains, opts.ReverseProxyStreams, opts.ReverseProxyCerts)
	if selErr != nil {
		return selErr
	}

	selectedHostFiles, hostErr := resolveHostFileTargets(manifest.HostFiles, opts.HostFilesMode)
	if hostErr != nil {
		return hostErr
	}

	steps := filterRestoreSteps(effectiveRestoreSteps(&manifest), opts.OnlySteps, opts.SkipSteps)
	if len(steps) == 0 {
		return errors.New("no restore steps selected after filtering")
	}
	if prereqErr := validateReverseProxyRestorePrereqs(steps, reverseProxySel, reverseProxyStack); prereqErr != nil {
		return prereqErr
	}

	userStatus, userErr := o.SysUser.EnsureUser(ctx, manifest.User, manifest.StackDir, opts.DryRun)
	if userErr != nil {
		return fmt.Errorf("system user validation failed: %w", userErr)
	}

	if opts.DryRun {
		printRestoreDryRun(out, &manifest, string(userStatus), reverseProxySel, selectedHostFiles, steps)
		return nil
	}

	willExtractFiles := hasRestoreAction(steps, config.RestoreActionExtractFiles)
	workDir, workErr := o.prepareRestoreWorkDir(ctx, global, opts.ArchivePath, manifest.StackDir, manifest.FilesUncompressedBytes, willExtractFiles)
	if workErr != nil {
		return workErr
	}

	unpackDir, mkErr := createWorkSubdir(workDir, fmt.Sprintf("%s%s-*", restoreDirPrefix, manifest.StackName))
	if mkErr != nil {
		return fmt.Errorf("create restore unpack directory: %w", mkErr)
	}

	rctx := &restoreExecutionContext{
		manifest:          &manifest,
		global:            global,
		reverseProxyStack: reverseProxyStack,
		out:               out,
		unpackDir:         unpackDir,
		reverseProxySel:   reverseProxySel,
		hostFiles:         selectedHostFiles,
	}
	execErr := o.runRestoreSequence(ctx, opts.ArchivePath, rctx, steps)
	rmErr := os.RemoveAll(unpackDir)
	return errors.Join(execErr, wrapRemoveErr(rmErr, unpackDir))
}

func (o *Orchestrator) verifyRestoreContainer(
	ctx context.Context,
	archivePath string,
	limits archive.ContainerLimits,
	dryRun bool,
) (archive.Manifest, error) {
	var (
		manifest archive.Manifest
		err      error
	)
	if dryRun {
		manifest, err = o.Archive.VerifyContainerWithLimits(ctx, archivePath, limits)
	} else {
		manifest, err = archive.VerifyContainerWithLimits(ctx, archivePath, limits)
	}
	if err != nil {
		return archive.Manifest{}, fmt.Errorf("verify archive %q: %w", archivePath, err)
	}
	return manifest, nil
}

func (o *Orchestrator) prepareRestoreWorkDir(
	ctx context.Context,
	global *config.GlobalConfig,
	archivePath string,
	stackDir string,
	filesUncompressedBytes int64,
	willExtractFiles bool,
) (string, error) {
	workDir := resolveRestoreWorkDir(global)
	if err := validateRestoreWorkDirSeparation(workDir, stackDir); err != nil {
		return "", err
	}
	if err := pruneStaleWorkDirs(workDir); err != nil {
		return "", fmt.Errorf("prepare restore work directory: %w", err)
	}
	if err := o.checkRestoreFreeSpace(ctx, global, archivePath, workDir, stackDir, filesUncompressedBytes, willExtractFiles); err != nil {
		return "", err
	}
	return workDir, nil
}

func hasRestoreAction(steps []config.RestoreStep, action string) bool {
	return slices.ContainsFunc(steps, func(step config.RestoreStep) bool {
		return step.Action == action
	})
}

func (o *Orchestrator) runRestoreSequence(
	ctx context.Context,
	archivePath string,
	rctx *restoreExecutionContext,
	steps []config.RestoreStep,
) (err error) {
	limits := archive.ContainerLimitsFromConfig(rctx.global.MaxArchiveGB, rctx.global.EffectiveMaxUncompressedGB())
	if unpackErr := archive.UnpackContainerWithLimits(ctx, archivePath, rctx.unpackDir, limits); unpackErr != nil {
		return fmt.Errorf("unpack container %q: %w", archivePath, unpackErr)
	}

	defer func() {
		if closeErr := rctx.closeFiles(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()

	if prepErr := o.prepareValidatedRestorePayloads(ctx, rctx, limits, steps); prepErr != nil {
		return prepErr
	}

	for idx := range steps {
		step := &steps[idx]
		writeLine(rctx.out, fmt.Sprintf("[restore %d/%d] action=%s", idx+1, len(steps), step.Action))
		if stepErr := o.executeRestoreStep(ctx, rctx, step); stepErr != nil {
			return fmt.Errorf("restore step[%d] (%s): %w", idx, step.Action, stepErr)
		}
	}
	return nil
}

func (o *Orchestrator) prepareValidatedRestorePayloads(
	ctx context.Context,
	rctx *restoreExecutionContext,
	limits archive.ContainerLimits,
	steps []config.RestoreStep,
) error {
	wantFiles := rctx.manifest.FilesArchive != ""
	wantHost := rctx.manifest.HostFilesArchive != "" && len(rctx.hostFiles) > 0
	if !wantFiles && !wantHost {
		return nil
	}

	unpackRoot, openErr := osOpenRoot(filepath.Clean(rctx.unpackDir))
	if openErr != nil {
		return fmt.Errorf("open restore unpack directory %q: %w", rctx.unpackDir, openErr)
	}

	prepErr := o.openAndValidateInnerArchives(ctx, unpackRoot, rctx, limits, steps, wantFiles, wantHost)
	return errors.Join(prepErr, rootClose(unpackRoot))
}

func (o *Orchestrator) openAndValidateInnerArchives(
	ctx context.Context,
	unpackRoot *os.Root,
	rctx *restoreExecutionContext,
	limits archive.ContainerLimits,
	steps []config.RestoreStep,
	wantFiles bool,
	wantHost bool,
) error {
	if wantFiles {
		if err := o.openAndValidateFilesArchive(ctx, unpackRoot, rctx, limits, steps); err != nil {
			return err
		}
	}
	if wantHost {
		return o.openAndValidateHostArchive(ctx, unpackRoot, rctx, limits)
	}
	return nil
}

func (o *Orchestrator) openAndValidateFilesArchive(
	ctx context.Context,
	unpackRoot *os.Root,
	rctx *restoreExecutionContext,
	limits archive.ContainerLimits,
	steps []config.RestoreStep,
) error {
	f, err := unpackRoot.Open(filepath.FromSlash(rctx.manifest.FilesArchive))
	if err != nil {
		return fmt.Errorf("open staged files archive %q: %w", rctx.manifest.FilesArchive, err)
	}
	rctx.filesFile = f
	rctx.filesLimit = effectiveInnerExtractLimit(rctx.manifest.FilesUncompressedBytes, limits.MaxUncompressedBytes)
	stats, valErr := o.Archive.ValidateStackArchiveFile(ctx, f, rctx.manifest.FilesArchive, rctx.filesLimit)
	if valErr != nil {
		return fmt.Errorf("pre-validate stack files: %w", valErr)
	}
	rctx.filesStats = stats
	if !hasRestoreAction(steps, config.RestoreActionExtractFiles) {
		return nil
	}
	rctx.reserveBytes = postUnpackReserveBytes(rctx.global, rctx.manifest.StackDir)
	if capErr := checkExtractCapacityFn(ctx, rctx.manifest.StackDir, stats, archive.CapacityOptions{
		AllowReclaim: true,
		ReserveBytes: rctx.reserveBytes,
	}); capErr != nil {
		return fmt.Errorf("pre-check stack extract capacity: %w", capErr)
	}
	return nil
}

func (o *Orchestrator) openAndValidateHostArchive(
	ctx context.Context,
	unpackRoot *os.Root,
	rctx *restoreExecutionContext,
	limits archive.ContainerLimits,
) error {
	hf, err := unpackRoot.Open(filepath.FromSlash(rctx.manifest.HostFilesArchive))
	if err != nil {
		return fmt.Errorf("open staged host_files archive %q: %w", rctx.manifest.HostFilesArchive, err)
	}
	rctx.hostFile = hf
	rctx.hostLimit = effectiveInnerExtractLimit(rctx.manifest.HostFilesUncompressedBytes, limits.MaxUncompressedBytes)
	if valErr := o.Archive.ValidateHostArchiveFile(ctx, hf, rctx.manifest.HostFilesArchive, rctx.hostLimit); valErr != nil {
		return fmt.Errorf("pre-validate host_files: %w", valErr)
	}
	return nil
}

func (o *Orchestrator) executeRestoreStep(ctx context.Context, rctx *restoreExecutionContext, step *config.RestoreStep) error {
	if handled, err := o.executeDataOrInfraStep(ctx, rctx, step); handled {
		return err
	}
	if handled, err := o.executeComposeLifecycleStep(ctx, rctx.manifest.ComposeFile, step); handled {
		return err
	}
	return fmt.Errorf("unsupported restore step action %q", step.Action)
}

func (o *Orchestrator) executeDataOrInfraStep(ctx context.Context, rctx *restoreExecutionContext, step *config.RestoreStep) (bool, error) {
	switch step.Action {
	case config.RestoreActionExtractFiles:
		if rctx.manifest.FilesArchive == "" {
			return true, errors.New("manifest missing files_archive")
		}
		if rctx.filesFile != nil {
			if err := o.Archive.ExtractValidatedStackArchiveFile(
				ctx,
				rctx.filesFile,
				rctx.manifest.FilesArchive,
				rctx.manifest.StackDir,
				rctx.filesLimit,
				rctx.filesStats,
				archive.CapacityOptions{
					AllowReclaim: true,
					ReserveBytes: rctx.reserveBytes,
				},
			); err != nil {
				return true, fmt.Errorf("extract stack files: %w", err)
			}
			return true, nil
		}
		filesTar := filepath.Join(rctx.unpackDir, rctx.manifest.FilesArchive)
		limit := effectiveInnerExtractLimit(rctx.manifest.FilesUncompressedBytes, globalMaxUncompressedBytes(rctx.global))
		if err := o.Archive.ExtractStackFilesCleanSlateWithLimits(ctx, filesTar, rctx.manifest.StackDir, limit); err != nil {
			return true, fmt.Errorf("extract stack files: %w", err)
		}
		return true, nil
	case config.RestoreActionApplyDAC:
		if len(rctx.manifest.DAC) == 0 {
			return true, nil
		}
		if _, err := o.DAC.ApplyStack(ctx, rctx.manifest.StackDir, rctx.manifest.User, rctx.manifest.DAC, false); err != nil {
			return true, fmt.Errorf("apply stack DAC: %w", err)
		}
		return true, nil
	case config.RestoreActionExtractHostFiles:
		return true, o.restoreHostFiles(ctx, rctx)
	case config.RestoreActionMoveContents:
		return true, moveStackContents(ctx, rctx.manifest.StackDir, step.From, step.To)
	case config.RestoreActionDeployReverseProxy:
		return true, deployReverseProxyWithRollback(ctx, o.Docker, o.DAC, rctx.reverseProxyStack, resolveRestoreWorkDir(rctx.global), rctx.unpackDir, rctx.reverseProxySel)
	case config.RestoreActionDBImport:
		return true, o.restoreDatabaseStep(ctx, rctx, step.DatabaseID)
	default:
		return false, nil
	}
}

func (o *Orchestrator) executeComposeLifecycleStep(ctx context.Context, composeFile string, step *config.RestoreStep) (bool, error) {
	switch step.Action {
	case config.RestoreActionComposeDown:
		if _, err := os.Stat(composeFile); errors.Is(err, os.ErrNotExist) {
			return true, nil
		}
		if err := o.Docker.Down(ctx, composeFile); err != nil {
			return true, fmt.Errorf("compose down: %w", err)
		}
		return true, nil
	case config.RestoreActionComposeUp:
		if err := o.Docker.Up(ctx, composeFile, step.Services...); err != nil {
			return true, fmt.Errorf("compose up: %w", err)
		}
		return true, nil
	case config.RestoreActionWaitHealthy:
		timeout := time.Duration(step.TimeoutSec) * time.Second
		if err := o.Docker.WaitHealthy(ctx, composeFile, step.Services, timeout); err != nil {
			return true, fmt.Errorf("wait healthy: %w", err)
		}
		return true, nil
	case config.RestoreActionComposeRestart:
		if err := o.Docker.Restart(ctx, composeFile, step.Services...); err != nil {
			return true, fmt.Errorf("compose restart: %w", err)
		}
		return true, nil
	case config.RestoreActionComposeExec, config.RestoreActionComposeRun:
		return true, o.executeComposeRestoreCommand(ctx, composeFile, step)
	default:
		return false, nil
	}
}

func (o *Orchestrator) executeComposeRestoreCommand(ctx context.Context, composeFile string, step *config.RestoreStep) error {
	cmdArgs := step.Command
	if len(cmdArgs) == 0 {
		cmdArgs = step.Args
	}
	if step.Action == config.RestoreActionComposeExec {
		if err := o.Docker.Exec(ctx, composeFile, step.Service, nil, cmdArgs, nil, nil); err != nil {
			return fmt.Errorf("compose exec %s: %w", step.Service, err)
		}
		return nil
	}
	if err := o.Docker.Run(ctx, composeFile, step.Service, nil, cmdArgs, nil, nil); err != nil {
		return fmt.Errorf("compose run %s: %w", step.Service, err)
	}
	return nil
}

func effectiveRestoreSteps(manifest *archive.Manifest) []config.RestoreStep {
	if len(manifest.RestoreSteps) > 0 {
		return manifest.RestoreSteps
	}
	return []config.RestoreStep{
		{Action: config.RestoreActionComposeDown},
		{Action: config.RestoreActionExtractFiles},
		{Action: config.RestoreActionApplyDAC},
		{Action: config.RestoreActionExtractHostFiles},
		{Action: config.RestoreActionDeployReverseProxy},
		{Action: config.RestoreActionComposeUp},
		{Action: config.RestoreActionWaitHealthy},
	}
}

func filterRestoreSteps(steps []config.RestoreStep, only, skip []string) []config.RestoreStep {
	filtered := make([]config.RestoreStep, 0, len(steps))
	for i := range steps {
		action := steps[i].Action
		if len(only) > 0 && !slices.Contains(only, action) {
			continue
		}
		if len(skip) > 0 && slices.Contains(skip, action) {
			continue
		}
		filtered = append(filtered, steps[i])
	}
	return filtered
}

func printRestoreDryRun(
	out io.Writer,
	manifest *archive.Manifest,
	userStatus string,
	reverseProxySel reverseProxySelection,
	hostFiles []string,
	steps []config.RestoreStep,
) {
	writeLine(out, fmt.Sprintf("Dry-run restore plan for stack %q (created_at=%s):", manifest.StackName, manifest.CreatedAt))
	writeLine(out, fmt.Sprintf("  user: %s (uid=%d, gid=%d, status=%s)", manifest.User.Name, manifest.User.UID, manifest.User.GID, userStatus))
	writeLine(out, "  stack_dir: "+manifest.StackDir)
	writeLine(out, fmt.Sprintf("  reverse_proxy_domains: %v | reverse_proxy_streams: %v | reverse_proxy_certs: %v", reverseProxySel.Domains, reverseProxySel.Streams, reverseProxySel.Certs))
	writeLine(out, fmt.Sprintf("  host_files: %v", hostFiles))
	writeLine(out, fmt.Sprintf("  dac_rules: %d", len(manifest.DAC)))
	writeLine(out, "  steps:")
	for idx := range steps {
		step := &steps[idx]
		writeLine(out, fmt.Sprintf("    %d. %s (service=%s services=%v db=%s)", idx+1, step.Action, step.Service, step.Services, step.DatabaseID))
	}
}

func validateReverseProxyRestorePrereqs(
	steps []config.RestoreStep,
	reverseProxySel reverseProxySelection,
	reverseProxyStack *config.StackConfig,
) error {
	if reverseProxySel.isEmpty() {
		return nil
	}
	for i := range steps {
		if steps[i].Action != config.RestoreActionDeployReverseProxy {
			continue
		}
		if reverseProxyStack == nil || reverseProxyStack.ReverseProxyProvider == nil {
			return errors.New("global reverse_proxy_stack provider is required to deploy reverse-proxy assets")
		}
		return nil
	}
	return nil
}

func globalMaxUncompressedBytes(global *config.GlobalConfig) int64 {
	if global == nil {
		return archive.ContainerLimitsFromConfig(0, 0).MaxUncompressedBytes
	}
	return archive.ContainerLimitsFromConfig(global.MaxArchiveGB, global.EffectiveMaxUncompressedGB()).MaxUncompressedBytes
}

func effectiveInnerExtractLimit(declaredBytes, fallbackMax int64) int64 {
	if declaredBytes > 0 && declaredBytes < fallbackMax {
		return declaredBytes
	}
	return fallbackMax
}
