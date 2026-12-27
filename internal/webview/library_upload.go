package webview

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/Eurekaimer/TOUKO/internal/app"
	"github.com/Eurekaimer/TOUKO/internal/domain"
	"github.com/Eurekaimer/TOUKO/internal/image"
	"github.com/Eurekaimer/TOUKO/internal/repository"
)

// libraryCapacityLimit is the per-repository publication waterline used when a
// library spreads uploads across its members.
const libraryCapacityLimit = app.DefaultCapacityBytes

// libraryMaxImageBytes keeps uploads under jsDelivr's 20 MB per-file limit.
const libraryMaxImageBytes int64 = 20_000_000

// uploadTarget is the routing state of one member during a single batch.
type uploadTarget struct {
	server    *Server
	id        string
	reader    repository.Reader
	preview   *app.Capacity
	projected int64
	paths     map[string]domain.ContentObject
	inputs    []app.PreparedInput
	indexes   []int
	err       error
}

// tryAccept loads the member's capacity the first time routing needs it. Most
// batches fit the first member, so later members are not read at all.
func (t *uploadTarget) tryAccept(ctx context.Context, input app.PreparedInput) bool {
	t.load(ctx)
	if t.err != nil {
		return false
	}
	objectPath := repository.ObjectPath(input.Asset)
	if existing, ok := t.paths[objectPath]; ok {
		return existing == input.Asset.Object
	}
	return t.projected+input.Asset.Object.Size <= libraryCapacityLimit
}

func (t *uploadTarget) load(ctx context.Context) {
	if t.err != nil || t.reader != nil {
		return
	}
	reader, err := t.server.capacityReader(ctx)
	if err != nil {
		t.err = err
		return
	}
	capacity, err := t.server.service.PreviewPrepared(ctx, reader, nil, libraryCapacityLimit)
	if err != nil {
		t.err = err
		return
	}
	t.reader, t.preview = reader, &capacity
	t.projected = capacity.ProjectedBytes
}

func (t *uploadTarget) assign(index int, input app.PreparedInput) {
	objectPath := repository.ObjectPath(input.Asset)
	if _, ok := t.paths[objectPath]; !ok {
		t.projected += input.Asset.Object.Size
	}
	t.paths[objectPath] = input.Asset.Object
	t.inputs = append(t.inputs, input)
	t.indexes = append(t.indexes, index)
}

// libraryUpload parses one batch, then routes each prepared image to the first
// member that fits it. Every file is ingested exactly once; nothing is staged
// until the whole batch has been validated.
func (m *workspaceSet) libraryUpload(w http.ResponseWriter, r *http.Request, libraryID string) {
	fail := func(err error) {
		status, code, message := errorDetail(err)
		if logErr := m.root.recordOperationFailure("/api/upload", status, code, message); logErr != nil {
			w.Header().Set("X-Touko-Log-Error", "1")
		}
		m.root.respondError(w, err)
	}
	library, err := m.libraryByID(libraryID)
	if err != nil {
		fail(err)
		return
	}
	ctx := r.Context()
	parsed, err := m.root.parseUploadBatch(w, r, libraryMaxImageBytes)
	if err != nil {
		fail(err)
		return
	}
	defer parsed.discard()
	options, err := parsed.options()
	if err != nil {
		fail(err)
		return
	}
	prepared := make([]app.PreparedInput, 0, len(parsed.files))
	for _, raw := range parsed.files {
		item, err := app.PrepareInput(raw.result, raw.name, options)
		if err != nil {
			for _, done := range prepared {
				os.Remove(done.Payload.TempPath)
			}
			fail(err)
			return
		}
		prepared = append(prepared, item)
	}

	targets := make([]*uploadTarget, 0, len(library.Workspaces))
	for _, memberID := range library.Workspaces {
		server, err := m.open(ctx, memberID, false)
		if err != nil {
			targets = append(targets, &uploadTarget{id: memberID, err: err})
			continue
		}
		target := &uploadTarget{server: server, id: memberID, paths: map[string]domain.ContentObject{}}
		raw, err := server.state(ctx)
		if err != nil {
			target.err = err
			targets = append(targets, target)
			continue
		}
		state, _ := raw.(map[string]any)
		initialized, _ := state["initialized"].(bool)
		if !initialized {
			target.err = fmt.Errorf("%s is not initialized yet", memberID)
			targets = append(targets, target)
			continue
		}
		if state["publication"] != nil {
			target.err = fmt.Errorf("%s has an unresolved publication; sync it first", memberID)
			targets = append(targets, target)
			continue
		}
		for _, view := range assetViews(state) {
			target.paths[repository.ObjectPath(view.Asset)] = view.Asset.Object
		}
		targets = append(targets, target)
	}
	failed := make([]map[string]any, 0)
	for index, input := range prepared {
		var chosen *uploadTarget
		objectPath := repository.ObjectPath(input.Asset)
		// Reuse only an existing object at the same object path: identical bytes
		// under another namespace or directory is a separate asset, and moving
		// existing objects between members is out of scope.
		for _, target := range targets {
			if target.err != nil {
				continue
			}
			if existing, ok := target.paths[objectPath]; ok && existing == input.Asset.Object {
				target.load(ctx)
				if target.err == nil {
					chosen = target
					break
				}
			}
		}
		if chosen == nil {
			for _, target := range targets {
				if target.tryAccept(ctx, input) {
					chosen = target
					break
				}
			}
		}
		if chosen == nil {
			failed = append(failed, map[string]any{"index": index, "code": "capacity_full", "message": capacityMessage(ctx, targets)})
			continue
		}
		chosen.assign(index, input)
	}

	results := make([]map[string]any, 0, len(prepared))
	for _, target := range targets {
		if len(target.inputs) == 0 {
			continue
		}
		if target.err != nil {
			for _, index := range target.indexes {
				_, code, message := errorDetail(target.err)
				failed = append(failed, map[string]any{"index": index, "code": code, "message": message})
			}
			continue
		}
		views, err := m.stageMember(ctx, target)
		if err != nil {
			for _, index := range target.indexes {
				_, code, message := errorDetail(err)
				failed = append(failed, map[string]any{"index": index, "workspace": target.id, "code": code, "message": message})
			}
			continue
		}
		byAsset := make(map[domain.AssetID]app.AssetView, len(views))
		for _, view := range views {
			byAsset[view.Asset.ID] = view
		}
		for i, index := range target.indexes {
			view := byAsset[target.inputs[i].Asset.ID]
			results = append(results, map[string]any{
				"index": index, "workspace": target.id,
				"asset_id": view.Asset.ID.String(), "asset": view, "state": view.State,
			})
		}
	}
	sort.Slice(results, func(i, j int) bool { return results[i]["index"].(int) < results[j]["index"].(int) })
	sort.Slice(failed, func(i, j int) bool { return failed[i]["index"].(int) < failed[j]["index"].(int) })
	status := http.StatusOK
	if len(failed) > 0 {
		status = http.StatusMultiStatus
		for _, item := range failed {
			code, _ := item["code"].(string)
			message, _ := item["message"].(string)
			if logErr := m.root.recordOperationFailure("/api/upload", status, code, message); logErr != nil {
				w.Header().Set("X-Touko-Log-Error", "1")
			}
		}
	}
	m.root.jsonStatus(w, status, map[string]any{"results": results, "failed": failed})
}

// stageMember serializes one member's HTTP work before handing the batch to the
// service, which takes its own cross-process lock and revalidates capacity.
func (m *workspaceSet) stageMember(ctx context.Context, target *uploadTarget) ([]app.AssetView, error) {
	target.server.workMu.Lock()
	defer target.server.workMu.Unlock()
	return target.server.service.AddPrepared(ctx, target.inputs, app.PreparedOptions{Reader: target.reader, MaxBytes: libraryCapacityLimit, Preview: target.preview})
}

func capacityMessage(ctx context.Context, targets []*uploadTarget) string {
	parts := make([]string, 0, len(targets))
	for _, target := range targets {
		target.load(ctx)
		if target.err != nil {
			parts = append(parts, fmt.Sprintf("%s unavailable: %v", target.id, target.err))
			continue
		}
		parts = append(parts, fmt.Sprintf("%s has %d bytes remaining", target.id, max64(libraryCapacityLimit-target.projected, 0)))
	}
	return "no member can hold this image (" + strings.Join(parts, "; ") + "); connect another repository"
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// uploadFile is one accepted image part together with its ingested bytes. The
// payload temporary is owned by the caller until it is staged.
type uploadFile struct {
	name   string
	result image.Result
}

// uploadBatch is one validated multipart upload. Parsing never writes
// repository state: every part is read and ingested first, so a malformed part
// cannot leave earlier images staged.
type uploadBatch struct {
	files  []uploadFile
	fields map[string]string
	// dir owns every ingested temporary. Parsing must not delete it: the staged
	// payload is renamed out of this directory only when the batch is accepted.
	dir string
}

func (b uploadBatch) options() (app.AddOptions, error) {
	namespace, err := domain.ParseNamespace(b.fields["namespace"])
	if err != nil {
		return app.AddOptions{}, usage("%v", err)
	}
	options := app.AddOptions{
		Namespace: namespace, Directory: b.fields["directory"],
		WebPQuality: image.DefaultWebPQuality,
	}
	if title, ok := b.fields["title"]; ok {
		options.Title = &title
	}
	for _, field := range []struct {
		name   string
		target *[]string
	}{{"tags", &options.Tags}, {"collections", &options.Collections}} {
		if value, ok := b.fields[field.name]; ok {
			if err := json.Unmarshal([]byte(value), field.target); err != nil || *field.target == nil {
				return app.AddOptions{}, usage("%s must be a JSON array of strings", field.name)
			}
		}
	}
	if value, ok := b.fields["convert_webp"]; ok {
		switch value {
		case "true":
			options.ConvertWebP = true
		case "false":
		default:
			return app.AddOptions{}, usage("convert_webp must be true or false")
		}
	}
	if value, ok := b.fields["keep_name"]; ok {
		switch value {
		case "true":
			options.KeepOriginalName = true
		case "false":
		default:
			return app.AddOptions{}, usage("keep_name must be true or false")
		}
	}
	options.Filename = b.fields["filename"]
	if value, ok := b.fields["compute_hash"]; ok {
		switch value {
		case "true":
			options.ComputeHash = true
		case "false":
		default:
			return app.AddOptions{}, usage("compute_hash must be true or false")
		}
	}
	if value, ok := b.fields["webp_quality"]; ok {
		quality, err := strconv.Atoi(value)
		if err != nil || quality < 1 || quality > 100 {
			return app.AddOptions{}, usage("webp_quality must be between 1 and 100")
		}
		if !options.ConvertWebP {
			return app.AddOptions{}, usage("webp_quality requires convert_webp=true")
		}
		options.WebPQuality = quality
	}
	return options, nil
}

// discard removes every temporary this batch created, including the directory
// that held them. It is safe after staging: staged payloads were renamed out.
func (b uploadBatch) discard() {
	if b.dir != "" {
		os.RemoveAll(b.dir)
	}
}

type rawUpload struct {
	name, path string
	hash       [sha256.Size]byte
}

func (s *Server) ingestUpload(ctx context.Context, raw rawUpload, dir string, opts app.AddOptions) (image.Result, error) {
	if opts.ConvertWebP {
		if entry, ok := s.authOwner().webpCache.get(webpKey{raw.hash, opts.WebPQuality}); ok {
			// The request owns this private temporary. Reuse it in place;
			// an unchanged original already contains exactly the right bytes.
			if entry.object.Size < entry.originalSize {
				if err := os.WriteFile(raw.path, entry.data, 0600); err != nil {
					return image.Result{}, err
				}
			}
			if !opts.ComputeHash {
				entry.object.Hash = domain.ObjectHash{}
			}
			return image.Result{Object: entry.object, TempPath: raw.path}, nil
		}
	}
	result, err := image.IngestFileWithOptions(ctx, raw.path, dir, image.Options{
		ConvertWebP: opts.ConvertWebP, WebPQuality: opts.WebPQuality,
		ComputeHash: opts.ComputeHash, SourceHash: &raw.hash, SkipSync: true,
	})
	if err != nil {
		return image.Result{}, usage("invalid image: %v", err)
	}
	return result, nil
}

// parseUploadBatch reads a multipart upload into ingested temporaries. Callers
// own the batch and must either stage it or discard it. maxImage bounds one
// image; the shared 100-file and 500 MB batch limits always apply. The
// temporaries live under the service directory for same-filesystem staging.
func (s *Server) parseUploadBatch(w http.ResponseWriter, r *http.Request, maxImage int64) (uploadBatch, error) {
	batch := uploadBatch{fields: make(map[string]string)}
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes)
	if r.ContentLength > maxUploadBytes {
		return batch, tooLarge("upload request exceeds 500 MB")
	}
	reader, err := r.MultipartReader()
	if err != nil {
		return batch, usage("multipart/form-data is required: %v", err)
	}
	dir, err := os.MkdirTemp(s.service.Dir, "upload-")
	if err != nil {
		return batch, err
	}
	batch.dir = dir
	keep := false
	defer func() {
		if !keep {
			os.RemoveAll(dir)
		}
	}()
	var total int64
	raw := make([]rawUpload, 0, maxUploadFiles)
	for {
		if err = r.Context().Err(); err != nil {
			return batch, err
		}
		part, e := reader.NextPart()
		if e == io.EOF {
			break
		}
		if e != nil {
			return batch, bodyError(e)
		}
		name := part.FormName()
		if part.FileName() != "" {
			if name != "files" {
				return batch, usage("file field must be named files")
			}
			if len(raw) >= maxUploadFiles {
				return batch, tooLarge("at most 100 files may be uploaded together")
			}
			file, e := os.CreateTemp(dir, "image-")
			if e != nil {
				return batch, e
			}
			h := sha256.New()
			n, e := io.Copy(io.MultiWriter(file, h), io.LimitReader(contextReader{r.Context(), part}, maxImage+1))
			closeErr := file.Close()
			if e != nil {
				return batch, bodyError(e)
			}
			if closeErr != nil {
				return batch, closeErr
			}
			if n > maxImage {
				return batch, tooLarge(fmt.Sprintf("each image must be at most %d bytes", maxImage))
			}
			if n == 0 {
				return batch, usage("image is empty")
			}
			total += n
			if total > maxUploadBytes {
				return batch, tooLarge("upload request exceeds 500 MB")
			}
			// Conversion options may arrive after the file parts, so the raw part
			// is kept until every metadata field has been read.
			item := rawUpload{name: part.FileName(), path: file.Name()}
			h.Sum(item.hash[:0])
			raw = append(raw, item)
			if e = part.Close(); e != nil {
				return batch, bodyError(e)
			}
			continue
		}
		switch name {
		case "namespace", "directory", "title", "tags", "collections", "convert_webp", "webp_quality", "compute_hash", "keep_name", "filename":
		default:
			return batch, usage("unknown multipart field %q", name)
		}
		if _, exists := batch.fields[name]; exists {
			return batch, usage("duplicate multipart field %q", name)
		}
		value, e := io.ReadAll(io.LimitReader(contextReader{r.Context(), part}, maxJSONBytes+1))
		if e != nil {
			return batch, bodyError(e)
		}
		if len(value) > maxJSONBytes {
			return batch, tooLarge("multipart metadata exceeds 1 MiB")
		}
		batch.fields[name] = string(value)
		if e = part.Close(); e != nil {
			return batch, bodyError(e)
		}
	}
	if len(raw) == 0 {
		return batch, usage("select at least one image")
	}
	options, err := batch.options()
	if err != nil {
		return batch, err
	}
	if options.Filename != "" && len(raw) > 1 {
		return batch, usage("a custom filename can name only one image")
	}
	ctx, cancel := context.WithCancelCause(r.Context())
	defer cancel(nil)
	batch.files = make([]uploadFile, len(raw))
	var next atomic.Int32
	var workers sync.WaitGroup
	for range min(4, runtime.NumCPU(), len(raw)) {
		workers.Go(func() {
			for ctx.Err() == nil {
				i := int(next.Add(1)) - 1
				if i >= len(raw) {
					return
				}
				result, err := s.ingestUpload(ctx, raw[i], dir, options)
				if err != nil {
					cancel(err)
					return
				}
				batch.files[i] = uploadFile{name: raw[i].name, result: result}
			}
		})
	}
	// No worker may still be writing when the error path removes dir.
	workers.Wait()
	if err := context.Cause(ctx); err != nil {
		return batch, err
	}
	keep = true
	return batch, nil
}
