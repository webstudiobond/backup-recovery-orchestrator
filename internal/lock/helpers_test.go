package lock

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"
	"time"
)

func mockFailingFlock(_, _ int) error {
	return errors.New("simulated flock failure")
}

func mockFailingCloseFile(f *os.File) error {
	if err := f.Close(); err != nil {
		return fmt.Errorf("close fixture: %w", err)
	}
	return errors.New("simulated close failure")
}

func mockFailingLstat(_ string) (fs.FileInfo, error) {
	return nil, errors.New("simulated lstat failure")
}

func mockWritableDirLstat(_ string) (fs.FileInfo, error) {
	return fakeLockFileInfo{
		name: "open_dir",
		mode: fs.ModeDir | 0o777,
		sys:  &syscall.Stat_t{Uid: 0},
	}, nil
}

func mockFailingFileStat(_ *os.File) (fs.FileInfo, error) {
	return nil, errors.New("simulated fstat failure")
}

func mockMissingStatSys(_ fs.FileInfo) (*syscall.Stat_t, bool) {
	return nil, false
}

func mockZeroGeteuid() int {
	return 0
}

func mockNegativeGeteuid() int {
	return -1
}

type mockSequentialGeteuid struct {
	remainingMatches int
}

func (m *mockSequentialGeteuid) geteuid() int {
	if m.remainingMatches > 0 {
		m.remainingMatches--
		return os.Geteuid()
	}
	return -1
}

type fakeLockFileInfo struct {
	sys  any
	name string
	mode fs.FileMode
}

func (f fakeLockFileInfo) Name() string       { return f.name }
func (f fakeLockFileInfo) Size() int64        { return 0 }
func (f fakeLockFileInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeLockFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeLockFileInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeLockFileInfo) Sys() any           { return f.sys }
