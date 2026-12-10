// SPDX-License-Identifier: AGPL-3.0-or-later

package itest

import (
	"strings"
	"testing"
)

func TestServeWithUserArgsAreLoopbackAndCredentialed(t *testing.T) {
	for _, kind := range []string{"sftp", "ftp"} {
		args := serveUserArgs(kind, "data", "c.conf", "127.0.0.1:9", "user1", "pw1")
		joined := strings.Join(args, " ")
		for _, want := range []string{"serve " + kind + " data", "--config c.conf", "--addr 127.0.0.1:9", "--user user1", "--pass pw1"} {
			if !strings.Contains(joined, want) {
				t.Errorf("%s args %q missing %q", kind, joined, want)
			}
		}
		if strings.Contains(joined, "--rc") {
			t.Errorf("%s args enable the rc API: %q", kind, joined)
		}
	}
}

func TestHTTPServeArgsAreLoopbackOnly(t *testing.T) {
	joined := strings.Join(httpServeArgs("data", "c.conf", "127.0.0.1:9"), " ")
	for _, want := range []string{"serve http data", "--config c.conf", "--addr 127.0.0.1:9"} {
		if !strings.Contains(joined, want) {
			t.Errorf("args %q missing %q", joined, want)
		}
	}
}

func TestBackendSections(t *testing.T) {
	tests := []struct {
		name, got string
		want      []string
	}{
		{"sftp", sftpSection("127.0.0.1", 2222, "u", "OBS"), []string{"[backend]", "type = sftp", "host = 127.0.0.1", "port = 2222", "user = u", "pass = OBS"}},
		{"ftp", ftpSection("127.0.0.1", 2121, "u", "OBS"), []string{"[backend]", "type = ftp", "host = 127.0.0.1", "port = 2121", "user = u", "pass = OBS"}},
		{"crypt", cryptSection("data", "OBS"), []string{"[backend]", "type = crypt", "remote = data", "password = OBS", "filename_encryption = standard"}},
		{"http", httpSection("http://127.0.0.1:8"), []string{"[backend]", "type = http", "url = http://127.0.0.1:8"}},
		{"memory", memorySection(), []string{"[backend]", "type = memory"}},
	}
	for _, tc := range tests {
		for _, w := range tc.want {
			if !strings.Contains(tc.got, w+"\n") {
				t.Errorf("%s section %q missing line %q", tc.name, tc.got, w)
			}
		}
	}
}

func TestRandomSecretIsFreshAndHex(t *testing.T) {
	a, b := randomSecret(t), randomSecret(t)
	if a == b || len(a) != 32 || strings.Trim(a, "0123456789abcdef") != "" {
		t.Fatalf("secrets %q %q", a, b)
	}
}
