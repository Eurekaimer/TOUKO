package desktop

import (
	"context"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"
)

var proxyEnvironment = [...]string{"http_proxy", "HTTP_PROXY", "https_proxy", "HTTPS_PROXY", "all_proxy", "ALL_PROXY"}

func hasProxyEnvironment() bool {
	for _, name := range proxyEnvironment {
		if os.Getenv(name) != "" {
			return true
		}
	}
	return false
}

// Start the lookup while opening SQLite. Apply the result once, before the
// HTTP host can make a request and cache its proxy environment.
func startGitProxy() func() {
	if hasProxyEnvironment() {
		return ensureLoopbackNoProxy
	}
	found := make(chan string, 1)
	go func() { found <- readGitProxy() }()
	return func() { applyGitProxy(<-found) }
}

func readGitProxy() string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "git", "config", "--global", "--get", "http.proxy").Output()
	if err != nil {
		return ""
	}
	raw := strings.TrimSpace(string(out))
	if raw == "" || strings.ContainsAny(raw, "\r\n\x00") {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Hostname() == "" || parsed.User != nil {
		return ""
	}
	switch parsed.Scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return ""
	}
	return raw
}

func applyGitProxy(raw string) {
	if raw == "" {
		return
	}
	_ = os.Setenv("HTTP_PROXY", raw)
	_ = os.Setenv("HTTPS_PROXY", raw)
	_ = os.Setenv("http_proxy", raw)
	_ = os.Setenv("https_proxy", raw)
	ensureLoopbackNoProxy()
}

func ensureLoopbackNoProxy() {
	existing := os.Getenv("NO_PROXY")
	if existing == "" {
		existing = os.Getenv("no_proxy")
	}
	parts := []string{}
	seen := map[string]bool{}
	for _, p := range strings.Split(existing, ",") {
		p = strings.TrimSpace(p)
		if p != "" && !seen[p] {
			seen[p] = true
			parts = append(parts, p)
		}
	}
	for _, host := range []string{"127.0.0.1", "localhost", "::1"} {
		if !seen[host] {
			seen[host] = true
			parts = append(parts, host)
		}
	}
	joined := strings.Join(parts, ",")
	_ = os.Setenv("NO_PROXY", joined)
	_ = os.Setenv("no_proxy", joined)
}
