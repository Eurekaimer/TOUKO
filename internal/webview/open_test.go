package webview

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Eurekaimer/TOUKO/internal/app"
	"github.com/Eurekaimer/TOUKO/internal/localgit"
	"github.com/Eurekaimer/TOUKO/internal/repository"
	"github.com/Eurekaimer/TOUKO/internal/staging"
)

func uploadImage(t *testing.T, f *fixture, data []byte, opts map[string]string) app.AssetView {
	t.Helper()
	out := f.uploadOptions([][]byte{data}, opts, 200)
	var result struct {
		Assets []app.AssetView `json:"assets"`
	}
	if err := json.Unmarshal(out.Body.Bytes(), &result); err != nil || len(result.Assets) != 1 {
		t.Fatalf("upload: %s (%v)", out.Body, err)
	}
	return result.Assets[0]
}

func githubImageFixture(t *testing.T, f *fixture, data []byte) *atomic.Int32 {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.service.Dir, "config.json"), []byte(`{"backend":"github","owner":"owner","name":"gallery","branch":"main"}`), 0600); err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	branchAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/repos/owner/gallery/git/blobs/") {
			t.Errorf("unexpected GitHub request %s", r.URL.Path)
			w.WriteHeader(404)
			return
		}
		requests.Add(1)
		w.Write(data)
	})
	return &requests
}

func TestOpenBrowserAndRequestBoundaries(t *testing.T) {
	f := newFixture(t)
	f.setup()
	id, _ := f.add()
	base := "/api/assets/" + id + "/"
	if err := f.server.OpenAssetByRequestPath(t.Context(), base+"image"); err == nil {
		t.Fatal("native open without a launcher succeeded")
	}
	for _, prefix := range []string{"", "/w/default"} {
		out := f.request("POST", prefix+base+"open", nil, 200)
		var response struct{ Mode, URL string }
		if err := json.Unmarshal(out.Body.Bytes(), &response); err != nil || response.Mode != "browser" || response.URL != prefix+base+"image" {
			t.Fatalf("browser response %s", out.Body)
		}
	}
	f.server.SetFileOpener(func(context.Context, string) error { t.Fatal("untrusted request launched a file"); return nil })
	for _, path := range []string{"/etc/passwd", testOrigin + base + "image", base + "open", base + "image/extra", "/api/assets/bad/image", "/w/../" + base + "image", "/l/unknown/w/default" + base + "image"} {
		if err := f.server.OpenAssetByRequestPath(t.Context(), path); err == nil {
			t.Errorf("accepted %s", path)
		}
	}
	f.request("POST", base+"open", map[string]string{"path": "/tmp/file"}, 400)
	f.request("POST", "/api/assets/11111111-1111-4111-8111-111111111111/open", nil, 404)
	if code := f.raw("POST", base+"open"); code != 403 {
		t.Fatalf("no CSRF: %d", code)
	}
	for _, tc := range []struct {
		method, path string
		code         int
		allow        string
	}{
		{"POST", "/api/assets/bad/open", 400, ""}, {"GET", "/api/assets/bad/image", 400, ""}, {"GET", base + "open", 405, "POST"}, {"HEAD", base + "image", 405, "GET"}, {"GET", base + "unknown", 404, ""}, {"GET", "/api//state", 404, ""},
	} {
		out := f.request(tc.method, tc.path, nil, tc.code)
		var result struct {
			Error struct{ Code, Message string }
		}
		if err := json.Unmarshal(out.Body.Bytes(), &result); err != nil || result.Error.Code != "usage" || result.Error.Message == "" || out.Header().Get("Allow") != tc.allow {
			t.Errorf("%s: %s %v", tc.path, out.Body, out.Header())
		}
	}
}

func TestOpenStagedLibraryMember(t *testing.T) {
	f, lib, ids, token := createLibraryFixture(t)
	member, err := f.server.spaces.open(t.Context(), ids[1], false)
	if err != nil {
		t.Fatal(err)
	}
	child := &fixture{t: t, server: member, service: member.service, csrf: member.csrf}
	data := imageBytes(t)
	asset := uploadImage(t, child, data, nil).Asset
	base := "w/" + ids[1] + "/api/assets/" + asset.ID.String() + "/"
	out := libraryCall(t, f, "POST", lib+base+"open", nil, token)
	if out.Code != 200 || !strings.Contains(out.Body.String(), lib+base+"image") {
		t.Fatalf("library browser: %d %s", out.Code, out.Body)
	}
	if got := f.request("GET", lib+base+"image", nil, 200); !bytes.Equal(got.Body.Bytes(), data) {
		t.Fatal("wrong member preview")
	}
	count := 0
	f.server.SetFileOpener(func(ctx context.Context, path string) error {
		count++
		if path != staging.PayloadPath(member.service.Dir, asset) {
			t.Fatalf("unexpected staged path %s", path)
		}
		return nil
	})
	if got := libraryCall(t, f, "POST", lib+base+"open", nil, member.csrf); got.Code != 403 {
		t.Fatalf("member CSRF accepted: %d", got.Code)
	}
	for prefix, csrf := range map[string]string{"/": member.csrf, lib: token} {
		got := libraryCall(t, f, "POST", prefix+base+"open", nil, csrf)
		if got.Code != 200 || !strings.Contains(got.Body.String(), `"opened":true`) || !strings.Contains(got.Body.String(), `"mode":"desktop"`) {
			t.Fatalf("desktop: %d %s", got.Code, got.Body)
		}
		if err := f.server.OpenAssetByRequestPath(t.Context(), prefix+base+"image?variant=thumb"); err != nil {
			t.Fatal(err)
		}
	}
	config, err := f.server.spaces.loadViews()
	if err != nil {
		t.Fatal(err)
	}
	config.Libraries[0].Workspaces = ids[:1]
	if err := f.server.spaces.saveViews(config); err != nil {
		t.Fatal(err)
	}
	if err := f.server.OpenAssetByRequestPath(t.Context(), lib+base+"image"); err == nil {
		t.Fatal("removed member opened")
	}
	if count != 4 {
		t.Fatalf("launch count %d", count)
	}
}

func TestOpenCommittedImage(t *testing.T) {
	for _, clone := range []bool{true, false} {
		t.Run(map[bool]string{true: "verified clone", false: "remote cache"}[clone], func(t *testing.T) {
			f := newFixture(t)
			f.setup()
			data := imageBytes(t)
			asset := uploadImage(t, f, data, map[string]string{"compute_hash": "true"}).Asset
			f.request("POST", "/api/commit", map[string]string{"message": "publish"}, 200)
			dir := repository.CloneDir(f.service.Dir)
			if clone {
				remote := (&url.URL{Scheme: "file", Path: filepath.Join(f.root, "gallery.git")}).String()
				if err := localgit.Clone(t.Context(), remote, dir, "main", ""); err != nil {
					t.Fatal(err)
				}
			}
			requests := githubImageFixture(t, f, data)
			var paths []string
			f.server.SetFileOpener(func(ctx context.Context, path string) error {
				got, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(got, data) || filepath.Ext(path) != ".png" {
					t.Fatalf("opened wrong bytes at %s: %v", path, err)
				}
				paths = append(paths, path)
				return nil
			})
			base := "/api/assets/" + asset.ID.String() + "/"
			f.request("POST", base+"open", struct{}{}, 200)
			if err := f.server.OpenAssetByRequestPath(t.Context(), base+"image?thumb=1"); err != nil {
				t.Fatal(err)
			}
			if len(paths) != 2 || paths[0] != paths[1] {
				t.Fatalf("opened paths %v", paths)
			}
			if clone {
				if paths[0] != filepath.Join(dir, filepath.FromSlash(repository.ObjectPath(asset))) || requests.Load() != 0 {
					t.Fatalf("not local: %v", paths)
				}
				if err := os.WriteFile(paths[0], make([]byte, len(data)), 0600); err != nil {
					t.Fatal(err)
				}
				f.request("POST", base+"open", nil, 200)
				if paths[2] == paths[0] {
					t.Fatal("opened tampered clone")
				}
			} else {
				if filepath.Dir(paths[0]) != filepath.Join(f.service.Dir, "open-cache") || requests.Load() != 1 {
					t.Fatalf("cache miss: %v, %d requests", paths, requests.Load())
				}
				if err := os.Truncate(paths[0], 1); err != nil {
					t.Fatal(err)
				}
				f.request("POST", base+"open", nil, 200)
				if requests.Load() != 2 {
					t.Fatal("truncated cache reused")
				}
			}
		})
	}
}

func TestSyncAcceptNDJSON(t *testing.T) {
	f := newFixture(t)
	f.setup()
	req := httptest.NewRequest("POST", testOrigin+"/api/sync", strings.NewReader(`{}`))
	req.Header.Set("Origin", testOrigin)
	req.Header.Set("X-Touko-CSRF", f.csrf)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/x-ndjson")
	out := httptest.NewRecorder()
	f.server.ServeHTTP(out, req)
	if out.Code != 200 || !strings.HasPrefix(out.Header().Get("Content-Type"), "application/x-ndjson") || !strings.HasSuffix(out.Body.String(), "\n") {
		t.Fatalf("sync: %d %q %s", out.Code, out.Header().Get("Content-Type"), out.Body)
	}
	lines := strings.Split(strings.TrimSpace(out.Body.String()), "\n")
	if len(lines) == 0 {
		t.Fatalf("empty ndjson stream")
	}
	var last struct {
		Type   string `json:"type"`
		Status int    `json:"status"`
	}
	for _, line := range lines {
		if !json.Valid([]byte(line)) {
			t.Fatalf("invalid ndjson line: %s", line)
		}
		if err := json.Unmarshal([]byte(line), &last); err != nil {
			t.Fatalf("decode ndjson line: %v", err)
		}
	}
	if last.Type != "result" || last.Status != 200 {
		t.Fatalf("unexpected final ndjson record: %+v", last)
	}
}
