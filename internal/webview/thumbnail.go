package webview

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"sync"

	galleryimage "github.com/Eurekaimer/TOUKO/internal/image"
	"github.com/gen2brain/webp"
)

const thumbSide = 480

// A gallery card only displays a few hundred pixels, while WebKit retains the
// full decoded pixels of every mounted <img>. A multi-megapixel original can
// therefore cost tens of MiB per visible card. Native libwebp encodes a 480 px
// thumbnail in a few milliseconds, whereas the pure-Go WASM fallback costs
// ~0.1-1.5 s per image, so lower the pixel threshold only when the native
// encoder is available and keep the old file-size/side thresholds otherwise.
var (
	thumbnailMinBytes     int64 = 2 << 20
	thumbnailWebPMinBytes int64 = 4 << 20
	thumbnailMinSide            = 1600
	thumbnailMinPixels    int64 = func() int64 {
		if webp.Dynamic() == nil {
			return 1_000_000
		}
		return 4_000_000
	}()
)

func (snap *imageSnapshot) canThumbnail() bool {
	o := snap.asset.Object
	if o.MIME == "image/gif" || o.Width <= 0 || o.Height <= 0 || max(o.Width, o.Height) <= thumbSide {
		return false
	}
	if int64(o.Width)*int64(o.Height) >= thumbnailMinPixels {
		return true
	}
	if max(o.Width, o.Height) <= thumbnailMinSide {
		return false
	}
	if o.MIME == "image/webp" {
		return o.Size > thumbnailWebPMinBytes
	}
	return o.Size > thumbnailMinBytes
}

// Bound peak decoder memory across workspaces as well as deduplicating each key.
// Two large decodes already overlap disk and encode work while keeping the
// worst-case decoder footprint predictable on machines with many cores.
var thumbnailSlots = make(chan struct{}, max(1, min(2, runtime.NumCPU())))

type thumbnailFlights struct {
	mu       sync.Mutex
	inflight map[string]chan struct{}
}

func (f *thumbnailFlights) acquire(ctx context.Context, key string) (func(), error) {
	for {
		f.mu.Lock()
		if f.inflight == nil {
			f.inflight = make(map[string]chan struct{})
		}
		done := f.inflight[key]
		if done == nil {
			done = make(chan struct{})
			f.inflight[key] = done
			f.mu.Unlock()
			return func() {
				f.mu.Lock()
				delete(f.inflight, key)
				close(done)
				f.mu.Unlock()
			}, nil
		}
		f.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-done:
		}
	}
}

// On conversion failure return the bytes we already fetched, not a second Git request.
func (s *Server) thumbnail(w http.ResponseWriter, r *http.Request, snap *imageSnapshot) (bool, io.ReadCloser) {
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(snap.tag+"thumb-480-q80")))
	tag := `"thumb-` + key + `"`
	cacheControl := "private, max-age=86400"
	if snap.staged && !snap.asset.Object.HasHash() {
		cacheControl = "private, no-cache"
	}
	if matchesETag(r.Header.Get("If-None-Match"), tag) {
		w.Header().Set("ETag", tag)
		w.Header().Set("Cache-Control", cacheControl)
		w.WriteHeader(http.StatusNotModified)
		return true, nil
	}
	path := filepath.Join(s.service.Dir, "thumb-cache", key+".webp")
	file, size := cachedThumbnail(path)
	if file == nil {
		var original []byte
		file, size, original = s.buildThumbnail(r.Context(), path, snap)
		if file == nil {
			if original != nil {
				return false, io.NopCloser(bytes.NewReader(original))
			}
			return false, nil
		}
	}
	defer file.Close()
	w.Header().Set("ETag", tag)
	w.Header().Set("Cache-Control", cacheControl)
	w.Header().Set("Content-Type", "image/webp")
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	w.Header().Set("Content-Disposition", "inline")
	if _, err := io.CopyN(w, file, size); err != nil {
		panic(http.ErrAbortHandler)
	}
	return true, nil
}

func cachedThumbnail(path string) (*os.File, int64) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return nil, 0
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, 0
	}
	return file, info.Size()
}

func (s *Server) buildThumbnail(ctx context.Context, path string, snap *imageSnapshot) (*os.File, int64, []byte) {
	release, err := s.thumbnails.acquire(ctx, path)
	if err != nil {
		return nil, 0, nil
	}
	defer release()
	if file, size := cachedThumbnail(path); file != nil {
		return file, size, nil
	}
	select {
	case thumbnailSlots <- struct{}{}:
		defer func() { <-thumbnailSlots }()
	case <-ctx.Done():
		return nil, 0, nil
	}
	source, err := s.imageSource(ctx, snap)
	if err != nil {
		return nil, 0, nil
	}
	if snap.file == nil {
		defer source.Close()
	}
	if snap.asset.Object.Size <= 0 || snap.asset.Object.Size > galleryimage.MaxBytes {
		return nil, 0, nil
	}
	data := make([]byte, snap.asset.Object.Size)
	if _, err := io.ReadFull(contextReader{ctx, source}, data); err != nil {
		if snap.file != nil {
			_, _ = snap.file.Seek(0, io.SeekStart)
		}
		return nil, 0, nil
	}
	err = s.thumbCache.write(path, 2000, func(out io.Writer) error {
		return encodeThumbnail(ctx, data, out)
	})
	if err != nil {
		return nil, 0, data
	}
	file, size := cachedThumbnail(path)
	return file, size, nil
}

func encodeThumbnail(ctx context.Context, data []byte, out io.Writer) error {
	// Repository metadata is not a safe allocation bound. Check the actual header.
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || format == "gif" || cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width) > galleryimage.MaxConvertPixels/int64(cfg.Height) {
		return errors.New("unsupported thumbnail dimensions or format")
	}
	release, err := galleryimage.AcquireDecode(ctx, cfg)
	if err != nil {
		return err
	}
	defer release()
	decoded, _, err := image.Decode(contextReader{ctx, bytes.NewReader(data)})
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return webp.Encode(out, resizeThumbnail(decoded), webp.Options{Quality: 80})
}

// Bilinear interpolation at pixel centers in premultiplied color avoids dark transparent edges.
func resizeThumbnail(src image.Image) *image.RGBA {
	bounds := src.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	long := max(width, height)
	w, h := max(1, (width*thumbSide+long/2)/long), max(1, (height*thumbSide+long/2)/long)
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	at := func(x, y int) color.RGBA64 {
		r, g, b, a := src.At(x, y).RGBA()
		return color.RGBA64{R: uint16(r), G: uint16(g), B: uint16(b), A: uint16(a)}
	}
	if fast, ok := src.(image.RGBA64Image); ok {
		at = fast.RGBA64At
	}
	for y := range h {
		sy := (float64(y)+0.5)*float64(height)/float64(h) - 0.5
		y0 := bounds.Min.Y + int(sy)
		y1 := min(y0+1, bounds.Max.Y-1)
		fy := sy - float64(int(sy))
		for x := range w {
			sx := (float64(x)+0.5)*float64(width)/float64(w) - 0.5
			x0 := bounds.Min.X + int(sx)
			x1 := min(x0+1, bounds.Max.X-1)
			fx := sx - float64(int(sx))
			a, b, c, d := at(x0, y0), at(x1, y0), at(x0, y1), at(x1, y1)
			mix := func(a, b, c, d uint16) uint8 {
				top := float64(a)*(1-fx) + float64(b)*fx
				bottom := float64(c)*(1-fx) + float64(d)*fx
				return uint8((top*(1-fy)+bottom*fy)/257 + 0.5)
			}
			dst.SetRGBA(x, y, color.RGBA{R: mix(a.R, b.R, c.R, d.R), G: mix(a.G, b.G, c.G, d.G), B: mix(a.B, b.B, c.B, d.B), A: mix(a.A, b.A, c.A, d.A)})
		}
	}
	return dst
}

// Cache files are disposable. Publish complete files atomically; only scan the
// directory on first use and when the running upper bound exceeds the quota.
type imageCache struct {
	mu    sync.Mutex
	files int
	bytes int64
}

func (c *imageCache) write(path string, limit int, write func(io.Writer) error) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		return errors.New("invalid image cache directory")
	}
	file, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	err = write(file)
	closeErr := file.Close()
	if err != nil || closeErr != nil {
		return errors.Join(err, closeErr)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := os.Rename(file.Name(), path); err != nil {
		return err
	}
	const maxBytes = 256 << 20
	if c.files > 0 {
		if info, err := os.Stat(path); err == nil {
			c.files++
			c.bytes += info.Size()
			if c.files <= limit && c.bytes <= maxBytes {
				return nil
			}
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	c.files, c.bytes = 0, 0
	var files []os.FileInfo
	for _, entry := range entries {
		if entry.Name()[0] == '.' {
			continue
		}
		if info, err := entry.Info(); err == nil && info.Mode().IsRegular() {
			c.files++
			c.bytes += info.Size()
			if entry.Name() != filepath.Base(path) {
				files = append(files, info)
			}
		}
	}
	if c.files > limit || c.bytes > maxBytes {
		sort.Slice(files, func(i, j int) bool { return files[i].ModTime().Before(files[j].ModTime()) })
		for _, info := range files {
			if os.Remove(filepath.Join(dir, info.Name())) == nil {
				c.files--
				c.bytes -= info.Size()
			}
			if c.files <= limit-limit/10 && c.bytes <= maxBytes*9/10 {
				break
			}
		}
	}
	return nil
}
