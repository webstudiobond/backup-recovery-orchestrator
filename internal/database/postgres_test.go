package database

import (
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
	"github.com/webstudiobond/backup-recovery-orchestrator/internal/docker"
)

func TestBuildPostgresContainerScript(t *testing.T) {
	t.Parallel()

	probe := `sh -c 'printf "%s|" "${PGPASSWORD:-}"; printf "[%s]" "$@"' _`

	cases := []struct {
		name       string
		initArgs   string
		user       string
		db         string
		host       string
		wantStdout string
	}{
		{
			name:       "dump binds user database and host to their options",
			initArgs:   "--no-owner --no-acl",
			user:       "pg_user\r\n",
			db:         "pg_db\r\n",
			host:       "/run/postgresql/dump",
			wantStdout: "sec_pass|[-d][pg_db][-U][pg_user][-h][/run/postgresql/dump][--no-owner][--no-acl]",
		},
		{
			name:       "database name with leading dash stays attached to its option",
			initArgs:   "-v ON_ERROR_STOP=1",
			user:       "pg_restore\n",
			db:         "--all-databases\n",
			host:       "/run/postgresql/restore",
			wantStdout: "sec_pass|[-d][--all-databases][-U][pg_restore][-h][/run/postgresql/restore][-v][ON_ERROR_STOP=1]",
		},
		{
			name:       "empty user and database files keep their options optional",
			initArgs:   "--no-owner --no-acl",
			wantStdout: "sec_pass|[--no-owner][--no-acl]",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			userFile, dbFile, passFile := secretFixture(t, t.TempDir(), tc.user, tc.db)

			stdout, err := runContainerScript(t, buildPostgresContainerScript(tc.initArgs, probe), userFile, dbFile, passFile, tc.host)
			if err != nil {
				t.Fatalf("script err = %v (stdout=%q)", err, stdout)
			}
			if stdout != tc.wantStdout {
				t.Fatalf("script stdout = %q, want %q", stdout, tc.wantStdout)
			}
		})
	}
}

func TestPostgresDumpAndImport(t *testing.T) {
	t.Parallel()

	runner := &fakeDBRunner{dumpBytes: []byte("CREATE TABLE pg (id int);")}
	engine := NewEngine(runner, docker.NewClient(runner))
	db := &config.DatabaseConfig{
		ID:      "pg-sec",
		Service: "pg-svc",
		Host:    "/run/postgresql/app",
		Secrets: containerSecrets(),
	}

	if err := engine.dumpPostgres(t.Context(), "/home/pg/docker-compose.yaml", db, io.Discard); err != nil {
		t.Fatalf("dumpPostgres error: %v", err)
	}
	if err := engine.importPostgres(t.Context(), "/home/pg/docker-compose.yaml", db, strings.NewReader("DROP TABLE pg;")); err != nil {
		t.Fatalf("importPostgres error: %v", err)
	}

	wantOperands := []string{db.Secrets.UserFile, db.Secrets.DBFile, db.Secrets.PasswordFile, db.Host}
	cases := []struct {
		name      string
		wantStdin string
		fragments []string
	}{
		{
			name: "pg_dump command",
			fragments: []string{
				`export PGPASSWORD="$p"`,
				`exec pg_dump "$@"`,
				`if [ -n "$d" ]; then set -- -d "$d" "$@"; fi`,
			},
		},
		{
			name: "psql import",
			fragments: []string{
				`set -- -v ON_ERROR_STOP=1`,
				`exec psql "$@"`,
				`if [ -n "$u" ]; then set -- -U "$u" "$@"; fi`,
			},
			wantStdin: "DROP TABLE pg;",
		},
	}

	if len(runner.calls) != len(cases) {
		t.Fatalf("expected %d docker calls, got %d", len(cases), len(runner.calls))
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			script, operands, ok := splitContainerCall(&runner.calls[i])
			if !ok {
				t.Fatalf("call %d is not a container script call: %+v", i, runner.calls[i])
			}
			if !slices.Equal(operands, wantOperands) {
				t.Fatalf("script operands = %v, want %v", operands, wantOperands)
			}
			for _, fragment := range tc.fragments {
				if !strings.Contains(script, fragment) {
					t.Fatalf("script %q misses fragment %q", script, fragment)
				}
			}
			if runner.calls[i].stdin != tc.wantStdin {
				t.Fatalf("stdin = %q, want %q", runner.calls[i].stdin, tc.wantStdin)
			}
		})
	}
}
