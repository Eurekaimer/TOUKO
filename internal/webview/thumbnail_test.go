package webview

import (
	"bytes"
	"image"
	"image/color/palette"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"math/rand/v2"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/gen2brain/webp"
)

func noisyImage(w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	rng := rand.New(rand.NewPCG(13, 24))
	for i := 0; i < len(img.Pix); i += 4 {
		n := rng.Uint32()
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = byte(n), byte(n>>8), byte(n>>16), 255
	}
	return img
}

func withSmallThumbnailThreshold(t *testing.T) {
	t.Helper()
	oldBytes, oldWebP, oldSide, oldPixels := thumbnailMinBytes, thumbnailWebPMinBytes, thumbnailMinSide, thumbnailMinPixels
	thumbnailMinBytes, thumbnailWebPMinBytes, thumbnailMinSide, thumbnailMinPixels = 48<<10, 48<<10, thumbSide, 1<<60
	t.Cleanup(func() {
		thumbnailMinBytes, thumbnailWebPMinBytes, thumbnailMinSide, thumbnailMinPixels = oldBytes, oldWebP, oldSide, oldPixels
	})
}

func TestThumbnailConcurrentRemoteCache(t *testing.T) {
	withSmallThumbnailThreshold(t)
	f := newFixture(t)
	f.setup()
	var buf bytes.Buffer
	if err := png.Encode(&buf, noisyImage(800, 400)); err != nil {
		t.Fatal(err)
	}
	asset := uploadImage(t, f, buf.Bytes(), nil).Asset
	f.request("POST", "/api/commit", map[string]string{"message": "publish"}, 200)
	requests := githubImageFixture(t, f, buf.Bytes())
	path := "/api/assets/" + asset.ID.String() + "/image"
	var group sync.WaitGroup
	var results [8]*httptest.ResponseRecorder
	for i := range results {
		group.Go(func() {
			out := httptest.NewRecorder()
			f.server.ServeHTTP(out, httptest.NewRequest("GET", testOrigin+path+"?variant=thumb", nil))
			results[i] = out
		})
	}
	group.Wait()
	first := results[0]
	for _, out := range results {
		if out.Code != 200 || out.Header().Get("Content-Type") != "image/webp" || out.Header().Get("Content-Length") != strconv.Itoa(out.Body.Len()) || !bytes.Equal(out.Body.Bytes(), first.Body.Bytes()) {
			t.Fatalf("thumbnail: %d %v", out.Code, out.Header())
		}
	}
	cfg, err := webp.DecodeConfig(bytes.NewReader(first.Body.Bytes()))
	if err != nil || cfg.Width != 480 || cfg.Height != 240 {
		t.Fatalf("thumbnail dimensions %+v %v", cfg, err)
	}
	tag := first.Header().Get("ETag")
	if tag == "" || first.Header().Get("Cache-Control") != "private, max-age=86400" {
		t.Fatalf("cache headers %v", first.Header())
	}
	files, err := filepath.Glob(filepath.Join(f.service.Dir, "thumb-cache", "*.webp"))
	if err != nil || len(files) != 1 {
		t.Fatalf("cached files %v %v", files, err)
	}
	fresh, err := New(f.service, "", testOrigin)
	if err != nil {
		t.Fatal(err)
	}
	for _, validator := range []string{"", tag} {
		req := httptest.NewRequest("GET", testOrigin+path+"?thumb=1", nil)
		req.Header.Set("If-None-Match", validator)
		out := httptest.NewRecorder()
		fresh.ServeHTTP(out, req)
		if validator == "" && (out.Code != 200 || !bytes.Equal(out.Body.Bytes(), first.Body.Bytes())) {
			t.Fatal("disk cache did not survive server restart")
		}
		if validator != "" && (out.Code != 304 || out.Body.Len() != 0 || out.Header().Get("ETag") != tag) {
			t.Fatalf("revalidation: %d %v", out.Code, out.Header())
		}
	}
	if requests.Load() != 1 {
		t.Fatalf("concurrent generation and cache hits fetched %d blobs", requests.Load())
	}
	original := f.request("GET", path, nil, 200)
	if original.Header().Get("ETag") == tag || !bytes.Equal(original.Body.Bytes(), buf.Bytes()) {
		t.Fatal("thumbnail replaced original")
	}
}

func TestThumbnailStagedFormatsAndFallback(t *testing.T) {
	t.Run("ordinary local webp bypasses wasm transcoding", func(t *testing.T) {
		f := newFixture(t)
		f.setup()
		var wp bytes.Buffer
		if err := webp.Encode(&wp, noisyImage(800, 600), webp.Options{Quality: 85}); err != nil {
			t.Fatal(err)
		}
		asset := uploadImage(t, f, wp.Bytes(), nil).Asset
		out := f.request("GET", "/api/assets/"+asset.ID.String()+"/image?variant=thumb", nil, 200)
		if !bytes.Equal(out.Body.Bytes(), wp.Bytes()) || out.Header().Get("Content-Type") != "image/webp" {
			t.Fatal("ordinary webp image should stream directly without re-encoding")
		}
	})
	withSmallThumbnailThreshold(t)
	f := newFixture(t)
	f.setup()
	portrait := noisyImage(300, 600)
	var jpg, wp, animated, small, flat bytes.Buffer
	if err := jpeg.Encode(&jpg, portrait, nil); err != nil {
		t.Fatal(err)
	}
	if err := webp.Encode(&wp, portrait, webp.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	frame := image.NewPaletted(portrait.Bounds(), palette.Plan9)
	for i := range frame.Pix {
		frame.Pix[i] = portrait.Pix[4*i]
	}
	if err := gif.EncodeAll(&animated, &gif.GIF{Image: []*image.Paletted{frame, frame}, Delay: []int{1, 2}}); err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(&small, noisyImage(480, 120)); err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(&flat, image.NewRGBA(portrait.Bounds())); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		data    []byte
		convert bool
	}{
		{"jpeg", jpg.Bytes(), true}, {"webp", wp.Bytes(), true}, {"animated gif", animated.Bytes(), false}, {"small dimensions", small.Bytes(), false}, {"small file", flat.Bytes(), false}, {"truncated jpeg", jpg.Bytes()[:60000], false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			asset := uploadImage(t, f, tc.data, nil).Asset
			path := "/api/assets/" + asset.ID.String() + "/image"
			out := f.request("GET", path+"?thumb=1", nil, 200)
			if out.Header().Get("Cache-Control") != "private, no-cache" {
				t.Fatalf("staged caching %v", out.Header())
			}
			if !tc.convert {
				if !bytes.Equal(out.Body.Bytes(), tc.data) || out.Header().Get("Content-Type") != asset.Object.MIME {
					t.Fatal("original not preserved")
				}
				return
			}
			cfg, err := webp.DecodeConfig(out.Body)
			if err != nil || cfg.Width != 240 || cfg.Height != 480 {
				t.Fatalf("portrait %+v %v", cfg, err)
			}
		})
	}
}

func TestThumbnailHighResolutionSmallFile(t *testing.T) {
	oldPixels := thumbnailMinPixels
	thumbnailMinPixels = 1_000_000
	t.Cleanup(func() { thumbnailMinPixels = oldPixels })
	f := newFixture(t)
	f.setup()
	flat := image.NewRGBA(image.Rect(0, 0, 2000, 1500))
	for i := 3; i < len(flat.Pix); i += 4 {
		flat.Pix[i] = 255
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, flat); err != nil {
		t.Fatal(err)
	}
	if int64(buf.Len()) >= thumbnailMinBytes {
		t.Fatalf("fixture is not a small file: %d bytes", buf.Len())
	}
	asset := uploadImage(t, f, buf.Bytes(), nil).Asset
	path := "/api/assets/" + asset.ID.String() + "/image"
	if original := f.request("GET", path, nil, 200); !bytes.Equal(original.Body.Bytes(), buf.Bytes()) {
		t.Fatal("thumbnail replaced original")
	}
	out := f.request("GET", path+"?variant=thumb", nil, 200)
	if out.Header().Get("Content-Type") != "image/webp" {
		t.Fatalf("high-resolution card image was not thumbnailed: %v", out.Header())
	}
	cfg, err := webp.DecodeConfig(bytes.NewReader(out.Body.Bytes()))
	if err != nil || cfg.Width != 480 || cfg.Height != 360 {
		t.Fatalf("thumbnail dimensions %+v %v", cfg, err)
	}
}

func TestImageCacheBoundsAndAtomicFailure(t *testing.T) {
	dir := t.TempDir()
	var cache imageCache
	put := func(name string, size int64) error {
		return cache.write(filepath.Join(dir, name), 64, func(w io.Writer) error { return w.(*os.File).Truncate(size) })
	}
	if err := put("old", 1); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(dir, "old")
	if err := os.Chtimes(old, time.Unix(1, 0), time.Unix(1, 0)); err != nil {
		t.Fatal(err)
	}
	for i := range 64 {
		if err := put(strconv.Itoa(i), 1); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatal("oldest file not evicted")
	}
	for _, name := range []string{"a", "b", "c"} {
		if err := put(name, 90<<20); err != nil {
			t.Fatal(err)
		}
	}
	if err := cache.write(filepath.Join(dir, "c"), 64, func(w io.Writer) error { return io.ErrUnexpectedEOF }); err == nil {
		t.Fatal("failed write succeeded")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var total int64
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			t.Fatal(err)
		}
		total += info.Size()
		if entry.Name()[0] == '.' {
			t.Fatal("temporary left behind")
		}
	}
	if total > 256<<20 || len(entries) > 64 {
		t.Fatalf("cache: %d bytes, %d files", total, len(entries))
	}
	if info, err := os.Stat(filepath.Join(dir, "c")); err != nil || info.Size() != 90<<20 {
		t.Fatal("failed write replaced valid entry")
	}
}
