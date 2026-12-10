package database

import (
	"fmt"
	"path"
	"strings"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
	"github.com/webstudiobond/backup-recovery-orchestrator/internal/identifier"
)

// ValidateDatabases verifies unique identifiers, registered drivers, service names, and the secret files each driver mandates.
func ValidateDatabases(databases []config.DatabaseConfig) error {
	seen := make(map[string]struct{}, len(databases))
	for i := range databases {
		db := &databases[i]
		if err := identifier.Validate(db.ID, "database id"); err != nil {
			return fmt.Errorf("validate database id %q: %w", db.ID, err)
		}
		if _, dup := seen[db.ID]; dup {
			return fmt.Errorf("duplicate database id %q", db.ID)
		}
		seen[db.ID] = struct{}{}

		if err := validateDatabaseDriver(db); err != nil {
			return err
		}
		if err := validateDBSecrets(db.ID, db.Secrets); err != nil {
			return err
		}
	}
	return nil
}

func validateDatabaseDriver(db *config.DatabaseConfig) error {
	ops, supported := databaseDrivers[db.Driver]
	if !supported {
		return fmt.Errorf("database %q has unsupported driver %q", db.ID, db.Driver)
	}
	if err := identifier.Validate(db.Service, "service"); err != nil {
		return fmt.Errorf("database %q service: %w", db.ID, err)
	}

	switch {
	case ops.usesSecrets && db.Secrets == nil:
		return fmt.Errorf("database %q with driver %q requires the secrets block", db.ID, db.Driver)
	case !ops.usesSecrets && db.Secrets != nil:
		return fmt.Errorf("database %q with driver %q must not define the secrets block", db.ID, db.Driver)
	}
	return nil
}

func validateDBSecrets(dbID string, secrets *config.DBSecretsConfig) error {
	if secrets == nil {
		return nil
	}
	for _, entry := range []struct {
		field string
		value string
	}{
		{field: "user_file", value: secrets.UserFile},
		{field: "db_file", value: secrets.DBFile},
		{field: "password_file", value: secrets.PasswordFile},
	} {
		if entry.value == "" {
			return fmt.Errorf("database %q secrets.%s is required", dbID, entry.field)
		}
		if err := validateContainerSecretPath(dbID, entry.field, entry.value); err != nil {
			return err
		}
	}
	return nil
}

func validateContainerSecretPath(dbID, field, raw string) error {
	if strings.TrimSpace(raw) != raw || strings.ContainsAny(raw, "\x00\r\n\t") {
		return fmt.Errorf("database %q secrets.%s %q contains invalid whitespace or control characters", dbID, field, raw)
	}
	if !strings.HasPrefix(raw, "/") || raw == "/" || path.Clean(raw) != raw {
		return fmt.Errorf("database %q secrets.%s %q must be a clean non-root absolute container path", dbID, field, raw)
	}
	return nil
}
