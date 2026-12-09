package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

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
	stack             *config.StackConfig
	manifest          *archive.Manifest
	global            *config.GlobalConfig
	reverseProxyStack *config.StackConfig
	out               io.Writer
	filesFile         *os.File
	hostFile          *os.File
	unpackDir         string
	hostFiles         []string
	hostDAC           []config.HostFileConfig
	reverseProxySel   reverseProxySelection
	ownerRemap        archive.OwnerRemap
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

type restorePlan struct {
	steps           []config.RestoreStep
	hostFiles       []string
	hostDAC         []config.HostFileConfig
	reverseProxySel reverseProxySelection
}

// Restore verifies a single TAR backup container, checks host configuration, and executes declarative restore_steps from conf.d.
func (o *Orchestrator) Restore(ctx context.Context, bundle *validator.Bundle, opts *RestoreOptions) error {
	if err := validateRestoreRequest(ctx, bundle, opts); err != nil {
		return err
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

	stack, ok := rawBundle.StackByName(manifest.StackName)
	if !ok {
		return fmt.Errorf("stack %q is not configured in conf_dir", manifest.StackName)
	}

	plan, planErr := buildRestorePlan(&stack, &manifest, reverseProxyStack, opts)
	if planErr != nil {
		return planErr
	}
	if preflightErr := o.verifyReverseProxyHostPrereqs(ctx, plan.steps, plan.reverseProxySel, reverseProxyStack); preflightErr != nil {
		return preflightErr
	}

	userStatus, userErr := o.SysUser.EnsureUser(ctx, stack.User, stack.StackDir, opts.DryRun)
	if userErr != nil {
		return fmt.Errorf("system user validation failed: %w", userErr)
	}

	remap := archive.NewOwnerRemap(manifest.User, stack.User)
	if opts.DryRun {
		printRestoreDryRun(out, &stack, &manifest, string(userStatus), remap, plan.reverseProxySel, plan.hostFiles, plan.steps)
		return nil
	}
	if remap.Active() {
		writeLine(out, fmt.Sprintf("[restore] stack=%s remapping archive %s", stack.Name, remap.String()))
	}

	willExtractFiles := hasRestoreAction(plan.steps, config.RestoreActionExtractFiles)
	workDir, workErr := o.prepareRestoreWorkDir(ctx, global, opts.ArchivePath, stack.StackDir, manifest.FilesUncompressedBytes, willExtractFiles)
	if workErr != nil {
		return workErr
	}

	unpackDir, mkErr := createWorkSubdir(workDir, fmt.Sprintf("%s%s-*", restoreDirPrefix, stack.Name))
	if mkErr != nil {
		return fmt.Errorf("create restore unpack directory: %w", mkErr)
	}

	rctx := &restoreExecutionContext{
		stack:             &stack,
		manifest:          &manifest,
		global:            global,
		reverseProxyStack: reverseProxyStack,
		out:               out,
		unpackDir:         unpackDir,
		reverseProxySel:   plan.reverseProxySel,
		hostFiles:         plan.hostFiles,
		hostDAC:           plan.hostDAC,
		ownerRemap:        remap,
	}
	execErr := o.runRestoreSequence(ctx, opts.ArchivePath, rctx, plan.steps)
	rmErr := os.RemoveAll(unpackDir)
	return errors.Join(execErr, wrapRemoveErr(rmErr, unpackDir))
}

func validateRestoreRequest(ctx context.Context, bundle *validator.Bundle, opts *RestoreOptions) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("context canceled before restore: %w", err)
	}
	if bundle == nil {
		return errors.New("configuration bundle must not be nil")
	}
	if opts == nil || strings.TrimSpace(opts.ArchivePath) == "" {
		return errors.New("archive path is required for restore")
	}
	return nil
}

func buildRestorePlan(
	stack *config.StackConfig,
	manifest *archive.Manifest,
	reverseProxyStack *config.StackConfig,
	opts *RestoreOptions,
) (restorePlan, error) {
	reverseProxySel, selErr := resolveReverseProxySelection(&stack.ReverseProxy, &manifest.ReverseProxy, opts.ReverseProxyMode, opts.ReverseProxyDomains, opts.ReverseProxyStreams, opts.ReverseProxyCerts)
	if selErr != nil {
		return restorePlan{}, selErr
	}

	selectedHostFiles, hostDAC, hostErr := resolveHostFileRestorePlan(stack.HostFiles, manifest.HostFiles, opts.HostFilesMode)
	if hostErr != nil {
		return restorePlan{}, hostErr
	}

	steps := filterRestoreSteps(effectiveRestoreSteps(stack), opts.OnlySteps, opts.SkipSteps)
	if len(steps) == 0 {
		return restorePlan{}, errors.New("no restore steps selected after filtering")
	}
	if prereqErr := validateReverseProxyRestorePrereqs(steps, reverseProxySel, reverseProxyStack); prereqErr != nil {
		return restorePlan{}, prereqErr
	}
	if artifactErr := validateRestorePlanArtifacts(stack, manifest, steps, selectedHostFiles, reverseProxySel); artifactErr != nil {
		return restorePlan{}, artifactErr
	}

	return restorePlan{
		steps:           steps,
		hostFiles:       selectedHostFiles,
		hostDAC:         hostDAC,
		reverseProxySel: reverseProxySel,
	}, nil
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
	if err := rctx.manifest.ValidateArtifactPath(rctx.manifest.FilesArchive); err != nil {
		return fmt.Errorf("files_archive: %w", err)
	}
	f, err := unpackRoot.Open(filepath.FromSlash(rctx.manifest.FilesArchive))
	if err != nil {
		return fmt.Errorf("open staged files archive %q: %w", rctx.manifest.FilesArchive, err)
	}
	rctx.filesFile = f
	rctx.filesLimit = archive.EffectiveInnerLimit(rctx.manifest.FilesUncompressedBytes, limits.MaxUncompressedBytes)
	stats, valErr := o.Archive.ValidateStackArchiveFile(ctx, f, rctx.manifest.FilesArchive, rctx.filesLimit)
	if valErr != nil {
		return fmt.Errorf("pre-validate stack files: %w", valErr)
	}
	rctx.filesStats = stats
	if !hasRestoreAction(steps, config.RestoreActionExtractFiles) {
		return nil
	}
	rctx.reserveBytes = postUnpackReserveBytes(rctx.global, rctx.stack.StackDir)
	if capErr := checkExtractCapacityFn(ctx, rctx.stack.StackDir, stats, archive.CapacityOptions{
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
	if err := rctx.manifest.ValidateArtifactPath(rctx.manifest.HostFilesArchive); err != nil {
		return fmt.Errorf("host_files_archive: %w", err)
	}
	hf, err := unpackRoot.Open(filepath.FromSlash(rctx.manifest.HostFilesArchive))
	if err != nil {
		return fmt.Errorf("open staged host_files archive %q: %w", rctx.manifest.HostFilesArchive, err)
	}
	rctx.hostFile = hf
	rctx.hostLimit = archive.EffectiveInnerLimit(rctx.manifest.HostFilesUncompressedBytes, limits.MaxUncompressedBytes)
	if valErr := o.Archive.ValidateHostArchiveFile(ctx, hf, rctx.manifest.HostFilesArchive, rctx.hostLimit); valErr != nil {
		return fmt.Errorf("pre-validate host_files: %w", valErr)
	}
	return nil
}
