package image

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	stdimage "image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/gen2brain/webp"
)

func encodedImage(t *testing.T, format string) []byte {
	t.Helper()
	img := stdimage.NewRGBA(stdimage.Rect(0, 0, 7, 5))
	img.Set(2, 3, color.RGBA{R: 200, A: 255})
	var b bytes.Buffer
	var err error
	switch format {
	case "png":
		err = png.Encode(&b, img)
	case "jpeg":
		err = jpeg.Encode(&b, img, nil)
	case "gif":
		err = gif.Encode(&b, img, nil)
	case "webp":
		err = webp.Encode(&b, img, webp.Options{Quality: 90})
	}
	if err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func encodedPhoto(t *testing.T, format string) []byte {
	t.Helper()
	img := stdimage.NewNRGBA(stdimage.Rect(0, 0, 256, 192))
	state := uint32(0x9e3779b9)
	for y := range 192 {
		for x := range 256 {
			state ^= state << 13
			state ^= state >> 17
			state ^= state << 5
			img.SetNRGBA(x, y, color.NRGBA{R: uint8(state), G: uint8(state >> 8), B: uint8(state >> 16), A: 255})
		}
	}
	var b bytes.Buffer
	var err error
	switch format {
	case "png":
		err = png.Encode(&b, img)
	case "jpeg":
		err = jpeg.Encode(&b, img, &jpeg.Options{Quality: 100})
	}
	if err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestLargeDecodeReservesEntireBudget(t *testing.T) {
	release, err := AcquireDecode(t.Context(), stdimage.Config{Width: 8000, Height: 6000})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if decodeSlots.TryAcquire(1) {
		decodeSlots.Release(1)
		t.Fatal("another frame could decode alongside a 48 MP image")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := AcquireDecode(ctx, stdimage.Config{Width: 640, Height: 480}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled decode: %v", err)
	}
}

func TestIngestContentIdentityAndFormats(t *testing.T) {
	for _, tc := range []struct{ format, ext, mime string }{
		{"png", "png", "image/png"},
		{"jpeg", "jpg", "image/jpeg"},
		{"gif", "gif", "image/gif"},
		{"webp", "webp", "image/webp"},
	} {
		t.Run(tc.format, func(t *testing.T) {
			data := encodedImage(t, tc.format)
			dir := t.TempDir()
			options := Options{ComputeHash: true}
			first, err := IngestWithOptions(context.Background(), bytes.NewReader(data), dir, options)
			if err != nil {
				t.Fatal(err)
			}
			second, err := IngestWithOptions(context.Background(), bytes.NewReader(data), dir, options)
			if err != nil {
				t.Fatal(err)
			}
			if first.Object != second.Object || first.TempPath == second.TempPath {
				t.Fatalf("repeated ingest did not preserve identity with independent temporaries: %+v %+v", first, second)
			}
			if first.Object.Hash != sha256.Sum256(data) || first.Object.Size != int64(len(data)) || first.Object.Ext != tc.ext || first.Object.MIME != tc.mime || first.Object.Width != 7 || first.Object.Height != 5 {
				t.Fatalf("unexpected object: %+v", first.Object)
			}
			persisted, err := os.ReadFile(first.TempPath)
			if err != nil || !bytes.Equal(persisted, data) {
				t.Fatalf("persisted bytes differ: %v", err)
			}
			info, err := os.Stat(first.TempPath)
			if err != nil || info.Mode().Perm() != 0600 {
				t.Fatalf("temporary permissions: %v %v", info, err)
			}
		})
	}
}

func TestIngestConvertsPNGAndJPEGToWebP(t *testing.T) {
	for _, format := range []string{"png", "jpeg"} {
		t.Run(format, func(t *testing.T) {
			result, err := IngestWithOptions(
				context.Background(),
				bytes.NewReader(encodedPhoto(t, format)),
				t.TempDir(),
				Options{ConvertWebP: true, WebPQuality: 80, ComputeHash: true},
			)
			if err != nil {
				t.Fatal(err)
			}
			if result.Object.Ext != "webp" || result.Object.MIME != "image/webp" || result.Object.Width != 256 || result.Object.Height != 192 {
				t.Fatalf("conversion metadata: %+v", result.Object)
			}
			encoded, err := os.ReadFile(result.TempPath)
			if err != nil {
				t.Fatal(err)
			}
			if result.Object.Size != int64(len(encoded)) || result.Object.Hash != sha256.Sum256(encoded) {
				t.Fatal("converted bytes do not match their manifest")
			}
			config, decodedFormat, err := stdimage.DecodeConfig(bytes.NewReader(encoded))
			if err != nil || decodedFormat != "webp" || config.Width != 256 || config.Height != 192 {
				t.Fatalf("staged WebP invalid: %+v %q %v", config, decodedFormat, err)
			}
		})
	}
}

func TestIngestKeepsSmallerOriginal(t *testing.T) {
	data := encodedImage(t, "png")
	result, err := IngestWithOptions(
		context.Background(),
		bytes.NewReader(data),
		t.TempDir(),
		Options{ConvertWebP: true, WebPQuality: 80, ComputeHash: true},
	)
	if err != nil {
		t.Fatal(err)
	}
	if result.Object.Ext != "png" || result.Object.Hash != sha256.Sum256(data) {
		t.Fatalf("larger WebP replaced a smaller PNG: %+v", result.Object)
	}
	persisted, err := os.ReadFile(result.TempPath)
	if err != nil || !bytes.Equal(persisted, data) {
		t.Fatalf("original bytes not retained: %v", err)
	}
}

func TestIngestDoesNotReencodeGIFOrWebP(t *testing.T) {
	for _, format := range []string{"gif", "webp"} {
		t.Run(format, func(t *testing.T) {
			data := encodedImage(t, format)
			result, err := IngestWithOptions(
				context.Background(),
				bytes.NewReader(data),
				t.TempDir(),
				Options{ConvertWebP: true, ComputeHash: true},
			)
			if err != nil {
				t.Fatal(err)
			}
			if result.Object.Hash != sha256.Sum256(data) || result.Object.Ext != format {
				t.Fatalf("input was re-encoded: %+v", result.Object)
			}
		})
	}
}

func TestIngestHashIsOptIn(t *testing.T) {
	data := encodedImage(t, "png")
	plain, err := Ingest(context.Background(), bytes.NewReader(data), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(plain.TempPath)
	if plain.Object.HasHash() || plain.Object.Size != int64(len(data)) || plain.Object.Ext != "png" {
		t.Fatalf("default ingest hashed or misdescribed: %+v", plain.Object)
	}
	persisted, err := os.ReadFile(plain.TempPath)
	if err != nil || !bytes.Equal(persisted, data) {
		t.Fatalf("hashless ingest lost bytes: %v", err)
	}
	converted, err := IngestWithOptions(context.Background(), bytes.NewReader(encodedPhoto(t, "png")), t.TempDir(), Options{ConvertWebP: true, WebPQuality: 80})
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(converted.TempPath)
	if converted.Object.Ext != "webp" || converted.Object.HasHash() {
		t.Fatalf("default conversion recorded a digest: %+v", converted.Object)
	}
	hashed, err := IngestWithOptions(context.Background(), bytes.NewReader(encodedPhoto(t, "png")), t.TempDir(), Options{ConvertWebP: true, WebPQuality: 80, ComputeHash: true})
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(hashed.TempPath)
	published, err := os.ReadFile(hashed.TempPath)
	if err != nil {
		t.Fatal(err)
	}
	if hashed.Object.Ext != "webp" || hashed.Object.Hash != sha256.Sum256(published) || hashed.Object.Size != int64(len(published)) {
		t.Fatalf("converted hash does not cover published bytes: %+v", hashed.Object)
	}
}

func TestIngestRejectsInvalidWebPQuality(t *testing.T) {
	for _, quality := range []int{-1, 101} {
		if result, err := IngestWithOptions(context.Background(), bytes.NewReader(encodedImage(t, "png")), t.TempDir(), Options{ConvertWebP: true, WebPQuality: quality}); err == nil || result != (Result{}) {
			t.Fatalf("quality %d accepted: %+v %v", quality, result, err)
		}
	}
}

func TestIngestFileWithOptions(t *testing.T) {
	for _, tc := range []struct {
		name, ext string
		data      []byte
	}{
		{"photo", "webp", encodedPhoto(t, "png")},
		{"tiny", "png", encodedImage(t, "png")},
		{"gif", "gif", encodedImage(t, "gif")},
		{"webp", "webp", encodedImage(t, "webp")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "source")
			if err := os.WriteFile(path, tc.data, 0600); err != nil {
				t.Fatal(err)
			}
			for _, hash := range []bool{false, true} {
				result, err := IngestFileWithOptions(t.Context(), path, dir, Options{
					SkipSync: true, ComputeHash: hash, ConvertWebP: true, WebPQuality: 80,
				})
				if err != nil {
					t.Fatal(err)
				}
				data, err := os.ReadFile(result.TempPath)
				if err != nil {
					t.Fatal(err)
				}
				if result.Object.Ext != tc.ext || result.Object.Size != int64(len(data)) ||
					result.Object.HasHash() != hash || hash && result.Object.Hash != sha256.Sum256(data) {
					t.Fatalf("wrong result: %+v", result)
				}
				if tc.name == "photo" {
					if result.TempPath == path || len(data) >= len(tc.data) {
						t.Fatal("expected a smaller, independent WebP")
					}
					if err := os.Remove(result.TempPath); err != nil {
						t.Fatal(err)
					}
				} else if result.TempPath != path || !bytes.Equal(data, tc.data) {
					t.Fatal("original copied or modified")
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if _, err := IngestFileWithOptions(ctx, path, dir, Options{}); !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled ingest: %v", err)
			}
			if data, err := os.ReadFile(path); err != nil || !bytes.Equal(data, tc.data) {
				t.Fatalf("lost source: %v", err)
			}
			if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
				t.Fatalf("left extra files: %v %v", entries, err)
			}
		})
	}
}

func TestPrepareDirAndSkipDirSetup(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ingest")
	if err := PrepareDir(dir); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(dir)
	if err != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("prepared directory mode: %v %v", info, err)
	}
	source := encodedImage(t, "png")
	result, err := IngestWithOptions(t.Context(), bytes.NewReader(source), dir, Options{SkipDirSetup: true, SkipSync: true})
	if err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(result.TempPath)
	if _, err := IngestWithOptions(t.Context(), bytes.NewReader(source), dir, Options{SkipDirSetup: true, ConvertWebP: true, WebPQuality: 101}); err == nil {
		t.Fatal("invalid WebP quality accepted with a prepared directory")
	}
}

func TestEstimateAndKeep(t *testing.T) {
	dir := t.TempDir()
	source := encodedPhoto(t, "png")
	want, err := EstimateConversion(t.Context(), bytes.NewReader(source), dir, 80)
	if err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("estimate leaked files: %v %v", entries, err)
	}
	got, result, err := EstimateAndKeep(t.Context(), bytes.NewReader(source), dir, 80)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(result.TempPath)
	if err != nil || got != want || got.OriginalSize != int64(len(source)) || got.EstimatedSize != int64(len(data)) ||
		got.Saved() <= 0 || result.Object.Hash != sha256.Sum256(data) {
		t.Fatalf("estimate %+v, payload %+v: %v", got, result, err)
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

type failedReader struct{ err error }

func (r failedReader) Read([]byte) (int, error) { return 0, r.err }

type cancelReader struct {
	reader io.Reader
	cancel context.CancelFunc
}

func (r cancelReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	r.cancel()
	return n, err
}

func TestIngestFailuresRemoveTemporary(t *testing.T) {
	readErr := errors.New("source failed")
	for _, name := range []string{"empty", "invalid", "read", "canceled", "cancel_during_read", "oversize"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var source io.Reader = bytes.NewReader(nil)
			var expected error
			switch name {
			case "invalid":
				source = bytes.NewBufferString("not an image")
			case "read":
				source, expected = failedReader{readErr}, readErr
			case "canceled":
				cancel()
				expected = context.Canceled
			case "cancel_during_read":
				source, expected = cancelReader{bytes.NewReader(encodedImage(t, "png")), cancel}, context.Canceled
			case "oversize":
				source = io.LimitReader(zeroReader{}, MaxBytes+1)
			}
			dir := t.TempDir()
			result, err := Ingest(ctx, source, dir)
			if err == nil || result != (Result{}) || (expected != nil && !errors.Is(err, expected)) {
				t.Fatalf("failure result=%+v err=%v expected=%v", result, err, expected)
			}
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 0 {
				t.Fatalf("failed ingest left temporary: %v %v", entries, err)
			}
		})
	}
}

func TestIngestAcceptsExactByteLimit(t *testing.T) {
	data := encodedImage(t, "png")
	source := io.MultiReader(bytes.NewReader(data), io.LimitReader(zeroReader{}, MaxBytes-int64(len(data))))
	result, err := Ingest(context.Background(), source, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if result.Object.Size != MaxBytes || result.Object.Width != 7 || result.Object.Ext != "png" {
		t.Fatalf("incorrect boundary object: %+v", result.Object)
	}
}

func TestIngestRejectsUnwritableTemporaryLocation(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "not-a-directory")
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	result, err := Ingest(context.Background(), bytes.NewReader(encodedImage(t, "png")), file.Name())
	if err == nil || result != (Result{}) {
		t.Fatalf("invalid temporary location: %+v %v", result, err)
	}
}
