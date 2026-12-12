package desktop

import (
	"context"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"
)

// inheritGitProxy copies an unauthenticated user-level Git http.proxy into the
// desktop process environment when GUI launchers omit shell proxy variables.
// Loopback addresses are always excluded via NO_PROXY so the embedded MyGo
// WebView talks directly to TOUKO's local HTTP host.
func inheritGitProxy() {
	for _, name := range []string{"http_proxy", "HTTP_PROXY", "https_proxy", "HTTPS_PROXY", "all_proxy", "ALL_PROXY"} {
		if os.Getenv(name) != "" {
			ensureLoopbackNoProxy()
			return
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "git", "config", "--global", "--get", "http.proxy").Output()
	if err != nil {
		return
	}
	raw := strings.TrimSpace(string(out))
	if raw == "" || strings.ContainsAny(raw, "\r\n\x00") {
		return
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Hostname() == "" || parsed.User != nil {
		return
	}
	switch parsed.Scheme {
	case "http", "https", "socks5", "socks5h":
	default:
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
