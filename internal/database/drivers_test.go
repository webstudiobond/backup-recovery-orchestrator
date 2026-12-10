package database

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
	"github.com/webstudiobond/backup-recovery-orchestrator/internal/docker"
)

func TestContainerSecretsScript(t *testing.T) {
	t.Parallel()

	script := containerSecretsScript("MYSQL_PWD", `printf '%s\n' "$u" "$d" "$h" "$MYSQL_PWD"`)

	cases := []struct {
		setup      func(t *testing.T, dir string) (userFile, dbFile, passFile string)
		name       string
		host       string
		wantStdout string
		wantErr    bool
	}{
		{
			name: "values come from secret files and trailing cr is stripped",
			setup: func(t *testing.T, dir string) (string, string, string) {
				return secretFixture(t, dir, "probe_user\r\n", "probe_db\r\n")
			},
			host:       "socket.db.example",
			wantStdout: "probe_user\nprobe_db\nsocket.db.example\nsec_pass\n",
		},
		{
			name: "value with spaces stays a single argument",
			setup: func(t *testing.T, dir string) (string, string, string) {
				return secretFixture(t, dir, "spaced user", "spaced db")
			},
			wantStdout: "spaced user\nspaced db\n\nsec_pass\n",
		},
		{
			name: "missing secret file aborts the script",
			setup: func(t *testing.T, dir string) (string, string, string) {
				_, dbFile, passFile := secretFixture(t, dir, "abandoned_user\n", "abandoned_db\n")
				return filepath.Join(dir, "missing.secret"), dbFile, passFile
			},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			userFile, dbFile, passFile := tc.setup(t, t.TempDir())

			stdout, err := runContainerScript(t, script, userFile, dbFile, passFile, tc.host)
			if (err != nil) != tc.wantErr {
				t.Fatalf("script err = %v, wantErr = %v (stdout=%q)", err, tc.wantErr, stdout)
			}
			if !tc.wantErr && stdout != tc.wantStdout {
				t.Fatalf("script stdout = %q, want %q", stdout, tc.wantStdout)
			}
		})
	}
}

func TestExecWithSecrets(t *testing.T) {
	t.Parallel()

	db := &config.DatabaseConfig{
		ID:      "probe-db",
		Service: "db",
		Host:    "probe.db.example",
		Secrets: containerSecrets(),
	}

	t.Run("secret paths are passed to the container in script order", func(t *testing.T) {
		t.Parallel()

		runner := &fakeDBRunner{}
		engine := NewEngine(runner, docker.NewClient(runner))

		if err := engine.execWithSecrets(t.Context(), "/home/probe/docker-compose.yaml", db, "probe script", nil, nil); err != nil {
			t.Fatalf("execWithSecrets error: %v", err)
		}

		wantArgs := []string{
			"compose", "-f", "/home/probe/docker-compose.yaml", "exec", "-T", "--", "db",
			"sh", "-c", "probe script", "_",
			db.Secrets.UserFile, db.Secrets.DBFile, db.Secrets.PasswordFile, db.Host,
		}
		if len(runner.calls) != 1 || !slices.Equal(runner.calls[0].args, wantArgs) {
			t.Fatalf("exec args = %+v, want %v", runner.calls, wantArgs)
		}
	})

	t.Run("missing secrets block fails before docker is called", func(t *testing.T) {
		t.Parallel()

		runner := &fakeDBRunner{}
		engine := NewEngine(runner, docker.NewClient(runner))
		orphan := &config.DatabaseConfig{ID: "orphan-db", Service: "db"}

		err := engine.execWithSecrets(t.Context(), "/home/probe/docker-compose.yaml", orphan, "probe script", nil, nil)
		if err == nil || !strings.Contains(err.Error(), "secrets block is required") {
			t.Fatalf("expected missing secrets error, got %v", err)
		}
		if len(runner.calls) != 0 {
			t.Fatalf("expected no docker calls, got %+v", runner.calls)
		}
	})

	t.Run("runner failure is wrapped with service and database", func(t *testing.T) {
		t.Parallel()

		runner := &fakeDBRunner{failAll: true}
		engine := NewEngine(runner, docker.NewClient(runner))

		err := engine.execWithSecrets(t.Context(), "/home/probe/docker-compose.yaml", db, "probe script", nil, nil)
		if err == nil || !strings.Contains(err.Error(), "docker exec db (probe-db)") {
			t.Fatalf("expected wrapped docker exec error, got %v", err)
		}
	})
}

func TestDriverStreamsRejectUnsupportedDriver(t *testing.T) {
	t.Parallel()

	engine := NewEngine(&fakeDBRunner{}, nil)
	db := &config.DatabaseConfig{ID: "unknown_db", Driver: "oracle_db", Service: "db"}

	if err := engine.dumpStream(t.Context(), "/home/unknown/docker-compose.yaml", db, nil); err == nil || !strings.Contains(err.Error(), "unsupported database driver") {
		t.Fatalf("expected dump driver error, got %v", err)
	}
	if err := engine.importStream(t.Context(), "/home/unknown/docker-compose.yaml", db, nil); err == nil || !strings.Contains(err.Error(), "unsupported database driver") {
		t.Fatalf("expected import driver error, got %v", err)
	}
}
