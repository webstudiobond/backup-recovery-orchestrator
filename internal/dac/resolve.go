package dac

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
)

func defaultMaxInt() uint64 {
	return math.MaxInt
}

var (
	maxIntLimit = defaultMaxInt
	filepathRel = filepath.Rel
)

func (a *Applier) resolveOwner(ownerSpec string, stackUser config.UserConfig) (uid, gid int, ok bool, err error) {
	if strings.TrimSpace(ownerSpec) == "" {
		return 0, 0, false, nil
	}

	userSpec, groupSpec, splitErr := splitOwnerSpec(ownerSpec)
	if splitErr != nil {
		return 0, 0, false, fmt.Errorf("invalid owner specification %q: %w", ownerSpec, splitErr)
	}

	resolvedUID, uidErr := a.resolvePrincipal(userSpec, stackUser.Name, stackUser.UID, true)
	if uidErr != nil {
		return 0, 0, false, uidErr
	}
	resolvedGID, gidErr := a.resolvePrincipal(groupSpec, stackUser.Name, stackUser.GID, false)
	if gidErr != nil {
		return 0, 0, false, gidErr
	}

	return resolvedUID, resolvedGID, true, nil
}

func (a *Applier) resolvePrincipal(token, stackName string, stackID uint32, isUser bool) (int, error) {
	if token == "root" {
		return 0, nil
	}
	if token == "stack" {
		return resolveStackAlias(stackID)
	}
	if numeric, err := strconv.ParseUint(token, 10, 32); err == nil {
		if numeric > math.MaxInt || numeric > maxIntLimit() {
			return 0, fmt.Errorf("numeric id %d exceeds int range", numeric)
		}
		return int(numeric), nil
	}
	if token == stackName && stackID > 0 {
		return convertStackID(stackID)
	}

	return a.lookupPrincipalByName(token, isUser)
}

func resolveStackAlias(stackID uint32) (int, error) {
	if stackID == 0 {
		return 0, errors.New("stack principal requires non-zero id")
	}
	return convertStackID(stackID)
}

func convertStackID(stackID uint32) (int, error) {
	if uint64(stackID) > math.MaxInt || uint64(stackID) > maxIntLimit() {
		return 0, fmt.Errorf("stack id %d exceeds int range", stackID)
	}
	return int(stackID), nil
}

func (a *Applier) lookupPrincipalByName(token string, isUser bool) (int, error) {
	if isUser {
		lookup := a.LookupUser
		if lookup == nil {
			lookup = defaultLookupUser
		}
		return lookup(token)
	}
	lookup := a.LookupGroup
	if lookup == nil {
		lookup = defaultLookupGroup
	}
	return lookup(token)
}

func splitOwnerSpec(spec string) (userSpec, groupSpec string, err error) {
	parts := strings.Split(spec, ":")
	if len(parts) != 2 {
		return "", "", errors.New("expected 'user:group'")
	}
	userSpec = strings.TrimSpace(parts[0])
	groupSpec = strings.TrimSpace(parts[1])
	if userSpec == "" || groupSpec == "" {
		return "", "", errors.New("expected 'user:group'")
	}
	return userSpec, groupSpec, nil
}

func parseOctalMode(raw string) (os.FileMode, error) {
	parsed, err := strconv.ParseUint(raw, 8, 32)
	if err != nil {
		return 0, fmt.Errorf("parse octal mode: %w", err)
	}
	if parsed > 0o0777 {
		return 0, errors.New("mode exceeds 0777")
	}
	return os.FileMode(parsed), nil
}

func parseOptionalMode(raw string) (mode os.FileMode, set bool, err error) {
	if strings.TrimSpace(raw) == "" {
		return 0, false, nil
	}
	parsed, parseErr := parseOctalMode(raw)
	if parseErr != nil {
		return 0, false, fmt.Errorf("parse mode %q: %w", raw, parseErr)
	}
	return parsed, true, nil
}

func resolveWithinRoot(absRoot, relPath string) (string, error) {
	if strings.TrimSpace(relPath) == "" {
		return "", fmt.Errorf("path %q must not be empty", relPath)
	}
	if filepath.IsAbs(relPath) {
		return "", fmt.Errorf("path %q must be relative to stack_dir", relPath)
	}
	joined := filepath.Join(absRoot, relPath)
	rel, err := filepathRel(absRoot, joined)
	if err != nil {
		return "", fmt.Errorf("resolve relative path %q: %w", relPath, err)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes stack_dir", relPath)
	}
	return rel, nil
}
