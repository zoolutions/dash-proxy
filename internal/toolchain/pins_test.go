// Package toolchain pins the Takt test image (.devcontainer/, takt.yml) to the
// versions the module and CI already declare, so a Go or golangci-lint bump in
// one place cannot leave the fleet's test image behind.
package toolchain

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", path))
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

func match(t *testing.T, text, pattern, what string) string {
	t.Helper()
	m := regexp.MustCompile(pattern).FindStringSubmatch(text)
	if m == nil {
		t.Fatalf("%s: no match for %s", what, pattern)
	}
	return m[1]
}

func TestDevcontainerGoVersionMatchesGoMod(t *testing.T) {
	want := match(t, read(t, "go.mod"), `(?m)^go (\S+)$`, "go.mod")
	got := match(t, read(t, ".devcontainer/Dockerfile"), `(?m)^ARG GO_VERSION=(\S+)$`, "Dockerfile")
	if got != want {
		t.Errorf("GO_VERSION = %s, go.mod says %s", got, want)
	}
}

func TestDevcontainerLintVersionMatchesCI(t *testing.T) {
	want := match(t, read(t, ".github/workflows/ci.yml"), `(?s)golangci-lint-action@.*?version: (v\S+)`, "ci.yml")
	got := match(t, read(t, ".devcontainer/Dockerfile"), `(?m)^ARG GOLANGCI_LINT_VERSION=(\S+)$`, "Dockerfile")
	if got != want {
		t.Errorf("GOLANGCI_LINT_VERSION = %s, ci.yml pins %s", got, want)
	}
}

func TestDevcontainerNamesNoArchitecture(t *testing.T) {
	var code []string
	for _, line := range strings.Split(read(t, ".devcontainer/Dockerfile"), "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "#") {
			code = append(code, line)
		}
	}
	if m := regexp.MustCompile(`x86_64|amd64|aarch64|arm64`).FindString(strings.Join(code, "\n")); m != "" {
		t.Errorf("Dockerfile names %s; it must build on arm64 and amd64 alike", m)
	}
}

func TestTaktRunsJobsInTheDevcontainerFromTheRoot(t *testing.T) {
	takt := read(t, "takt.yml")
	if !regexp.MustCompile(`(?m)^image: \.devcontainer$`).MatchString(takt) {
		t.Error("takt.yml must say image: .devcontainer")
	}
	// A job starts in the caller's subdirectory; cd "$(git …)" is cd "" when
	// git fails, so the root is named first and the cd fails loudly.
	runs := regexp.MustCompile(`(?m)^    run: (.*)$`).FindAllStringSubmatch(takt, -1)
	if len(runs) < 3 {
		t.Fatalf("takt.yml names %d jobs, want test, lint and verify", len(runs))
	}
	for _, run := range runs {
		if !strings.HasPrefix(run[1], `root=$(git rev-parse --show-toplevel) && cd "$root" && `) {
			t.Errorf("job %q must cd to the repository root first", run[1])
		}
	}
}
