package version

import (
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

func TestDefaults(t *testing.T) {
	if Version != "0.0.0-dev" || Commit != "unknown" {
		t.Fatalf("defaults = %q, %q", Version, Commit)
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
