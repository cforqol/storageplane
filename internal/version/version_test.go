// SPDX-License-Identifier: AGPL-3.0-or-later

package version

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	tests := []struct {
		in        string
		semver    string
		build     int
		wantValid bool
	}{
		{"1.2.3", "1.2.3", 0, true},
		{"1.2.3+45", "1.2.3", 45, true},
		{"0.0.0-dev", "0.0.0-dev", 0, true},
		{"1.2.3+x", "1.2.3", 0, false},
		{"1.2.3+", "1.2.3", 0, false},
		{"1.2.3+-4", "1.2.3", 0, false},
		{"", "", 0, false},
	}
	for _, tc := range tests {
		t.Run(tc.in, func(t *testing.T) {
			semver, build, ok := parse(tc.in)
			if semver != tc.semver || build != tc.build || ok != tc.wantValid {
				t.Fatalf("parse(%q) = %q, %d, %v; want %q, %d, %v",
					tc.in, semver, build, ok, tc.semver, tc.build, tc.wantValid)
			}
		})
	}
}

func withBuild(t *testing.T, v, c string) {
	t.Helper()
	oldV, oldC := Version, Commit
	Version, Commit = v, c
	t.Cleanup(func() { Version, Commit = oldV, oldC })
}

func TestDefaultVersionIsTheVersionFile(t *testing.T) {
	raw, err := os.ReadFile("VERSION")
	if err != nil {
		t.Fatal(err)
	}
	want := strings.TrimSpace(string(raw))
	if Version != want {
		t.Fatalf("Version = %q, VERSION file = %q", Version, want)
	}
	// X.Y.Z+N while the branch is in progress, bare X.Y.Z once finalized.
	if _, _, ok := parse(Version); !ok {
		t.Fatalf("VERSION %q is not X.Y.Z or X.Y.Z+N", Version)
	}
	if Commit != "unknown" {
		t.Fatalf("Commit default = %q", Commit)
	}
}

func repoFile(t *testing.T, parts ...string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(append([]string{"..", ".."}, parts...)...))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// The binary and the Docker image must share one version source: only the
// VERSION file may define it, and no build file may override it.
func TestNoBuildFileOverridesTheVersion(t *testing.T) {
	files := map[string]string{
		"Makefile":   repoFile(t, "Makefile"),
		"Dockerfile": repoFile(t, "Dockerfile"),
		"docker.yml": repoFile(t, ".github", "workflows", "docker.yml"),
	}
	for name, body := range files {
		if strings.Contains(body, "version.Version") {
			t.Errorf("%s overrides version.Version; the VERSION file is the only source", name)
		}
		if strings.Contains(body, "steps.meta.outputs.version") {
			t.Errorf("%s passes the metadata-action version to the build", name)
		}
	}
}

// Only main and release tags may publish an image; a PR or a manual run on a
// branch builds and verifies without pushing.
func TestDockerWorkflowPublishesOnlyFromMainAndTags(t *testing.T) {
	body := repoFile(t, ".github", "workflows", "docker.yml")
	if strings.Contains(body, "event_name != 'pull_request'") {
		t.Error("docker.yml publishes from any non-PR event, including manual runs on branches")
	}
	// The write permissions live in the publish job alone, never at the top or in verify.
	pub := strings.Index(body, "\n  publish:")
	if pub < 0 || strings.Contains(body[:pub], "packages: write") {
		t.Error("packages: write must only be granted in the publish job")
	}
	if got := strings.Count(body, "github.ref_type == 'tag' || github.ref == 'refs/heads/main'"); got != 2 {
		t.Errorf("publish condition appears %d times, want 2 (the publish job and the push flag)", got)
	}
}

func TestDockerWorkflowTagsFromTheVersionFile(t *testing.T) {
	body := repoFile(t, ".github", "workflows", "docker.yml")
	for _, want := range []string{"internal/version/VERSION", "--version"} {
		if !strings.Contains(body, want) {
			t.Errorf("docker.yml does not reference %q", want)
		}
	}
}

func TestEnv(t *testing.T) {
	withBuild(t, "1.2.3+45", "abc1234")
	env := Env()
	if env["APP_VERSION"] != "1.2.3" || env["APP_BUILD_NUMBER"] != "45" || len(env) != 2 {
		t.Fatalf("env = %v", env)
	}
}

func TestEnvWithoutBuildNumber(t *testing.T) {
	withBuild(t, "1.2.3", "abc1234")
	if got := Env()["APP_BUILD_NUMBER"]; got != "0" {
		t.Fatalf("build number = %q, want 0", got)
	}
}

func TestStringShowsVersionBuildAndCommit(t *testing.T) {
	withBuild(t, "1.2.3+45", "abc1234")
	got := String()
	for _, want := range []string{"1.2.3", "build 45", "abc1234"} {
		if !strings.Contains(got, want) {
			t.Errorf("String() = %q, missing %q", got, want)
		}
	}
}

func TestMalformedBuildNumberDoesNotPanic(t *testing.T) {
	withBuild(t, "1.2.3+x", "abc")
	if Env()["APP_BUILD_NUMBER"] != "0" {
		t.Fatal("malformed build number must read as 0")
	}
	_ = String()
}
