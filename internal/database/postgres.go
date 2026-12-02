package database

import (
	"context"
	"io"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
)

const driverPostgres = "postgres"

func buildPostgresContainerScript(initArgs, execBin string) string {
	return containerSecretsScript("PGPASSWORD", `set -- `+initArgs+`
if [ -n "$h" ]; then set -- -h "$h" "$@"; fi
if [ -n "$u" ]; then set -- -U "$u" "$@"; fi
if [ -n "$d" ]; then set -- -d "$d" "$@"; fi
exec `+execBin+` "$@"`)
}

func (e *Engine) dumpPostgres(ctx context.Context, composeFile string, db *config.DatabaseConfig, stdout io.Writer) error {
	return e.execWithSecrets(ctx, composeFile, db, buildPostgresContainerScript("--no-owner --no-acl", "pg_dump"), func() []string {
		return buildPostgresDirectArgs("pg_dump", db.Host, db.DBUser, db.DBName, "--no-owner", "--no-acl")
	}, nil, stdout)
}

func (e *Engine) importPostgres(ctx context.Context, composeFile string, db *config.DatabaseConfig, stdin io.Reader) error {
	return e.execWithSecrets(ctx, composeFile, db, buildPostgresContainerScript("-v ON_ERROR_STOP=1", "psql"), func() []string {
		return buildPostgresDirectArgs("psql", db.Host, db.DBUser, db.DBName, "-v", "ON_ERROR_STOP=1")
	}, stdin, nil)
}

func buildPostgresDirectArgs(bin, host, dbUser, dbName string, extra ...string) []string {
	args := make([]string, 0, 7+len(extra))
	args = append(args, bin)
	if host != "" {
		args = append(args, "-h", host)
	}
	if dbUser != "" {
		args = append(args, "-U", dbUser)
	}
	if dbName != "" {
		args = append(args, "-d", dbName)
	}
	args = append(args, extra...)
	return args
}
