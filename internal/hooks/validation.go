package hooks

import (
	"fmt"
	"strings"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
	"github.com/webstudiobond/backup-recovery-orchestrator/internal/identifier"
	"github.com/webstudiobond/backup-recovery-orchestrator/internal/safepath"
)

// ValidateHooks validates every configured hook step across pre-dump, pre-snapshot, and post-snapshot phases,
// requiring remove_path and wait_for_file targets to stay inside stackDir.
func ValidateHooks(stackDir string, hooks *config.HooksConfig) error {
	if hooks == nil {
		return nil
	}
	for i := range hooks.PreDump {
		if err := validateHookStep("pre_dump", stackDir, &hooks.PreDump[i]); err != nil {
			return err
		}
	}
	for i := range hooks.PreSnapshot {
		if err := validateHookStep("pre_snapshot", stackDir, &hooks.PreSnapshot[i]); err != nil {
			return err
		}
	}
	for i := range hooks.PostSnapshot {
		if err := validateHookStep("post_snapshot", stackDir, &hooks.PostSnapshot[i]); err != nil {
			return err
		}
	}
	return nil
}

func validateHookStep(phase, stackDir string, step *config.HookStep) error {
	switch step.Action {
	case hookActionRemovePath, hookActionWaitForFile:
		return validateFilesystemHook(phase, stackDir, step)
	case hookActionComposeKill:
		if err := identifier.Validate(step.Service, "service"); err != nil {
			return hookStepError(phase, step, err)
		}
		if !isStandardLinuxSignal(step.Signal) {
			return fmt.Errorf("%s %s hook: signal %q must be a standard Linux signal name with an optional SIG prefix", phase, step.Action, step.Signal)
		}
	case hookActionComposeExec, hookActionComposeRun:
		if err := identifier.Validate(step.Service, "service"); err != nil {
			return hookStepError(phase, step, err)
		}
		if len(step.Command) == 0 {
			return fmt.Errorf("%s %s hook requires command", phase, step.Action)
		}
	default:
		return fmt.Errorf("%s hook has unsupported action %q", phase, step.Action)
	}
	return nil
}

func validateFilesystemHook(phase, stackDir string, step *config.HookStep) error {
	if err := safepath.ValidateAbsPath(step.Path, "path"); err != nil {
		return hookStepError(phase, step, err)
	}
	if _, _, err := resolvePathWithinStack(stackDir, step.Action, step.Path); err != nil {
		return hookStepError(phase, step, err)
	}
	if step.Action == hookActionWaitForFile && step.TimeoutSec <= 0 {
		return fmt.Errorf("%s %s hook requires positive timeout_sec", phase, step.Action)
	}
	return nil
}

func hookStepError(phase string, step *config.HookStep, err error) error {
	return fmt.Errorf("%s %s hook: %w", phase, step.Action, err)
}

func isStandardLinuxSignal(signal string) bool {
	for _, r := range signal {
		if (r < 'A' || r > 'Z') && (r < 'a' || r > 'z') && (r < '0' || r > '9') {
			return false
		}
	}
	switch strings.TrimPrefix(strings.ToUpper(signal), "SIG") {
	case "HUP", "INT", "QUIT", "ILL", "TRAP", "ABRT", "BUS", "FPE", "KILL", "USR1", "SEGV", "USR2", "PIPE", "ALRM",
		"TERM", "STKFLT", "CONT", "STOP", "TSTP", "TTIN", "TTOU", "URG", "XCPU", "XFSZ", "VTALRM", "PROF", "WINCH", "IO", "PWR", "SYS":
		return true
	default:
		return false
	}
}
