package database

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/cmdexec"
	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
	"github.com/webstudiobond/backup-recovery-orchestrator/internal/docker"
)

func TestNewEngineDefaults(t *testing.T) {
	t.Parallel()

	eng := NewEngine(nil, nil)
	if eng.Runner == nil || eng.Docker == nil {
		t.Fatalf("expected defaults initialized, got runner=%v, docker=%v", eng.Runner, eng.Docker)
	}
}

func TestDumpAndRestoreDrivers(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	composeFile := "/home/app/docker-compose.yaml"

	cases := []struct {
		name           string
		id             string
		driver         string
		service        string
		host           string
		dbUser         string
		dbName         string
		wantDumpMatch  string
		wantImportTerm string
		useContainer   bool
	}{
		{name: "postgres container secrets", id: "pg-main", driver: driverPostgres, service: "pg", host: "/var/run/postgresql", useContainer: true, wantDumpMatch: "pg_dump", wantImportTerm: "psql"},
		{name: "mariadb container secrets", id: "maria-sec", driver: driverMariaDB, service: "db", useContainer: true, wantDumpMatch: "mariadb-dump", wantImportTerm: "/run/secrets/db_auth"},
		{name: "mariadb direct args", id: "maria-direct", driver: driverMariaDB, service: "db", dbUser: "appuser", dbName: "appdb", wantDumpMatch: "mariadb-dump", wantImportTerm: "appuser"},
		{name: "wp-cli driver", id: "wp", driver: driverWPCLI, service: "wp", wantDumpMatch: "export", wantImportTerm: "import"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dbCfg := config.DatabaseConfig{
				ID:      tc.id,
				Driver:  tc.driver,
				Service: tc.service,
				Host:    tc.host,
				DBUser:  tc.dbUser,
				DBName:  tc.dbName,
			}
			if tc.useContainer {
				secretsRoot := "/run/secrets"
				dbCfg.Secrets = &config.DBSecretsConfig{
					UserFile:     path.Join(secretsRoot, "db_user"),
					DBFile:       path.Join(secretsRoot, "db_name"),
					PasswordFile: path.Join(secretsRoot, "db_auth"),
				}
			}

			runner := &fakeDBRunner{dumpBytes: []byte("CREATE TABLE t(id int);")}
			engine := NewEngine(runner, docker.NewClient(runner))
			outDir := t.TempDir()
			fileName := dbCfg.ID + ".sql.zst"
			outPath := filepath.Join(outDir, fileName)

			n, err := engine.DumpToFile(ctx, composeFile, &dbCfg, 6, outPath)
			if err != nil {
				t.Fatalf("DumpToFile error: %v", err)
			}
			if n != int64(len("CREATE TABLE t(id int);")) {
				t.Fatalf("DumpToFile uncompressed bytes = %d, want %d", n, len("CREATE TABLE t(id int);"))
			}

			dirRoot, openErr := os.OpenRoot(outDir)
			if openErr != nil {
				t.Fatalf("open root %q: %v", outDir, openErr)
			}
			defer func() {
				if closeErr := dirRoot.Close(); closeErr != nil {
					t.Errorf("close root: %v", closeErr)
				}
			}()

			rawDump, readErr := dirRoot.ReadFile(fileName)
			if readErr != nil {
				t.Fatalf("read dump file: %v", readErr)
			}
			if string(rawDump) != "CREATE TABLE t(id int);" {
				t.Fatalf("unexpected dump file payload: %q", string(rawDump))
			}

			if !containsArgFragment(runner.calls, tc.wantDumpMatch) {
				t.Fatalf("expected dump call containing %q, calls=%+v", tc.wantDumpMatch, runner.calls)
			}

			runner.calls = nil
			assertDriverRestoreWithLimit(ctx, t, engine, runner, composeFile, &dbCfg, outPath, tc.wantImportTerm, int64(len(rawDump)))
		})
	}
}

func assertDriverRestoreWithLimit(
	ctx context.Context,
	t *testing.T,
	engine *Engine,
	runner *fakeDBRunner,
	composeFile string,
	dbCfg *config.DatabaseConfig,
	outPath string,
	wantImportTerm string,
	rawLen int64,
) {
	t.Helper()

	if err := engine.RestoreFromFile(ctx, composeFile, dbCfg, outPath); err != nil {
		t.Fatalf("RestoreFromFile error: %v", err)
	}
	if !containsArgFragment(runner.calls, wantImportTerm) {
		t.Fatalf("expected restore call containing %q, calls=%+v", wantImportTerm, runner.calls)
	}
	if err := engine.RestoreFromFileWithLimit(ctx, composeFile, dbCfg, outPath, rawLen); err != nil {
		t.Fatalf("RestoreFromFileWithLimit exact error: %v", err)
	}
	if err := engine.RestoreFromFileWithLimit(ctx, composeFile, dbCfg, outPath, 4); err == nil || !strings.Contains(err.Error(), "exceeds maximum allowed size") {
		t.Fatalf("expected size limit error, got %v", err)
	}
	limitedOut := filepath.Join(filepath.Dir(outPath), dbCfg.ID+"_limited.sql.zst")
	if _, dumpLimErr := engine.DumpToFileWithLimit(ctx, composeFile, dbCfg, 6, limitedOut, 4); dumpLimErr == nil || !strings.Contains(dumpLimErr.Error(), "exceeds maximum allowed uncompressed size") {
		t.Fatalf("expected dump size limit error, got %v", dumpLimErr)
	}
	if _, statErr := os.Stat(limitedOut); !os.IsNotExist(statErr) {
		t.Fatalf("expected over-limit dump %q to be removed, statErr=%v", limitedOut, statErr)
	}
	bw := &boundedDumpWriter{w: errWriter{}, limit: 16}
	if _, bwErr := bw.Write([]byte("abc")); bwErr == nil || !strings.Contains(bwErr.Error(), "write database dump stream") {
		t.Fatalf("expected boundedDumpWriter error, got %v", bwErr)
	}
}

type errWriter struct{}

func (errWriter) Write([]byte) (int, error) {
	return 0, errors.New("underlying dump pipe failure")
}

func TestDumpAndRestoreErrors(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	composeFile := "/home/app/docker-compose.yaml"
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	cases := []struct {
		ctx         context.Context
		name        string
		failOnCmd   string
		driver      string
		errContains string
		dumpBytes   []byte
		isRestore   bool
		checkClean  bool
	}{
		{ctx: ctx, name: "empty dump removes output", dumpBytes: nil, errContains: "empty dump"},
		{ctx: ctx, name: "zstd failure cleans partial dump", dumpBytes: []byte("sql"), failOnCmd: "zstd", checkClean: true, errContains: "simulated failure"},
		{ctx: canceledCtx, name: "canceled dump", errContains: "context canceled"},
		{ctx: canceledCtx, name: "canceled restore", isRestore: true, errContains: "context canceled"},
		{ctx: ctx, name: "missing restore dump file", isRestore: true, errContains: "open database dump"},
		{ctx: ctx, name: "restore import failure", driver: "oracle", isRestore: true, errContains: "unsupported database driver"},
		{ctx: ctx, name: "unsupported driver", driver: "oracle", errContains: "unsupported database driver"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			runner := &fakeDBRunner{
				dumpBytes: tc.dumpBytes,
				failOnCmd: tc.failOnCmd,
			}
			engine := NewEngine(runner, docker.NewClient(runner))
			target := filepath.Join(t.TempDir(), "test.sql.zst")

			driver := tc.driver
			if driver == "" {
				driver = "postgres"
			}
			db := config.DatabaseConfig{ID: "db", Driver: driver, Service: "svc"}

			var err error
			if tc.isRestore {
				if tc.name == "restore import failure" {
					if writeErr := os.WriteFile(target, []byte("zstd_dump_data"), 0o600); writeErr != nil {
						t.Fatalf("write restore fixture failed: %v", writeErr)
					}
				}
				err = engine.RestoreFromFile(tc.ctx, composeFile, &db, target)
			} else {
				_, err = engine.DumpToFile(tc.ctx, composeFile, &db, 6, target)
			}

			if err == nil || !strings.Contains(err.Error(), tc.errContains) {
				t.Fatalf("expected error containing %q, got %v", tc.errContains, err)
			}
			if tc.checkClean {
				if _, statErr := os.Stat(target); !os.IsNotExist(statErr) {
					t.Fatalf("expected partial dump %q to be removed", target)
				}
			}
		})
	}
}

func TestDumpToFileOSFailures(t *testing.T) {
	t.Parallel()

	runner := &fakeDBRunner{dumpBytes: []byte("CREATE TABLE dummy(id int);")}
	engine := NewEngine(runner, docker.NewClient(runner))
	dbCfg := &config.DatabaseConfig{ID: "dummy", Driver: "wp-cli", Service: "wp"}

	tmpFile := filepath.Join(t.TempDir(), "regular_file")
	if err := os.WriteFile(tmpFile, []byte("data"), 0o600); err != nil {
		t.Fatalf("write temp file: %v", err)
	}
	invalidPath := filepath.Join(tmpFile, "sub", "dump.sql.zst")
	if _, err := engine.DumpToFile(context.Background(), "/compose.yaml", dbCfg, 6, invalidPath); err == nil || !strings.Contains(err.Error(), "create database staging directory") {
		t.Fatalf("expected staging directory creation error, got %v", err)
	}

	existingDir := t.TempDir()
	if _, err := engine.DumpToFile(context.Background(), "/compose.yaml", dbCfg, 6, existingDir); err == nil || !strings.Contains(err.Error(), "create database dump file") {
		t.Fatalf("expected file open error, got %v", err)
	}

	lockedParent := t.TempDir()
	partialTarget := filepath.Join(lockedParent, "partial.sql.zst")

	removeFailRunner := &fakeDBRunner{
		dumpBytes: []byte("sql data"),
		onRun: func(_ *cmdexec.Spec) {
			if rmErr := os.Remove(partialTarget); rmErr != nil {
				t.Errorf("remove: %v", rmErr)
			}
			if mkdirErr := os.Mkdir(partialTarget, 0o700); mkdirErr != nil {
				t.Errorf("mkdir target: %v", mkdirErr)
			}
			if writeErr := os.WriteFile(filepath.Join(partialTarget, "child_file"), []byte("data"), 0o600); writeErr != nil {
				t.Errorf("write child: %v", writeErr)
			}
		},
		failAll: true,
	}
	_, err := NewEngine(removeFailRunner, docker.NewClient(removeFailRunner)).DumpToFile(context.Background(), "/compose.yaml", dbCfg, 6, partialTarget)
	if err == nil || !strings.Contains(err.Error(), "remove partial dump") {
		t.Fatalf("expected remove partial dump error, got %v", err)
	}

	statDir := t.TempDir()
	statTarget := filepath.Join(statDir, "vanished.sql.zst")
	statFailRunner := &fakeDBRunner{
		dumpBytes: []byte("valid table"),
		onRun: func(_ *cmdexec.Spec) {
			if rmErr := os.Remove(statTarget); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				t.Errorf("remove: %v", rmErr)
			}
		},
	}
	_, err = NewEngine(statFailRunner, docker.NewClient(statFailRunner)).DumpToFile(context.Background(), "/compose.yaml", dbCfg, 6, statTarget)
	if err == nil || !strings.Contains(err.Error(), "stat database dump") {
		t.Fatalf("expected stat database dump error, got %v", err)
	}
}

func TestExecWithSecretsErrors(t *testing.T) {
	t.Parallel()

	failingRunner := &fakeDBRunner{failAll: true}
	engine := NewEngine(failingRunner, docker.NewClient(failingRunner))

	cases := []struct {
		name       string
		user       string
		wantErrMsg string
		hasSecrets bool
	}{
		{name: "container source exec failure", wantErrMsg: "docker exec db", hasSecrets: true},
		{name: "direct exec failure", user: "user", wantErrMsg: "docker exec db", hasSecrets: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := config.DatabaseConfig{
				ID:      tc.name,
				Service: "db",
				DBUser:  tc.user,
			}
			if tc.hasSecrets {
				db.Secrets = &config.DBSecretsConfig{
					PasswordFile: path.Join("/run", "secrets", "db_token"),
				}
			}
			err := engine.execWithSecrets(context.Background(), "/compose.yaml", &db, "echo test", func() []string {
				return []string{"cmd"}
			}, nil, nil)
			if err == nil || !strings.Contains(err.Error(), tc.wantErrMsg) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErrMsg, err)
			}
		})
	}
}

func TestImportStreamUnsupportedDriver(t *testing.T) {
	t.Parallel()

	engine := NewEngine(&fakeDBRunner{}, nil)
	db := &config.DatabaseConfig{Driver: "unsupported_drv"}
	if err := engine.importStream(context.Background(), "/compose.yaml", db, nil); err == nil {
		t.Fatalf("expected unsupported driver error")
	}
}

func TestPipeAndFileCloseErrors(t *testing.T) {
	origPipe := newPipe
	origClose := closeFile
	t.Cleanup(func() {
		newPipe = origPipe
		closeFile = origClose
	})

	cases := []struct {
		name        string
		pipeSetup   func() (pipeReader, pipeWriter)
		closeSetup  func(*os.File) error
		errContains string
		isRestore   bool
	}{
		{
			name:        "dump pipe writer close error",
			pipeSetup:   mockWriterFailingPipe,
			errContains: "pipe writer close failure",
		},
		{
			name:        "dump pipe reader close error",
			pipeSetup:   mockReaderFailingPipe,
			errContains: "pipe reader close failure",
		},
		{
			name:        "dump file close error",
			closeSetup:  mockFailingCloseFile,
			errContains: "close database dump file",
		},
		{
			name:        "restore pipe writer close error",
			pipeSetup:   mockWriterFailingPipe,
			errContains: "pipe writer close failure",
			isRestore:   true,
		},
		{
			name:        "restore pipe reader close error",
			pipeSetup:   mockReaderFailingPipe,
			errContains: "pipe reader close failure",
			isRestore:   true,
		},
		{
			name:        "restore file close error",
			closeSetup:  mockFailingCloseFile,
			errContains: "close database dump",
			isRestore:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			newPipe = origPipe
			closeFile = origClose
			if tc.pipeSetup != nil {
				newPipe = tc.pipeSetup
			}
			if tc.closeSetup != nil {
				closeFile = tc.closeSetup
			}

			runner := &fakeDBRunner{dumpBytes: []byte("CREATE TABLE t(id int);")}
			engine := NewEngine(runner, docker.NewClient(runner))
			dbCfg := &config.DatabaseConfig{ID: "db-pipe", Driver: "mariadb", Service: "db"}
			target := filepath.Join(t.TempDir(), "target.sql.zst")

			var err error
			if tc.isRestore {
				if writeErr := os.WriteFile(target, []byte("zstd_data"), 0o600); writeErr != nil {
					t.Fatalf("write restore fixture failed: %v", writeErr)
				}
				err = engine.RestoreFromFile(context.Background(), "/compose.yaml", dbCfg, target)
			} else {
				_, err = engine.DumpToFile(context.Background(), "/compose.yaml", dbCfg, 6, target)
			}

			if err == nil || !strings.Contains(err.Error(), tc.errContains) {
				t.Fatalf("expected error containing %q, got %v", tc.errContains, err)
			}
		})
	}

	closedFile, openErr := os.CreateTemp(t.TempDir(), "already-closed")
	if openErr != nil {
		t.Fatalf("create temp: %v", openErr)
	}
	if closeErr := closedFile.Close(); closeErr != nil {
		t.Fatalf("close temp: %v", closeErr)
	}
	if err := defaultCloseFile(closedFile); err == nil {
		t.Fatalf("expected error closing already closed file")
	}
}

type failingDumpReader struct {
	err error
}

func (f *failingDumpReader) Read([]byte) (int, error) {
	return 0, f.err
}

func TestLimitedDumpReaderEdges(t *testing.T) {
	t.Parallel()

	buf := make([]byte, 8)
	failTail := &limitedDumpReader{r: &failingDumpReader{err: errors.New("tail failure")}, remaining: 0, limit: 4}
	if _, err := failTail.Read(buf); err == nil || !strings.Contains(err.Error(), "read decompressed database dump tail") {
		t.Fatalf("expected tail error, got %v", err)
	}
	failMid := &limitedDumpReader{r: &failingDumpReader{err: errors.New("mid failure")}, remaining: 4, limit: 4}
	if _, err := failMid.Read(buf); err == nil || !strings.Contains(err.Error(), "read decompressed database dump") {
		t.Fatalf("expected mid read error, got %v", err)
	}
}

func TestContainerSecretsScriptAndOpenFileRestore(t *testing.T) {
	t.Parallel()

	pgProbe := buildPostgresContainerScript("--no-owner --no-acl", `sh -c 'printf "%s|%s" "${PGPASSWORD:-}" "$*"' _`)
	mariaProbe := buildMariaContainerScript("--quick", `sh -c 'printf "%s|%s" "${MYSQL_PWD:-}" "$*"' _`)

	secDir := t.TempDir()
	uFile := filepath.Join(secDir, "u.sec")
	dFile := filepath.Join(secDir, "d.sec")
	pFile := filepath.Join(secDir, "p.sec")
	for _, item := range []struct {
		path string
		body string
	}{
		{path: uFile, body: "sec_user\r\n"},
		{path: dFile, body: "sec_db\r\n"},
		{path: pFile, body: "sec_pass\r\n"},
	} {
		if err := os.WriteFile(item.path, []byte(item.body), 0o600); err != nil {
			t.Fatalf("write secret %q: %v", item.path, err)
		}
	}

	cases := []struct {
		name    string
		script  string
		uFile   string
		uFall   string
		dFile   string
		dFall   string
		pFile   string
		host    string
		wantOut string
		wantErr bool
	}{
		{
			name:    "postgres secrets with crlf and socket host",
			script:  pgProbe,
			uFile:   uFile,
			dFile:   dFile,
			pFile:   pFile,
			host:    "/var/run/postgresql",
			wantOut: "sec_pass|-d sec_db -U sec_user -h /var/run/postgresql --no-owner --no-acl",
		},
		{
			name:    "mariadb secrets with crlf and host",
			script:  mariaProbe,
			uFile:   uFile,
			dFile:   dFile,
			pFile:   pFile,
			host:    "db.internal.example",
			wantOut: "sec_pass|-u sec_user -h db.internal.example --quick sec_db",
		},
		{
			name:    "postgres empty secrets use fallback values",
			script:  pgProbe,
			uFall:   "fb_user",
			dFall:   "fb_db",
			wantOut: "|-d fb_db -U fb_user --no-owner --no-acl",
		},
		{
			name:    "missing secret file aborts immediately under set -eu",
			script:  pgProbe,
			uFile:   filepath.Join(secDir, "missing.sec"),
			dFall:   "fb_db",
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var stdout bytes.Buffer
			cmd := exec.CommandContext(context.Background(), "/bin/sh")
			cmd.Args = append(cmd.Args, "-c", tc.script, "_", tc.uFile, tc.uFall, tc.dFile, tc.dFall, tc.pFile, tc.host)
			cmd.Stdout = &stdout
			err := cmd.Run()
			if (err != nil) != tc.wantErr {
				t.Fatalf("sh execution err = %v, wantErr = %v (out=%q)", err, tc.wantErr, stdout.String())
			}
			if !tc.wantErr && stdout.String() != tc.wantOut {
				t.Fatalf("stdout = %q, want %q", stdout.String(), tc.wantOut)
			}
		})
	}

	engine := NewEngine(&fakeDBRunner{}, nil)
	dbCfg := &config.DatabaseConfig{ID: "open_db", Driver: "mariadb", Service: "db"}
	if err := engine.RestoreFromOpenFileWithLimit(context.Background(), "/compose.yaml", dbCfg, nil, "nil.sql.zst", 1024); err == nil || !strings.Contains(err.Error(), "must not be nil") {
		t.Fatalf("expected nil file error, got %v", err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := engine.RestoreFromOpenFileWithLimit(canceledCtx, "/compose.yaml", dbCfg, nil, "canceled.sql.zst", 1024); err == nil || !strings.Contains(err.Error(), "context canceled") {
		t.Fatalf("expected context canceled error, got %v", err)
	}
}
