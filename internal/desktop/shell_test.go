package desktop

import (
	"testing"

	"github.com/egoist/mygo"
)

func TestDesktopURLBoundaries(t *testing.T) {
	for _, raw := range []string{"file:///tmp/a", "javascript:alert(1)", "https:opaque", "//example.org", "http://:80", "https://user@example.org", "https://example.org\n"} {
		if err := (shellBridge{}).OpenURL(raw); err == nil {
			t.Errorf("accepted %q", raw)
		}
		if windowOpenHandler(testOrigin, nil)(mygo.WindowOpenRequest{URL: raw}) != nil {
			t.Errorf("opened %q in a trusted viewer", raw)
		}
	}
	for _, origin := range []string{"https://example.org", "http://localhost:8111"} {
		if got := webOrigin(origin + "/path?q=1#fragment"); got != origin {
			t.Errorf("origin = %q, want %q", got, origin)
		}
	}
}

func TestSameOriginWindowOpen(t *testing.T) {
	for _, raw := range []string{"/api/assets/id/image", testOrigin + "/w/workspace/api/assets/id/image"} {
		req := mygo.WindowOpenRequest{URL: raw}
		var called string
		handle := windowOpenHandler(testOrigin, func(target string) bool {
			called = target
			return true
		})
		want := raw
		if raw[0] == '/' {
			want = testOrigin + raw
		}
		if handle(req) != nil || called != want {
			t.Fatalf("did not delegate %q exclusively to the asset opener (got %q)", raw, called)
		}
		viewer := windowOpenHandler(testOrigin, func(string) bool { return false })(req)
		if viewer == nil || viewer.Page.DevTools != mygo.DevToolsDisabled || len(viewer.Page.TrustedOrigins) != 1 || viewer.Page.TrustedOrigins[0] != testOrigin {
			t.Fatalf("unsafe or missing preview for %q", raw)
		}
	}
}
