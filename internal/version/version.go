// SPDX-License-Identifier: AGPL-3.0-or-later

// Package version is the single in-code source of truth for the build version.
//
// Version is "X.Y.Z" or "X.Y.Z+N" where N is the build number. It comes from the
// embedded VERSION file; only Commit is injected at build time:
//
//	-ldflags "-X github.com/cforqol/storageplane/internal/version.Commit=abc1234"
package version

import (
	_ "embed"
	"fmt"
	"strconv"
	"strings"
)

// versionFile is the single source of truth: the binary, the Docker image
// tags and the image label are all derived from it.
//
//go:embed VERSION
var versionFile string

// Version defaults to the embedded VERSION file; Commit is set via -ldflags.
var (
	Version = strings.TrimSpace(versionFile)
	Commit  = "unknown"
)

// parse splits v into its semver part and build number. A missing build number
// is 0. A malformed one yields 0 and ok=false; it never panics.
func parse(v string) (semver string, build int, ok bool) {
	semver, num, found := strings.Cut(v, "+")
	if semver == "" {
		return "", 0, false
	}
	if !found {
		return semver, 0, true
	}
	n, err := strconv.ParseUint(num, 10, 31)
	if err != nil {
		return semver, 0, false
	}
	return semver, int(n), true
}

// Semver returns the version without its build number.
func Semver() string {
	s, _, _ := parse(Version)
	return s
}

// Build returns the build number, 0 when absent or malformed.
func Build() int {
	_, b, _ := parse(Version)
	return b
}

// Env returns the APP_VERSION and APP_BUILD_NUMBER values derived from Version.
func Env() map[string]string {
	return map[string]string{
		"APP_VERSION":      Semver(),
		"APP_BUILD_NUMBER": strconv.Itoa(Build()),
	}
}

// String is the human-readable form shown by -version.
func String() string {
	return fmt.Sprintf("%s (build %d, commit %s)", Semver(), Build(), Commit)
}
