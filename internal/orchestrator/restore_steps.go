package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/archive"
	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
)

func hasRestoreAction(steps []config.RestoreStep, action string) bool {
	return slices.ContainsFunc(steps, func(step config.RestoreStep) bool {
		return step.Action == action
	})
}

func (o *Orchestrator) executeRestoreStep(ctx context.Context, rctx *restoreExecutionContext, step *config.RestoreStep) error {
	if handled, err := o.executeDataOrInfraStep(ctx, rctx, step); handled {
		return err
	}
	if handled, err := o.executeComposeLifecycleStep(ctx, rctx.stack.ComposeFile, step); handled {
		return err
	}
	return fmt.Errorf("unsupported restore step action %q", step.Action)
}

func (o *Orchestrator) executeDataOrInfraStep(ctx context.Context, rctx *restoreExecutionContext, step *config.RestoreStep) (bool, error) {
	switch step.Action {
	case config.RestoreActionExtractFiles:
		return true, o.executeExtractFilesStep(ctx, rctx)
	case config.RestoreActionApplyDAC:
		if len(rctx.stack.DAC) == 0 {
			return true, nil
		}
		if _, err := o.DAC.ApplyStack(ctx, rctx.stack.StackDir, rctx.stack.User, rctx.stack.DAC, false); err != nil {
			return true, fmt.Errorf("apply stack DAC: %w", err)
		}
		return true, nil
	case config.RestoreActionExtractHostFiles:
		return true, o.restoreHostFiles(ctx, rctx)
	case config.RestoreActionMoveContents:
		return true, moveStackContents(ctx, rctx.stack.StackDir, step.From, step.To)
	case config.RestoreActionDeployReverseProxy:
		return true, deployReverseProxyWithRollback(ctx, o.Docker, o.DAC, rctx.reverseProxyStack, resolveRestoreWorkDir(rctx.global), rctx.unpackDir, rctx.reverseProxySel)
	case config.RestoreActionDBImport:
		return true, o.restoreDatabaseStep(ctx, rctx, step.DatabaseID)
	default:
		return false, nil
	}
}

func (o *Orchestrator) executeExtractFilesStep(ctx context.Context, rctx *restoreExecutionContext) error {
	if rctx.manifest.FilesArchive == "" {
		return errors.New("manifest missing files_archive")
	}
	if rctx.filesFile == nil {
		return errors.New("staged files archive was not prepared")
	}
	if err := o.Archive.ExtractValidatedStackArchiveFile(
		ctx,
		rctx.filesFile,
		rctx.manifest.FilesArchive,
		rctx.stack.StackDir,
		rctx.filesLimit,
		rctx.filesStats,
		archive.CapacityOptions{
			AllowReclaim: true,
			ReserveBytes: rctx.reserveBytes,
		},
		rctx.ownerRemap,
	); err != nil {
		return fmt.Errorf("extract stack files: %w", err)
	}
	return nil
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

func effectiveRestoreSteps(stack *config.StackConfig) []config.RestoreStep {
	if stack != nil && len(stack.RestoreSteps) > 0 {
		return stack.RestoreSteps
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
	stack *config.StackConfig,
	manifest *archive.Manifest,
	userStatus string,
	remap archive.OwnerRemap,
	reverseProxySel reverseProxySelection,
	hostFiles []string,
	steps []config.RestoreStep,
) {
	writeLine(out, fmt.Sprintf("Dry-run restore plan for stack %q (created_at=%s):", stack.Name, manifest.CreatedAt))
	writeLine(out, fmt.Sprintf("  user: %s (uid=%d, gid=%d, status=%s)", stack.User.Name, stack.User.UID, stack.User.GID, userStatus))
	if remap.Active() {
		writeLine(out, "  owner_remap: "+remap.String())
	}
	writeLine(out, "  stack_dir: "+stack.StackDir)
	writeLine(out, fmt.Sprintf("  reverse_proxy_domains: %v | reverse_proxy_streams: %v | reverse_proxy_certs: %v", reverseProxySel.Domains, reverseProxySel.Streams, reverseProxySel.Certs))
	writeLine(out, fmt.Sprintf("  host_files: %v", hostFiles))
	writeLine(out, fmt.Sprintf("  dac_rules: %d", len(stack.DAC)))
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

func validateRestorePlanArtifacts(
	stack *config.StackConfig,
	manifest *archive.Manifest,
	steps []config.RestoreStep,
	hostFiles []string,
	reverseProxySel reverseProxySelection,
) error {
	if hasRestoreAction(steps, config.RestoreActionExtractFiles) {
		if manifest.FilesArchive == "" {
			return errors.New("manifest missing files_archive")
		}
		if err := manifest.ValidateArtifactPath(manifest.FilesArchive); err != nil {
			return fmt.Errorf("files_archive: %w", err)
		}
	}
	if hasRestoreAction(steps, config.RestoreActionExtractHostFiles) && len(hostFiles) > 0 {
		if manifest.HostFilesArchive == "" {
			return errors.New("manifest missing host_files_archive")
		}
		if err := manifest.ValidateArtifactPath(manifest.HostFilesArchive); err != nil {
			return fmt.Errorf("host_files_archive: %w", err)
		}
	}
	if hasRestoreAction(steps, config.RestoreActionDeployReverseProxy) && !reverseProxySel.isEmpty() {
		if err := validateReverseProxyPlanArtifacts(manifest, reverseProxySel); err != nil {
			return err
		}
	}
	for i := range steps {
		if steps[i].Action != config.RestoreActionDBImport {
			continue
		}
		if _, err := resolveStepDatabases(stack.Databases, manifest, steps[i].DatabaseID); err != nil {
			return err
		}
	}
	return nil
}

func validateReverseProxyPlanArtifacts(manifest *archive.Manifest, sel reverseProxySelection) error {
	for _, d := range sel.Domains {
		if err := manifest.ValidateArtifactPath("domains/" + d); err != nil {
			return fmt.Errorf("reverse-proxy domain %q: %w", d, err)
		}
	}
	for _, s := range sel.Streams {
		if err := manifest.ValidateArtifactPath("stream/" + s); err != nil {
			return fmt.Errorf("reverse-proxy stream %q: %w", s, err)
		}
	}
	for _, c := range sel.Certs {
		prefix := "certs/" + c + "/"
		found := false
		for k := range manifest.Artifacts {
			if strings.HasPrefix(k, prefix) {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("reverse-proxy cert %q artifacts are missing from verified manifest digests", c)
		}
	}
	return nil
}

func globalMaxUncompressedBytes(global *config.GlobalConfig) int64 {
	if global == nil {
		return archive.ContainerLimitsFromConfig(0, 0).MaxUncompressedBytes
	}
	return archive.ContainerLimitsFromConfig(global.MaxArchiveGB, global.EffectiveMaxUncompressedGB()).MaxUncompressedBytes
}
