package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestDockerfileInjectsVersion guards the release build: without -X the binary
// keeps the "dev" default no matter which VERSION the image was built with.
func TestDockerfileInjectsVersion(t *testing.T) {
	dockerfile := readRepoFile(t, "Dockerfile")
	if !strings.Contains(dockerfile, "-X main.version=$VERSION") {
		t.Fatal("Dockerfile does not pass -X main.version=$VERSION to go build")
	}
}

// TestMakefileInjectsVersion keeps `make build` honest as well: a local binary
// should report TAG, not just the release image.
func TestMakefileInjectsVersion(t *testing.T) {
	makefile := readRepoFile(t, "Makefile")
	if !strings.Contains(makefile, "-X main.version=$(TAG)") {
		t.Fatal("Makefile build does not pass -X main.version=$(TAG) to go build")
	}
}

// TestRcloneServicesSelfHealStaleSocket is a static guard for the crash-loop
// fix. Docker restarts only the failed rclone container after SIGKILL/OOM, so
// the cleanup must live in the container command, not only in hooks/pre-start
// or the standalone prepare service.
func TestRcloneServicesSelfHealStaleSocket(t *testing.T) {
	tests := []struct {
		name string
		path string
	}{
		{name: "umbrel", path: "cloudferry-migrator/docker-compose.yml"},
		{name: "standalone", path: "deploy/standalone/docker-compose.yml"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			block := composeService(t, readRepoFile(t, tt.path), "rclone")
			for _, want := range []string{
				`entrypoint: ["/bin/sh", "-c"]`,
				"rm -f /run/rclone/*.sock",
				"exec rclone rcd",
				"restart:",
				`user: "1000:1000"`,
				"healthcheck:",
				"core/version",
			} {
				if !strings.Contains(block, want) {
					t.Errorf("rclone service in %s is missing %q", tt.path, want)
				}
			}
			if strings.Contains(block, `command: ["rcd"]`) {
				t.Errorf("rclone service in %s still uses the old command without socket cleanup", tt.path)
			}
		})
	}
}

func readRepoFile(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot(t), name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return string(data)
}

// composeService returns the YAML block of a top-level service. It is a small
// line-based reader on purpose: the repository has no YAML dependency and the
// checks only need one flat service block.
func composeService(t *testing.T, compose, name string) string {
	t.Helper()
	lines := strings.Split(compose, "\n")
	marker := "  " + name + ":"
	start := -1
	for i, line := range lines {
		if strings.TrimRight(line, " \t") == marker {
			start = i
			break
		}
	}
	if start == -1 {
		t.Fatalf("service %q not found", name)
	}
	end := len(lines)
	for i := start + 1; i < len(lines); i++ {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " "))
		if indent == 2 && strings.HasSuffix(trimmed, ":") {
			end = i
			break
		}
	}
	return strings.Join(lines[start:end], "\n")
}
