package repository

import (
	"context"
	"fmt"
	"io"
	"path"
	"strings"
	"sync"

	"github.com/Eurekaimer/TOUKO/internal/domain"
)

type Snapshot struct {
	Manifest domain.Repository
	Head     domain.RepositoryHead
	Tree     TreeID
	Assets   map[domain.AssetID]domain.Asset
	Entries  []GitEntry
}

func readMetadata(ctx context.Context, r Reader, entry GitEntry, limit int) ([]byte, error) {
	if entry.Type != "blob" || entry.Mode != "100644" || entry.Size < 0 || entry.Size > int64(limit) {
		return nil, corrupt(fmt.Errorf("invalid metadata entry %s", entry.Path))
	}
	body, err := r.OpenBlob(ctx, BlobID(entry.SHA))
	if err != nil {
		return nil, err
	}
	b, err := io.ReadAll(io.LimitReader(body, int64(limit)+1))
	closeErr := body.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, closeErr
	}
	if len(b) > limit || int64(len(b)) != entry.Size {
		return nil, corrupt(fmt.Errorf("invalid metadata length %s", entry.Path))
	}
	return b, nil
}
func ReadSnapshot(ctx context.Context, r Reader, head domain.RepositoryHead) (Snapshot, error) {
	return readSnapshot(ctx, r, head, nil)
}

// ReadSnapshotReusing reuses parsed metadata from a freshly validated base
// only when its complete Git entry is unchanged.
func ReadSnapshotReusing(ctx context.Context, r Reader, head domain.RepositoryHead, base Snapshot) (Snapshot, error) {
	return readSnapshot(ctx, r, head, &base)
}

func readSnapshot(ctx context.Context, r Reader, head domain.RepositoryHead, base *Snapshot) (Snapshot, error) {
	s := Snapshot{Head: head, Assets: make(map[domain.AssetID]domain.Asset)}
	if head == "" {
		return s, domain.ErrRepositoryUninitialized
	}
	commit, err := r.Commit(ctx, head)
	if err != nil {
		return s, err
	}
	s.Tree = commit.Tree
	s.Entries, err = r.Tree(ctx, commit.Tree)
	if err != nil {
		return s, err
	}
	entries := make(map[string]GitEntry, len(s.Entries))
	partial := false
	for _, e := range s.Entries {
		if e.Path == "" || path.Clean(e.Path) != e.Path || strings.HasPrefix(e.Path, "/") || e.Path == ".." || strings.HasPrefix(e.Path, "../") || strings.ContainsRune(e.Path, 0) {
			return s, corrupt(fmt.Errorf("unsafe tree path %q", e.Path))
		}
		if _, ok := entries[e.Path]; ok {
			return s, corrupt(fmt.Errorf("duplicate tree path %s", e.Path))
		}
		entries[e.Path] = e
		if e.Path == ".touko" || strings.HasPrefix(e.Path, ".touko/") {
			partial = true
		}
	}
	manifest, ok := entries[ManifestPath]
	if !ok {
		if partial {
			return s, corrupt(fmt.Errorf("partial .touko without manifest"))
		}
		return s, domain.ErrRepositoryUninitialized
	}
	baseEntries := make(map[string]GitEntry)
	baseAssets := make(map[string]domain.Asset)
	if base != nil {
		for _, entry := range base.Entries {
			baseEntries[entry.Path] = entry
		}
		for _, asset := range base.Assets {
			baseAssets[AssetPath(asset.ID)] = asset
		}
	}
	if previous, ok := baseEntries[manifest.Path]; ok && previous == manifest {
		s.Manifest = base.Manifest
	} else {
		data, err := readMetadata(ctx, r, manifest, MaxManifestBytes)
		if err != nil {
			return s, err
		}
		s.Manifest, err = DecodeManifest(data)
		if err != nil {
			return s, err
		}
	}
	validator := assetValidator{
		snapshot: &s, entries: entries,
		hashes: make(map[domain.ObjectHash]domain.ContentObject),
		paths:  make(map[string]domain.ContentObject),
	}
	var metadata []GitEntry
	for _, entry := range s.Entries {
		if !strings.HasPrefix(entry.Path, ".touko/assets/") {
			continue
		}
		if err := ctx.Err(); err != nil {
			return s, err
		}
		if asset, ok := baseAssets[entry.Path]; ok && baseEntries[entry.Path] == entry {
			if err := validator.add(asset); err != nil {
				return s, err
			}
			continue
		}
		if entry.Type != "blob" || entry.Mode != "100644" || entry.Size < 0 || entry.Size > MaxMetadataBytes {
			return s, corrupt(fmt.Errorf("invalid metadata entry %s", entry.Path))
		}
		metadata = append(metadata, entry)
	}
	err = loadAssets(ctx, r, metadata, validator)
	return s, err
}

type assetValidator struct {
	snapshot *Snapshot
	entries  map[string]GitEntry
	hashes   map[domain.ObjectHash]domain.ContentObject
	paths    map[string]domain.ContentObject
}

func (v assetValidator) decode(entry GitEntry, data []byte) error {
	a, err := DecodeAsset(data, strings.TrimPrefix(entry.Path, ".touko/assets/"))
	if err != nil {
		return err
	}
	return v.add(a)
}

func (v assetValidator) add(a domain.Asset) error {
	if v.snapshot.Manifest.FormatVersion == 1 && a.Path != "" {
		return corrupt(fmt.Errorf("explicit asset path requires repository format v2"))
	}
	if _, ok := v.snapshot.Assets[a.ID]; ok {
		return corrupt(fmt.Errorf("duplicate asset %s", a.ID))
	}
	if a.Object.HasHash() {
		if previous, ok := v.hashes[a.Object.Hash]; ok && previous != a.Object {
			return corrupt(fmt.Errorf("contradictory object description %s", a.Object.Hash))
		}
		v.hashes[a.Object.Hash] = a.Object
	}
	objectPath := ObjectPath(a)
	if previous, ok := v.paths[objectPath]; ok && (!a.Object.HasHash() || previous != a.Object) {
		return corrupt(fmt.Errorf("contradictory object descriptions for path %s", objectPath))
	}
	v.paths[objectPath] = a.Object
	e, ok := v.entries[objectPath]
	if !ok || e.Type != "blob" || (e.Mode != "100644" && e.Mode != "100755") || e.Size != a.Object.Size {
		return corrupt(fmt.Errorf("missing or invalid referenced object %s", objectPath))
	}
	v.snapshot.Assets[a.ID] = a
	return nil
}

// A batch reader delivers exactly entry.Size bytes per blob, in order.
// The callback must consume the bounded stream before returning success.
type blobBatchReader interface {
	ReadBlobs(context.Context, []GitEntry, func(GitEntry, io.Reader) error) error
}

func loadAssets(ctx context.Context, r Reader, metadata []GitEntry, validator assetValidator) error {
	if batch, ok := r.(blobBatchReader); ok {
		var buf []byte
		return batch.ReadBlobs(ctx, metadata, func(entry GitEntry, body io.Reader) error {
			if int64(cap(buf)) < entry.Size {
				buf = make([]byte, entry.Size)
			}
			data := buf[:entry.Size]
			if _, err := io.ReadFull(body, data); err != nil {
				return err
			}
			return validator.decode(entry, data)
		})
	}
	// Remote readers still overlap up to eight round trips, but validate
	// in tree order and discard each group before starting the next.
	for len(metadata) > 0 {
		group := metadata[:min(8, len(metadata))]
		if err := loadAssetGroup(ctx, r, group, validator); err != nil {
			return err
		}
		metadata = metadata[len(group):]
	}
	return nil
}

func loadAssetGroup(ctx context.Context, r Reader, group []GitEntry, validator assetValidator) error {
	type result struct {
		data []byte
		err  error
	}
	results := make([]result, len(group))
	var wg sync.WaitGroup
	for i, entry := range group {
		wg.Go(func() {
			if err := ctx.Err(); err != nil {
				results[i].err = err
				return
			}
			results[i].data, results[i].err = readMetadata(ctx, r, entry, MaxMetadataBytes)
		})
	}
	wg.Wait()
	for i, result := range results {
		if result.err != nil {
			return result.err
		}
		if err := validator.decode(group[i], result.data); err != nil {
			return err
		}
	}
	return nil
}
