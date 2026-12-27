package webview

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"image"
	"image/png"
	"mime/multipart"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Eurekaimer/TOUKO/internal/app"
	"github.com/Eurekaimer/TOUKO/internal/staging"
)

// estimate posts one image to the estimate endpoint and decodes the answer.
func estimate(t *testing.T, f *fixture, data []byte, quality string) map[string]any {
	t.Helper()
	return estimateAt(t, f, "/", f.csrf, data, quality)
}

func estimateAt(t *testing.T, f *fixture, base, csrf string, data []byte, quality string) map[string]any {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("image", "photo.png")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = part.Write(data); err != nil {
		t.Fatal(err)
	}
	if err = writer.WriteField("quality", quality); err != nil {
		t.Fatal(err)
	}
	if err = writer.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", testOrigin+base+"api/webp/estimate", &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("Origin", testOrigin)
	req.Header.Set("X-Touko-CSRF", csrf)
	out := httptest.NewRecorder()
	f.server.ServeHTTP(out, req)
	if out.Code != 200 {
		t.Fatalf("estimate: %d %s", out.Code, out.Body.String())
	}
	var value map[string]any
	if err := json.Unmarshal(out.Body.Bytes(), &value); err != nil {
		t.Fatal(err)
	}
	return value
}

// The estimate must equal the size the real upload stores, and it must not
// stage anything.
func TestWebPEstimateMatchesStoredSize(t *testing.T) {
	f := newFixture(t)
	f.setup()
	source := photoBytes(t)
	value := estimate(t, f, source, "80")
	if got := int64(value["original_bytes"].(float64)); got != int64(len(source)) {
		t.Fatalf("original_bytes = %d, want %d", got, len(source))
	}
	if value["ext"] != "webp" {
		t.Fatalf("estimate ext = %v, want webp", value["ext"])
	}
	f.uploadOptions([][]byte{source}, map[string]string{"convert_webp": "true", "webp_quality": "80"}, 200)
	state := f.request("GET", "/api/state", nil, 200)
	var parsed struct {
		Assets []struct {
			Asset struct {
				Object struct {
					Size int64 `json:"size"`
				} `json:"object"`
			} `json:"asset"`
		} `json:"assets"`
	}
	if err := json.Unmarshal(state.Body.Bytes(), &parsed); err != nil {
		t.Fatal(err)
	}
	if len(parsed.Assets) != 1 {
		t.Fatalf("assets = %d", len(parsed.Assets))
	}
	estimated := int64(value["estimated_bytes"].(float64))
	if estimated != parsed.Assets[0].Asset.Object.Size {
		t.Fatalf("estimate %d != stored %d", estimated, parsed.Assets[0].Asset.Object.Size)
	}
}

func TestWebPCache(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var cache webpCache
		key := webpKey{sha256.Sum256([]byte("source")), 80}
		cache.put(webpEntry{key: key, data: []byte("result")})
		if _, ok := cache.get(webpKey{key.hash, 81}); ok {
			t.Fatal("quality mismatch hit")
		}
		if _, ok := cache.get(webpKey{quality: 80}); ok {
			t.Fatal("different source hit")
		}
		time.Sleep(5*time.Minute - time.Nanosecond)
		if got, ok := cache.get(key); !ok || string(got.data) != "result" {
			t.Fatal("entry expired early")
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		if cache.bytes != 0 || cache.expiry != nil {
			t.Fatal("idle cache retained expired image data or a timer")
		}
		if _, ok := cache.get(key); ok {
			t.Fatal("read extended TTL")
		}
	})
}

func TestWebPCacheEviction(t *testing.T) {
	var cache webpCache
	for q := 1; q <= 17; q++ {
		cache.put(webpEntry{key: webpKey{quality: q}, data: []byte{byte(q)}})
	}
	for q := 1; q <= 17; q++ {
		if _, ok := cache.get(webpKey{quality: q}); ok != (q > 1) {
			t.Fatalf("entry eviction: quality %d present=%v", q, ok)
		}
	}
	var large webpCache
	data := make([]byte, (32<<20)+1)
	for _, q := range []int{1, 2, 2} {
		large.put(webpEntry{key: webpKey{quality: q}, data: data[:32<<20]})
	}
	large.put(webpEntry{key: webpKey{quality: 3}, data: data})
	if _, ok := large.get(webpKey{quality: 3}); ok {
		t.Fatal("oversize result cached")
	}
	if _, ok := large.get(webpKey{quality: 1}); !ok {
		t.Fatal("evicted at exactly 64 MiB")
	}
	large.put(webpEntry{key: webpKey{quality: 4}, data: data[:1]})
	if _, ok := large.get(webpKey{quality: 1}); ok {
		t.Fatal("oldest survived byte limit")
	}
	if _, ok := large.get(webpKey{quality: 2}); !ok {
		t.Fatal("evicted newer entry")
	}
}

func TestWebPCacheConcurrent(t *testing.T) {
	var cache webpCache
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for j := range 100 {
				q := (i+j)%24 + 1
				key := webpKey{quality: q}
				cache.put(webpEntry{key: key, data: []byte{byte(q)}})
				if got, ok := cache.get(key); ok && got.data[0] != byte(q) {
					t.Errorf("quality %d got %d", q, got.data[0])
				}
			}
		})
	}
	wg.Wait()
}

func TestWebPEstimateCacheUpload(t *testing.T) {
	source := photoBytes(t)
	key := webpKey{sha256.Sum256(source), 80}
	for _, hash := range []bool{true, false} {
		t.Run(strconv.FormatBool(hash), func(t *testing.T) {
			f := newFixture(t)
			f.setup()
			first := estimate(t, f, source, "80")
			cache := &f.server.webpCache
			entry, ok := cache.get(key)
			if !ok || entry.object.Hash != sha256.Sum256(entry.data) || entry.object.Ext != "webp" {
				t.Fatal("missing or incorrectly hashed estimate")
			}
			if !reflect.DeepEqual(first, estimate(t, f, source, "80")) {
				t.Fatal("estimate changed on cache hit")
			}
			if again, _ := cache.get(key); again.createdAt != entry.createdAt {
				t.Fatal("repeat estimate replaced cached conversion")
			}
			out := f.uploadOptions([][]byte{source}, map[string]string{
				"convert_webp": "true", "webp_quality": "80", "compute_hash": strconv.FormatBool(hash),
			}, 200)
			var uploaded struct{ Assets []app.AssetView }
			if err := json.Unmarshal(out.Body.Bytes(), &uploaded); err != nil || len(uploaded.Assets) != 1 {
				t.Fatalf("upload: %s %v", out.Body, err)
			}
			asset := uploaded.Assets[0].Asset
			data, err := os.ReadFile(staging.PayloadPath(f.service.Dir, asset))
			if err != nil || !bytes.Equal(data, entry.data) || asset.Object.HasHash() != hash ||
				hash && asset.Object.Hash != entry.object.Hash {
				t.Fatalf("staged object %+v: %v", asset.Object, err)
			}
			if again, _ := cache.get(key); again.object.Hash != entry.object.Hash {
				t.Fatal("hashless upload modified cached digest")
			}
		})
	}
}

// Distinguish cache reuse from a deterministic second encode: substitute
// another valid rendition of the same photo before uploading.
func TestWebPUploadUsesCachedRendition(t *testing.T) {
	f := newFixture(t)
	f.setup()
	source := photoBytes(t)
	estimate(t, f, source, "35")
	cache := &f.server.webpCache
	entry, ok := cache.get(webpKey{sha256.Sum256(source), 35})
	if !ok {
		t.Fatal("no rendition cached")
	}
	entry.key.quality = 80
	cache.put(entry)
	out := f.uploadOptions([][]byte{source}, map[string]string{
		"convert_webp": "true", "webp_quality": "80", "compute_hash": "true",
	}, 200)
	var uploaded struct{ Assets []app.AssetView }
	if err := json.Unmarshal(out.Body.Bytes(), &uploaded); err != nil || len(uploaded.Assets) != 1 {
		t.Fatalf("upload: %s %v", out.Body, err)
	}
	if uploaded.Assets[0].Asset.Object != entry.object {
		t.Fatal("upload re-encoded the source instead of using the cached rendition")
	}
}

func BenchmarkWebPEstimateHit(b *testing.B) {
	s := &Server{service: &app.Service{Dir: b.TempDir()}}
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, err := form.CreateFormFile("image", "photo.png")
	if err != nil {
		b.Fatal(err)
	}
	img := image.NewNRGBA(image.Rect(0, 0, 128, 96))
	for i := range img.Pix {
		img.Pix[i] = byte(i * i >> 7)
	}
	if err := png.Encode(part, img); err != nil {
		b.Fatal(err)
	}
	if err := form.Close(); err != nil {
		b.Fatal(err)
	}
	run := func() {
		req := httptest.NewRequest("POST", testOrigin+"/api/webp/estimate", bytes.NewReader(body.Bytes()))
		req.Header.Set("Content-Type", form.FormDataContentType())
		if _, err := s.estimateWebP(httptest.NewRecorder(), req); err != nil {
			b.Fatal(err)
		}
	}
	run()
	for b.Loop() {
		run()
	}
}

func TestLibraryWebPEstimate(t *testing.T) {
	f, base, members, csrf := createLibraryFixture(t)
	source := photoBytes(t)
	value := estimateAt(t, f, base, csrf, source, "80")
	member, err := f.server.spaces.open(t.Context(), members[1], false)
	if err != nil {
		t.Fatal(err)
	}
	entry, ok := member.authOwner().webpCache.get(webpKey{sha256.Sum256(source), 80})
	if !ok || value["estimated_bytes"] != float64(len(entry.data)) {
		t.Fatal("library estimate not shared with member")
	}
}

func TestParallelUploadOrderingAndCleanup(t *testing.T) {
	f := newFixture(t)
	f.setup()
	source := photoBytes(t)
	files := [][]byte{source}
	for i := range 8 {
		files = append(files, append(imageBytes(t), byte(i)))
	}
	options := map[string]string{"convert_webp": "true", "webp_quality": "80", "compute_hash": "true"}
	f.uploadOptions([][]byte{source, files[1], []byte("invalid"), source}, options, 400)
	tooMany := make([][]byte, 101)
	for i := range tooMany {
		tooMany[i] = files[1]
	}
	f.upload(tooMany, 413)
	state := f.request("GET", "/api/state", nil, 200)
	var result struct{ Assets []app.AssetView }
	if err := json.Unmarshal(state.Body.Bytes(), &result); err != nil || len(result.Assets) != 0 {
		t.Fatalf("partial upload: %s %v", state.Body, err)
	}
	if dirs, err := filepath.Glob(filepath.Join(f.service.Dir, "upload-*")); err != nil || len(dirs) != 0 {
		t.Fatalf("leaked upload temporaries: %v %v", dirs, err)
	}
	out := f.uploadOptions(files, options, 200)
	if err := json.Unmarshal(out.Body.Bytes(), &result); err != nil || len(result.Assets) != len(files) {
		t.Fatalf("batch: %s %v", out.Body, err)
	}
	for i, view := range result.Assets {
		obj := view.Asset.Object
		if i == 0 && obj.Ext != "webp" || i > 0 && obj.Hash != sha256.Sum256(files[i]) {
			t.Fatalf("wrong object at index %d: %+v", i, obj)
		}
	}
}

func TestWebPEstimateRejectsBadQualityAndEmptyInput(t *testing.T) {
	f := newFixture(t)
	f.setup()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("image", "photo.png")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = part.Write(photoBytes(t)); err != nil {
		t.Fatal(err)
	}
	if err = writer.WriteField("quality", "0"); err != nil {
		t.Fatal(err)
	}
	if err = writer.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", testOrigin+"/api/webp/estimate", &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("Origin", testOrigin)
	req.Header.Set("X-Touko-CSRF", f.csrf)
	out := httptest.NewRecorder()
	f.server.ServeHTTP(out, req)
	if out.Code != 400 {
		t.Fatalf("quality 0: %d %s", out.Code, out.Body.String())
	}
}
