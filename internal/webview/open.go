package webview

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/Eurekaimer/TOUKO/internal/domain"
	"github.com/Eurekaimer/TOUKO/internal/repository"
)

func (s *Server) rootServer() *Server { return s.authOwner() }

// SetFileOpener installs the desktop launcher for all workspaces. Nil restores browser mode.
func (s *Server) SetFileOpener(fn func(context.Context, string) error) {
	root := s.rootServer()
	root.openerMu.Lock()
	defer root.openerMu.Unlock()
	root.opener = fn
}

func (s *Server) fileOpener() func(context.Context, string) error {
	root := s.rootServer()
	root.openerMu.RLock()
	defer root.openerMu.RUnlock()
	return root.opener
}

func (s *Server) openAsset(w http.ResponseWriter, r *http.Request) (any, error) {
	if r.ContentLength != 0 {
		if err := decodeJSON(w, r, &struct{}{}); err != nil {
			return nil, err
		}
	}
	id := r.PathValue("id")
	opener := s.fileOpener()
	if opener == nil {
		if _, err := s.imageSnapshot(r.Context(), id, func(*imageSnapshot) bool { return true }); err != nil {
			return nil, err
		}
		prefix := "/"
		if r.Context().Value(workspaceRequest{}) != nil {
			prefix = workspaceURL(s.workspaceID)
		}
		if lib, ok := r.Context().Value(libraryRequest{}).(string); ok {
			prefix = libraryURL(lib) + "w/" + s.workspaceID + "/"
		}
		return map[string]string{"mode": "browser", "url": prefix + "api/assets/" + id + "/image"}, nil
	}
	if err := s.launchImage(r.Context(), id, opener); err != nil {
		return nil, err
	}
	return map[string]any{"mode": "desktop", "opened": true}, nil
}

// OpenAssetByRequestPath handles a WebKit image link, never a filesystem path or remote URL.
func (s *Server) OpenAssetByRequestPath(ctx context.Context, rawPath string) error {
	opener := s.fileOpener()
	if opener == nil {
		return errors.New("no desktop file opener registered")
	}
	path, _, _ := strings.Cut(rawPath, "?")
	parts := strings.Split(path, "/")
	if len(parts) < 5 || parts[0] != "" || parts[len(parts)-1] != "image" {
		return usage("invalid image path")
	}
	base := len(parts) - 4
	id := parts[base+2]
	if _, err := domain.ParseAssetID(id); err != nil || parts[base] != "api" || parts[base+1] != "assets" {
		return usage("invalid image path")
	}
	server := s.rootServer()
	var err error
	switch {
	case base == 1:
	case base == 3 && parts[1] == "w" && server.spaces != nil:
		server, err = server.spaces.open(ctx, parts[2], false)
	case base == 5 && parts[1] == "l" && parts[3] == "w" && server.spaces != nil:
		server, err = server.spaces.libraryImageMember(ctx, parts[2], parts[4])
	default:
		return usage("invalid image path")
	}
	if err != nil {
		return err
	}
	return server.launchImage(ctx, id, opener)
}

func (s *Server) launchImage(ctx context.Context, id string, opener func(context.Context, string) error) error {
	snap, err := s.imageSnapshot(ctx, id, func(*imageSnapshot) bool { return false })
	if err != nil {
		return err
	}
	if snap.file != nil {
		defer snap.file.Close()
	}
	path, err := s.launchPath(ctx, snap)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return opener(ctx, path)
}

// A repository filename can be unrelated to its MIME type. Only hand the OS a
// regular, non-symlink image with the validated extension, never e.g. a .desktop file.
func directImagePath(root, path, ext string) bool {
	if !strings.EqualFold(filepath.Ext(path), ext) {
		return false
	}
	base, err := filepath.EvalSymlinks(root)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(root, path)
	if err != nil || !filepath.IsLocal(rel) {
		return false
	}
	resolved, err := filepath.EvalSymlinks(path)
	return err == nil && resolved == filepath.Join(base, rel)
}

func (s *Server) launchPath(ctx context.Context, snap *imageSnapshot) (string, error) {
	asset := snap.asset
	if err := asset.Object.Validate(); err != nil {
		return "", err
	}
	ext := "." + asset.Object.Ext
	if snap.file != nil {
		path := snap.file.Name()
		if directImagePath(s.service.Dir, path, ext) {
			return path, nil
		}
		if strings.EqualFold(filepath.Ext(path), ext) {
			return "", errors.New("unsafe staged image path")
		}
	} else if asset.Object.HasHash() {
		location, err := s.service.Location(ctx)
		if err != nil {
			return "", err
		}
		if _, dir, err := s.localPreviewRepo(ctx, location); err == nil {
			path := filepath.Join(dir, filepath.FromSlash(repository.ObjectPath(*asset)))
			if directImagePath(dir, path, ext) {
				if source, ok, _ := localImage(dir, asset); ok {
					source.Close()
					return path, nil
				}
			}
		}
	}
	dir := filepath.Join(s.service.Dir, "open-cache")
	path := filepath.Join(dir, fmt.Sprintf("%x%s", sha256.Sum256([]byte(snap.tag)), ext))
	if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() && info.Size() == asset.Object.Size && directImagePath(s.service.Dir, path, ext) {
		return path, nil
	}
	source, err := s.imageSource(ctx, snap)
	if err != nil {
		return "", err
	}
	if snap.file == nil {
		defer source.Close()
	}
	err = s.openCache.write(path, 64, func(out io.Writer) error {
		_, err := io.CopyN(out, contextReader{ctx, source}, asset.Object.Size)
		return err
	})
	return path, err
}
