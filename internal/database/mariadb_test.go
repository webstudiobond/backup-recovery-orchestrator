package database

import (
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
	"github.com/webstudiobond/backup-recovery-orchestrator/internal/docker"
)

func TestBuildMariaContainerScript(t *testing.T) {
	t.Parallel()

	probe := `sh -c 'printf "%s|" "${MYSQL_PWD:-}"; printf "[%s]" "$@"' _`

	cases := []struct {
		name       string
		initArgs   string
		user       string
		db         string
		host       string
		wantStdout string
	}{
		{
			name:       "database name with leading dash stays one operand after the separator",
			initArgs:   "--single-transaction --quick",
			user:       "maria_user\r\n",
			db:         "--all-databases\r\n",
			host:       "maria.remote.example",
			wantStdout: "sec_pass|[-u][maria_user][-h][maria.remote.example][--single-transaction][--quick][--][--all-databases]",
		},
		{
			name:       "import command without host",
			user:       "maria_admin\n",
			db:         "maria_db\n",
			wantStdout: "sec_pass|[-u][maria_admin][--][maria_db]",
		},
		{
			name:       "empty user and database files keep their options optional",
			initArgs:   "--quick",
			host:       "maria.local.example",
			wantStdout: "sec_pass|[-h][maria.local.example][--quick]",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			userFile, dbFile, passFile := secretFixture(t, t.TempDir(), tc.user, tc.db)

			stdout, err := runContainerScript(t, buildMariaContainerScript(tc.initArgs, probe), userFile, dbFile, passFile, tc.host)
			if err != nil {
				t.Fatalf("script err = %v (stdout=%q)", err, stdout)
			}
			if stdout != tc.wantStdout {
				t.Fatalf("script stdout = %q, want %q", stdout, tc.wantStdout)
			}
		})
	}
}

func TestMariaDBDumpAndImport(t *testing.T) {
	t.Parallel()

	runner := &fakeDBRunner{dumpBytes: []byte("CREATE TABLE maria (id int);")}
	engine := NewEngine(runner, docker.NewClient(runner))
	db := &config.DatabaseConfig{
		ID:      "maria-sec",
		Service: "maria-db",
		Host:    "maria.db.example",
		Secrets: containerSecrets(),
	}

	if err := engine.dumpMariaDB(t.Context(), "/home/maria/docker-compose.yaml", db, io.Discard); err != nil {
		t.Fatalf("dumpMariaDB error: %v", err)
	}
	if err := engine.importMariaDB(t.Context(), "/home/maria/docker-compose.yaml", db, strings.NewReader("DROP TABLE maria;")); err != nil {
		t.Fatalf("importMariaDB error: %v", err)
	}

	wantOperands := []string{db.Secrets.UserFile, db.Secrets.DBFile, db.Secrets.PasswordFile, db.Host}
	cases := []struct {
		name      string
		wantStdin string
		fragments []string
	}{
		{
			name: "dump command",
			fragments: []string{
				`exec mariadb-dump "$@"`,
				`set -- --single-transaction --quick --skip-dump-date`,
				`if [ -n "$d" ]; then set -- "$@" -- "$d"; fi`,
			},
		},
		{
			name: "import command",
			fragments: []string{
				`exec mariadb "$@"`,
				`if [ -n "$d" ]; then set -- "$@" -- "$d"; fi`,
			},
			wantStdin: "DROP TABLE maria;",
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
