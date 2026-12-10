// Package safepath validates canonical filesystem paths before they reach OS tools or root-scoped operations.
package safepath

import (
	"fmt"
	"path/filepath"
	"unicode"
)

// ValidateAbsPath ensures path is non-empty, clean, absolute, and free of control characters.
func ValidateAbsPath(path, label string) error {
	if err := validatePathText(path, label); err != nil {
		return err
	}
	if !filepath.IsAbs(path) {
		return fmt.Errorf("%s %q must be an absolute path", label, path)
	}
	return validateCleanPath(path, label)
}

// ValidateAbsDir ensures path satisfies ValidateAbsPath and does not target the filesystem root.
func ValidateAbsDir(path, label string) error {
	if err := ValidateAbsPath(path, label); err != nil {
		return err
	}
	if path == string(filepath.Separator) {
		return fmt.Errorf("%s must not be filesystem root %q", label, path)
	}
	return nil
}

// ValidateRelDir ensures path is a clean relative subdirectory path that cannot escape its base directory.
func ValidateRelDir(path, label string) error {
	if err := validatePathText(path, label); err != nil {
		return err
	}
	if !filepath.IsLocal(path) {
		return fmt.Errorf("%s %q must be a relative path inside its base directory", label, path)
	}
	if path == "." {
		return fmt.Errorf("%s %q must name a subdirectory of its base directory", label, path)
	}
	return validateCleanPath(path, label)
}

func validatePathText(path, label string) error {
	if path == "" {
		return fmt.Errorf("%s must not be empty", label)
	}
	for _, r := range path {
		if unicode.IsControl(r) {
			return fmt.Errorf("%s %q contains control character", label, path)
		}
	}
	return nil
}

func validateCleanPath(path, label string) error {
	if filepath.Clean(path) != path {
		return fmt.Errorf("%s %q must be a clean canonical path", label, path)
	}
	return nil
}
