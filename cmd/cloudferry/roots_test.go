package main

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestResolveDestinationRootsDefaultsToDownloads(t *testing.T) {
	downloads := mkdirAll(t, filepath.Join(t.TempDir(), "downloads"))

	for _, destRoots := range []string{"", "  ", " , "} {
		got, err := resolveDestinationRoots(downloads+string(filepath.Separator), destRoots, false)
		if err != nil {
			t.Fatalf("DEST_ROOTS=%q: resolve roots: %v", destRoots, err)
		}
		if got.Downloads != downloads {
			t.Errorf("DEST_ROOTS=%q: Downloads = %q, want %q", destRoots, got.Downloads, downloads)
		}
		if want := []string{downloads}; !slices.Equal(got.Roots, want) {
			t.Errorf("DEST_ROOTS=%q: Roots = %q, want %q", destRoots, got.Roots, want)
		}
	}
}

func TestResolveDestinationRootsMissingDownloadsFailsClosed(t *testing.T) {
	downloads := filepath.Join(t.TempDir(), "downloads")

	_, err := resolveDestinationRoots(downloads, "", false)
	requireErrorContains(t, err, "DOWNLOADS_DIR", "mount", "CF_CREATE_MISSING_ROOTS", downloads)
	if _, statErr := os.Stat(downloads); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("missing downloads was created without opt-in: %v", statErr)
	}
}

func TestResolveDestinationRootsCreatesMissingDownloadsWithFlag(t *testing.T) {
	downloads := filepath.Join(t.TempDir(), "downloads")

	got, err := resolveDestinationRoots(downloads, "", true)
	if err != nil {
		t.Fatalf("resolve roots: %v", err)
	}
	info, err := os.Stat(downloads)
	if err != nil {
		t.Fatalf("downloads was not created: %v", err)
	}
	if !info.IsDir() {
		t.Fatalf("downloads is not a directory: %v", info.Mode())
	}
	if want := []string{downloads}; !slices.Equal(got.Roots, want) {
		t.Errorf("Roots = %q, want %q", got.Roots, want)
	}
}

func TestResolveDestinationRootsRejectsFileDownloads(t *testing.T) {
	downloads := writeFile(t, filepath.Join(t.TempDir(), "downloads"))

	_, err := resolveDestinationRoots(downloads, "", true)
	requireErrorContains(t, err, "DOWNLOADS_DIR", "not a directory")
}

func TestResolveDestinationRootsRejectsRelativePaths(t *testing.T) {
	t.Run("downloads", func(t *testing.T) {
		_, err := resolveDestinationRoots("downloads", "", true)
		requireErrorContains(t, err, "DOWNLOADS_DIR", "absolute path")
	})

	t.Run("dest roots entry", func(t *testing.T) {
		downloads := mkdirAll(t, filepath.Join(t.TempDir(), "downloads"))
		_, err := resolveDestinationRoots(downloads, downloads+",relative/destination", false)
		requireErrorContains(t, err, "DEST_ROOTS entry", "absolute path")
	})
}

func TestResolveDestinationRootsRequiresDownloadsInDestRoots(t *testing.T) {
	base := t.TempDir()
	downloads := mkdirAll(t, filepath.Join(base, "downloads"))
	other := mkdirAll(t, filepath.Join(base, "destination"))

	_, err := resolveDestinationRoots(downloads, other, false)
	requireErrorContains(t, err, "DOWNLOADS_DIR", downloads, "DEST_ROOTS")
}

func TestResolveDestinationRootsConfigErrorDoesNotCreateAnything(t *testing.T) {
	base := t.TempDir()
	downloads := filepath.Join(base, "downloads")
	other := mkdirAll(t, filepath.Join(base, "destination"))

	_, err := resolveDestinationRoots(downloads, other, true)
	requireErrorContains(t, err, "DEST_ROOTS", "DOWNLOADS_DIR")
	if _, statErr := os.Stat(downloads); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("downloads was created before DEST_ROOTS was validated: %v", statErr)
	}
}

func TestResolveDestinationRootsSkipsMissingOptionalRoot(t *testing.T) {
	base := t.TempDir()
	downloads := mkdirAll(t, filepath.Join(base, "downloads"))
	optional := filepath.Join(base, "destination")

	got, err := resolveDestinationRoots(downloads, downloads+","+optional, false)
	if err != nil {
		t.Fatalf("resolve roots: %v", err)
	}
	if want := []string{downloads}; !slices.Equal(got.Roots, want) {
		t.Errorf("Roots = %q, want %q", got.Roots, want)
	}
	if _, statErr := os.Stat(optional); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("optional root was created without opt-in: %v", statErr)
	}
}

func TestResolveDestinationRootsCreatesMissingOptionalRoot(t *testing.T) {
	base := t.TempDir()
	downloads := mkdirAll(t, filepath.Join(base, "downloads"))
	optional := filepath.Join(base, "destination")

	got, err := resolveDestinationRoots(downloads, downloads+","+optional, true)
	if err != nil {
		t.Fatalf("resolve roots: %v", err)
	}
	if want := []string{downloads, optional}; !slices.Equal(got.Roots, want) {
		t.Errorf("Roots = %q, want %q", got.Roots, want)
	}
	info, err := os.Stat(optional)
	if err != nil || !info.IsDir() {
		t.Fatalf("optional root was not created as a directory: %v", err)
	}
}

func TestResolveDestinationRootsSkipsOptionalFile(t *testing.T) {
	base := t.TempDir()
	downloads := mkdirAll(t, filepath.Join(base, "downloads"))
	optional := writeFile(t, filepath.Join(base, "destination"))

	for _, createMissing := range []bool{false, true} {
		got, err := resolveDestinationRoots(downloads, downloads+","+optional, createMissing)
		if err != nil {
			t.Fatalf("createMissing=%v: resolve roots: %v", createMissing, err)
		}
		if want := []string{downloads}; !slices.Equal(got.Roots, want) {
			t.Errorf("createMissing=%v: Roots = %q, want %q", createMissing, got.Roots, want)
		}
	}
}

func TestResolveDestinationRootsNormalizesAndDeduplicates(t *testing.T) {
	base := t.TempDir()
	downloads := mkdirAll(t, filepath.Join(base, "downloads"))
	optional := mkdirAll(t, filepath.Join(base, "destination"))

	got, err := resolveDestinationRoots(
		downloads+string(filepath.Separator),
		" "+downloads+string(filepath.Separator)+" , "+optional+string(filepath.Separator)+" ,"+downloads,
		false,
	)
	if err != nil {
		t.Fatalf("resolve roots: %v", err)
	}
	if want := []string{downloads, optional}; !slices.Equal(got.Roots, want) {
		t.Errorf("Roots = %q, want %q", got.Roots, want)
	}
}

func TestResolveDestinationRootsCreatesDownloadsAndOptionalWithFlag(t *testing.T) {
	base := t.TempDir()
	downloads := filepath.Join(base, "downloads")
	optional := filepath.Join(base, "destination")

	got, err := resolveDestinationRoots(downloads, downloads+","+optional, true)
	if err != nil {
		t.Fatalf("resolve roots: %v", err)
	}
	if want := []string{downloads, optional}; !slices.Equal(got.Roots, want) {
		t.Errorf("Roots = %q, want %q", got.Roots, want)
	}
	for _, root := range got.Roots {
		info, err := os.Stat(root)
		if err != nil || !info.IsDir() {
			t.Errorf("%s was not created as a directory: %v", root, err)
		}
	}
}

func TestEnvBool(t *testing.T) {
	tests := []struct {
		value string
		want  bool
	}{
		{"", false},
		{"false", false},
		{"0", false},
		{"true", true},
		{"TRUE", true},
		{" 1 ", true},
		{"yes", false},
	}
	for _, tt := range tests {
		t.Setenv("CF_TEST_BOOL", tt.value)
		if got := envBool("CF_TEST_BOOL"); got != tt.want {
			t.Errorf("envBool(%q) = %v, want %v", tt.value, got, tt.want)
		}
	}
}

func mkdirAll(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	return path
}

func writeFile(t *testing.T, path string) string {
	t.Helper()
	if err := os.WriteFile(path, []byte("not a directory"), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

func requireErrorContains(t *testing.T, err error, substrings ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("expected an error, got nil")
	}
	for _, want := range substrings {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err, want)
		}
	}
}
