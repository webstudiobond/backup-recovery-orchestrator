// Package account enforces host account naming and unprivileged UID/GID boundaries without inspecting host files.
package account

import (
	"errors"
	"fmt"
	"unicode/utf8"
)

const (
	minAccountID      uint32 = 1000
	maxAccountID      uint32 = 59999
	maxAccountNameLen        = 32
)

// Validate enforces Debian/Ubuntu adduser-style naming and non-system UID/GID bounds to avoid host and dynamic ID collisions.
func Validate(name string, uid, gid uint32) error {
	if err := validateAccountName(name); err != nil {
		return err
	}
	if uid < minAccountID || uid > maxAccountID {
		return fmt.Errorf("user uid %d must be between %d and %d", uid, minAccountID, maxAccountID)
	}
	if gid < minAccountID || gid > maxAccountID {
		return fmt.Errorf("user gid %d must be between %d and %d", gid, minAccountID, maxAccountID)
	}
	return nil
}

func validateAccountName(name string) error {
	if name == "" {
		return errors.New("user name must not be empty")
	}
	if utf8.RuneCountInString(name) > maxAccountNameLen {
		return fmt.Errorf("user name %q exceeds %d characters", name, maxAccountNameLen)
	}
	for i, r := range name {
		if i == 0 {
			if r < 'a' || r > 'z' {
				return fmt.Errorf("user name %q must start with a lowercase ASCII letter", name)
			}
			continue
		}
		if !isAllowedAccountRune(r) {
			return fmt.Errorf("user name %q contains disallowed character %q", name, r)
		}
	}
	if name == "root" || name == "stack" {
		return fmt.Errorf("user name %q is reserved", name)
	}
	return nil
}

func isAllowedAccountRune(r rune) bool {
	return (r >= 'a' && r <= 'z') ||
		(r >= '0' && r <= '9') ||
		r == '_' || r == '-'
}
