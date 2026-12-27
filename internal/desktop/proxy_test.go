package desktop

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestEnsureLoopbackNoProxy(t *testing.T) {
	for _, tc := range []struct{ upper, lower, want string }{
		{"", "", "127.0.0.1,localhost,::1"},
		{"", "example.org, localhost", "example.org,localhost,127.0.0.1,::1"},
		{" ::1,foo,foo,,127.0.0.1, ::1", "ignored", "::1,foo,127.0.0.1,localhost"},
	} {
		t.Setenv("NO_PROXY", tc.upper)
		t.Setenv("no_proxy", tc.lower)
		ensureLoopbackNoProxy()
		ensureLoopbackNoProxy()
		for _, name := range []string{"NO_PROXY", "no_proxy"} {
			if got := os.Getenv(name); got != tc.want {
				t.Errorf("%s = %q, want %q", name, got, tc.want)
			}
		}
	}
}

func TestInheritGitProxy(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	for _, tc := range []struct{ raw, want string }{
		{"https://user:pass@example.org", ""},
		{"socks5://user@example.org", ""},
		{"ftp://example.org", ""},
		{"http://:8080", ""},
		{"proxy.example:3128", "http://proxy.example:3128"},
		{"socks5h://proxy.example:1234", "socks5h://proxy.example:1234"},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
				t.Setenv(key, "")
			}
			t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "gitconfig"))
			if err := exec.Command("git", "config", "--global", "http.proxy", tc.raw).Run(); err != nil {
				t.Fatal(err)
			}
			apply := startGitProxy()
			apply()
			for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
				if got := os.Getenv(key); got != tc.want {
					t.Errorf("%s = %q, want %q", key, got, tc.want)
				}
			}
			if tc.want != "" && os.Getenv("NO_PROXY") != "127.0.0.1,localhost,::1" {
				t.Fatal("inherited proxy did not exempt loopback")
			}
		})
	}
}
