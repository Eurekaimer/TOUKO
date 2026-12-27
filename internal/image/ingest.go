package image

import (
	"context"
	"crypto/sha256"
	"fmt"
	"hash"
	stdimage "image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"os"
	"sync"

	"github.com/Eurekaimer/TOUKO/internal/domain"
	"github.com/gen2brain/webp"
	"golang.org/x/sync/semaphore"
)

const MaxBytes int64 = 100_000_000

// DefaultWebPQuality balances size and visible loss for converted uploads.
const DefaultWebPQuality = 85

// MaxConvertPixels bounds the decoded image used for an opt-in WebP conversion.
// Decoding is the expensive step; a 50-megapixel RGBA frame is already 200 MB.
const MaxConvertPixels int64 = 50_000_000

// Limit live frames across estimates, uploads and thumbnails, not per HTTP
// request. Four ordinary frames can overlap; large ones run alone. This is a
// pixel budget, not a byte limit on codec scratch space or native allocations.
const decodeBudget = 16_000_000

var decodeSlots = semaphore.NewWeighted(decodeBudget)

// AcquireDecode reserves capacity for a validated image header. Call release
// after encoding, when the decoded pixels are no longer needed.
func AcquireDecode(ctx context.Context, cfg stdimage.Config) (release func(), err error) {
	weight := min(int64(decodeBudget), max(decodeBudget/4, int64(cfg.Width)*int64(cfg.Height)))
	if err := decodeSlots.Acquire(ctx, weight); err != nil {
		return nil, err
	}
	return func() { decodeSlots.Release(weight) }, nil
}

type Result struct {
	Object   domain.ContentObject
	TempPath string
}

type Options struct {
	// ConvertWebP re-encodes PNG and JPEG uploads as WebP. GIF and WebP inputs
	// stay byte-for-byte unchanged, so animation and already-compressed data are
	// never silently degraded.
	ConvertWebP bool
	// WebPQuality is 1..100; zero selects DefaultWebPQuality.
	WebPQuality int
	// ComputeHash records the SHA-256 of the bytes that will actually be
	// published (including a WebP conversion). It is off by default: new
	// uploads are named by their staging timestamp, so the digest is metadata,
	// not identity, and hashing every upload costs a pass over the bytes.
	ComputeHash bool
	// SkipSync is for disposable files or callers that sync at installation.
	SkipSync bool
	// SkipDirSetup is for batch callers that already created and secured tempDir
	// with PrepareDir. Single calls let prepare create it.
	SkipDirSetup bool
	// SourceHash optionally supplies the SHA-256 already computed while
	// writing an immutable input to IngestFileWithOptions.
	SourceHash *[sha256.Size]byte
}

// Ingest reads source once. On success the caller owns the returned temporary;
// all failures remove it. Source remains owned by the caller.
func Ingest(ctx context.Context, source io.Reader, tempDir string) (Result, error) {
	return IngestWithOptions(ctx, source, tempDir, Options{})
}

// PrepareDir creates and secures the directory used for ingest temporaries.
// A batch may call it once and pass Options.SkipDirSetup to every ingest.
func PrepareDir(tempDir string) error {
	if err := os.MkdirAll(tempDir, 0700); err != nil {
		return fmt.Errorf("create ingest directory: %w", err)
	}
	if err := os.Chmod(tempDir, 0700); err != nil {
		return fmt.Errorf("secure ingest directory: %w", err)
	}
	return nil
}

func (opts *Options) prepare(ctx context.Context, tempDir string) error {
	if opts.WebPQuality == 0 {
		opts.WebPQuality = DefaultWebPQuality
	}
	if opts.WebPQuality < 1 || opts.WebPQuality > 100 {
		return fmt.Errorf("WebP quality must be between 1 and 100")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if opts.SkipDirSetup {
		return nil
	}
	return PrepareDir(tempDir)
}

func IngestWithOptions(ctx context.Context, source io.Reader, tempDir string, opts Options) (Result, error) {
	if err := opts.prepare(ctx, tempDir); err != nil {
		return Result{}, err
	}
	file, err := os.CreateTemp(tempDir, "ingest-*")
	if err != nil {
		return Result{}, fmt.Errorf("create ingest temporary: %w", err)
	}
	filePath := file.Name()
	keep := false
	defer func() {
		if file != nil {
			file.Close()
		}
		if !keep {
			os.Remove(filePath)
		}
	}()
	var digest hash.Hash
	if opts.ComputeHash {
		digest = sha256.New()
	}
	writer := io.Writer(file)
	if digest != nil {
		writer = io.MultiWriter(file, digest)
	}
	size, err := copyLimited(ctx, writer, source, MaxBytes+1)
	if err != nil {
		return Result{}, fmt.Errorf("stream image: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if digest != nil {
		var sum [sha256.Size]byte
		digest.Sum(sum[:0])
		opts.SourceHash = &sum
	}
	result, err := ingestFile(ctx, file, size, tempDir, opts)
	closeErr := file.Close()
	file = nil
	if err == nil && closeErr != nil {
		if result.TempPath != filePath {
			_ = os.Remove(result.TempPath)
		}
		return Result{}, fmt.Errorf("close image temporary: %w", closeErr)
	}
	keep = result.TempPath == filePath
	return result, err
}

// IngestFileWithOptions borrows a private, immutable temporary. The caller
// owns sourcePath even on error. The result either aliases it or names a new
// WebP temporary that the caller also owns.
func IngestFileWithOptions(ctx context.Context, sourcePath, tempDir string, opts Options) (Result, error) {
	if err := opts.prepare(ctx, tempDir); err != nil {
		return Result{}, err
	}
	flags := os.O_RDONLY
	if !opts.SkipSync {
		flags = os.O_RDWR
	}
	file, err := os.OpenFile(sourcePath, flags, 0)
	if err != nil {
		return Result{}, fmt.Errorf("open image: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return Result{}, err
	}
	return ingestFile(ctx, file, info.Size(), tempDir, opts)
}

func ingestFile(ctx context.Context, file *os.File, size int64, tempDir string, opts Options) (Result, error) {
	if size == 0 {
		return Result{}, fmt.Errorf("image is empty")
	}
	if size > MaxBytes {
		return Result{}, fmt.Errorf("image exceeds %d byte limit", MaxBytes)
	}
	if !opts.SkipSync {
		if err := file.Sync(); err != nil {
			return Result{}, fmt.Errorf("sync image temporary: %w", err)
		}
	}
	reader := io.NewSectionReader(file, 0, size)
	config, format, decodeErr := stdimage.DecodeConfig(contextReader{ctx, reader})
	if decodeErr != nil {
		return Result{}, fmt.Errorf("decode image header: %w", decodeErr)
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	var ext, mime string
	switch format {
	case "png":
		ext, mime = "png", "image/png"
	case "jpeg":
		ext, mime = "jpg", "image/jpeg"
	case "gif":
		ext, mime = "gif", "image/gif"
	case "webp":
		ext, mime = "webp", "image/webp"
	default:
		return Result{}, fmt.Errorf("unsupported image format %q", format)
	}
	if opts.ConvertWebP && (format == "png" || format == "jpeg") {
		if int64(config.Width)*int64(config.Height) > MaxConvertPixels {
			return Result{}, fmt.Errorf("image is too large to convert (%d×%d; limit %d pixels); upload without WebP conversion", config.Width, config.Height, MaxConvertPixels)
		}
		release, err := AcquireDecode(ctx, config)
		if err != nil {
			return Result{}, err
		}
		converted, err := convertToWebP(ctx, io.NewSectionReader(file, 0, size), tempDir, opts)
		release()
		if err != nil {
			return Result{}, err
		}
		// The option exists to save bytes. A synthetic, tiny or already tiny image
		// can grow after WebP framing, so keep the original in that case.
		if converted.Object.Size < size {
			return converted, nil
		}
		_ = os.Remove(converted.TempPath)
	}
	object := domain.ContentObject{MIME: mime, Ext: ext, Size: size, Width: config.Width, Height: config.Height}
	if opts.ComputeHash {
		if opts.SourceHash != nil {
			object.Hash = *opts.SourceHash
		} else {
			h := sha256.New()
			if _, err := io.Copy(h, contextReader{ctx, io.NewSectionReader(file, 0, size)}); err != nil {
				return Result{}, err
			}
			h.Sum(object.Hash[:0])
		}
	}
	if err := object.Validate(); err != nil {
		return Result{}, err
	}
	return Result{Object: object, TempPath: file.Name()}, nil
}

func convertToWebP(ctx context.Context, source io.Reader, tempDir string, opts Options) (Result, error) {
	decoded, _, decodeErr := stdimage.Decode(contextReader{ctx, source})
	if decodeErr != nil {
		return Result{}, fmt.Errorf("decode image for WebP conversion: %w", decodeErr)
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	bounds := decoded.Bounds()
	if bounds.Dx() <= 0 || bounds.Dy() <= 0 {
		return Result{}, fmt.Errorf("decoded image has invalid dimensions")
	}
	output, err := os.CreateTemp(tempDir, "webp-*")
	if err != nil {
		return Result{}, fmt.Errorf("create WebP temporary: %w", err)
	}
	outputPath := output.Name()
	keep := false
	defer func() {
		_ = output.Close()
		if !keep {
			_ = os.Remove(outputPath)
		}
	}()
	var digest hash.Hash
	writer := io.Writer(output)
	if opts.ComputeHash {
		digest = sha256.New()
		writer = io.MultiWriter(output, digest)
	}
	if err := webp.Encode(writer, decoded, webp.Options{Quality: opts.WebPQuality}); err != nil {
		return Result{}, fmt.Errorf("encode WebP: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if !opts.SkipSync {
		if err := output.Sync(); err != nil {
			return Result{}, fmt.Errorf("sync WebP temporary: %w", err)
		}
	}
	info, err := output.Stat()
	if err != nil {
		return Result{}, fmt.Errorf("stat WebP temporary: %w", err)
	}
	if err := output.Close(); err != nil {
		return Result{}, fmt.Errorf("close WebP temporary: %w", err)
	}
	object := domain.ContentObject{
		MIME: "image/webp", Ext: "webp", Size: info.Size(),
		Width: bounds.Dx(), Height: bounds.Dy(),
	}
	if digest != nil {
		digest.Sum(object.Hash[:0])
	}
	if err := object.Validate(); err != nil {
		return Result{}, err
	}
	keep = true
	return Result{Object: object, TempPath: outputPath}, nil
}

var copyBufPool = sync.Pool{New: func() any {
	buf := make([]byte, 32<<10)
	return &buf
}}

// copyLimited is io.Copy with a bounded byte count, cancellation between
// reads, and one pooled buffer instead of a fresh 32 KiB allocation per file.
func copyLimited(ctx context.Context, dst io.Writer, src io.Reader, limit int64) (int64, error) {
	bufp := copyBufPool.Get().(*[]byte)
	defer copyBufPool.Put(bufp)
	buf := *bufp
	var written int64
	for written < limit {
		if err := ctx.Err(); err != nil {
			return written, err
		}
		want := len(buf)
		if remaining := limit - written; int64(want) > remaining {
			want = int(remaining)
		}
		n, readErr := src.Read(buf[:want])
		if n > 0 {
			wn, writeErr := dst.Write(buf[:n])
			written += int64(wn)
			if writeErr != nil {
				return written, writeErr
			}
			if wn != n {
				return written, io.ErrShortWrite
			}
		}
		if err := ctx.Err(); err != nil {
			return written, err
		}
		if readErr != nil {
			if readErr == io.EOF {
				return written, nil
			}
			return written, readErr
		}
	}
	return written, nil
}

type contextReader struct {
	ctx    context.Context
	source io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.source.Read(p)
	if canceled := r.ctx.Err(); canceled != nil {
		return n, canceled
	}
	return n, err
}
