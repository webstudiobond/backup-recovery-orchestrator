package mount

import (
	"fmt"
	"strings"
)

// ValidateUnitName verifies that unit is a mount or automount unit name that systemctl cannot mistake for an option or a path.
func ValidateUnitName(unit string) error {
	if unit == "" {
		return nil
	}

	stem, ok := strings.CutSuffix(unit, ".mount")
	if !ok {
		stem, ok = strings.CutSuffix(unit, ".automount")
	}
	if !ok || stem == "" {
		return fmt.Errorf("systemd unit %q must be a .mount or .automount unit name", unit)
	}
	if strings.HasPrefix(stem, "-") || strings.HasPrefix(stem, ".") || strings.Contains(stem, "..") {
		return fmt.Errorf("systemd unit %q must not start with '-' or '.' or contain '..'", unit)
	}
	if strings.ContainsFunc(stem, isForbiddenUnitNameRune) {
		return fmt.Errorf("systemd unit %q must contain only letters, digits, '_', '-', '.', and '\\'", unit)
	}
	return nil
}

func isForbiddenUnitNameRune(r rune) bool {
	switch {
	case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		return false
	case r == '_' || r == '-' || r == '.' || r == '\\':
		return false
	default:
		return true
	}
}
