package lvm

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/cmdexec"
)

type lvmCall struct {
	name string
	args []string
}

type fakeLVMRunner struct {
	failCommands map[string]error
	calls        []lvmCall
	mu           sync.Mutex
}

func (f *fakeLVMRunner) Run(_ context.Context, spec *cmdexec.Spec) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, lvmCall{name: spec.Name, args: slices.Clone(spec.Args)})
	if err, ok := f.failCommands[spec.Name]; ok {
		return err
	}
	return nil
}

func (f *fakeLVMRunner) Output(_ context.Context, _ *cmdexec.Spec) ([]byte, error) {
	return nil, nil
}

func mockFailingStatfs(_ string, _ *syscall.Statfs_t) error {
	return errors.New("simulated statfs error")
}

func mockZeroBlockStatfs(_ string, stat *syscall.Statfs_t) error {
	stat.Bsize = 0
	return nil
}

func mockAlwaysMissingStat(_ string) (os.FileInfo, error) {
	return nil, fs.ErrNotExist
}

func newMockedManager(runner cmdexec.Runner) *Manager {
	return &Manager{
		Runner:           runner,
		ResolvePathFn:    mockResolvedSamePath,
		MountPointStatFn: mockTrustedChainStat,
		VerifyOriginFn:   mockMatchingOrigin,
	}
}

func newFreshSnapshotRunner() *fakeLVMRunner {
	return &fakeLVMRunner{
		failCommands: map[string]error{
			"mountpoint": errors.New("not mounted"),
			"lvs":        errors.New("not present"),
		},
	}
}

func assertLVMScript(t *testing.T, calls []lvmCall, want []string) {
	t.Helper()

	if len(calls) != len(want) {
		t.Fatalf("expected %d calls, got %d (%+v)", len(want), len(calls), calls)
	}
	for i, name := range want {
		if calls[i].name != name {
			t.Fatalf("call[%d] expected %q, got %q", i, name, calls[i].name)
		}
	}
}

func snapshotScript() []string {
	return []string{"mountpoint", "lvs", "lvcreate", "mount"}
}

func assertNoLVMCall(t *testing.T, calls []lvmCall) {
	t.Helper()

	if len(calls) != 0 {
		t.Fatalf("expected no command to run, got %+v", calls)
	}
}

func mockResolvedSamePath(path string) (string, error) {
	return path, nil
}

func mockResolvedOtherPath(_ string) (string, error) {
	return "/home", nil
}

func mockFailingResolvePath(_ string) (string, error) {
	return "", errors.New("simulated resolve error")
}

func mockMatchingOrigin(_, _ string) error {
	return nil
}

func mockDifferingOrigin(_, _ string) error {
	return errors.New("simulated origin mismatch")
}

type fakeMountPointInfo struct {
	sys  any
	mode os.FileMode
}

func (f fakeMountPointInfo) Name() string       { return "chain" }
func (f fakeMountPointInfo) Size() int64        { return 0 }
func (f fakeMountPointInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeMountPointInfo) ModTime() time.Time { return time.Time{} }
func (f fakeMountPointInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeMountPointInfo) Sys() any           { return f.sys }

func mockTrustedChainStat(_ string) (fs.FileInfo, error) {
	return fakeMountPointInfo{mode: fs.ModeDir | 0o755, sys: &syscall.Stat_t{Dev: 1}}, nil
}

func mockForeignOwnerChainStat(_ string) (fs.FileInfo, error) {
	return fakeMountPointInfo{mode: fs.ModeDir | 0o755, sys: &syscall.Stat_t{Dev: 1, Uid: 1001}}, nil
}

func mockGroupWritableChainStat(_ string) (fs.FileInfo, error) {
	return fakeMountPointInfo{mode: fs.ModeDir | 0o775, sys: &syscall.Stat_t{Dev: 1}}, nil
}

func mockOthersWritableChainStat(_ string) (fs.FileInfo, error) {
	return fakeMountPointInfo{mode: fs.ModeDir | 0o757, sys: &syscall.Stat_t{Dev: 1}}, nil
}

func mockFileChainStat(_ string) (fs.FileInfo, error) {
	return fakeMountPointInfo{mode: 0o644, sys: &syscall.Stat_t{Dev: 1}}, nil
}

func mockMissingChainStat(_ string) (fs.FileInfo, error) {
	return nil, errors.New("simulated chain stat error")
}

func mockMetadatalessLstat(_ string) (fs.FileInfo, error) {
	return fakeMountPointInfo{mode: fs.ModeDir}, nil
}

func mockMetadatalessChainStat(_ string) (fs.FileInfo, error) {
	return fakeMountPointInfo{mode: fs.ModeDir}, nil
}

func mockNilMetadataChainStat(_ string) (fs.FileInfo, error) {
	return fakeMountPointInfo{mode: fs.ModeDir, sys: (*syscall.Stat_t)(nil)}, nil
}

func mockCrossedFileSystemChainStat() func(string) (fs.FileInfo, error) {
	calls := 0
	return func(string) (fs.FileInfo, error) {
		calls++
		if calls == 1 {
			return fakeMountPointInfo{mode: fs.ModeDir | 0o755, sys: &syscall.Stat_t{Dev: 1}}, nil
		}
		return fakeMountPointInfo{mode: fs.ModeDir | 0o755, sys: &syscall.Stat_t{Dev: 2}}, nil
	}
}

func mockSplitFileSystemStatfs(path string, stat *syscall.Statfs_t) error {
	if strings.HasSuffix(path, "live") {
		stat.Fsid = fileSystemIDWithWord(1)
		return nil
	}
	stat.Fsid = fileSystemIDWithWord(2)
	return nil
}

func fileSystemIDWithWord(word int32) syscall.Fsid {
	var fsid syscall.Fsid
	reflect.ValueOf(&fsid).Elem().Field(0).Index(0).SetInt(int64(word))
	return fsid
}
