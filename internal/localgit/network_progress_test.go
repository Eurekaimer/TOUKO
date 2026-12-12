package localgit

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func isolatedGitEnvironment(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, name := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(name, "")
	}
}

func TestCloneRetriesIdleTransportAndReportsFailure(t *testing.T) {
	isolatedGitEnvironment(t)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(4 * time.Second):
		}
	}))
	defer server.Close()
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	var mu sync.Mutex
	var events []Progress
	ctx = WithProgress(ctx, func(p Progress) {
		mu.Lock()
		events = append(events, p)
		mu.Unlock()
	})
	_, err := runNetwork(ctx, dir, "", true, 1, 3, "clone", "--progress", "--", server.URL+"/gallery.git", dir)
	if err == nil || !strings.Contains(err.Error(), "all 3 attempts failed") {
		t.Fatalf("expected exhausted low-speed retries, got %v", err)
	}
	if got := requests.Load(); got != 3 {
		t.Fatalf("expected three real Git HTTP attempts, got %d", got)
	}
	mu.Lock()
	defer mu.Unlock()
	var retries []int
	for _, event := range events {
		if event.Phase == "retry" {
			retries = append(retries, event.Attempt)
		}
	}
	if fmt.Sprint(retries) != "[2 3]" {
		t.Fatalf("retry progress did not describe actual attempts: %v", retries)
	}
}

func TestCloneRecognizesIdleTimeoutAfterLongProgress(t *testing.T) {
	var events []Progress
	ctx := WithProgress(t.Context(), func(p Progress) { events = append(events, p) })
	writer := &gitProgressWriter{ctx: ctx}
	_, _ = writer.Write([]byte(strings.Repeat("Receiving objects:  1% (1/100)\r", 3000)))
	_, _ = writer.Write([]byte("fatal: Operation too slow. Less than 1 bytes/sec transferred\n"))
	if !writer.timedOut {
		t.Fatal("long clone output hid the idle timeout, preventing retry")
	}
	if len(events) == 0 || events[len(events)-1].Phase != "receiving" {
		t.Fatal("real Git progress was not reported")
	}
}

func TestCloneUsesUserGitProxyWithoutLoadingOtherGlobalSettings(t *testing.T) {
	isolatedGitEnvironment(t)
	var requests atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Error(w, "proxy denied this test request", http.StatusForbidden)
	}))
	defer proxy.Close()
	cmd := exec.Command("git", "config", "--global", "http.proxy", proxy.URL)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("configure test proxy: %v: %s", err, out)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err := Clone(ctx, "http://example.invalid/gallery.git", filepath.Join(t.TempDir(), "clone"), "main", "")
	if err == nil {
		t.Fatal("expected the proxy's 403 to fail the clone")
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("expected the configured proxy once, got %d requests", got)
	}
}
