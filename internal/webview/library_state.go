package webview

import (
	"context"
	"sort"

	"github.com/Eurekaimer/TOUKO/internal/app"
	"github.com/Eurekaimer/TOUKO/internal/buildinfo"
	"github.com/Eurekaimer/TOUKO/internal/domain"
	"github.com/Eurekaimer/TOUKO/internal/repository"
)

// libraryAsset tags an asset with the workspace that owns it. Asset IDs are only
// unique inside one repository, so the owner is part of every identity here.
type libraryAsset struct {
	app.AssetView
	Workspace string `json:"workspace"`
}

type libraryMemberState struct {
	ID          string                `json:"id"`
	URL         string                `json:"url"`
	CSRF        string                `json:"csrf"`
	Location    *repository.Location  `json:"location"`
	Initialized bool                  `json:"initialized"`
	Head        string                `json:"head"`
	BaseHead    string                `json:"base_head"`
	Assets      []app.AssetView       `json:"assets"`
	Changes     []domain.Change       `json:"changes"`
	Publication any                   `json:"publication"`
	LocalRead   any                   `json:"local_read"`
	Capacity    *app.Capacity         `json:"capacity"`
	Cloudflare  *app.CloudflareStatus `json:"cloudflare,omitempty"`
	Error       string                `json:"error,omitempty"`
}

// memberState reads one member without inventing a shared head or location. An
// unreadable member keeps its real error next to the others instead of looking
// like an empty repository.
func (m *workspaceSet) memberState(ctx context.Context, id string) (libraryMemberState, error) {
	member := libraryMemberState{ID: id, URL: workspaceURL(id)}
	server, err := m.open(ctx, id, false)
	if err != nil {
		member.Error = err.Error()
		return member, nil
	}
	member.CSRF = server.csrf
	raw, err := server.state(ctx)
	if err != nil {
		member.Error = err.Error()
		return member, nil
	}
	state, ok := raw.(map[string]any)
	if !ok {
		member.Error = "member state has an unexpected shape"
		return member, nil
	}
	if location, ok := state["location"].(*repository.Location); ok {
		member.Location = location
	}
	if initialized, ok := state["initialized"].(bool); ok {
		member.Initialized = initialized
	}
	// Heads are domain.RepositoryHead values, a named string type, so a plain
	// string assertion would silently report an empty HEAD.
	member.Head = headString(state["head"])
	member.BaseHead = headString(state["base_head"])
	member.Assets, _ = state["assets"].([]app.AssetView)
	member.Changes, _ = state["changes"].([]domain.Change)
	member.Publication = state["publication"]
	member.LocalRead = state["local_read"]
	member.Cloudflare, _ = state["cloudflare"].(*app.CloudflareStatus)
	return member, nil
}

func (m *workspaceSet) libraryState(ctx context.Context, id string) (any, error) {
	library, err := m.libraryByID(id)
	if err != nil {
		return nil, err
	}
	csrf, err := m.libraryCSRF(id)
	if err != nil {
		return nil, err
	}
	members := make([]libraryMemberState, 0, len(library.Workspaces))
	assets := make([]libraryAsset, 0)
	changes := make([]map[string]any, 0)
	for _, memberID := range library.Workspaces {
		member, err := m.memberState(ctx, memberID)
		if err != nil {
			return nil, err
		}
		members = append(members, member)
		for _, view := range member.Assets {
			assets = append(assets, libraryAsset{AssetView: view, Workspace: memberID})
		}
		for _, change := range member.Changes {
			changes = append(changes, map[string]any{"workspace": memberID, "change": change})
		}
	}
	sort.SliceStable(assets, func(i, j int) bool {
		a, b := assets[i].Asset.CreatedAt, assets[j].Asset.CreatedAt
		if a.Equal(b) {
			if assets[i].Workspace == assets[j].Workspace {
				return assets[i].Asset.ID.String() < assets[j].Asset.ID.String()
			}
			return assets[i].Workspace < assets[j].Workspace
		}
		return a.Before(b)
	})
	return map[string]any{
		"kind": "library", "library": library, "csrf": csrf,
		"members": members, "assets": assets, "changes": changes,
		"url": libraryURL(id), "version": buildinfo.Version, "commit": buildinfo.Commit,
	}, nil
}

func headString(value any) string {
	if head, ok := value.(domain.RepositoryHead); ok {
		return string(head)
	}
	text, _ := value.(string)
	return text
}

func assetViews(state map[string]any) []app.AssetView {
	views, _ := state["assets"].([]app.AssetView)
	return views
}
