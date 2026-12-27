package webview

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"os"
	"strings"

	"github.com/Eurekaimer/TOUKO/internal/github"
	"github.com/Eurekaimer/TOUKO/internal/repository"
)

// serveLibrary dispatches /l/<id>/... The library performs its own exact Origin
// and library-CSRF check before any write: a valid member or root token must
// never authorize a library mutation, and vice versa.
func (m *workspaceSet) serveLibrary(w http.ResponseWriter, r *http.Request) {
	parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/l/"), "/", 2)
	id := parts[0]
	if !validLibraryID(id) {
		m.root.fail(w, 404, "usage", "unknown library")
		return
	}
	if _, err := m.libraryByID(id); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			m.root.fail(w, 404, "usage", "unknown library")
		} else {
			m.root.respondError(w, err)
		}
		return
	}
	if len(parts) != 2 {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			m.root.fail(w, 404, "usage", "library URL requires a trailing slash")
			return
		}
		http.Redirect(w, r, libraryURL(id), http.StatusPermanentRedirect)
		return
	}
	if r.Method != "GET" && r.Method != "HEAD" {
		csrf, err := m.libraryCSRF(id)
		if err != nil {
			m.root.respondError(w, err)
			return
		}
		if r.Header.Get("Origin") != m.root.origin || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Touko-CSRF")), []byte(csrf)) != 1 {
			m.root.fail(w, http.StatusForbidden, "unauthorized", "exact Origin and this library's X-Touko-CSRF are required")
			return
		}
	}
	rest := parts[1]
	if strings.HasPrefix(rest, "api/") || rest == "api" {
		m.libraryAPI(w, r, id, rest)
		return
	}
	if r.Method != "GET" && r.Method != "HEAD" {
		w.Header().Set("Allow", "GET, HEAD")
		m.root.fail(w, 405, "usage", "method not allowed")
		return
	}
	rewritten := r.Clone(context.WithValue(r.Context(), libraryRequest{}, id))
	rewritten.URL.Path, rewritten.URL.RawPath = "/"+rest, ""
	serveStatic(w, rewritten)
}

func (m *workspaceSet) libraryAPI(w http.ResponseWriter, r *http.Request, id, rest string) {
	switch rest {
	case "api/publish/status", "api/publish/retry":
		want := "GET"
		if rest == "api/publish/retry" {
			want = "POST"
		}
		if r.Method != want {
			w.Header().Set("Allow", want)
			m.root.fail(w, 405, "usage", "method not allowed")
			return
		}
		if want == "POST" {
			if err := decodeJSON(w, r, &struct{}{}); err != nil {
				m.root.respondError(w, err)
				return
			}
		}
		library, err := m.libraryByID(id)
		if err != nil {
			m.root.respondError(w, err)
			return
		}
		members := make([]BackgroundPublishStatus, 0, len(library.Workspaces))
		for _, workspaceID := range library.Workspaces {
			server, err := m.open(r.Context(), workspaceID, false)
			if err != nil {
				m.root.respondError(w, err)
				return
			}
			if want == "POST" && server.publish.snapshot(workspaceID).State == "failed" {
				if err := server.startPublish("", true); err != nil {
					m.root.respondError(w, err)
					return
				}
			}
			members = append(members, server.publish.snapshot(workspaceID))
		}
		m.root.json(w, map[string]any{"members": members})
	case "api/state":
		if r.Method != "GET" && r.Method != "HEAD" {
			w.Header().Set("Allow", "GET")
			m.root.fail(w, 405, "usage", "method not allowed")
			return
		}
		result, err := m.libraryState(r.Context(), id)
		if err != nil {
			m.root.respondError(w, err)
			return
		}
		m.root.json(w, result)
	case "api/detail":
		if r.Method != "GET" && r.Method != "HEAD" {
			w.Header().Set("Allow", "GET")
			m.root.fail(w, 405, "usage", "method not allowed")
			return
		}
		result, err := m.libraryDetail(r.Context(), id)
		if err != nil {
			m.root.respondError(w, err)
			return
		}
		m.root.json(w, result)
	case "api/select":
		if r.Method != "POST" {
			w.Header().Set("Allow", "POST")
			m.root.fail(w, 405, "usage", "method not allowed")
			return
		}
		result, err := m.selectLibrary(w, r, id)
		if err != nil {
			m.root.respondError(w, err)
			return
		}
		m.root.json(w, result)
	case "api/members":
		if r.Method != "POST" {
			w.Header().Set("Allow", "POST")
			m.root.fail(w, 405, "usage", "method not allowed")
			return
		}
		result, err := m.addMembers(w, r, id)
		if err != nil {
			m.root.respondError(w, err)
			return
		}
		m.root.json(w, result)
	case "api/upload":
		if r.Method != "POST" {
			w.Header().Set("Allow", "POST")
			m.root.fail(w, 405, "usage", "method not allowed")
			return
		}
		m.libraryUpload(w, r, id)
	case "api/webp/estimate":
		if r.Method != "POST" {
			w.Header().Set("Allow", "POST")
			m.root.fail(w, 405, "usage", "method not allowed")
			return
		}
		m.root.result(m.root.estimateWebP)(w, r)
	default:
		m.root.fail(w, 404, "usage", "unknown library endpoint")
	}
}

// handleLibraries serves the list and creation endpoints under the current view
// prefix, so a connection dialog works from both /w/ and /l/.
func (m *workspaceSet) handleLibraries(w http.ResponseWriter, r *http.Request, workspaceID string) (any, error) {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		config, err := m.loadViews()
		if err != nil {
			return nil, err
		}
		active := map[string]any{"kind": config.Active.Kind, "id": config.Active.ID}
		type librarySummary struct {
			libraryView
			MemberCount int `json:"member_count"`
		}
		summaries := make([]librarySummary, 0, len(config.Libraries))
		for _, library := range config.Libraries {
			summaries = append(summaries, librarySummary{libraryView: library, MemberCount: len(library.Workspaces)})
		}
		return map[string]any{"current": workspaceID, "active": active, "libraries": summaries}, nil
	case http.MethodPost:
		return m.createLibrary(w, r)
	default:
		w.Header().Set("Allow", "GET, POST")
		return nil, usage("method not allowed")
	}
}

type repositoryChoice struct {
	Repository string `json:"repository"`
	Branch     string `json:"branch"`
}

type libraryRequestInput struct {
	Name         string             `json:"name"`
	Repositories []repositoryChoice `json:"repositories"`
}

// resolveRepositories validates every requested repository and branch before
// any configuration is written. The default branch is taken from GitHub, not
// guessed from the repository name.
func (m *workspaceSet) resolveRepositories(ctx context.Context, choices []repositoryChoice) ([]*Server, error) {
	if len(choices) == 0 {
		return nil, usage("select at least one repository")
	}
	resolved := make([]*Server, 0, len(choices))
	for _, choice := range choices {
		parts := strings.Split(choice.Repository, "/")
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			return nil, usage("repository must be OWNER/REPO")
		}
		token, _, err := m.root.credentials(ctx, false)
		if err != nil {
			return nil, err
		}
		client, err := githubClient(parts[0], parts[1], token)
		if err != nil {
			return nil, err
		}
		location, err := client.Discover(ctx, parts[0], parts[1], choice.Branch)
		if err != nil {
			return nil, err
		}
		server, err := m.selectLocation(ctx, location)
		if err != nil {
			return nil, err
		}
		resolved = append(resolved, server)
	}
	return resolved, nil
}

func (m *workspaceSet) createLibrary(w http.ResponseWriter, r *http.Request) (any, error) {
	var input libraryRequestInput
	if err := decodeJSON(w, r, &input); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(input.Name)
	if name == "" {
		return nil, usage("library name must not be empty")
	}
	if len([]rune(name)) > 80 {
		return nil, usage("library name is too long")
	}
	ctx := r.Context()
	servers, err := m.resolveRepositories(ctx, input.Repositories)
	if err != nil {
		return nil, err
	}
	id, err := randomToken()
	if err != nil {
		return nil, err
	}
	library := libraryView{ID: id, Name: name}
	seen := make(map[string]bool, len(servers))
	for _, server := range servers {
		if seen[server.workspaceID] {
			continue
		}
		seen[server.workspaceID] = true
		library.Workspaces = append(library.Workspaces, server.workspaceID)
	}
	config, err := m.loadViews()
	if err != nil {
		return nil, err
	}
	config.Libraries = append(config.Libraries, library)
	config.Active = activeView{Kind: "library", ID: id}
	if err := m.saveViews(config); err != nil {
		return nil, err
	}
	members := make([]map[string]any, 0, len(library.Workspaces))
	for _, server := range servers {
		members = append(members, map[string]any{"id": server.workspaceID, "url": workspaceURL(server.workspaceID)})
	}
	return map[string]any{"library": library, "url": libraryURL(id), "members": members}, nil
}

// libraryDetail reports one library's members with their real location, so the
// dialog can show what is connected and let the user pick which one to open.
func (m *workspaceSet) libraryDetail(ctx context.Context, id string) (any, error) {
	library, err := m.libraryByID(id)
	if err != nil {
		return nil, err
	}
	members := make([]map[string]any, 0, len(library.Workspaces))
	for _, memberID := range library.Workspaces {
		entry := map[string]any{"id": memberID, "url": workspaceURL(memberID)}
		server, err := m.open(ctx, memberID, false)
		if err != nil {
			entry["error"] = err.Error()
			members = append(members, entry)
			continue
		}
		if location, locErr := server.service.Location(ctx); locErr == nil {
			entry["location"] = location
		} else {
			entry["error"] = locErr.Error()
		}
		members = append(members, entry)
	}
	return map[string]any{"library": library, "members": members, "url": libraryURL(id)}, nil
}

// selectLibrary makes one of the configured libraries the active view.
func (m *workspaceSet) selectLibrary(w http.ResponseWriter, r *http.Request, id string) (any, error) {
	var input struct {
		Workspace string `json:"workspace"`
	}
	if err := decodeJSON(w, r, &input); err != nil {
		return nil, err
	}
	library, err := m.libraryByID(id)
	if err != nil {
		return nil, err
	}
	if input.Workspace != "" {
		present := false
		for _, member := range library.Workspaces {
			if member == input.Workspace {
				present = true
				break
			}
		}
		if !present {
			return nil, usage("workspace is not a member of this library")
		}
	}
	config, err := m.loadViews()
	if err != nil {
		return nil, err
	}
	config.Active = activeView{Kind: "library", ID: id}
	if err := m.saveViews(config); err != nil {
		return nil, err
	}
	return map[string]any{"url": libraryURL(id), "library": library}, nil
}

// addMembers appends repositories to an existing library. Already-connected
// workspaces are kept in place, never duplicated, and no repository is created
// or initialized implicitly.
func (m *workspaceSet) addMembers(w http.ResponseWriter, r *http.Request, libraryID string) (any, error) {
	var input struct {
		Repositories []repositoryChoice `json:"repositories"`
	}
	if err := decodeJSON(w, r, &input); err != nil {
		return nil, err
	}
	library, err := m.libraryByID(libraryID)
	if err != nil {
		return nil, err
	}
	servers, err := m.resolveRepositories(r.Context(), input.Repositories)
	if err != nil {
		return nil, err
	}
	present := make(map[string]bool, len(library.Workspaces))
	for _, id := range library.Workspaces {
		present[id] = true
	}
	added := make([]string, 0, len(servers))
	for _, server := range servers {
		if present[server.workspaceID] {
			continue
		}
		present[server.workspaceID] = true
		library.Workspaces = append(library.Workspaces, server.workspaceID)
		added = append(added, server.workspaceID)
	}
	config, err := m.loadViews()
	if err != nil {
		return nil, err
	}
	replaced := false
	for i, existing := range config.Libraries {
		if existing.ID == libraryID {
			config.Libraries[i] = library
			replaced = true
			break
		}
	}
	if !replaced {
		return nil, os.ErrNotExist
	}
	if err := m.saveViews(config); err != nil {
		return nil, err
	}
	return map[string]any{"library": library, "added": added}, nil
}

func githubClient(owner, name, token string) (*github.Repository, error) {
	return github.New(repository.Location{Backend: "github", Owner: owner, Name: name, Branch: "main"}, token)
}
