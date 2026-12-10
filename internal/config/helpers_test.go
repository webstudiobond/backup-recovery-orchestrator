package config

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

func TestMain(m *testing.M) {
	requiredOwner = currentUserOwner
	os.Exit(m.Run())
}

func currentUserOwner() fileOwner {
	return fileOwner{uid: os.Geteuid(), gid: os.Getegid()}
}

func loadTestBundle(ctx context.Context, t *testing.T, baseDir string) (Bundle, error) {
	t.Helper()

	global, err := loadGlobalFromDir(ctx, baseDir)
	if err != nil {
		return Bundle{}, err
	}
	return loadBundleFromDir(ctx, baseDir, &global)
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir %q: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %q: %v", path, err)
	}
}

func newConfigDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	chmodConfigEntry(t, dir, 0o700)
	return dir
}

func chmodConfigEntry(t *testing.T, path string, mode fs.FileMode) {
	t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("chmod %q: %v", path, err)
	}
}

func prepareConfigSymlink(t *testing.T, link, target string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink %q -> %q: %v", link, target, err)
	}
}

func prepareSymlinkedConfigFile(t *testing.T, path string) {
	t.Helper()
	target := path + ".target.json"
	writeTestFile(t, target, "{}")
	prepareConfigSymlink(t, path, target)
}

func prepareSymlinkedConfigDir(t *testing.T, path string) {
	t.Helper()
	target := path + ".target"
	prepareConfigDir(t, target)
	prepareConfigSymlink(t, path, target)
}

func prepareConfigDir(t *testing.T, path string) {
	t.Helper()
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatalf("mkdir %q: %v", path, err)
	}
}

func prepareConfigFIFO(t *testing.T, path string) {
	t.Helper()
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatalf("mkfifo %q: %v", path, err)
	}
}

func prepareRegularConfigEntry(t *testing.T, path string) {
	t.Helper()
	writeTestFile(t, path, "not a directory")
}

func foreignUIDOwner() fileOwner {
	return fileOwner{uid: os.Geteuid() + 1, gid: os.Getegid()}
}

func foreignGIDOwner() fileOwner {
	return fileOwner{uid: os.Geteuid(), gid: os.Getegid() + 1}
}

func negativeOwner() fileOwner {
	return fileOwner{uid: -1, gid: -1}
}

func failingFileStat(_ *os.File) (fs.FileInfo, error) {
	return nil, errors.New("simulated fstat failure")
}

func failingOpenFile(_ string, _ int, _ fs.FileMode) (*os.File, error) {
	return nil, errors.New("simulated open failure")
}

func closedOpenFile(path string, flag int, perm fs.FileMode) (*os.File, error) {
	file, err := os.OpenFile(filepath.Clean(path), flag, perm)
	if err != nil {
		return nil, err
	}
	if closeErr := file.Close(); closeErr != nil {
		return nil, closeErr
	}
	return file, nil
}

func writeOnlyOpenFile(path string, _ int, _ fs.FileMode) (*os.File, error) {
	return os.OpenFile(filepath.Clean(path), os.O_WRONLY, 0)
}

func missingStatSys(_ fs.FileInfo) (*syscall.Stat_t, bool) {
	return nil, false
}

func assertTrustedPathError(t *testing.T, err error, path, wantText string) {
	t.Helper()

	if err == nil {
		t.Fatalf("expected %q to be rejected, got nil error", path)
	}
	if !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), wantText) {
		t.Fatalf("expected error naming %q and containing %q, got %v", path, wantText, err)
	}
}

func openConfigTree(t *testing.T, path string) *os.Root {
	t.Helper()
	root, err := os.OpenRoot(path)
	if err != nil {
		t.Fatalf("open tree %q: %v", path, err)
	}
	t.Cleanup(func() {
		if closeErr := root.Close(); closeErr != nil {
			t.Errorf("close tree %q: %v", path, closeErr)
		}
	})
	return root
}

func copyConfigTree(t *testing.T, source, target string) {
	t.Helper()

	sourceRoot := openConfigTree(t, source)
	targetRoot := openConfigTree(t, target)

	walkErr := filepath.WalkDir(source, func(walkPath string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, relErr := filepath.Rel(source, walkPath)
		if relErr != nil {
			return relErr
		}
		if rel == "." {
			return nil
		}
		if entry.IsDir() {
			return targetRoot.Mkdir(rel, 0o700)
		}
		data, readErr := sourceRoot.ReadFile(rel)
		if readErr != nil {
			return readErr
		}
		return targetRoot.WriteFile(rel, data, 0o600)
	})
	if walkErr != nil {
		t.Fatalf("copy tree %q to %q: %v", source, target, walkErr)
	}
}

func assertAlphaStack(t *testing.T, bundle *Bundle, stack *StackConfig) {
	t.Helper()

	if stack.Name != "app-alpha" || !stack.Enabled {
		t.Fatalf("unexpected app-alpha identity/enabled state: %+v", *stack)
	}
	if stack.StackDir != "/home/app-alpha" || stack.ComposeFile != "/home/app-alpha/docker-compose.yaml" {
		t.Fatalf("unexpected default paths: dir=%q compose=%q", stack.StackDir, stack.ComposeFile)
	}
	if stack.ZstdLevel != 1 || stack.Retention.LocalCount != 1 || stack.Retention.RemoteCount != 5 {
		t.Fatalf("unexpected app-alpha overrides: zstd=%d retention=%+v", stack.ZstdLevel, stack.Retention)
	}
	if !slices.Equal(stack.Destinations, []string{"cloud-primary", "s3-archive"}) {
		t.Fatalf("unexpected app-alpha destinations: %v", stack.Destinations)
	}
	if got := stack.RemoteCountFor(&bundle.Global.Destinations[0]); got != 14 {
		t.Fatalf("expected cloud-primary remote_count 14 (destination override), got %d", got)
	}
	if got := stack.RemoteCountFor(&bundle.Global.Destinations[1]); got != 2 {
		t.Fatalf("expected s3-archive remote_count 2 (stack remote_overrides), got %d", got)
	}
	assertAlphaAssets(t, stack)
}

func assertAlphaAssets(t *testing.T, stack *StackConfig) {
	t.Helper()

	expectedExcludes := []string{"*.tmp", "postgres/*", "logs/*"}
	if !slices.Equal(stack.Files.Excludes, expectedExcludes) {
		t.Fatalf("expected additive excludes %v, got %v", expectedExcludes, stack.Files.Excludes)
	}
	if len(stack.DAC) != 3 || stack.DAC[1].Owner != "root:stack" || stack.DAC[1].DirMode != "0750" || stack.DAC[1].FileMode != "0440" {
		t.Fatalf("unexpected additive DAC rules: %+v", stack.DAC)
	}
	if len(stack.HostFiles) != 2 ||
		stack.HostFiles[0].Path != "/etc/cron.d/svc-app-alpha" ||
		stack.HostFiles[1].Path != "/etc/logrotate.d/app-alpha" {
		t.Fatalf("unexpected host_files: %+v", stack.HostFiles)
	}
	if len(stack.Databases) != 1 || stack.Databases[0].Secrets == nil {
		t.Fatalf("expected inherited database with secrets, got %+v", stack.Databases)
	}
	if len(stack.RestoreSteps) != 9 {
		t.Fatalf("expected 9 inherited restore steps, got %d", len(stack.RestoreSteps))
	}
}

func assertBetaStack(t *testing.T, stack *StackConfig) {
	t.Helper()

	if stack.Enabled {
		t.Fatalf("expected app-beta stack disabled")
	}
	if len(stack.ReverseProxy.ACMENames) != 2 || len(stack.ReverseProxy.DomainConfs) != 2 || len(stack.ReverseProxy.StreamConfs) != 1 {
		t.Fatalf("expected multi-domain and stream reverse_proxy assets, got %+v", stack.ReverseProxy)
	}
	if len(stack.Hooks.PreSnapshot) != 3 || len(stack.Hooks.PostSnapshot) != 1 {
		t.Fatalf("unexpected app-beta hooks: %+v", stack.Hooks)
	}
	if !stack.Files.NoWildcardsMatchSlash {
		t.Fatalf("expected no_wildcards_match_slash enabled on app-beta")
	}
}
