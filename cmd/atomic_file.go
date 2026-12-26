package cmd

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Usefused/cli/internal/configfile"
)

// maxBackupFileBytes bounds pre-mutation rollback snapshots so unexpectedly huge or special files cannot exhaust memory.
const maxBackupFileBytes = 16 << 20

type contentValidator func([]byte) error

// fileBackup snapshots exact pre-mutation file state so multi-file syncs can roll back cleanly.
type fileBackup struct {
	path        string
	data        []byte
	mode        os.FileMode
	existed     bool
	createdDirs []string
}

// captureFileBackup records existing regular-file contents or missing parent dirs for crash-safe rollback.
// It delegates symlink, regularity, TOCTOU, and size checks to configfile.ReadRegularFileBounded.
func captureFileBackup(targetPath string) (fileBackup, error) {
	backup := fileBackup{path: targetPath, mode: 0o644}
	data, info, err := configfile.ReadRegularFileBounded(targetPath, maxBackupFileBytes)
	// Missing destinations record any absent parent directories so rollback can prune empty dirs it creates.
	if errors.Is(err, os.ErrNotExist) {
		backup.createdDirs = collectMissingParentDirs(targetPath)
		return backup, nil
	}
	// Symlinks, non-regular targets, oversized files, and unexpected stat/read errors must fail closed before mutation.
	if err != nil {
		return backup, fmt.Errorf("backup %s: %w", targetPath, err)
	}
	backup.data = data
	backup.mode = info.Mode().Perm()
	backup.existed = true
	return backup, nil
}

// collectMissingParentDirs walks upward from targetPath's parent and returns nonexistent directories deepest-first.
func collectMissingParentDirs(targetPath string) []string {
	var missing []string
	dir := filepath.Dir(targetPath)
	for {
		// Stop at the current directory marker or filesystem root.
		if dir == "." || dir == "" {
			break
		}
		_, err := os.Lstat(dir)
		// Stop once an existing ancestor is reached; only absent subdirectories will be created by this batch.
		if !errors.Is(err, os.ErrNotExist) {
			break
		}
		missing = append(missing, dir)
		parent := filepath.Dir(dir)
		// Filesystem root terminates upward traversal cleanly.
		if parent == dir {
			break
		}
		dir = parent
	}
	return missing
}

// rollbackFileBackups restores backed-up files in reverse order and removes empty directories created during the batch.
func rollbackFileBackups(backups []fileBackup) error {
	var errs []error
	for i := len(backups) - 1; i >= 0; i-- {
		b := backups[i]
		// Existing files regain their exact bytes and mode; newly created files are removed to restore absence.
		if b.existed {
			if err := atomicWriteFile(b.path, b.data, b.mode, nil); err != nil {
				errs = append(errs, fmt.Errorf("restore %s: %w", b.path, err))
			}
			continue
		}
		if err := os.Remove(b.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("remove %s: %w", b.path, err))
		}
	}
	// Collect all unique created directories across every backup before sorting globally deepest-first,
	// so shallower parents referenced by a later backup are never evaluated before deeper children are pruned.
	seenDir := make(map[string]bool)
	var dirs []string
	for _, b := range backups {
		for _, dir := range b.createdDirs {
			clean := filepath.Clean(dir)
			// Deduplicate shared ancestors so each directory is checked and removed at most once.
			if seenDir[clean] {
				continue
			}
			seenDir[clean] = true
			dirs = append(dirs, clean)
		}
	}
	sep := string(filepath.Separator)
	sort.Slice(dirs, func(i, j int) bool {
		depthI := strings.Count(dirs[i], sep)
		depthJ := strings.Count(dirs[j], sep)
		// Deeper separator count must precede shallower parents; length and lex order break ties deterministically.
		if depthI != depthJ {
			return depthI > depthJ
		}
		if len(dirs[i]) != len(dirs[j]) {
			return len(dirs[i]) > len(dirs[j])
		}
		return dirs[i] < dirs[j]
	})
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		// Skip missing or non-empty directories so unowned files are never disturbed.
		if err != nil || len(entries) > 0 {
			continue
		}
		// Ignore races where the directory disappeared between ReadDir and Remove.
		if rmErr := os.Remove(dir); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("remove dir %s: %w", dir, rmErr))
		}
	}
	return errors.Join(errs...)
}

// atomicCreateFile writes data to a sibling temp file and hard-links it into path so existing files are never replaced.
func atomicCreateFile(path string, data []byte, mode fs.FileMode, validate contentValidator) error {
	if validate != nil {
		if err := validate(data); err != nil {
			return fmt.Errorf("refusing to create %s with invalid content: %w", path, err)
		}
	}
	temp, err := createSiblingTemp(path, mode.Perm())
	if err != nil {
		return err
	}
	tempPath := temp.Name()
	defer func() { _ = os.Remove(tempPath) }()
	if err := writeAndSyncTemp(temp, data); err != nil {
		return err
	}
	// Why: linking a completed sibling file publishes it atomically while
	// O_EXCL-style existence checks ensure init can never replace another
	// process's config between a preliminary stat and the final write.
	if err := os.Link(tempPath, path); err != nil {
		// Wrap os.ErrExist so callers can detect pre-existing targets with errors.Is instead of string matching.
		if os.IsExist(err) {
			return fmt.Errorf("config %s already exists; pass --extend to merge into it: %w", path, os.ErrExist)
		}
		return fmt.Errorf("create %s: %w", path, err)
	}
	syncDirectory(filepath.Dir(path))
	return nil
}

func atomicWriteFile(path string, data []byte, defaultMode fs.FileMode, validate contentValidator) error {
	mode, err := existingFileMode(path, defaultMode)
	if err != nil {
		return err
	}
	temp, err := createSiblingTemp(path, mode)
	if err != nil {
		return err
	}
	tempPath := temp.Name()
	defer func() { _ = os.Remove(tempPath) }()
	if err := writeAndSyncTemp(temp, data); err != nil {
		return err
	}
	if validate != nil {
		if err := validate(data); err != nil {
			return fmt.Errorf("refusing to replace %s with invalid content: %w", path, err)
		}
	}
	if err := os.Rename(tempPath, path); err != nil {
		return err
	}
	syncDirectory(filepath.Dir(path))
	return nil
}

func existingFileMode(path string, fallback fs.FileMode) (fs.FileMode, error) {
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		return fallback.Perm(), nil
	}
	if err != nil {
		return 0, err
	}
	return info.Mode().Perm(), nil
}

func createSiblingTemp(path string, mode fs.FileMode) (*os.File, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, err
	}
	// Why: a sibling temporary file guarantees rename stays on the same
	// filesystem, which is required for atomic replacement.
	temp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return nil, err
	}
	if err := temp.Chmod(mode); err != nil {
		_ = temp.Close()
		_ = os.Remove(temp.Name())
		return nil, err
	}
	return temp, nil
}

func writeAndSyncTemp(temp *os.File, data []byte) error {
	if _, err := temp.Write(data); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		return err
	}
	return temp.Close()
}

func syncDirectory(path string) {
	dir, err := os.Open(path)
	if err != nil {
		return
	}
	defer dir.Close()
	// Directory fsync is not supported by every platform/filesystem, so the
	// atomic rename remains successful even when this durability hint fails.
	_ = dir.Sync()
}
