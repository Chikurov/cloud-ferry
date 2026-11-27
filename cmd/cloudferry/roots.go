package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// destinationRoots is the validated destination layout. Downloads is always
// one of Roots and is also passed separately to the UI as the default folder.
type destinationRoots struct {
	Downloads string
	Roots     []string
}

// resolveDestinationRoots enforces the fail-closed mount policy. A missing
// DOWNLOADS_DIR means the folder was not mounted; creating it silently would
// write into the container layer and lose files on restart, so that is allowed
// only with an explicit opt-in. Optional DEST_ROOTS entries keep the old
// permissive behaviour unless the same opt-in is set.
func resolveDestinationRoots(downloadsRaw, destRootsRaw string, createMissing bool) (destinationRoots, error) {
	downloads, err := cleanRootPath("DOWNLOADS_DIR", downloadsRaw)
	if err != nil {
		return destinationRoots{}, err
	}

	configured, err := splitDestRoots(destRootsRaw)
	if err != nil {
		return destinationRoots{}, err
	}
	if len(configured) > 0 && !containsRoot(configured, downloads) {
		return destinationRoots{}, fmt.Errorf(
			"DEST_ROOTS must include DOWNLOADS_DIR %q: the UI uses it by default; add it explicitly or leave DEST_ROOTS empty",
			downloads,
		)
	}

	// Validate the whole configuration before creating anything: a mismatched
	// DEST_ROOTS must not leave half-created directories behind.
	if err := ensureDownloadsRoot(downloads, createMissing); err != nil {
		return destinationRoots{}, err
	}

	if len(configured) == 0 {
		configured = []string{downloads}
	}
	roots := make([]string, 0, len(configured))
	seen := make(map[string]bool, len(configured))
	for _, root := range configured {
		if root == downloads {
			if !seen[root] {
				roots = append(roots, root)
				seen[root] = true
			}
			continue
		}
		available, err := ensureOptionalRoot(root, createMissing)
		if err != nil {
			return destinationRoots{}, err
		}
		if available && !seen[root] {
			roots = append(roots, root)
			seen[root] = true
		}
	}
	if len(roots) == 0 {
		// Downloads is always present; keep the helper total even if that
		// invariant changes later.
		roots = []string{downloads}
	}
	return destinationRoots{Downloads: downloads, Roots: roots}, nil
}

func cleanRootPath(name, raw string) (string, error) {
	root := strings.TrimSpace(raw)
	if root == "" {
		return "", fmt.Errorf("%s is empty", name)
	}
	if !filepath.IsAbs(root) {
		return "", fmt.Errorf("%s must be an absolute path, got %q", name, root)
	}
	return filepath.Clean(root), nil
}

func splitDestRoots(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var roots []string
	for _, part := range strings.Split(raw, ",") {
		if strings.TrimSpace(part) == "" {
			continue
		}
		root, err := cleanRootPath("DEST_ROOTS entry", part)
		if err != nil {
			return nil, err
		}
		roots = append(roots, root)
	}
	return roots, nil
}

func containsRoot(roots []string, root string) bool {
	for _, candidate := range roots {
		if candidate == root {
			return true
		}
	}
	return false
}

func ensureDownloadsRoot(root string, createMissing bool) error {
	info, err := os.Stat(root)
	switch {
	case err == nil:
		if !info.IsDir() {
			return fmt.Errorf("DOWNLOADS_DIR %q is not a directory: check the mount, a file cannot be a destination root", root)
		}
		return nil
	case errors.Is(err, os.ErrNotExist):
		if !createMissing {
			return fmt.Errorf(
				"DOWNLOADS_DIR %q is missing: check the mount (Umbrel folderAccess or standalone CF_DEST) or set CF_CREATE_MISSING_ROOTS=true (-create-missing-roots) to create it",
				root,
			)
		}
		if err := os.MkdirAll(root, 0o755); err != nil {
			return fmt.Errorf("create DOWNLOADS_DIR %q: %w", root, err)
		}
		return nil
	default:
		return fmt.Errorf("check DOWNLOADS_DIR %q: %w", root, err)
	}
}

// ensureOptionalRoot reports whether an optional root can be used. A missing
// root is skipped unless createMissing is set; an existing non-directory is
// skipped because it is only an optional folder slot.
func ensureOptionalRoot(root string, createMissing bool) (bool, error) {
	info, err := os.Stat(root)
	switch {
	case err == nil:
		return info.IsDir(), nil
	case errors.Is(err, os.ErrNotExist):
		if !createMissing {
			return false, nil
		}
		if err := os.MkdirAll(root, 0o755); err != nil {
			return false, fmt.Errorf("create DEST_ROOTS entry %q: %w", root, err)
		}
		return true, nil
	default:
		return false, fmt.Errorf("check DEST_ROOTS entry %q: %w", root, err)
	}
}
