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
				{ID: "shared_db_entry", Driver: driverMariaDB, Service: "maria_one"},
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
			name: "secrets validation failure",
			dbs: []config.DatabaseConfig{
				{
					ID:      "db_bad_secrets",
					Driver:  driverMariaDB,
					Service: "maria_svc",
					Secrets: &config.DBSecretsConfig{},
				},
			},
			wantErr: true,
		},
		{
			name: "valid distinct databases configuration",
			dbs: []config.DatabaseConfig{
				{ID: "main_wp", Driver: driverWPCLI, Service: "wp_primary"},
				{ID: "main_pg", Driver: driverPostgres, Service: "postgres_primary"},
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
			name:    "valid postgres driver with service",
			db:      config.DatabaseConfig{ID: "valid_pg_id", Driver: driverPostgres, Service: "pg_inst"},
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
			name: "relative container secret path rejected",
			secrets: &config.DBSecretsConfig{
				PasswordFile: filepath.Join("secrets", "auth_token_file"),
			},
			wantErr: true,
		},
		{
			name: "uncleaned traversal secret path rejected",
			secrets: &config.DBSecretsConfig{
				UserFile: "/run/data/../etc/shadow",
			},
			wantErr: true,
		},
		{
			name: "root secret path rejected",
			secrets: &config.DBSecretsConfig{
				UserFile: "/",
			},
			wantErr: true,
		},
		{
			name: "whitespace in secret path rejected",
			secrets: &config.DBSecretsConfig{
				DBFile: " /run/secrets/db_name ",
			},
			wantErr: true,
		},
		{
			name: "control character in secret path rejected",
			secrets: &config.DBSecretsConfig{
				PasswordFile: path.Join("/run", "secrets", "db\x00file"),
			},
			wantErr: true,
		},
		{
			name:    "all secret file paths empty rejected",
			secrets: &config.DBSecretsConfig{},
			wantErr: true,
		},
		{
			name: "valid container secrets with password file",
			secrets: &config.DBSecretsConfig{
				PasswordFile: path.Join("/run", "secrets", "auth_token_file"),
			},
			wantErr: false,
		},
		{
			name: "valid container secrets with user and db file",
			secrets: &config.DBSecretsConfig{
				UserFile: "/run/secrets/db_user_spec",
				DBFile:   "/run/secrets/db_name_spec",
			},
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
