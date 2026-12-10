package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestDefaultRequiredOwnerIsRoot(t *testing.T) {
	owner := defaultRequiredOwner()
	if owner.uid != 0 || owner.gid != 0 {
		t.Fatalf("expected root ownership requirement, got %+v", owner)
	}
}

func TestReadTrustedFileChecksModeAndType(t *testing.T) {
	t.Parallel()

	cases := []struct {
		prepare func(t *testing.T, path string)
		name    string
		errText string
		mode    fs.FileMode
	}{
		{name: "owner read only", mode: 0o400},
		{name: "owner read write", mode: 0o600},
		{name: "group can read", mode: 0o640, errText: "0640"},
		{name: "everyone can read", mode: 0o644, errText: "0644"},
		{name: "others can execute", mode: 0o601, errText: "0601"},
		{name: "symlinked file", prepare: prepareSymlinkedConfigFile, errText: "must not be a symlink"},
		{name: "directory", prepare: prepareConfigDir, errText: "must be a regular file"},
		{name: "named pipe", prepare: prepareConfigFIFO, errText: "must be a regular file"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "config.json")
			if tc.prepare != nil {
				tc.prepare(t, path)
			} else {
				writeTestFile(t, path, "trusted body")
				chmodConfigEntry(t, path, tc.mode)
			}

			data, err := readTrustedFile(path)
			if tc.errText != "" {
				assertTrustedPathError(t, err, path, tc.errText)
				return
			}
			if err != nil {
				t.Fatalf("unexpected error reading %q: %v", path, err)
			}
			if string(data) != "trusted body" {
				t.Fatalf("expected the file content to be returned, got %q", data)
			}
		})
	}
}

func TestVerifyTrustedDirChecksModeAndType(t *testing.T) {
	t.Parallel()

	cases := []struct {
		prepare func(t *testing.T, path string)
		name    string
		errText string
		mode    fs.FileMode
	}{
		{name: "owner only", mode: 0o700},
		{name: "owner read execute", mode: 0o500},
		{name: "group can list", mode: 0o750, errText: "0750"},
		{name: "everyone can list", mode: 0o755, errText: "0755"},
		{name: "others can traverse", mode: 0o701, errText: "0701"},
		{name: "symlinked directory", prepare: prepareSymlinkedConfigDir, errText: "not a symlink"},
		{name: "regular file", prepare: prepareRegularConfigEntry, errText: "real directory"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "conf.d")
			if tc.prepare != nil {
				tc.prepare(t, path)
			} else {
				prepareConfigDir(t, path)
				chmodConfigEntry(t, path, tc.mode)
			}

			err := verifyTrustedDir(path)
			if tc.errText != "" {
				assertTrustedPathError(t, err, path, tc.errText)
				return
			}
			if err != nil {
				t.Fatalf("unexpected error verifying %q: %v", path, err)
			}
		})
	}
}

func TestTrustedPathsReportMissingEntries(t *testing.T) {
	t.Parallel()

	missing := filepath.Join(t.TempDir(), "missing")
	assertTrustedPathError(t, verifyTrustedDir(missing), missing, "stat config directory")

	_, err := readTrustedFile(missing)
	assertTrustedPathError(t, err, missing, "stat config file")
}

func TestTrustedPathsRequireExactOwner(t *testing.T) {
	cases := []struct {
		owner   func() fileOwner
		statSys func(fs.FileInfo) (*syscall.Stat_t, bool)
		name    string
		errText string
	}{
		{name: "foreign uid", owner: foreignUIDOwner},
		{name: "foreign gid", owner: foreignGIDOwner},
		{name: "negative owner", owner: negativeOwner},
		{name: "missing ownership metadata", statSys: missingStatSys, errText: "missing ownership metadata"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			confDir := filepath.Join(root, "conf.d")
			cfgPath := filepath.Join(root, "config.json")
			prepareConfigDir(t, confDir)
			writeTestFile(t, cfgPath, "{}")

			wantText := tc.errText
			origOwner, origStatSys := requiredOwner, statSysFn
			t.Cleanup(func() { requiredOwner, statSysFn = origOwner, origStatSys })
			if tc.owner != nil {
				requiredOwner = tc.owner
				wantText = fmt.Sprintf("expected uid %d gid %d", tc.owner().uid, tc.owner().gid)
			}
			if tc.statSys != nil {
				statSysFn = tc.statSys
			}

			assertTrustedPathError(t, verifyTrustedDir(confDir), confDir, wantText)

			_, err := readTrustedFile(cfgPath)
			assertTrustedPathError(t, err, cfgPath, wantText)
		})
	}
}

func TestReadTrustedFilePropagatesStatFailure(t *testing.T) {
	origFileStat := fileStat
	t.Cleanup(func() { fileStat = origFileStat })
	fileStat = failingFileStat

	path := filepath.Join(t.TempDir(), "config.json")
	writeTestFile(t, path, "{}")

	_, err := readTrustedFile(path)
	assertTrustedPathError(t, err, path, "stat config file")
}

func TestDefaultFileStat(t *testing.T) {
	t.Parallel()

	content := "stat probe body"
	path := filepath.Join(t.TempDir(), "config.json")
	writeTestFile(t, path, content)

	openFile, err := os.Open(filepath.Clean(path))
	if err != nil {
		t.Fatalf("open %q: %v", path, err)
	}

	info, statErr := defaultFileStat(openFile)
	if statErr != nil || info == nil || !info.Mode().IsRegular() || info.Size() != int64(len(content)) {
		t.Fatalf("expected regular file info, got %+v, %v", info, statErr)
	}

	if closeErr := openFile.Close(); closeErr != nil {
		t.Fatalf("close %q: %v", path, closeErr)
	}

	_, closedErr := defaultFileStat(openFile)
	if !errors.Is(closedErr, os.ErrClosed) {
		t.Fatalf("expected closed file error, got %v", closedErr)
	}
}

func TestReadTrustedFilePropagatesFileFailures(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	writeTestFile(t, path, "{}")

	cases := []struct {
		name     string
		open     func(string, int, fs.FileMode) (*os.File, error)
		stat     func(*os.File) (fs.FileInfo, error)
		wantText []string
	}{
		{name: "open failure", open: failingOpenFile, wantText: []string{"open config file", "simulated open failure"}},
		{name: "read failure", open: writeOnlyOpenFile, wantText: []string{"read config file"}},
		{name: "close failure joins the primary error", open: closedOpenFile, stat: failingFileStat, wantText: []string{"stat config file", "close config file"}},
	}

	origOpen, origStat := osOpenFile, fileStat
	t.Cleanup(func() { osOpenFile, fileStat = origOpen, origStat })

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			osOpenFile, fileStat = tc.open, origStat
			if tc.stat != nil {
				fileStat = tc.stat
			}

			data, err := readTrustedFile(path)
			if data != nil || err == nil {
				t.Fatalf("expected no data and an error, got %q, %v", data, err)
			}
			for _, want := range tc.wantText {
				assertTrustedPathError(t, err, path, want)
			}
		})
	}
}
