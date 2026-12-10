package database

import (
	"path"
	"path/filepath"
	"testing"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
)

func TestValidateDatabases(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		dbs     []config.DatabaseConfig
		wantErr bool
	}{
		{
			name: "invalid database identifier format",
			dbs: []config.DatabaseConfig{
				{ID: ".hidden_db", Driver: "couchdb", Service: "maria_service"},
			},
			wantErr: true,
		},
		{
			name: "duplicate database identifier detected",
			dbs: []config.DatabaseConfig{
				{ID: "shared_db_entry", Driver: driverMariaDB, Service: "maria_one", Secrets: containerSecrets()},
				{ID: "shared_db_entry", Driver: "sqlite", Service: "sqlite_two"},
			},
			wantErr: true,
		},
		{
			name: "driver validation failure",
			dbs: []config.DatabaseConfig{
				{ID: "db_bad_driver", Driver: "sqlite", Service: "sqlite_svc"},
			},
			wantErr: true,
		},
		{
			name: "service name shaped as an option",
			dbs: []config.DatabaseConfig{
				{ID: "db_opt_service", Driver: driverMariaDB, Service: "--privileged", Secrets: containerSecrets()},
			},
			wantErr: true,
		},
		{
			name: "credential driver without secrets block",
			dbs: []config.DatabaseConfig{
				{ID: "db_no_secrets", Driver: driverPostgres, Service: "pg_main"},
			},
			wantErr: true,
		},
		{
			name: "credential driver with partial secrets block",
			dbs: []config.DatabaseConfig{
				{ID: "db_part_secrets", Driver: driverMariaDB, Service: "maria_main", Secrets: &config.DBSecretsConfig{UserFile: "/run/secrets/db_user"}},
			},
			wantErr: true,
		},
		{
			name: "wp-cli driver with secrets block",
			dbs: []config.DatabaseConfig{
				{ID: "db_wp_secrets", Driver: driverWPCLI, Service: "wp_main", Secrets: containerSecrets()},
			},
			wantErr: true,
		},
		{
			name: "valid wp-cli and postgres databases",
			dbs: []config.DatabaseConfig{
				{ID: "main_wp", Driver: driverWPCLI, Service: "wp_primary"},
				{ID: "main_pg", Driver: driverPostgres, Service: "postgres_primary", Secrets: containerSecrets()},
			},
			wantErr: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			err := ValidateDatabases(tc.dbs)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ValidateDatabases() error = %v, wantErr = %v", err, tc.wantErr)
			}
		})
	}
}

func TestValidateDatabaseDriver(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		db      config.DatabaseConfig
		wantErr bool
	}{
		{
			name:    "wp driver missing service definition",
			db:      config.DatabaseConfig{ID: "db_wp_nosvc", Driver: driverWPCLI, Service: "\t "},
			wantErr: true,
		},
		{
			name:    "unsupported driver type",
			db:      config.DatabaseConfig{ID: "db_unsupported", Driver: "redis_db", Service: "redis_svc"},
			wantErr: true,
		},
		{
			name:    "postgres driver without secrets block",
			db:      config.DatabaseConfig{ID: "pg_orphan", Driver: driverPostgres, Service: "pg_inst"},
			wantErr: true,
		},
		{
			name:    "wp-cli driver with secrets block",
			db:      config.DatabaseConfig{ID: "wp_with_secrets", Driver: driverWPCLI, Service: "wp_inst", Secrets: containerSecrets()},
			wantErr: true,
		},
		{
			name:    "service name starting with a dash",
			db:      config.DatabaseConfig{ID: "pg_dash_service", Driver: driverPostgres, Service: "-u0", Secrets: containerSecrets()},
			wantErr: true,
		},
		{
			name:    "service name containing whitespace",
			db:      config.DatabaseConfig{ID: "pg_space_service", Driver: driverPostgres, Service: "pg svc", Secrets: containerSecrets()},
			wantErr: true,
		},
		{
			name:    "valid postgres driver with service and secrets",
			db:      config.DatabaseConfig{ID: "valid_pg_id", Driver: driverPostgres, Service: "pg_inst", Secrets: containerSecrets()},
			wantErr: false,
		},
		{
			name:    "valid wp-cli driver without secrets",
			db:      config.DatabaseConfig{ID: "valid_wp_id", Driver: driverWPCLI, Service: "wp_cli"},
			wantErr: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			err := validateDatabaseDriver(&tc.db)
			if (err != nil) != tc.wantErr {
				t.Fatalf("validateDatabaseDriver() error = %v, wantErr = %v", err, tc.wantErr)
			}
		})
	}
}

func TestValidateDBSecrets(t *testing.T) {
	t.Parallel()

	cases := []struct {
		secrets *config.DBSecretsConfig
		name    string
		wantErr bool
	}{
		{
			name:    "nil secrets config returns nil",
			secrets: nil,
			wantErr: false,
		},
		{
			name:    "missing user file rejected",
			secrets: withSecrets(func(s *config.DBSecretsConfig) { s.UserFile = "" }),
			wantErr: true,
		},
		{
			name:    "missing db file rejected",
			secrets: withSecrets(func(s *config.DBSecretsConfig) { s.DBFile = "" }),
			wantErr: true,
		},
		{
			name:    "missing password file rejected",
			secrets: withSecrets(func(s *config.DBSecretsConfig) { s.PasswordFile = "" }),
			wantErr: true,
		},
		{
			name: "relative container secret path rejected",
			secrets: withSecrets(func(s *config.DBSecretsConfig) {
				s.PasswordFile = filepath.Join("secrets", "auth_token_file")
			}),
			wantErr: true,
		},
		{
			name: "uncleaned traversal secret path rejected",
			secrets: withSecrets(func(s *config.DBSecretsConfig) {
				s.UserFile = "/run/data/../etc/shadow"
			}),
			wantErr: true,
		},
		{
			name:    "root secret path rejected",
			secrets: withSecrets(func(s *config.DBSecretsConfig) { s.UserFile = "/" }),
			wantErr: true,
		},
		{
			name:    "whitespace in secret path rejected",
			secrets: withSecrets(func(s *config.DBSecretsConfig) { s.DBFile = " /run/secrets/db_name " }),
			wantErr: true,
		},
		{
			name: "control character in secret path rejected",
			secrets: withSecrets(func(s *config.DBSecretsConfig) {
				s.PasswordFile = path.Join("/run", "secrets", "db\x00file")
			}),
			wantErr: true,
		},
		{
			name:    "all three secret files accepted",
			secrets: containerSecrets(),
			wantErr: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			err := validateDBSecrets("target_db_id", tc.secrets)
			if (err != nil) != tc.wantErr {
				t.Fatalf("validateDBSecrets() error = %v, wantErr = %v", err, tc.wantErr)
			}
		})
	}
}
