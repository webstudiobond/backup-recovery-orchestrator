// Package database implements online containerized database export and restoration drivers.
package database

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/cmdexec"
	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
	"github.com/webstudiobond/backup-recovery-orchestrator/internal/docker"
)

// Engine orchestrates zstd-compressed database dumps and restores across configured database drivers.
type Engine struct {
	Docker *docker.Client
	Runner cmdexec.Runner
}

type resolvedCreds struct {
	User     string
	Database string
	Password string
}

// NewEngine creates a database engine backed by the given command runner and Docker Compose client.
func NewEngine(runner cmdexec.Runner, dockerClient *docker.Client) *Engine {
	if runner == nil {
		runner = cmdexec.OSRunner{}
	}
	if dockerClient == nil {
		dockerClient = docker.NewClient(runner)
	}
	return &Engine{
		Docker: dockerClient,
		Runner: runner,
	}
}

type pipeReader interface {
	io.Reader
	CloseWithError(error) error
}

type pipeWriter interface {
	io.Writer
	CloseWithError(error) error
}

func defaultPipe() (pipeReader, pipeWriter) {
	return io.Pipe()
}

func defaultCloseFile(f *os.File) error {
	if err := f.Close(); err != nil {
		return fmt.Errorf("close file: %w", err)
	}
	return nil
}

var (
	newPipe   = defaultPipe
	closeFile = defaultCloseFile
)

type boundedDumpWriter struct {
	w     io.Writer
	n     int64
	limit int64
}

func (w *boundedDumpWriter) Write(p []byte) (int, error) {
	if w.limit > 0 && int64(len(p)) > w.limit-w.n {
		return 0, fmt.Errorf("database dump exceeds maximum allowed uncompressed size of %d bytes", w.limit)
	}
	written, err := w.w.Write(p)
	w.n += int64(written)
	if err != nil {
		return written, fmt.Errorf("write database dump stream: %w", err)
	}
	return written, nil
}

type limitedDumpReader struct {
	r         io.Reader
	remaining int64
	limit     int64
}

func (l *limitedDumpReader) Read(p []byte) (int, error) {
	if l.remaining <= 0 {
		var probe [1]byte
		n, err := l.r.Read(probe[:])
		if n > 0 {
			return 0, fmt.Errorf("decompressed database dump exceeds maximum allowed size of %d bytes", l.limit)
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return 0, fmt.Errorf("read decompressed database dump tail: %w", err)
		}
		return 0, io.EOF
	}
	if int64(len(p)) > l.remaining {
		p = p[:l.remaining]
	}
	n, err := l.r.Read(p)
	l.remaining -= int64(n)
	if errors.Is(err, io.EOF) {
		return n, io.EOF
	}
	if err != nil {
		return n, fmt.Errorf("read decompressed database dump: %w", err)
	}
	return n, nil
}

func effectiveRestoreLimit(maxBytes int64) int64 {
	if maxBytes > 0 {
		return maxBytes
	}
	return int64(config.DefaultMaxUncompressedGB) << 30
}

// DumpToFile exports a database stream, compresses it on the fly with zstd into outPath,
// and returns the uncompressed SQL dump byte count.
func (e *Engine) DumpToFile(ctx context.Context, composeFile string, db *config.DatabaseConfig, zstdLevel int, outPath string) (int64, error) {
	return e.DumpToFileWithLimit(ctx, composeFile, db, zstdLevel, outPath, 0)
}

// DumpToFileWithLimit exports a database stream up to maxBytes uncompressed, compresses it on the fly with zstd
// into outPath, and returns the uncompressed SQL dump byte count.
func (e *Engine) DumpToFileWithLimit(
	ctx context.Context,
	composeFile string,
	db *config.DatabaseConfig,
	zstdLevel int,
	outPath string,
	maxBytes int64,
) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, fmt.Errorf("context canceled before dumping database %q: %w", db.ID, err)
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o700); err != nil {
		return 0, fmt.Errorf("create database staging directory: %w", err)
	}

	outFile, err := os.OpenFile(filepath.Clean(outPath), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, fmt.Errorf("create database dump file %q: %w", outPath, err)
	}

	dumpCtx, cancelDump := context.WithCancel(ctx)
	defer cancelDump()

	limit := effectiveRestoreLimit(maxBytes)
	pr, pw := newPipe()
	var (
		dumpErr      error
		zstdErr      error
		writtenBytes int64
		wg           sync.WaitGroup
	)
	wg.Add(2)

	go func() {
		defer wg.Done()
		bw := &boundedDumpWriter{w: pw, limit: limit}
		dumpErr = e.dumpStream(dumpCtx, composeFile, db, bw)
		writtenBytes = bw.n
		if dumpErr != nil {
			cancelDump()
		}
		if closeErr := pw.CloseWithError(dumpErr); closeErr != nil && dumpErr == nil {
			dumpErr = closeErr
		}
	}()

	go func() {
		defer wg.Done()
		zstdErr = e.Runner.Run(dumpCtx, &cmdexec.Spec{
			Name:   cmdexec.BinZstd,
			Args:   []string{fmt.Sprintf("-%d", zstdLevel), "-q"},
			Stdin:  pr,
			Stdout: outFile,
		})
		if closeErr := pr.CloseWithError(zstdErr); closeErr != nil && zstdErr == nil {
			zstdErr = closeErr
		}
	}()

	wg.Wait()
	closeFileErr := closeFile(outFile)
	if closeFileErr != nil {
		closeFileErr = fmt.Errorf("close database dump file %q: %w", outPath, closeFileErr)
	}

	if combinedErr := errors.Join(dumpErr, zstdErr, closeFileErr); combinedErr != nil {
		if rmErr := os.Remove(outPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return 0, errors.Join(combinedErr, fmt.Errorf("remove partial dump %q: %w", outPath, rmErr))
		}
		return 0, combinedErr
	}

	info, statErr := os.Stat(outPath)
	if statErr != nil {
		return 0, fmt.Errorf("stat database dump %q: %w", outPath, statErr)
	}
	if info.Size() == 0 {
		return 0, fmt.Errorf("database %q produced an empty dump archive %q", db.ID, outPath)
	}
	return writtenBytes, nil
}

// RestoreFromFile decompresses a zstd database archive and streams it directly into the target container.
func (e *Engine) RestoreFromFile(ctx context.Context, composeFile string, db *config.DatabaseConfig, dumpPath string) error {
	return e.RestoreFromFileWithLimit(ctx, composeFile, db, dumpPath, 0)
}

// RestoreFromFileWithLimit decompresses a zstd database archive up to maxBytes uncompressed and streams it to the container.
func (e *Engine) RestoreFromFileWithLimit(
	ctx context.Context,
	composeFile string,
	db *config.DatabaseConfig,
	dumpPath string,
	maxBytes int64,
) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("context canceled before restoring database %q: %w", db.ID, err)
	}

	inFile, err := os.Open(filepath.Clean(dumpPath))
	if err != nil {
		return fmt.Errorf("open database dump %q: %w", dumpPath, err)
	}

	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()

	limit := effectiveRestoreLimit(maxBytes)
	pr, pw := newPipe()
	var (
		zstdErr   error
		importErr error
		wg        sync.WaitGroup
	)
	wg.Add(2)

	go func() {
		defer wg.Done()
		zstdErr = e.Runner.Run(streamCtx, &cmdexec.Spec{
			Name:   cmdexec.BinZstd,
			Args:   []string{"-dc"},
			Stdin:  inFile,
			Stdout: pw,
		})
		if closeErr := pw.CloseWithError(zstdErr); closeErr != nil && zstdErr == nil {
			zstdErr = closeErr
		}
	}()

	go func() {
		defer wg.Done()
		bounded := &limitedDumpReader{r: pr, remaining: limit, limit: limit}
		importErr = e.importStream(streamCtx, composeFile, db, bounded)
		if importErr != nil {
			cancelStream()
		}
		if closeErr := pr.CloseWithError(importErr); closeErr != nil && importErr == nil {
			importErr = closeErr
		}
	}()

	wg.Wait()
	closeFileErr := closeFile(inFile)
	if closeFileErr != nil {
		closeFileErr = fmt.Errorf("close database dump %q: %w", dumpPath, closeFileErr)
	}
	return errors.Join(zstdErr, importErr, closeFileErr)
}

const (
	secretsSourceContainer = "container"
	secretsSourceHost      = "host"
)

type dbDriverOps struct {
	dump    func(*Engine, context.Context, string, *config.DatabaseConfig, io.Writer) error
	restore func(*Engine, context.Context, string, *config.DatabaseConfig, io.Reader) error
}

var databaseDrivers = map[string]dbDriverOps{
	driverPostgres: {dump: (*Engine).dumpPostgres, restore: (*Engine).importPostgres},
	driverMariaDB:  {dump: (*Engine).dumpMariaDB, restore: (*Engine).importMariaDB},
	driverWPCLI:    {dump: (*Engine).dumpWPCLI, restore: (*Engine).importWPCLI},
}

func (e *Engine) dumpStream(ctx context.Context, composeFile string, db *config.DatabaseConfig, stdout io.Writer) error {
	ops, ok := databaseDrivers[db.Driver]
	if !ok {
		return fmt.Errorf("unsupported database driver %q", db.Driver)
	}
	return ops.dump(e, ctx, composeFile, db, stdout)
}

func (e *Engine) importStream(ctx context.Context, composeFile string, db *config.DatabaseConfig, stdin io.Reader) error {
	ops, ok := databaseDrivers[db.Driver]
	if !ok {
		return fmt.Errorf("unsupported database driver %q", db.Driver)
	}
	return ops.restore(e, ctx, composeFile, db, stdin)
}

func (e *Engine) execWithSecrets(
	ctx context.Context,
	composeFile string,
	db *config.DatabaseConfig,
	containerScript string,
	passEnvKey string,
	directCmdBuilder func(creds resolvedCreds) []string,
	stdin io.Reader,
	stdout io.Writer,
) error {
	if db.Secrets != nil && db.Secrets.Source == secretsSourceContainer {
		args := []string{
			"sh", "-c", containerScript, "_",
			db.Secrets.UserFile,
			db.DBUser,
			db.Secrets.DBFile,
			db.DBName,
			db.Secrets.PasswordFile,
			db.Host,
		}
		if err := e.Docker.Exec(ctx, composeFile, db.Service, nil, args, stdin, stdout); err != nil {
			return fmt.Errorf("docker exec %s (%s): %w", db.Service, db.ID, err)
		}
		return nil
	}

	creds, err := readHostCreds(db)
	if err != nil {
		return err
	}

	var env []string
	if creds.Password != "" {
		env = []string{passEnvKey + "=" + creds.Password}
	}

	cmdArgs := directCmdBuilder(creds)
	if execErr := e.Docker.Exec(ctx, composeFile, db.Service, env, cmdArgs, stdin, stdout); execErr != nil {
		return fmt.Errorf("docker exec %s (%s): %w", db.Service, db.ID, execErr)
	}
	return nil
}

func readHostCreds(db *config.DatabaseConfig) (resolvedCreds, error) {
	creds := resolvedCreds{
		User:     db.DBUser,
		Database: db.DBName,
	}
	if db.Secrets == nil || db.Secrets.Source != secretsSourceHost {
		return creds, nil
	}

	var err error
	if db.Secrets.UserFile != "" {
		creds.User, err = readSecretValue(db.Secrets.UserFile)
		if err != nil {
			return resolvedCreds{}, err
		}
	}
	if db.Secrets.DBFile != "" {
		creds.Database, err = readSecretValue(db.Secrets.DBFile)
		if err != nil {
			return resolvedCreds{}, err
		}
	}
	if db.Secrets.PasswordFile != "" {
		creds.Password, err = readSecretValue(db.Secrets.PasswordFile)
		if err != nil {
			return resolvedCreds{}, err
		}
	}
	return creds, nil
}

func readSecretValue(path string) (string, error) {
	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return "", fmt.Errorf("read secret file %q: %w", path, err)
	}
	return strings.TrimRight(string(raw), "\r\n"), nil
}
