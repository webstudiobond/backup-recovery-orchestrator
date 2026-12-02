package database

import (
	"context"
	"io"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
)

const driverMariaDB = "mariadb"

func buildMariaContainerScript(initArgs, execBin string) string {
	return containerSecretsScript("MYSQL_PWD", `set -- `+initArgs+`
if [ -n "$h" ]; then set -- -h "$h" "$@"; fi
if [ -n "$u" ]; then set -- -u "$u" "$@"; fi
if [ -n "$d" ]; then set -- "$@" "$d"; fi
exec `+execBin+` "$@"`)
}

func (e *Engine) dumpMariaDB(ctx context.Context, composeFile string, db *config.DatabaseConfig, stdout io.Writer) error {
	return e.execWithSecrets(ctx, composeFile, db, buildMariaContainerScript("--single-transaction --quick --skip-dump-date", "mariadb-dump"), func() []string {
		return buildMariaDirectArgs("mariadb-dump", db.Host, db.DBUser, db.DBName, "--single-transaction", "--quick", "--skip-dump-date")
	}, nil, stdout)
}

func (e *Engine) importMariaDB(ctx context.Context, composeFile string, db *config.DatabaseConfig, stdin io.Reader) error {
	return e.execWithSecrets(ctx, composeFile, db, buildMariaContainerScript("", "mariadb"), func() []string {
		return buildMariaDirectArgs("mariadb", db.Host, db.DBUser, db.DBName)
	}, stdin, nil)
}

func buildMariaDirectArgs(bin, host, dbUser, dbName string, flags ...string) []string {
	args := make([]string, 0, 6+len(flags))
	args = append(args, bin)
	args = append(args, flags...)
	if host != "" {
		args = append(args, "-h", host)
	}
	if dbUser != "" {
		args = append(args, "-u", dbUser)
	}
	if dbName != "" {
		args = append(args, dbName)
	}
	return args
}
