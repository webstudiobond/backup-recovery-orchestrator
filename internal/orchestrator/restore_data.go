package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/webstudiobond/backup-recovery-orchestrator/internal/archive"
	"github.com/webstudiobond/backup-recovery-orchestrator/internal/config"
)

var filepathAbs = filepath.Abs

func (o *Orchestrator) restoreHostFiles(ctx context.Context, rctx *restoreExecutionContext) error {
	if len(rctx.hostFiles) == 0 {
		return nil
	}
	if rctx.manifest.HostFilesArchive == "" {
		return errors.New("manifest missing host_files_archive")
	}
	if rctx.hostFile == nil {
		return errors.New("staged host_files archive was not prepared")
	}
	if err := o.Archive.ExtractValidatedHostArchiveFile(ctx, rctx.hostFile, rctx.manifest.HostFilesArchive, rctx.hostFiles, rctx.hostLimit, rctx.ownerRemap); err != nil {
		return fmt.Errorf("extract host_files: %w", err)
	}

	if _, err := o.DAC.ApplyHostFiles(ctx, rctx.stack.User, rctx.hostDAC, false); err != nil {
		return fmt.Errorf("apply host_files DAC: %w", err)
	}
	return nil
}

func moveStackContents(ctx context.Context, stackDir, fromRel, toRel string) (err error) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("context canceled before moving contents: %w", ctxErr)
	}

	absRoot, absErr := filepathAbs(filepath.Clean(stackDir))
	if absErr != nil {
		return fmt.Errorf("resolve stack_dir %q: %w", stackDir, absErr)
	}
	srcRel, srcPathErr := resolveSafeStackSubdir(absRoot, fromRel)
	if srcPathErr != nil {
		return fmt.Errorf("source path: %w", srcPathErr)
	}
	dstRel, dstPathErr := resolveSafeStackSubdir(absRoot, toRel)
	if dstPathErr != nil {
		return fmt.Errorf("destination path: %w", dstPathErr)
	}
	if srcRel == dstRel {
		return fmt.Errorf("source and destination must differ (%q)", fromRel)
	}
	if strings.HasPrefix(dstRel, srcRel+"/") {
		return fmt.Errorf("destination %q cannot reside inside source %q", toRel, fromRel)
	}

	stackRoot, openErr := osOpenRoot(absRoot)
	if openErr != nil {
		return fmt.Errorf("open stack_dir %q: %w", absRoot, openErr)
	}
	defer func() {
		if closeErr := rootClose(stackRoot); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close stack_dir %q: %w", absRoot, closeErr))
		}
	}()

	srcRoot, srcErr := openStackDirNoSymlink(stackRoot, srcRel, false)
	if srcErr != nil {
		return srcErr
	}
	srcInfo, srcStatErr := rootStat(srcRoot, ".")
	if srcStatErr != nil {
		return errors.Join(fmt.Errorf("stat source directory %q: %w", srcRel, srcStatErr), rootClose(srcRoot))
	}
	dstRoot, dstErr := openStackDirNoSymlink(stackRoot, dstRel, true)
	if dstErr != nil {
		return errors.Join(dstErr, rootClose(srcRoot))
	}

	moveErr := moveDirectoryEntries(ctx, stackRoot, srcRoot, dstRoot, srcRel, dstRel)
	closeErr := errors.Join(rootClose(srcRoot), rootClose(dstRoot))
	if combined := errors.Join(moveErr, closeErr); combined != nil {
		return combined
	}

	return removeEmptyStackDir(stackRoot, srcRel, srcInfo)
}

func moveDirectoryEntries(ctx context.Context, stackRoot, srcRoot, dstRoot *os.Root, srcRel, dstRel string) error {
	entries, err := rootReadDir(srcRoot)
	if err != nil {
		return fmt.Errorf("read source directory %q: %w", srcRel, err)
	}
	for _, entry := range entries {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("context canceled during move_contents: %w", ctxErr)
		}
		name := entry.Name()
		if _, statErr := rootLstat(dstRoot, name); statErr == nil {
			return fmt.Errorf("destination entry %q already exists", path.Join(dstRel, name))
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return fmt.Errorf("stat destination entry %q: %w", path.Join(dstRel, name), statErr)
		}
		if renErr := rootRename(stackRoot, srcRoot, dstRoot, srcRel, dstRel, name); renErr != nil {
			return fmt.Errorf("move %q to %q: %w", path.Join(srcRel, name), path.Join(dstRel, name), renErr)
		}
	}
	return nil
}

func resolveSafeStackSubdir(absRoot, rawRel string) (string, error) {
	trimmed := strings.TrimSpace(rawRel)
	if trimmed == "" || filepath.IsAbs(trimmed) {
		return "", fmt.Errorf("path %q must be non-empty and relative", rawRel)
	}
	candidate := filepath.Join(absRoot, filepath.Clean(trimmed))
	rel, err := filepathRel(absRoot, candidate)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes stack_dir %q", rawRel, absRoot)
	}
	return filepath.ToSlash(rel), nil
}

type resolvedRestoreDB struct {
	cfg  *config.DatabaseConfig
	meta *archive.ManifestDB
}

func resolveStepDatabases(stackDBs []config.DatabaseConfig, manifest *archive.Manifest, databaseID string) ([]resolvedRestoreDB, error) {
	if databaseID == "" {
		if len(stackDBs) == 0 {
			return nil, errors.New("no databases configured for stack")
		}
		out := make([]resolvedRestoreDB, 0, len(stackDBs))
		for i := range stackDBs {
			pair, err := matchConfiguredDBToManifest(&stackDBs[i], manifest)
			if err != nil {
				return nil, err
			}
			out = append(out, pair)
		}
		return out, nil
	}

	dbCfg, ok := findConfiguredDB(stackDBs, databaseID)
	if !ok {
		return nil, fmt.Errorf("database_id %q not found in stack configuration", databaseID)
	}
	pair, err := matchConfiguredDBToManifest(dbCfg, manifest)
	if err != nil {
		return nil, err
	}
	return []resolvedRestoreDB{pair}, nil
}

func matchConfiguredDBToManifest(dbCfg *config.DatabaseConfig, manifest *archive.Manifest) (resolvedRestoreDB, error) {
	dbMeta, ok := findManifestDB(manifest.Databases, dbCfg.ID)
	if !ok {
		return resolvedRestoreDB{}, fmt.Errorf("database_id %q not found in manifest", dbCfg.ID)
	}
	if dbMeta.Driver != dbCfg.Driver {
		return resolvedRestoreDB{}, fmt.Errorf("database %q driver mismatch: manifest=%q configured=%q", dbCfg.ID, dbMeta.Driver, dbCfg.Driver)
	}
	if err := manifest.ValidateArtifactPath(dbMeta.ArtifactPath); err != nil {
		return resolvedRestoreDB{}, fmt.Errorf("database %q artifact: %w", dbCfg.ID, err)
	}
	return resolvedRestoreDB{cfg: dbCfg, meta: dbMeta}, nil
}

func (o *Orchestrator) restoreDatabaseStep(ctx context.Context, rctx *restoreExecutionContext, databaseID string) error {
	resolved, err := resolveStepDatabases(rctx.stack.Databases, rctx.manifest, databaseID)
	if err != nil {
		return err
	}
	unpackRoot, openErr := osOpenRoot(filepath.Clean(rctx.unpackDir))
	if openErr != nil {
		return fmt.Errorf("open restore unpack directory %q: %w", rctx.unpackDir, openErr)
	}

	var stepErr error
	for i := range resolved {
		if dbErr := o.restoreSingleStackDB(ctx, rctx, unpackRoot, resolved[i].cfg, resolved[i].meta); dbErr != nil {
			stepErr = dbErr
			break
		}
	}
	return errors.Join(stepErr, rootClose(unpackRoot))
}

func (o *Orchestrator) restoreSingleStackDB(
	ctx context.Context,
	rctx *restoreExecutionContext,
	unpackRoot *os.Root,
	dbCfg *config.DatabaseConfig,
	dbMeta *archive.ManifestDB,
) error {
	dumpFile, err := unpackRoot.Open(filepath.FromSlash(dbMeta.ArtifactPath))
	if err != nil {
		return fmt.Errorf("open staged database dump %q: %w", dbMeta.ArtifactPath, err)
	}
	limit := archive.EffectiveInnerLimit(dbMeta.UncompressedBytes, globalMaxUncompressedBytes(rctx.global))
	importErr := o.Database.RestoreFromOpenFileWithLimit(ctx, rctx.stack.ComposeFile, dbCfg, dumpFile, dbMeta.ArtifactPath, limit)
	closeErr := fileClose(dumpFile)
	if importErr != nil {
		importErr = fmt.Errorf("import database %q: %w", dbCfg.ID, importErr)
	}
	if closeErr != nil {
		closeErr = fmt.Errorf("close staged database dump %q: %w", dbMeta.ArtifactPath, closeErr)
	}
	return errors.Join(importErr, closeErr)
}

func findConfiguredDB(dbs []config.DatabaseConfig, id string) (*config.DatabaseConfig, bool) {
	for i := range dbs {
		if dbs[i].ID == id {
			return &dbs[i], true
		}
	}
	return nil, false
}

func findManifestDB(dbs []archive.ManifestDB, id string) (*archive.ManifestDB, bool) {
	for i := range dbs {
		if dbs[i].ID == id {
			return &dbs[i], true
		}
	}
	return nil, false
}

func resolveHostFileRestorePlan(
	configured []config.HostFileConfig,
	manifestItems []archive.ManifestHostFile,
	mode string,
) (tarRels []string, dacItems []config.HostFileConfig, err error) {
	switch mode {
	case "", RestoreModeNone:
		return nil, nil, nil
	case RestoreModeAll:
		byPath := make(map[string]archive.ManifestHostFile, len(manifestItems))
		for i := range manifestItems {
			rec := manifestItems[i]
			byPath[filepath.Clean(rec.Path)] = rec
		}
		for i := range configured {
			item := configured[i]
			cleanPath := filepath.Clean(item.Path)
			expectedTarRel := archive.HostPathToTarRel(cleanPath)
			rec, ok := byPath[cleanPath]
			if !ok || !rec.Present {
				if item.Optional {
					continue
				}
				return nil, nil, fmt.Errorf("required host_file %q is not present in archive", cleanPath)
			}
			if rec.TarPath != expectedTarRel {
				return nil, nil, fmt.Errorf("archive host_file %q tar_path %q does not match expected %q", cleanPath, rec.TarPath, expectedTarRel)
			}
			tarRels = append(tarRels, expectedTarRel)
			dacItems = append(dacItems, item)
		}
		return tarRels, dacItems, nil
	default:
		return nil, nil, fmt.Errorf("unsupported host-files mode %q (expected 'none' or 'all')", mode)
	}
}
