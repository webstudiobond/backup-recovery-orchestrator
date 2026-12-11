package config

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/identifier"
)

const (
	defaultConfigDir = "/etc/bro"
	configFileName   = "config.json"
	profilesDirName  = "profiles"
	confDirName      = "conf.d"
)

var configDir = defaultConfigDir

type globalConfigJSON struct {
	ZstdLevel         *int                `json:"zstd_level"`
	MinFreeGB         *uint64             `json:"min_free_gb"`
	MaxArchiveGB      *uint64             `json:"max_archive_gb"`
	MaxUncompressedGB *uint64             `json:"max_uncompressed_gb"`
	Retention         *RetentionOverride  `json:"retention"`
	BackupRoot        string              `json:"backup_root"`
	RestoreWorkDir    string              `json:"restore_work_dir"`
	Timezone          string              `json:"timezone"`
	ReverseProxyStack string              `json:"reverse_proxy_stack"`
	LVM               LVMConfig           `json:"lvm"`
	Destinations      []DestinationConfig `json:"destinations"`
}

// LoadGlobal reads only the global orchestrator configuration from /etc/bro, applying defaults and path cleaning.
func LoadGlobal(ctx context.Context) (GlobalConfig, error) {
	return loadGlobalFromDir(ctx, configDir)
}

func loadGlobalFromDir(ctx context.Context, baseDir string) (GlobalConfig, error) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return GlobalConfig{}, fmt.Errorf("context canceled before loading config: %w", ctxErr)
	}

	if err := verifyTrustedDir(baseDir); err != nil {
		return GlobalConfig{}, err
	}

	cleanPath := filepath.Join(filepath.Clean(baseDir), configFileName)
	return loadGlobalConfig(cleanPath)
}

// LoadBundle resolves profile inheritance for every /etc/bro/conf.d file using an already loaded global configuration.
func LoadBundle(ctx context.Context, global *GlobalConfig) (Bundle, error) {
	return loadBundleFromDir(ctx, configDir, global)
}

func loadBundleFromDir(ctx context.Context, baseDir string, global *GlobalConfig) (Bundle, error) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return Bundle{}, fmt.Errorf("context canceled before loading bundle: %w", ctxErr)
	}
	if global == nil {
		return Bundle{}, errors.New("global config must not be nil")
	}

	cleanBase := filepath.Clean(baseDir)
	profiles, profErr := loadProfiles(filepath.Join(cleanBase, profilesDirName))
	if profErr != nil {
		return Bundle{}, profErr
	}

	stacks, stackErr := loadStacks(filepath.Join(cleanBase, confDirName), global, profiles)
	if stackErr != nil {
		return Bundle{}, stackErr
	}

	return Bundle{
		Global: *global,
		Stacks: stacks,
	}, nil
}

func loadGlobalConfig(path string) (GlobalConfig, error) {
	var raw globalConfigJSON
	if err := decodeStrictJSONFile(path, &raw); err != nil {
		return GlobalConfig{}, fmt.Errorf("load global config %q: %w", path, err)
	}
	if err := validateSnapshotMountPoint(raw.LVM.MountPoint); err != nil {
		return GlobalConfig{}, fmt.Errorf("load global config %q: %w", path, err)
	}

	backupRoot := strings.TrimSpace(raw.BackupRoot)
	if backupRoot == "" {
		backupRoot = DefaultBackupRoot
	}
	restoreWorkDir := strings.TrimSpace(raw.RestoreWorkDir)
	if restoreWorkDir != "" {
		restoreWorkDir = filepath.Clean(restoreWorkDir)
	}

	tz := strings.TrimSpace(raw.Timezone)
	if tz == "" {
		tz = DefaultTimezone
	}

	minFreeGB := uint64(DefaultMinFreeGB)
	if raw.MinFreeGB != nil {
		minFreeGB = *raw.MinFreeGB
	}
	maxArchiveGB := uint64(DefaultMaxArchiveGB)
	if raw.MaxArchiveGB != nil {
		maxArchiveGB = *raw.MaxArchiveGB
	}
	maxUncompressedGB := max(uint64(DefaultMaxUncompressedGB), maxArchiveGB)
	if raw.MaxUncompressedGB != nil {
		maxUncompressedGB = *raw.MaxUncompressedGB
	}
	zstdLevel := DefaultZstdLevel
	if raw.ZstdLevel != nil {
		zstdLevel = *raw.ZstdLevel
	}

	retention := RetentionConfig{
		LocalCount:      DefaultLocalRetention,
		RemoteCount:     DefaultRemoteRetain,
		RemoteOverrides: make(map[string]int),
	}
	if raw.Retention != nil {
		applyRetentionOverride(&retention, raw.Retention)
	}

	return GlobalConfig{
		BackupRoot:        filepath.Clean(backupRoot),
		RestoreWorkDir:    restoreWorkDir,
		Timezone:          tz,
		ReverseProxyStack: strings.TrimSpace(raw.ReverseProxyStack),
		LVM:               raw.LVM,
		Retention:         retention,
		Destinations:      cleanGlobalDestinations(raw.Destinations),
		MinFreeGB:         minFreeGB,
		MaxArchiveGB:      maxArchiveGB,
		MaxUncompressedGB: maxUncompressedGB,
		ZstdLevel:         zstdLevel,
	}, nil
}

func cleanGlobalDestinations(raw []DestinationConfig) []DestinationConfig {
	dests := make([]DestinationConfig, len(raw))
	for i := range raw {
		dests[i] = raw[i]
		if dests[i].WaitTimeoutSec == 0 {
			dests[i].WaitTimeoutSec = DefaultWaitTimeoutSec
		}
		if dests[i].MountPoint != "" {
			dests[i].MountPoint = filepath.Clean(dests[i].MountPoint)
		}
		if dests[i].BackupDir != "" {
			dests[i].BackupDir = filepath.Clean(dests[i].BackupDir)
		}
	}
	return dests
}

func loadProfiles(dir string) (map[string]StackLayer, error) {
	profiles := make(map[string]StackLayer)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return profiles, nil
		}
		return nil, fmt.Errorf("read profiles directory %q: %w", dir, err)
	}
	if err := verifyTrustedDir(dir); err != nil {
		return nil, err
	}

	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		profileName := strings.TrimSuffix(entry.Name(), ".json")
		filePath := filepath.Join(dir, entry.Name())

		var layer StackLayer
		if err := decodeStrictJSONFile(filePath, &layer); err != nil {
			return nil, fmt.Errorf("profile %q: %w", entry.Name(), err)
		}
		layer.Name = profileName
		profiles[profileName] = layer
	}

	return profiles, nil
}

func loadStacks(confDir string, global *GlobalConfig, profiles map[string]StackLayer) ([]StackConfig, error) {
	entries, err := os.ReadDir(confDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("conf_dir %q does not exist", confDir)
		}
		return nil, fmt.Errorf("read conf_dir %q: %w", confDir, err)
	}
	if err := verifyTrustedDir(confDir); err != nil {
		return nil, err
	}

	seenNames := make(map[string]struct{})
	var stacks []StackConfig

	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		stackName := strings.TrimSuffix(entry.Name(), ".json")
		if err := identifier.Validate(stackName, "stack name from file "+entry.Name()); err != nil {
			return nil, fmt.Errorf("validate stack filename %q: %w", entry.Name(), err)
		}

		filePath := filepath.Join(confDir, entry.Name())
		var rawLayer StackLayer
		if err := decodeStrictJSONFile(filePath, &rawLayer); err != nil {
			return nil, fmt.Errorf("stack config %q: %w", entry.Name(), err)
		}
		if rawLayer.Name == "" {
			rawLayer.Name = stackName
		}

		resolved, resolveErr := resolveStack(global, profiles, &rawLayer)
		if resolveErr != nil {
			return nil, fmt.Errorf("resolve stack %q: %w", stackName, resolveErr)
		}

		if _, duplicate := seenNames[resolved.Name]; duplicate {
			return nil, fmt.Errorf("duplicate stack name %q", resolved.Name)
		}
		seenNames[resolved.Name] = struct{}{}

		stacks = append(stacks, resolved)
	}

	slices.SortFunc(stacks, func(a, b StackConfig) int {
		return strings.Compare(a.Name, b.Name)
	})

	return stacks, nil
}

func decodeStrictJSONFile(path string, target any) error {
	cleanPath := filepath.Clean(path)
	data, err := readTrustedFile(cleanPath)
	if err != nil {
		return fmt.Errorf("read file: %w", err)
	}

	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decErr := decoder.Decode(target); decErr != nil {
		return fmt.Errorf("decode json: %w", decErr)
	}

	var trailing any
	if trailErr := decoder.Decode(&trailing); !errors.Is(trailErr, io.EOF) {
		return errors.New("unexpected trailing data after JSON object")
	}

	return nil
}
