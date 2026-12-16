package services

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// DefaultUploadDirectory is the mounted upload volume in container deployments.
// Local/binary deployments override it through UPLOAD_DIR so the Go gateway and
// Python sidecar share the same filesystem location.
const DefaultUploadDirectory = "/data/uploads"

// UploadDirectory returns one absolute, cleaned root for all managed reference
// files. Relative paths are deliberately ignored: the sidecar runs as a
// separate process and its working directory need not match the gateway's.
func UploadDirectory() string {
	configured := strings.TrimSpace(os.Getenv("UPLOAD_DIR"))
	if configured == "" || !filepath.IsAbs(configured) {
		return DefaultUploadDirectory
	}
	return filepath.Clean(configured)
}

// EnsureUploadDirectory creates the configured upload root before a reference
// upload, URL import, or temporary analysis file is written.
func EnsureUploadDirectory() (string, error) {
	directory := UploadDirectory()
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return "", err
	}
	return directory, nil
}

// ManagedUploadPath verifies that a path belongs to the configured upload root
// before a cleanup operation removes it.
func ManagedUploadPath(filePath string) (string, error) {
	root, err := filepath.Abs(UploadDirectory())
	if err != nil {
		return "", err
	}
	target, err := filepath.Abs(filePath)
	if err != nil {
		return "", err
	}
	if !pathWithinManagedRoot(root, target, false) {
		return "", os.ErrPermission
	}

	// filepath.Rel only checks the lexical path. Resolve the configured root and
	// the target's parent so an upload subdirectory symlink cannot redirect a
	// cleanup outside the managed volume. The final component is intentionally
	// not resolved: os.Remove on a symlink removes the link itself.
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		resolvedRoot = root
	}
	resolvedParent, err := filepath.EvalSymlinks(filepath.Dir(target))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// An absent parent makes the eventual remove idempotently return
			// os.ErrNotExist. There is no existing symlink chain to escape through.
			return target, nil
		}
		return "", err
	}
	if !pathWithinManagedRoot(resolvedRoot, resolvedParent, true) {
		return "", os.ErrPermission
	}
	return target, nil
}

func pathWithinManagedRoot(root, target string, allowRoot bool) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	if rel == "." {
		return allowRoot
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}
