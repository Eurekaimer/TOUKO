package webview

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/Eurekaimer/TOUKO/internal/app"
	"github.com/Eurekaimer/TOUKO/internal/buildinfo"
	"github.com/Eurekaimer/TOUKO/internal/delivery"
	"github.com/Eurekaimer/TOUKO/internal/domain"
	"github.com/Eurekaimer/TOUKO/internal/github"
	"github.com/Eurekaimer/TOUKO/internal/localgit"
	"github.com/Eurekaimer/TOUKO/internal/repository"
)

func (s *Server) api(w http.ResponseWriter, r *http.Request) {
	// Don't let ServeMux redirect malformed paths to a different endpoint.
	if path.Clean(r.URL.Path) != r.URL.Path {
		s.fail(w, 404, "usage", "unknown API endpoint")
		return
	}
	s.apiOnce.Do(s.registerAPI)
	s.apiMux.ServeHTTP(w, r)
}

type apiAction func(http.ResponseWriter, *http.Request) (any, error)

func (s *Server) registerAPI() {
	// Register methodless fallbacks too: the default mux errors are plain text
	// and GET normally includes HEAD, which this API has never supported.
	route := func(pattern string, get, post http.HandlerFunc) {
		allow := "POST"
		if get != nil {
			allow = "GET"
			if post != nil {
				allow = "GET, POST"
			}
		}
		register := func(pattern string, handler http.HandlerFunc) {
			s.apiMux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
				if id := r.PathValue("id"); id != "" {
					if _, err := domain.ParseAssetID(id); err != nil {
						s.respondError(w, usage("asset selector must be a full lowercase UUID"))
						return
					}
				}
				handler(w, r)
			})
		}
		reject := func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Allow", allow)
			s.fail(w, 405, "usage", "method not allowed")
		}
		register(pattern, reject)
		if get != nil {
			register("GET "+pattern, get)
			register("HEAD "+pattern, reject)
		}
		if post != nil {
			register("POST "+pattern, post)
		}
	}
	s.apiMux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		s.fail(w, 404, "usage", "unknown API endpoint")
	})
	read := func(fn func(context.Context) (any, error)) http.HandlerFunc {
		return s.result(func(_ http.ResponseWriter, r *http.Request) (any, error) {
			return fn(r.Context())
		})
	}
	write := func(action apiAction) http.HandlerFunc {
		return s.result(func(w http.ResponseWriter, r *http.Request) (any, error) {
			s.workMu.Lock()
			defer s.workMu.Unlock()
			if err := r.Context().Err(); err != nil {
				return nil, err
			}
			return action(w, r)
		})
	}
	empty := func(fn func(context.Context) (any, error)) apiAction {
		return func(w http.ResponseWriter, r *http.Request) (any, error) {
			if err := decodeJSON(w, r, &struct{}{}); err != nil {
				return nil, err
			}
			return fn(r.Context())
		}
	}

	route("/api/state", read(s.state), nil)
	route("/api/auth", read(s.authentication), nil)
	route("/api/repos", read(s.repositories), nil)
	route("/api/branches", s.result(func(_ http.ResponseWriter, r *http.Request) (any, error) {
		names := r.URL.Query()["repository"]
		if len(names) != 1 {
			return nil, usage("exactly one repository=OWNER/REPO is required")
		}
		return s.branches(r.Context(), names[0])
	}), nil)
	route("/api/workspaces", read(func(ctx context.Context) (any, error) {
		return s.spaces.list(ctx, s.workspaceID)
	}), nil)
	libraries := func(w http.ResponseWriter, r *http.Request) (any, error) {
		return s.spaces.handleLibraries(w, r, s.workspaceID)
	}
	route("/api/libraries", s.result(libraries), write(libraries))
	route("/api/clone", s.cloneAPI, s.cloneAPI)
	route("/api/appearance", s.appearanceAPI, s.appearanceAPI)
	route("/api/hash-cache", s.hashCacheAPI, s.hashCacheAPI)
	route("/api/webp/estimate", nil, s.result(s.estimateWebP))
	route("/api/auth/login", read(func(context.Context) (any, error) {
		return s.loginStateResponse(), nil
	}), s.result(empty(func(context.Context) (any, error) { return s.startLogin(), nil })))
	route("/api/auth/login/cancel", nil, s.result(empty(func(context.Context) (any, error) {
		return s.cancelLogin(), nil
	})))
	route("/api/auth/login/open", nil, s.result(empty(func(ctx context.Context) (any, error) {
		return s.openLoginDevice(ctx)
	})))
	route("/api/auth/install", nil, s.result(empty(func(ctx context.Context) (any, error) {
		opened, message := s.openGHInstall(ctx)
		return map[string]any{"opened": opened, "url": ghInstallURL, "message": message}, nil
	})))

	route("/api/assets/{id}/image", func(w http.ResponseWriter, r *http.Request) {
		s.preview(w, r, r.PathValue("id"))
	}, nil)
	route("/api/assets/{id}/url", s.result(func(_ http.ResponseWriter, r *http.Request) (any, error) {
		return s.assetURL(r, r.PathValue("id"))
	}), nil)
	route("/api/assets/{id}/edit", nil, write(s.editAsset))
	route("/api/assets/{id}/open", nil, s.result(s.openAsset))
	route("/api/repo", nil, write(s.selectRepository))
	route("/api/upload", nil, write(s.upload))
	route("/api/import", nil, write(s.importAssets))
	commitJSON := write(s.commitAssets)
	route("/api/commit", nil, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") == "application/x-ndjson" {
			s.streamCommit(w, r)
			return
		}
		commitJSON(w, r)
	})
	route("/api/publish/status", read(func(context.Context) (any, error) {
		return s.publish.snapshot(s.workspaceID), nil
	}), nil)
	route("/api/publish/retry", nil, s.result(empty(func(context.Context) (any, error) {
		if err := s.startPublish("", true); err != nil {
			return nil, err
		}
		return s.publish.snapshot(s.workspaceID), nil
	})))
	route("/api/remove", nil, write(s.removeAssets))
	route("/api/reset", nil, write(s.resetAssets))
	route("/api/cloudflare/config", s.result(s.cloudflareConfig), write(s.cloudflareConfig))
	route("/api/cloudflare/sync", nil, write(s.cloudflareSync))
	route("/api/cloudflare/credentials", nil, write(s.cloudflareCredentials))
	syncJSON := write(empty(func(ctx context.Context) (any, error) {
		return s.syncRepository(ctx)
	}))
	route("/api/sync", nil, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") == "application/x-ndjson" {
			s.streamSync(w, r)
			return
		}
		syncJSON(w, r)
	})
	route("/api/init", nil, write(empty(func(ctx context.Context) (any, error) {
		git, err := s.backend(ctx)
		if err != nil {
			return nil, err
		}
		return s.service.Initialize(ctx, git)
	})))
	route("/api/reindex", nil, write(empty(func(ctx context.Context) (any, error) {
		git, err := s.reader(ctx)
		if err != nil {
			return nil, err
		}
		return s.service.Reindex(ctx, git)
	})))
	route("/api/verify", nil, write(empty(func(ctx context.Context) (any, error) {
		git, err := s.reader(ctx)
		if err != nil {
			return nil, err
		}
		return s.service.Verify(ctx, git)
	})))
}

func (s *Server) result(action apiAction) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		result, err := action(w, r)
		path := r.URL.Path
		if err != nil {
			if loggedOperation(path) {
				status, code, message := errorDetail(err)
				if logErr := s.recordOperationFailure(path, status, code, message); logErr != nil {
					w.Header().Set("X-Touko-Log-Error", "1")
				}
			}
			s.respondError(w, err)
			return
		}
		var mirror *app.CloudflareResult
		switch value := result.(type) {
		case app.CommitResult:
			mirror = value.Cloudflare
		case app.SyncResult:
			mirror = value.Cloudflare
		}
		if mirror != nil && (mirror.Status == "failed" || mirror.Status == "pending") {
			if logErr := s.recordOperationFailure(path, 200, "cloudflare_incomplete", mirror.ErrorCode); logErr != nil {
				w.Header().Set("X-Touko-Log-Error", "1")
			}
		}
		if result == nil {
			result = map[string]bool{"ok": true}
		}
		s.json(w, result)
	}
}

func (s *Server) editAsset(w http.ResponseWriter, r *http.Request) (any, error) {
	var input struct {
		Title       *string   `json:"title"`
		Tags        *[]string `json:"tags"`
		Collections *[]string `json:"collections"`
	}
	if err := decodeJSON(w, r, &input); err != nil {
		return nil, err
	}
	return nil, s.service.Edit(r.Context(), r.PathValue("id"), app.EditOptions{Title: input.Title, Tags: input.Tags, Collections: input.Collections})
}

func (s *Server) importAssets(w http.ResponseWriter, r *http.Request) (any, error) {
	var input struct {
		Directory   string   `json:"directory"`
		Namespace   string   `json:"namespace"`
		Tags        []string `json:"tags"`
		Collections []string `json:"collections"`
	}
	if err := decodeJSON(w, r, &input); err != nil {
		return nil, err
	}
	namespace, err := domain.ParseNamespace(input.Namespace)
	if err != nil {
		return nil, err
	}
	git, err := s.reader(r.Context())
	if err != nil {
		return nil, err
	}
	return s.service.ImportLegacy(r.Context(), git, app.ImportOptions{Directory: input.Directory, Namespace: namespace, Tags: input.Tags, Collections: input.Collections})
}

func (s *Server) removeAssets(w http.ResponseWriter, r *http.Request) (any, error) {
	var input struct {
		Selectors []string `json:"selectors"`
	}
	if err := decodeJSON(w, r, &input); err != nil {
		return nil, err
	}
	if len(input.Selectors) == 0 {
		return nil, usage("select at least one asset")
	}
	for _, id := range input.Selectors {
		if _, err := domain.ParseAssetID(id); err != nil {
			return nil, usage("asset selectors must be full lowercase UUIDs")
		}
	}
	return nil, s.service.Remove(r.Context(), input.Selectors)
}

func (s *Server) commitAssets(w http.ResponseWriter, r *http.Request) (any, error) {
	var input struct {
		Message string `json:"message"`
	}
	if err := decodeJSON(w, r, &input); err != nil {
		return nil, err
	}
	if strings.TrimSpace(input.Message) == "" {
		return nil, usage("commit message must not be empty")
	}
	git, err := s.commitReader(r.Context())
	if err != nil {
		return nil, err
	}
	return s.service.Commit(r.Context(), git, input.Message)
}

func (s *Server) resetAssets(w http.ResponseWriter, r *http.Request) (any, error) {
	var input struct {
		Confirm bool `json:"confirm"`
	}
	if err := decodeJSON(w, r, &input); err != nil {
		return nil, err
	}
	if !input.Confirm {
		return nil, usage("reset requires confirm: true")
	}
	// Ordinary offline reset only needs a backend for publication recovery.
	if err := s.service.Reset(r.Context(), &lazyGit{server: s}); err != nil {
		return nil, err
	}
	// A mirror warning cannot turn a successful reset into a failure.
	if st, views, err := s.service.ReadView(r.Context()); err == nil {
		if status := s.service.CloudflareStatus(r.Context(), st, views); status != nil {
			return map[string]any{"ok": true, "cloudflare": status}, nil
		}
	}
	return nil, nil
}

func (s *Server) location(ctx context.Context) (*repository.Location, error) {
	// Location's user-facing missing-selection error is intentionally not a
	// sentinel. Inspect only this known config path, not arbitrary request input.
	if _, err := os.Stat(filepath.Join(s.service.Dir, "config.json")); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	location, err := s.service.Location(ctx)
	if err != nil {
		return nil, err
	}
	return &location, nil
}
func (s *Server) backend(ctx context.Context) (repository.Git, error) {
	location, err := s.location(ctx)
	if err != nil {
		return nil, err
	}
	if location == nil {
		return nil, usage("select a repository first")
	}
	switch location.Backend {
	case "localgit":
		return localgit.Open(ctx, location.Path, location.Branch)
	case "github":
		token, _, err := s.credentials(ctx, false)
		if err != nil {
			return nil, err
		}
		return github.New(*location, token)
	default:
		return nil, fmt.Errorf("unsupported configured backend")
	}
}

// state answers from one read-only database snapshot. It deliberately does not
// take the cross-process operation lock: SQLite runs in WAL mode, so a running
// commit must not make the gallery unreadable. Only writers are serialized.
func (s *Server) state(ctx context.Context) (any, error) {
	location, err := s.location(ctx)
	if err != nil {
		return nil, err
	}
	st, assets, err := s.service.ReadView(ctx)
	if err != nil {
		return nil, err
	}
	s.queueHashes(st, assets)
	changes := make([]domain.Change, 0, len(st.Changes))
	for _, change := range st.Changes {
		changes = append(changes, change)
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].AssetID.String() < changes[j].AssetID.String() })
	var publication any
	if st.Publication != nil {
		publication = map[string]any{"base_head": st.Publication.BaseHead, "candidate_head": st.Publication.CandidateHead, "candidate_tree": st.Publication.CandidateTree}
	}
	available, clonePath := s.CloneStatus(ctx)
	result := map[string]any{"csrf": s.csrf, "location": location, "initialized": st.Manifest != nil, "head": st.Head, "base_head": st.BaseHead, "assets": assets, "changes": changes, "publication": publication, "auth": s.authenticationState(), "local_read": map[string]any{"available": available, "path": clonePath}, "workspace": s.workspaceID, "version": buildinfo.Version, "commit": buildinfo.Commit}
	// Derive the optional mirror status from this exact ReadView; disabled or
	// unconfigured workspaces must not gain a new JSON key.
	if cloudflare := s.service.CloudflareStatus(ctx, st, assets); cloudflare != nil {
		result["cloudflare"] = cloudflare
	}
	return result, nil
}
func (s *Server) selectRepository(w http.ResponseWriter, r *http.Request) (any, error) {
	var input struct {
		Backend    string `json:"backend"`
		Path       string `json:"path"`
		Branch     string `json:"branch"`
		Create     bool   `json:"create"`
		Repository string `json:"repository"`
	}
	if err := decodeJSON(w, r, &input); err != nil {
		return nil, err
	}
	ctx := r.Context()
	var location repository.Location
	var git repository.Git
	var err error
	switch input.Backend {
	case "localgit":
		if input.Repository != "" || !filepath.IsAbs(input.Path) {
			return nil, usage("local repository requires an absolute path and no GitHub repository")
		}
		if input.Branch == "" {
			input.Branch = "main"
		}
		location = repository.Location{Backend: "localgit", Path: filepath.Clean(input.Path), Branch: input.Branch}
		if err = location.Validate(); err != nil {
			return nil, usage("%v", err)
		}
		if input.Create {
			git, err = localgit.Init(ctx, location.Path, location.Branch)
		} else {
			git, err = localgit.Open(ctx, location.Path, location.Branch)
		}
	case "github":
		if input.Path != "" || input.Create {
			return nil, usage("GitHub selection does not create a repository or accept a local path")
		}
		parts := strings.Split(input.Repository, "/")
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			return nil, usage("repository must be OWNER/REPO")
		}
		token, _, credentialErr := s.credentials(ctx, false)
		if credentialErr != nil {
			return nil, credentialErr
		}
		client, clientErr := github.New(repository.Location{Backend: "github", Owner: parts[0], Name: parts[1], Branch: "main"}, token)
		if clientErr != nil {
			return nil, usage("%v", clientErr)
		}
		location, err = client.Discover(ctx, parts[0], parts[1], input.Branch)
	default:
		return nil, usage("backend must be localgit or github")
	}
	if err != nil {
		return nil, err
	}
	target, err := s.spaces.selectLocation(ctx, location)
	if err != nil {
		return nil, err
	}
	if input.Create {
		if _, err = target.service.Initialize(ctx, git); err != nil {
			return nil, err
		}
	}
	if err := s.spaces.remember(target.workspaceID); err != nil {
		return nil, err
	}
	if location.Backend == "github" {
		target.tryRestoreCloudflareFromGist(ctx)
	}
	return map[string]any{"url": workspaceURL(target.workspaceID), "location": location}, nil
}
func (s *Server) assetURL(r *http.Request, selector string) (any, error) {
	provider := r.URL.Query().Get("provider")
	if provider == "cloudflare" {
		url, err := s.service.CloudflareURL(r.Context(), selector)
		if err != nil {
			return nil, err
		}
		return map[string]any{"url": url, "committed": true}, nil
	}
	if provider != "github" && provider != "jsdelivr" {
		return nil, usage("provider must be github, jsdelivr or cloudflare")
	}
	location, err := s.location(r.Context())
	if err != nil {
		return nil, err
	}
	if location == nil {
		return nil, usage("select a repository first")
	}
	view, err := s.service.Show(r.Context(), selector)
	if err != nil {
		return nil, err
	}
	url, err := delivery.BuildURL(*location, repository.ObjectPath(view.Asset), delivery.Provider(provider))
	if err != nil {
		return nil, err
	}
	return map[string]any{"url": url, "committed": view.State != "added"}, nil
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}

// upload stages one repository's images through the same parser and prepared
// metadata path the library uses. A single repository keeps its documented
// contract: no publication waterline is applied here, only the 100 MB per-image
// and 500 MB batch limits.
func (s *Server) upload(w http.ResponseWriter, r *http.Request) (any, error) {
	batch, err := s.parseUploadBatch(w, r, maxImageBytes)
	if err != nil {
		return nil, err
	}
	defer batch.discard()
	options, err := batch.options()
	if err != nil {
		return nil, err
	}
	inputs := make([]app.PreparedInput, 0, len(batch.files))
	for _, file := range batch.files {
		item, err := app.PrepareInput(file.result, file.name, options)
		if err != nil {
			for _, done := range inputs {
				os.Remove(done.Payload.TempPath)
			}
			return nil, err
		}
		inputs = append(inputs, item)
	}
	assets, err := s.service.StagePrepared(r.Context(), inputs)
	if err != nil {
		return nil, err
	}
	return map[string]any{"assets": assets}, nil
}

// lazyGit opens the backend only when recovery actually needs it. Every method
// resolves the backend, so ordinary reset remains offline without relying on a
// particular call order in the publication coordinator.
type lazyGit struct {
	server *Server
	mu     sync.Mutex
	git    repository.Git
}

func (g *lazyGit) resolve(ctx context.Context) (repository.Git, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.git != nil {
		return g.git, nil
	}
	git, err := g.server.backend(ctx)
	if err == nil {
		g.git = git
	}
	return git, err
}
func (g *lazyGit) Head(ctx context.Context) (domain.RepositoryHead, error) {
	r, e := g.resolve(ctx)
	if e != nil {
		return "", e
	}
	return r.Head(ctx)
}
func (g *lazyGit) Commit(ctx context.Context, h domain.RepositoryHead) (repository.GitCommit, error) {
	r, e := g.resolve(ctx)
	if e != nil {
		return repository.GitCommit{}, e
	}
	return r.Commit(ctx, h)
}
func (g *lazyGit) Tree(ctx context.Context, id repository.TreeID) ([]repository.GitEntry, error) {
	r, e := g.resolve(ctx)
	if e != nil {
		return nil, e
	}
	return r.Tree(ctx, id)
}
func (g *lazyGit) OpenBlob(ctx context.Context, id repository.BlobID) (io.ReadCloser, error) {
	r, e := g.resolve(ctx)
	if e != nil {
		return nil, e
	}
	return r.OpenBlob(ctx, id)
}
func (g *lazyGit) IsAncestor(ctx context.Context, a, b domain.RepositoryHead) (bool, error) {
	r, e := g.resolve(ctx)
	if e != nil {
		return false, e
	}
	return r.IsAncestor(ctx, a, b)
}
func (g *lazyGit) CreateBlob(ctx context.Context, source io.Reader, size int64) (repository.BlobID, error) {
	r, e := g.resolve(ctx)
	if e != nil {
		return "", e
	}
	return r.CreateBlob(ctx, source, size)
}
func (g *lazyGit) CreateTree(ctx context.Context, base repository.TreeID, changes []repository.TreeChange) (repository.TreeID, error) {
	r, e := g.resolve(ctx)
	if e != nil {
		return "", e
	}
	return r.CreateTree(ctx, base, changes)
}
func (g *lazyGit) CreateCommit(ctx context.Context, tree repository.TreeID, parent domain.RepositoryHead, message string) (domain.RepositoryHead, error) {
	r, e := g.resolve(ctx)
	if e != nil {
		return "", e
	}
	return r.CreateCommit(ctx, tree, parent, message)
}
func (g *lazyGit) UpdateRef(ctx context.Context, a, b domain.RepositoryHead) error {
	r, e := g.resolve(ctx)
	if e != nil {
		return e
	}
	return r.UpdateRef(ctx, a, b)
}
