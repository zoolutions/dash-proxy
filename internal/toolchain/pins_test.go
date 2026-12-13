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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", path))
	require.NoError(t, err)
	return string(b)
}

func match(t *testing.T, text, pattern string) string {
	t.Helper()
	m := regexp.MustCompile(pattern).FindStringSubmatch(text)
	require.NotNil(t, m, "no match for %s", pattern)
	return m[1]
}

func goVersion(t *testing.T) string {
	return match(t, read(t, ".devcontainer/Dockerfile"), `(?m)^ARG GO_VERSION=(\S+)$`)
}

func lintVersionInCI(t *testing.T) string {
	return match(t, read(t, ".github/workflows/ci.yml"), `(?s)golangci-lint-action@.*?version: (v\S+)`)
}

func TestDevcontainerGoVersionMatchesGoMod(t *testing.T) {
	assert.Equal(t, match(t, read(t, "go.mod"), `(?m)^go (\S+)$`), goVersion(t))
}

// The image runs with GOTOOLCHAIN=local, so a toolchain directive newer than
// the image's Go would fail every job before a test runs.
func TestGoModToolchainIsTheImageGo(t *testing.T) {
	m := regexp.MustCompile(`(?m)^toolchain go(\S+)$`).FindStringSubmatch(read(t, "go.mod"))
	if m != nil {
		assert.Equal(t, goVersion(t), m[1])
	}
}

func TestDevcontainerLintVersionMatchesCI(t *testing.T) {
	got := match(t, read(t, ".devcontainer/Dockerfile"), `(?m)^ARG GOLANGCI_LINT_VERSION=(\S+)$`)
	assert.Equal(t, lintVersionInCI(t), got)
}

func TestAgentsInstallsTheLintVersionCIPins(t *testing.T) {
	got := match(t, read(t, "AGENTS.md"), `golangci-lint/v2/cmd/golangci-lint@(v[0-9.]+)`)
	assert.Equal(t, lintVersionInCI(t), got)
}

func TestDevcontainerNamesNoArchitecture(t *testing.T) {
	var code []string
	for _, line := range strings.Split(read(t, ".devcontainer/Dockerfile"), "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "#") {
			code = append(code, line)
		}
	}
	assert.NotRegexp(t, `x86_64|amd64|aarch64|arm64`, strings.Join(code, "\n"), "it must build on arm64 and amd64 alike")
}

func TestTaktRunsJobsInTheDevcontainerFromTheRoot(t *testing.T) {
	takt := read(t, "takt.yml")
	assert.Regexp(t, `(?m)^image: \.devcontainer$`, takt)

	// A job starts in the caller's subdirectory; cd "$(git …)" is cd "" when
	// git fails, so the root is named first and the cd fails loudly.
	runs := regexp.MustCompile(`(?m)^    run: (.*)$`).FindAllStringSubmatch(takt, -1)
	require.Len(t, runs, 3, "takt.yml names test, lint and verify")
	for _, run := range runs {
		assert.True(t, strings.HasPrefix(run[1], `root=$(git rev-parse --show-toplevel) && cd "$root" && `), "job %q must cd to the repository root first", run[1])
	}
}

// A bare `test -z "$(gofmt -l …)"` fails with an empty log.
func TestVerifyPrintsTheFilesGofmtWouldChange(t *testing.T) {
	assert.Contains(t, read(t, "takt.yml"), `fmt=$(gofmt -l internal/ cmd/) && { test -z "$fmt" || { echo "$fmt"; false; }; }`)
}
