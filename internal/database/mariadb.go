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
if [ -n "$d" ]; then set -- "$@" -- "$d"; fi
exec `+execBin+` "$@"`)
}

func (e *Engine) dumpMariaDB(ctx context.Context, composeFile string, db *config.DatabaseConfig, stdout io.Writer) error {
	script := buildMariaContainerScript("--single-transaction --quick --skip-dump-date", "mariadb-dump")
	return e.execWithSecrets(ctx, composeFile, db, script, nil, stdout)
}

func (e *Engine) importMariaDB(ctx context.Context, composeFile string, db *config.DatabaseConfig, stdin io.Reader) error {
	return e.execWithSecrets(ctx, composeFile, db, buildMariaContainerScript("", "mariadb"), stdin, nil)
}
