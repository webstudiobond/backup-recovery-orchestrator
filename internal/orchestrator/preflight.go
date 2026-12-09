package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
)

func (o *Orchestrator) warnBackupHostAccountDrift(ctx context.Context, out io.Writer, targets []config.StackConfig) {
	for i := range targets {
		st := &targets[i]
		if err := o.SysUser.VerifyExistingUser(ctx, st.User); err != nil {
			writeLine(out, fmt.Sprintf(
				"[backup-warn] stack=%s host_account=%v (manifest records configured uid/gid; owner remap on restore may skip files; run 'bro dac' or fix host account)",
				st.Name, err,
			))
		}
	}
}

func (o *Orchestrator) verifyReverseProxyHostPrereqs(
	ctx context.Context,
	steps []config.RestoreStep,
	sel reverseProxySelection,
	reverseProxyStack *config.StackConfig,
) error {
	if sel.isEmpty() || !hasRestoreAction(steps, config.RestoreActionDeployReverseProxy) {
		return nil
	}
	if reverseProxyStack == nil || reverseProxyStack.ReverseProxyProvider == nil {
		return errors.New("reverse-proxy preflight failed: global reverse_proxy_stack provider is required")
	}

	dirInfo, dirErr := os.Stat(reverseProxyStack.StackDir)
	if dirErr != nil {
		return fmt.Errorf("reverse-proxy preflight failed for stack %q: stack_dir %q check failed: %w", reverseProxyStack.Name, reverseProxyStack.StackDir, dirErr)
	}
	if !dirInfo.IsDir() {
		return fmt.Errorf("reverse-proxy preflight failed for stack %q: stack_dir %q is not a directory", reverseProxyStack.Name, reverseProxyStack.StackDir)
	}

	if strings.TrimSpace(reverseProxyStack.ComposeFile) == "" {
		return fmt.Errorf("reverse-proxy preflight failed for stack %q: compose_file is required", reverseProxyStack.Name)
	}
	composeInfo, composeErr := os.Stat(reverseProxyStack.ComposeFile)
	if composeErr != nil {
		return fmt.Errorf("reverse-proxy preflight failed for stack %q: compose_file %q check failed: %w", reverseProxyStack.Name, reverseProxyStack.ComposeFile, composeErr)
	}
	if !composeInfo.Mode().IsRegular() {
		return fmt.Errorf("reverse-proxy preflight failed for stack %q: compose_file %q is not a regular file", reverseProxyStack.Name, reverseProxyStack.ComposeFile)
	}

	if err := o.SysUser.VerifyExistingUser(ctx, reverseProxyStack.User); err != nil {
		return fmt.Errorf("reverse-proxy preflight failed for stack %q: host account check failed: %w", reverseProxyStack.Name, err)
	}
	return nil
}
