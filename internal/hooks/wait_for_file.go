package hooks

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"
)

func (r *Runner) waitForFile(ctx context.Context, stackDir, path string, timeout time.Duration) error {
	if timeout <= 0 {
		return errors.New("wait_for_file timeout must be positive")
	}

	absRoot, relPath, err := resolvePathWithinStack(stackDir, hookActionWaitForFile, path)
	if err != nil {
		return err
	}

	interval := r.PollInterval
	if interval <= 0 {
		interval = defaultWaitPollInterval
	}

	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	for {
		ready, readyErr := readyWithinStackRoot(absRoot, relPath, path)
		if readyErr != nil {
			return readyErr
		}
		if ready {
			return nil
		}

		timer := time.NewTimer(interval)
		select {
		case <-waitCtx.Done():
			timer.Stop()
			return fmt.Errorf("timed out waiting for %q after %s: %w", path, timeout, waitCtx.Err())
		case <-timer.C:
		}
	}
}

func readyWithinStackRoot(absRoot, relPath, origPath string) (bool, error) {
	root, openErr := openRoot(absRoot)
	if openErr != nil {
		return false, fmt.Errorf("open stack_dir %q: %w", absRoot, openErr)
	}

	info, statErr := rootStat(root, relPath)
	closeErr := rootClose(root)
	if statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) && closeErr == nil {
			return false, nil
		}
		return false, errors.Join(fmt.Errorf("wait_for_file %q: %w", origPath, statErr), closeErr)
	}
	if closeErr != nil {
		return false, fmt.Errorf("close stack_dir %q: %w", absRoot, closeErr)
	}
	return !info.IsDir(), nil
}
