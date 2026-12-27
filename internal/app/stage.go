package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Eurekaimer/TOUKO/internal/domain"
	ingest "github.com/Eurekaimer/TOUKO/internal/image"
	"github.com/Eurekaimer/TOUKO/internal/index"
	"github.com/Eurekaimer/TOUKO/internal/staging"
)

type Input struct {
	Reader io.Reader
	Name   string
}
type AddOptions struct {
	Namespace         domain.Namespace
	Directory         string
	Title             *string
	Tags, Collections []string
	ConvertWebP       bool
	WebPQuality       int
	// KeepOriginalName uses the uploaded filename instead of the staging
	// timestamp. Filename overrides it when both are set.
	KeepOriginalName bool
	// Filename is a repository basename without a directory. Its extension is
	// replaced with the actual stored format.
	Filename string
	// ComputeHash records the SHA-256 of the published bytes. It is off by
	// default: the timestamp path is the upload's identity, and hashing is an
	// extra pass a caller must ask for.
	ComputeHash bool
}
type EditOptions struct {
	Title             *string
	Tags, Collections *[]string
}
type AssetView struct {
	Asset domain.Asset `json:"asset"`
	State string       `json:"state"`
}

func normalize(values []string) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	sort.Strings(out)
	return slices.Compact(out)
}
func mutable(st index.State) error {
	if st.Publication != nil {
		return fmt.Errorf("%w: unresolved publication; run sync", domain.ErrConflict)
	}
	if st.Manifest == nil || st.Head == "" {
		return fmt.Errorf("no committed snapshot; run sync before staging")
	}
	return nil
}
func bindBase(st *index.State) {
	if len(st.Changes) == 0 {
		st.BaseHead = ""
	} else if st.BaseHead == "" {
		st.BaseHead = st.Head
	}
}
func (s *Service) cleanup(ctx context.Context, st index.State) error {
	refs := make(map[string]bool)
	for _, c := range st.Changes {
		if c.Asset != nil {
			refs[staging.PayloadPath(s.Dir, *c.Asset)] = true
		}
	}
	return staging.Cleanup(ctx, s.Dir, refs)
}
func (s *Service) Add(ctx context.Context, inputs []Input, opts AddOptions) ([]AssetView, error) {
	unlock, err := s.Lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	st, err := s.Store.Load(ctx)
	if err != nil {
		return nil, err
	}
	if err = mutable(st); err != nil {
		return nil, err
	}
	if len(inputs) == 0 {
		return nil, fmt.Errorf("no input images")
	}
	ns, err := domain.ParseNamespace(string(opts.Namespace))
	if err != nil {
		return nil, err
	}
	if opts.Directory != "" {
		if err := domain.ValidateRepositoryPath(opts.Directory); err != nil {
			return nil, err
		}
	}
	// One ingest per input, then one shared install/save pass. Nothing is
	// durably staged until every input has been read and prepared. Each input
	// owns its own ingest temporary; staging.Install performs the durable sync.
	prepared, err := s.prepareInputs(ctx, inputs, ns, opts)
	installed := false
	defer func() {
		if !installed {
			discardTemps(prepared)
		}
	}()
	if err != nil {
		return nil, err
	}
	// The lock is held: this is the staging instant, one shared timestamp for
	// the batch, resolved against every path the index already owns.
	if err := allocateTimestampPaths(prepared, time.Now().UTC(), occupiedObjectPaths(st, nil)); err != nil {
		return nil, err
	}
	if err := validatePrepared(prepared, true); err != nil {
		return nil, err
	}
	next, err := applyPrepared(st, prepared)
	if err != nil {
		return nil, err
	}
	out, err := s.installPrepared(ctx, st, next, prepared)
	if err != nil {
		return nil, err
	}
	installed = true
	return out, nil
}

// distinctInputReaders guards concurrent ingest: a caller that passes the same
// reader for several inputs must still observe one sequential byte stream.
func distinctInputReaders(inputs []Input) bool {
	if len(inputs) < 2 {
		return false
	}
	seen := make(map[io.Reader]struct{}, len(inputs))
	for _, input := range inputs {
		if input.Reader == nil {
			continue
		}
		if !reflect.ValueOf(input.Reader).Comparable() {
			return false
		}
		if _, duplicate := seen[input.Reader]; duplicate {
			return false
		}
		seen[input.Reader] = struct{}{}
	}
	return true
}

// prepareInputs ingests every input and builds its immutable staging metadata
// before the lock assigns paths or anything becomes durable. Distinct readers
// may be consumed concurrently; a shared reader keeps the sequential path.
func (s *Service) prepareInputs(ctx context.Context, inputs []Input, ns domain.Namespace, opts AddOptions) ([]PreparedInput, error) {
	tempDir := filepath.Join(s.Dir, "stage", "tmp")
	ingestOpts := ingest.Options{
		ConvertWebP:  opts.ConvertWebP,
		WebPQuality:  opts.WebPQuality,
		ComputeHash:  opts.ComputeHash,
		SkipSync:     true,
		SkipDirSetup: true,
	}
	results := make([]ingest.Result, len(inputs))
	dropResults := func(from int) {
		for i := from; i < len(results); i++ {
			if results[i].TempPath != "" {
				_ = os.Remove(results[i].TempPath)
			}
		}
	}
	if err := ingest.PrepareDir(tempDir); err != nil {
		return nil, err
	}
	if !distinctInputReaders(inputs) {
		for i, input := range inputs {
			if input.Reader == nil {
				dropResults(0)
				return nil, fmt.Errorf("nil input")
			}
			result, err := ingest.IngestWithOptions(ctx, input.Reader, tempDir, ingestOpts)
			if err != nil {
				dropResults(0)
				return nil, err
			}
			results[i] = result
		}
	} else {
		poolCtx, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		errs := make([]error, len(inputs))
		var next atomic.Int64
		var wg sync.WaitGroup
		for range min(4, runtime.GOMAXPROCS(0), len(inputs)) {
			wg.Go(func() {
				for poolCtx.Err() == nil {
					i := int(next.Add(1) - 1)
					if i >= len(inputs) {
						return
					}
					input := inputs[i]
					if input.Reader == nil {
						errs[i] = fmt.Errorf("nil input")
						cancel(errs[i])
						return
					}
					result, err := ingest.IngestWithOptions(poolCtx, input.Reader, tempDir, ingestOpts)
					if err != nil {
						errs[i] = err
						cancel(err)
						return
					}
					results[i] = result
				}
			})
		}
		wg.Wait()
		if cause := context.Cause(poolCtx); cause != nil {
			dropResults(0)
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			for _, err := range errs {
				if err == nil {
					continue
				}
				if errors.Is(err, context.Canceled) && !errors.Is(cause, context.Canceled) {
					continue
				}
				return nil, err
			}
			return nil, cause
		}
	}
	// Preparation stays in input order so CreatedAt ordering and view order
	// match the caller's batch even when ingestion ran concurrently.
	prepared := make([]PreparedInput, len(inputs))
	for i, input := range inputs {
		item, err := prepareOne(results[i], input.Name, ns, opts)
		if err != nil {
			dropResults(i)
			return prepared, err
		}
		prepared[i] = item
	}
	return prepared, nil
}

func prepareOne(result ingest.Result, name string, ns domain.Namespace, opts AddOptions) (PreparedInput, error) {
	return PrepareInput(result, name, AddOptions{Namespace: ns, Directory: opts.Directory, Title: opts.Title, Tags: opts.Tags, Collections: opts.Collections, KeepOriginalName: opts.KeepOriginalName, Filename: opts.Filename})
}
func union(st index.State) map[domain.AssetID]domain.Asset {
	assets := make(map[domain.AssetID]domain.Asset, len(st.Assets)+len(st.Changes))
	for id, a := range st.Assets {
		assets[id] = a
	}
	for id, c := range st.Changes {
		if c.Kind == domain.Add && c.Asset != nil {
			assets[id] = *c.Asset
		}
	}
	return assets
}
func visibleAsset(st index.State, id domain.AssetID) (AssetView, bool) {
	if change, ok := st.Changes[id]; ok {
		switch change.Kind {
		case domain.Delete:
			return AssetView{}, false
		case domain.Add:
			return AssetView{Asset: *change.Asset, State: "added"}, true
		case domain.Update:
			return AssetView{Asset: *change.Asset, State: "modified"}, true
		}
	}
	asset, ok := st.Assets[id]
	return AssetView{Asset: asset, State: "committed"}, ok
}

func overlay(st index.State) []AssetView {
	out := make([]AssetView, 0, len(st.Assets)+len(st.Changes))
	for id := range st.Assets {
		if view, ok := visibleAsset(st, id); ok {
			out = append(out, view)
		}
	}
	for id := range st.Changes {
		if _, present := st.Assets[id]; !present {
			if view, ok := visibleAsset(st, id); ok {
				out = append(out, view)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := &out[i].Asset, &out[j].Asset
		if a.CreatedAt.Equal(b.CreatedAt) {
			return bytes.Compare(a.ID[:], b.ID[:]) < 0
		}
		return a.CreatedAt.Before(b.CreatedAt)
	})
	return out
}
func (s *Service) List(ctx context.Context) ([]AssetView, error) {
	st, err := s.Store.Load(ctx)
	if err != nil {
		return nil, err
	}
	return overlay(st), nil
}
func (s *Service) Show(ctx context.Context, selector string) (AssetView, error) {
	st, err := s.Store.Load(ctx)
	if err != nil {
		return AssetView{}, err
	}
	visible := make(map[domain.AssetID]domain.Asset)
	views := overlay(st)
	for _, v := range views {
		visible[v.Asset.ID] = v.Asset
	}
	id, err := domain.ResolveAsset(visible, selector)
	if err != nil {
		return AssetView{}, err
	}
	for _, v := range views {
		if v.Asset.ID == id {
			return v, nil
		}
	}
	return AssetView{}, domain.ErrAssetNotFound
}
func (s *Service) Edit(ctx context.Context, selector string, opts EditOptions) error {
	unlock, err := s.Lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	st, err := s.Store.Load(ctx)
	if err != nil {
		return err
	}
	if err = mutable(st); err != nil {
		return err
	}
	id, err := domain.ResolveAsset(union(st), selector)
	if err != nil {
		return err
	}
	c, changed := st.Changes[id]
	if changed && c.Kind == domain.Delete {
		return &domain.ConflictError{Base: st.BaseHead, Remote: st.Head, AssetID: &id, Reason: "delete_modify"}
	}
	a := st.Assets[id]
	if changed {
		a = *c.Asset
	}
	before := a
	if opts.Title != nil {
		a.Title = *opts.Title
	}
	if opts.Tags != nil {
		a.Tags = normalize(*opts.Tags)
	}
	if opts.Collections != nil {
		a.Collections = normalize(*opts.Collections)
	}
	if a.Title == before.Title && slices.Equal(a.Tags, before.Tags) && slices.Equal(a.Collections, before.Collections) {
		return nil
	}
	a.UpdatedAt = time.Now().UTC()
	kind := domain.Update
	if changed && c.Kind == domain.Add {
		kind = domain.Add
	}
	st.Changes[id] = domain.Change{Kind: kind, AssetID: id, Asset: &a}
	bindBase(&st)
	return s.Store.SaveWorkspace(ctx, st)
}
func (s *Service) Remove(ctx context.Context, selectors []string) error {
	unlock, err := s.Lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	st, err := s.Store.Load(ctx)
	if err != nil {
		return err
	}
	if err = mutable(st); err != nil {
		return err
	}
	all := union(st)
	ids := make([]domain.AssetID, 0, len(selectors))
	for _, sel := range selectors {
		id, err := domain.ResolveAsset(all, sel)
		if err != nil {
			return err
		}
		ids = append(ids, id)
	}
	seen := make(map[domain.AssetID]bool, len(ids))
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		if c, ok := st.Changes[id]; ok && c.Kind == domain.Add {
			delete(st.Changes, id)
		} else {
			st.Changes[id] = domain.Change{Kind: domain.Delete, AssetID: id}
		}
	}
	bindBase(&st)
	if err = s.Store.SaveWorkspace(ctx, st); err != nil {
		return err
	}
	return s.cleanup(ctx, st)
}
