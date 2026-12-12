package webview

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/Eurekaimer/TOUKO/internal/domain"
	"github.com/Eurekaimer/TOUKO/internal/localgit"
	"github.com/Eurekaimer/TOUKO/internal/repository"
)

func TestGitHubCommitObjectDestination(t *testing.T) {
	ctx := t.Context()
	remote := filepath.Join(t.TempDir(), "remote.git")
	api, err := localgit.Init(ctx, remote, "main")
	if err != nil {
		t.Fatal(err)
	}
	tree, err := api.CreateTree(ctx, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	base, err := api.CreateCommit(ctx, tree, "", "base")
	if err != nil {
		t.Fatal(err)
	}
	if err := api.UpdateRef(ctx, "", base); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "clone")
	local, err := localgit.WorkingCopy(ctx, remote, dir, "main", "")
	if err != nil {
		t.Fatal(err)
	}
	missing, err := api.CreateCommit(ctx, tree, base, "not in checkout")
	if err != nil {
		t.Fatal(err)
	}
	location := repository.Location{Backend: "github", Owner: "example", Name: "gallery", Branch: "main"}
	for _, tc := range []struct {
		name       string
		clone      *localgit.Repository
		head       domain.RepositoryHead
		recovering bool
		wantLocal  bool
	}{
		{"ready", local, base, false, true},
		{"recovery", local, base, true, false},
		{"empty", local, "", false, false},
		{"absent", nil, base, false, false},
		{"stale", local, missing, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := githubCommitGit(ctx, api, tc.clone, location, dir, "", tc.head, tc.recovering)
			id, err := g.CreateBlob(ctx, strings.NewReader(tc.name), int64(len(tc.name)))
			if err != nil {
				t.Fatal(err)
			}
			if local.HasObject(ctx, string(id)) != tc.wantLocal || api.HasObject(ctx, string(id)) == tc.wantLocal {
				t.Fatalf("wrong object destination; want local = %t", tc.wantLocal)
			}
		})
	}
}
