package webview

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/Eurekaimer/TOUKO/internal/domain"
	"github.com/Eurekaimer/TOUKO/internal/index"
	"github.com/Eurekaimer/TOUKO/internal/localgit"
	"github.com/Eurekaimer/TOUKO/internal/repository"
	"github.com/Eurekaimer/TOUKO/internal/staging"
)

func (s *Server) preview(w http.ResponseWriter, r *http.Request, selector string) {
	ctx := r.Context()
	ifNoneMatch := r.Header.Get("If-None-Match")
	query := r.URL.Query()
	wantThumb := query.Get("variant") == "thumb" || query.Get("thumb") == "1"
	snap, err := s.imageSnapshot(ctx, selector, func(snap *imageSnapshot) bool {
		return !(wantThumb && snap.canThumbnail()) && matchesETag(ifNoneMatch, snap.tag)
	})
	if err != nil {
		s.respondError(w, err)
		return
	}
	if snap.file != nil {
		defer snap.file.Close()
	}
	var source io.ReadCloser
	if wantThumb && snap.canThumbnail() {
		if served, original := s.thumbnail(w, r, snap); served {
			return
		} else {
			source = original
		}
	}
	if source != nil {
		defer source.Close()
	}
	cacheControl := "private, no-cache"
	if wantThumb && !snap.staged && (strings.HasPrefix(snap.tag, `"git-`) || strings.HasPrefix(snap.tag, `"sha256-`)) {
		cacheControl = "private, max-age=86400"
	}
	if matchesETag(ifNoneMatch, snap.tag) {
		w.Header().Set("ETag", snap.tag)
		w.Header().Set("Cache-Control", cacheControl)
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if source == nil {
		source, err = s.imageSource(ctx, snap)
		if err != nil {
			s.respondError(w, err)
			return
		}
		if snap.file == nil {
			defer source.Close()
		}
	}
	w.Header().Set("ETag", snap.tag)
	w.Header().Set("Cache-Control", cacheControl)
	object := snap.asset.Object
	w.Header().Set("Content-Type", object.MIME)
	w.Header().Set("Content-Length", strconv.FormatInt(object.Size, 10))
	w.Header().Set("Content-Disposition", "inline")
	// Neither redirects nor live branch URLs are involved, including for private
	// GitHub repositories. Backpressure and cancellation reach the blob stream.
	if _, err = io.CopyN(w, contextReader{ctx, source}, object.Size); err != nil {
		// Headers already describe an image. Abort rather than append JSON to bytes
		// or turn a truncated upstream stream into an apparently successful image.
		panic(http.ErrAbortHandler)
	}
}

func (s *Server) openCommittedImage(ctx context.Context, st index.State, asset *domain.Asset) (io.ReadCloser, error) {
	location, err := s.service.Location(ctx)
	if err != nil {
		return nil, err
	}
	if location.Backend == "github" {
		if dir, dirErr := s.service.CloneDir(); dirErr == nil {
			if source, ok, _ := localImage(dir, asset); ok {
				return source, nil
			}
		}
		local, dir, localErr := s.localPreviewRepo(ctx, location)
		if localErr == nil {
			source, openErr := s.openLocalCommitted(ctx, local, dir, st, asset)
			if openErr == nil {
				return source, nil
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	git, err := s.backend(ctx)
	if err != nil {
		return nil, err
	}
	blob, err := s.indexedImageBlob(ctx, git, st, asset)
	if err != nil {
		return nil, err
	}
	return git.OpenBlob(ctx, blob)
}

// localPreviewRepo never fetches or creates a clone. Sync owns network refresh.
func (s *Server) localPreviewRepo(ctx context.Context, location repository.Location) (*localgit.Repository, string, error) {
	dir := location.Path
	if location.Backend == "github" {
		var err error
		dir, err = s.service.CloneDir()
		if err != nil {
			return nil, "", err
		}
	}
	s.cacheMu.Lock()
	cached := s.cachedLocalRepo
	hit := cached != nil && s.cachedLocalDir == dir && s.cachedLocalBranch == location.Branch
	s.cacheMu.Unlock()
	if hit {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return cached, dir, nil
		}
		if _, err := os.Stat(filepath.Join(dir, "HEAD")); err == nil {
			return cached, dir, nil
		}
	}
	local, err := localgit.Open(ctx, dir, location.Branch)
	if err == nil {
		s.cacheMu.Lock()
		s.cachedLocalDir, s.cachedLocalBranch, s.cachedLocalRepo = dir, location.Branch, local
		s.cacheMu.Unlock()
	}
	return local, dir, err
}

func (s *Server) openLocalCommitted(ctx context.Context, local *localgit.Repository, dir string, st index.State, asset *domain.Asset) (io.ReadCloser, error) {
	if source, ok, err := localImage(dir, asset); err != nil {
		return nil, err
	} else if ok {
		return source, nil
	}
	blob, err := s.indexedImageBlob(ctx, local, st, asset)
	if err == nil {
		if source, openErr := local.OpenBlob(ctx, blob); openErr == nil {
			return source, nil
		}
	}
	// Old indexes lack blob IDs; if the clone is behind, match an asset
	// recorded with the same digest in its immutable local snapshot.
	if st.ImageBlobs[asset.ID] == "" && asset.Object.HasHash() && st.Manifest != nil {
		if old := s.legacyImageBlob(ctx, local, dir, st.Manifest.ID, asset); old != "" {
			return local.OpenBlob(ctx, old)
		}
	}
	if err != nil {
		return nil, err
	}
	return nil, os.ErrNotExist
}

type legacyImageCache struct {
	mu           sync.Mutex
	dir          string
	head         domain.RepositoryHead
	repositoryID domain.RepositoryID
	assets       map[domain.AssetID]domain.Asset
	blobs        map[domain.AssetID]repository.BlobID
}

func (s *Server) legacyImageBlob(ctx context.Context, local *localgit.Repository, dir string, repositoryID domain.RepositoryID, asset *domain.Asset) repository.BlobID {
	head, err := local.Head(ctx)
	if err != nil || head == "" {
		return ""
	}
	cache := &s.legacyImages
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.dir != dir || cache.head != head {
		snapshot, err := repository.ReadSnapshot(ctx, local, head)
		if err != nil {
			return ""
		}
		cache.dir, cache.head = dir, head
		cache.repositoryID, cache.assets, cache.blobs = snapshot.Manifest.ID, snapshot.Assets, snapshot.ImageBlobs()
	}
	if old, ok := cache.assets[asset.ID]; ok && cache.repositoryID == repositoryID && old.Object == asset.Object {
		return cache.blobs[asset.ID]
	}
	return ""
}

func (s *Server) indexedImageBlob(ctx context.Context, git repository.Reader, st index.State, asset *domain.Asset) (repository.BlobID, error) {
	if blob := st.ImageBlobs[asset.ID]; blob != "" {
		return blob, nil
	}
	entry, err := s.imageBlob(ctx, git, st, repository.ObjectPath(*asset))
	if err != nil {
		return "", err
	}
	if entry.Size != asset.Object.Size {
		return "", fmt.Errorf("%w: cached image size differs", domain.ErrRepositoryCorrupt)
	}
	return repository.BlobID(entry.SHA), nil
}

type imageSnapshot struct {
	state  index.State
	asset  *domain.Asset
	staged bool
	tag    string
	file   *os.File
}

func imageTag(st index.State, asset *domain.Asset, staged bool) string {
	switch blob := st.ImageBlobs[asset.ID]; {
	case !staged && blob != "":
		return `"git-` + string(blob) + `"`
	case staged && asset.Object.HasHash():
		return `"staged-` + asset.Object.Hash.String() + `"`
	case staged:
		return `"staged-` + asset.ID.String() + `"`
	case asset.Object.HasHash():
		return `"sha256-` + asset.Object.Hash.String() + `"`
	default:
		return `"asset-` + asset.ID.String() + "-" + string(st.Head) + `"`
	}
}

// Staged files are immutable. An open descriptor pins the bytes across cleanup;
// if publication wins the race to unlink, refresh the snapshot exactly once.
func (s *Server) imageSnapshot(ctx context.Context, selector string, metadataOnly func(*imageSnapshot) bool) (*imageSnapshot, error) {
	for attempt := 0; ; attempt++ {
		st, views, err := s.service.ReadView(ctx)
		if err != nil {
			return nil, err
		}
		var snap *imageSnapshot
		for i := range views {
			view := &views[i]
			if view.Asset.ID.String() == selector {
				staged := view.State == "added"
				snap = &imageSnapshot{state: st, asset: &view.Asset, staged: staged, tag: imageTag(st, &view.Asset, staged)}
				break
			}
		}
		if snap == nil {
			return nil, domain.ErrAssetNotFound
		}
		if !snap.staged || metadataOnly(snap) {
			return snap, nil
		}
		file, err := os.Open(staging.PayloadPath(s.service.Dir, *snap.asset))
		if errors.Is(err, os.ErrNotExist) {
			if attempt == 0 {
				continue
			}
			if snap.asset.Path != "" {
				// Legacy imports reference committed bytes without a payload.
				return snap, nil
			}
		}
		if err != nil {
			return nil, fmt.Errorf("%w: staged image unavailable: %v", domain.ErrRepositoryCorrupt, err)
		}
		info, err := file.Stat()
		if err != nil {
			file.Close()
			return nil, err
		}
		if !info.Mode().IsRegular() || info.Size() != snap.asset.Object.Size {
			file.Close()
			return nil, fmt.Errorf("%w: staged image size", domain.ErrHashMismatch)
		}
		snap.file = file
		return snap, nil
	}
}

func (s *Server) imageSource(ctx context.Context, snap *imageSnapshot) (io.ReadCloser, error) {
	if snap.file != nil {
		return snap.file, nil
	}
	return s.openCommittedImage(ctx, snap.state, snap.asset)
}

func (s *Server) imageBlob(ctx context.Context, git repository.Reader, st index.State, path string) (repository.GitEntry, error) {
	s.cacheMu.Lock()
	entry, known := s.cachedBlobs[path]
	hit := s.cachedTree == repository.TreeID(st.Tree) && known
	s.cacheMu.Unlock()
	if err := ctx.Err(); err != nil {
		return repository.GitEntry{}, err
	}
	tree := repository.TreeID(st.Tree)
	if tree == "" {
		return repository.GitEntry{}, domain.ErrRepositoryUninitialized
	}
	if !hit {
		entries, err := git.Tree(ctx, tree)
		if err != nil {
			return repository.GitEntry{}, err
		}
		wanted := make(map[string]repository.GitEntry, len(st.Assets)+len(st.Changes))
		for _, asset := range st.Assets {
			wanted[repository.ObjectPath(asset)] = repository.GitEntry{}
		}
		for _, change := range st.Changes {
			if change.Asset != nil {
				wanted[repository.ObjectPath(*change.Asset)] = repository.GitEntry{}
			}
		}
		for _, entry := range entries {
			if _, ok := wanted[entry.Path]; ok {
				wanted[entry.Path] = entry
			}
		}
		// Retain only one tree's referenced placements, never image payloads or
		// unrelated files from the repository. Replace the entire old cache.
		entry = wanted[path]
		s.cacheMu.Lock()
		s.cachedTree, s.cachedBlobs = tree, wanted
		s.cacheMu.Unlock()
	}
	if entry.Type != "blob" || (entry.Mode != "100644" && entry.Mode != "100755") || entry.SHA == "" {
		return repository.GitEntry{}, fmt.Errorf("%w: immutable image placement missing", domain.ErrRepositoryCorrupt)
	}
	return entry, nil
}
