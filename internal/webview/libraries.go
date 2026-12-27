package webview

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// A library is a named, ordered list of workspaces presented as one gallery.
// It stores no pictures: every asset still lives in, and is published from, the
// repository workspace that owns it. The configuration therefore holds only
// workspace IDs, which keeps a library reconstructible from the per-repository
// metadata rather than from this file.
const viewsFile = "views.json"
const viewsVersion = 1

// libraryRequest marks a request that a library handler already authorized.
type libraryRequest struct{ library string }

type libraryView struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	Workspaces []string `json:"workspaces"`
}

type activeView struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

type viewConfig struct {
	Version   int           `json:"version"`
	Active    activeView    `json:"active"`
	Libraries []libraryView `json:"libraries"`
}

func libraryURL(id string) string { return "/l/" + id + "/" }

func validLibraryID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for _, ch := range id {
		if !strings.ContainsRune("0123456789abcdef", ch) {
			return false
		}
	}
	return true
}

func (m *workspaceSet) viewsPath() string { return filepath.Join(m.root.service.Dir, viewsFile) }

// loadViews reads the library configuration, migrating the single
// active-workspace marker on first use. A corrupt file is reported, never
// silently replaced: a user's gallery list is not reconstructible from anywhere
// else on this device.
func (m *workspaceSet) loadViews() (viewConfig, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.loadViewsLocked()
}

func (m *workspaceSet) loadViewsLocked() (viewConfig, error) {
	data, err := os.ReadFile(m.viewsPath())
	if errors.Is(err, os.ErrNotExist) {
		return m.migrateActiveLocked()
	}
	if err != nil {
		return viewConfig{}, err
	}
	var config viewConfig
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&config); err != nil {
		return viewConfig{}, fmt.Errorf("views.json: %w", err)
	}
	if config.Version != viewsVersion {
		return viewConfig{}, fmt.Errorf("views.json: unsupported version %d", config.Version)
	}
	seen := make(map[string]bool, len(config.Libraries))
	for _, library := range config.Libraries {
		if !validLibraryID(library.ID) || strings.TrimSpace(library.Name) == "" {
			return viewConfig{}, fmt.Errorf("views.json: invalid library entry")
		}
		if seen[library.ID] {
			return viewConfig{}, fmt.Errorf("views.json: duplicate library %s", library.ID)
		}
		seen[library.ID] = true
		members := make(map[string]bool, len(library.Workspaces))
		for _, id := range library.Workspaces {
			if !validWorkspaceID(id) || members[id] {
				return viewConfig{}, fmt.Errorf("views.json: invalid member in library %s", library.ID)
			}
			members[id] = true
		}
	}
	switch config.Active.Kind {
	case "", "workspace":
		if config.Active.ID != "" && !validWorkspaceID(config.Active.ID) {
			return viewConfig{}, fmt.Errorf("views.json: invalid active workspace")
		}
	case "library":
		if !seen[config.Active.ID] {
			return viewConfig{}, fmt.Errorf("views.json: active library %s is missing", config.Active.ID)
		}
	default:
		return viewConfig{}, fmt.Errorf("views.json: unknown active view %q", config.Active.Kind)
	}
	if config.Libraries == nil {
		config.Libraries = []libraryView{}
	}
	return config, nil
}

// migrateActiveLocked converts the pre-library marker once. The old file is
// removed only after the new configuration is durable.
func (m *workspaceSet) migrateActiveLocked() (viewConfig, error) {
	config := viewConfig{Version: viewsVersion, Libraries: []libraryView{}}
	data, err := os.ReadFile(filepath.Join(m.root.service.Dir, "active-workspace"))
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return viewConfig{}, err
	default:
		id := strings.TrimSpace(string(data))
		if !validWorkspaceID(id) {
			return viewConfig{}, fmt.Errorf("invalid active workspace")
		}
		if _, err := os.Stat(filepath.Join(m.directory(id), "config.json")); err != nil {
			return viewConfig{}, fmt.Errorf("active workspace configuration: %w", err)
		}
		config.Active = activeView{Kind: "workspace", ID: id}
		if err := writeViews(m.viewsPath(), config); err != nil {
			return viewConfig{}, err
		}
		if err := os.Remove(filepath.Join(m.root.service.Dir, "active-workspace")); err != nil && !errors.Is(err, os.ErrNotExist) {
			return viewConfig{}, err
		}
		return config, nil
	}
	return config, nil
}

// saveViews writes the configuration atomically: a temporary file in the same
// directory is synced before it replaces the old configuration.
func (m *workspaceSet) saveViews(config viewConfig) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return writeViews(m.viewsPath(), config)
}

func writeViews(path string, config viewConfig) error {
	if config.Libraries == nil {
		config.Libraries = []libraryView{}
	}
	data, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	file, err := os.CreateTemp(dir, "views-")
	if err != nil {
		return err
	}
	name := file.Name()
	defer os.Remove(name)
	if _, err := file.Write(append(data, '\n')); err != nil {
		file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Chmod(name, 0600); err != nil {
		return err
	}
	return os.Rename(name, path)
}

// libraryByID returns one configured library. The caller supplies the already
// validated ID so unknown names never reach the filesystem.
func (m *workspaceSet) libraryByID(id string) (libraryView, error) {
	config, err := m.loadViews()
	if err != nil {
		return libraryView{}, err
	}
	for _, library := range config.Libraries {
		if library.ID == id {
			return library, nil
		}
	}
	return libraryView{}, os.ErrNotExist
}

// libraryCSRF returns this process's token for one library. It is generated on
// first use and never persisted, so a restart invalidates stale pages exactly
// like the per-workspace roots.
func (m *workspaceSet) libraryCSRF(id string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.libraryTokens == nil {
		m.libraryTokens = make(map[string]string)
	}
	if token, ok := m.libraryTokens[id]; ok {
		return token, nil
	}
	token, err := randomToken()
	if err != nil {
		return "", err
	}
	m.libraryTokens[id] = token
	return token, nil
}

func (m *workspaceSet) activeURL(ctx context.Context) (string, error) {
	config, err := m.loadViews()
	if err != nil {
		return "", err
	}
	switch config.Active.Kind {
	case "library":
		if config.Active.ID == "" {
			return "", nil
		}
		return libraryURL(config.Active.ID), nil
	case "workspace":
		id := config.Active.ID
		if id == "" {
			return "", nil
		}
		if !validWorkspaceID(id) {
			return "", fmt.Errorf("invalid active workspace")
		}
		if _, err := os.Stat(filepath.Join(m.directory(id), "config.json")); err != nil {
			return "", fmt.Errorf("active workspace configuration: %w", err)
		}
		return workspaceURL(id), nil
	default:
		return "", nil
	}
}

func (m *workspaceSet) remember(id string) error {
	config, err := m.loadViews()
	if err != nil {
		return err
	}
	config.Active = activeView{Kind: "workspace", ID: id}
	return m.saveViews(config)
}

func (m *workspaceSet) rememberLibrary(id string) error {
	config, err := m.loadViews()
	if err != nil {
		return err
	}
	config.Active = activeView{Kind: "library", ID: id}
	return m.saveViews(config)
}

func randomToken() (string, error) {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(nonce[:]), nil
}
