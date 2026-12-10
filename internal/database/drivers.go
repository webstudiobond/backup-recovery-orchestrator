package database

import (
	"context"
	"fmt"
	"io"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
)

func containerSecretsScript(passwordEnvVar, body string) string {
	return `set -eu
cr="$(printf '\r')"
u="$(cat "$1")"; u="${u%"$cr"}"
d="$(cat "$2")"; d="${d%"$cr"}"
p="$(cat "$3")"; p="${p%"$cr"}"; export ` + passwordEnvVar + `="$p"
h="$4"
` + body
}

type dbDriverOps struct {
	dump        func(*Engine, context.Context, string, *config.DatabaseConfig, io.Writer) error
	restore     func(*Engine, context.Context, string, *config.DatabaseConfig, io.Reader) error
	usesSecrets bool
}

var databaseDrivers = map[string]dbDriverOps{
	driverPostgres: {dump: (*Engine).dumpPostgres, restore: (*Engine).importPostgres, usesSecrets: true},
	driverMariaDB:  {dump: (*Engine).dumpMariaDB, restore: (*Engine).importMariaDB, usesSecrets: true},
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
	stdin io.Reader,
	stdout io.Writer,
) error {
	if db.Secrets == nil {
		return fmt.Errorf("docker exec %s (%s): secrets block is required", db.Service, db.ID)
	}

	args := []string{
		"sh", "-c", containerScript, "_",
		db.Secrets.UserFile,
		db.Secrets.DBFile,
		db.Secrets.PasswordFile,
		db.Host,
	}

	if err := e.Docker.Exec(ctx, composeFile, db.Service, nil, args, stdin, stdout); err != nil {
		return fmt.Errorf("docker exec %s (%s): %w", db.Service, db.ID, err)
	}
	return nil
}
