package localgit

import (
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Eurekaimer/TOUKO/internal/domain"
	"github.com/Eurekaimer/TOUKO/internal/repository"
)

func pushFixture(t *testing.T) (origin, local *Repository, base domain.RepositoryHead) {
	t.Helper()
	ctx := t.Context()
	origin, err := Init(ctx, filepath.Join(t.TempDir(), "origin.git"), "main")
	if err != nil {
		t.Fatal(err)
	}
	base, err = origin.CreateCommit(ctx, writeTree(t, origin, "original"), "", "base")
	if err != nil {
		t.Fatal(err)
	}
	if err := origin.UpdateRef(ctx, "", base); err != nil {
		t.Fatal(err)
	}
	remote := (&url.URL{Scheme: "file", Path: origin.path}).String()
	local, err = WorkingCopy(ctx, remote, filepath.Join(t.TempDir(), "clone"), "main", "")
	if err != nil {
		t.Fatal(err)
	}
	return origin, local, base
}

func TestPushGitPublishesLocalObjects(t *testing.T) {
	origin, local, base := pushFixture(t)
	// A nil API writer makes any accidental REST write fail the test.
	api := struct {
		repository.Reader
		repository.Writer
	}{Reader: origin}
	g := NewPushGit(api, local, local.path, origin.path, "main", "test-token")
	attempts := 0
	ctx := WithProgress(t.Context(), func(p Progress) {
		if p.Phase == "network-attempt" {
			attempts++
		}
	})
	parent, err := g.Commit(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	contents := []string{"image\x00data", "metadata", "image\x00data"}
	changes := make([]repository.TreeChange, len(contents))
	var wg sync.WaitGroup
	for i, text := range contents {
		wg.Go(func() {
			id, err := g.CreateBlob(ctx, strings.NewReader(text), int64(len(text)))
			if err != nil {
				t.Error(err)
				return
			}
			changes[i] = repository.TreeChange{Path: []string{"img/a", "meta", "img/b"}[i], Blob: &id}
		})
	}
	wg.Wait()
	if t.Failed() {
		return
	}
	tree, err := g.CreateTree(ctx, parent.Tree, changes)
	if err != nil {
		t.Fatal(err)
	}
	next, err := g.CreateCommit(ctx, tree, base, "publish")
	if err != nil {
		t.Fatal(err)
	}
	if origin.HasObject(ctx, string(next)) || readBlob(t, g, *changes[0].Blob) != contents[0] {
		t.Fatal("candidate objects should only exist locally before publication")
	}
	if err := g.UpdateRef(ctx, base, next); err != nil {
		t.Fatal(err)
	}
	if attempts != 1 {
		t.Fatalf("push attempts = %d", attempts)
	}
	for _, r := range []*Repository{origin, local} {
		if head, err := r.Head(ctx); err != nil || head != next {
			t.Fatalf("%s head = %s, %v", r.path, head, err)
		}
	}
	if got := gitCommand(t, local.path, nil, "rev-parse", "refs/remotes/origin/main"); got != string(next) {
		t.Fatalf("tracking ref = %s", got)
	}
	for i, change := range changes {
		data, err := os.ReadFile(filepath.Join(local.path, change.Path))
		if err != nil || string(data) != contents[i] || readBlob(t, origin, *change.Blob) != contents[i] {
			t.Fatalf("%s: %q, %v", change.Path, data, err)
		}
	}
}

func TestPushGitRejectsStaleAndDivergentUpdates(t *testing.T) {
	ctx := t.Context()
	origin, local, base := pushFixture(t)
	g := NewPushGit(origin, local, local.path, origin.path, "main", "")
	ahead, err := origin.CreateCommit(ctx, writeTree(t, origin, "external"), base, "ahead")
	if err != nil {
		t.Fatal(err)
	}
	if err := origin.UpdateRef(ctx, base, ahead); err != nil {
		t.Fatal(err)
	}
	if head, err := g.Head(ctx); err != nil || head != ahead {
		t.Fatalf("authoritative head = %s, %v", head, err)
	}
	if ok, err := g.IsAncestor(ctx, base, ahead); err != nil || !ok {
		t.Fatalf("authoritative ancestry = %t, %v", ok, err)
	}
	if _, err := g.Commit(ctx, ahead); err != nil {
		t.Fatal(err)
	}
	next, err := g.CreateCommit(ctx, writeTree(t, local, "local"), base, "sibling")
	if err != nil {
		t.Fatal(err)
	}
	if err := g.UpdateRef(ctx, base, next); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("stale base: %v", err)
	}
	// Even a matching lease must not authorize a non-fast-forward update.
	if err := g.UpdateRef(ctx, ahead, next); err == nil || !strings.Contains(err.Error(), "git push") {
		t.Fatalf("divergent update: %v", err)
	}
	if head, err := origin.Head(ctx); err != nil || head != ahead {
		t.Fatalf("remote changed: %s, %v", head, err)
	}
	if head, err := local.Head(ctx); err != nil || head != base {
		t.Fatalf("checkout changed: %s, %v", head, err)
	}
}

func TestPushCommitRejectsRewoundRemote(t *testing.T) {
	ctx := t.Context()
	origin, err := Init(ctx, filepath.Join(t.TempDir(), "origin.git"), "main")
	if err != nil {
		t.Fatal(err)
	}
	root, err := origin.CreateCommit(ctx, writeTree(t, origin, "root"), "", "root")
	if err != nil {
		t.Fatal(err)
	}
	if err := origin.UpdateRef(ctx, "", root); err != nil {
		t.Fatal(err)
	}
	remote := (&url.URL{Scheme: "file", Path: origin.path}).String()
	local, err := WorkingCopy(ctx, remote, filepath.Join(t.TempDir(), "clone"), "main", "")
	if err != nil {
		t.Fatal(err)
	}
	base, err := local.CreateCommit(ctx, writeTree(t, local, "base"), root, "base")
	if err != nil {
		t.Fatal(err)
	}
	if err := PushCommit(ctx, local.path, origin.path, "main", root, base, ""); err != nil {
		t.Fatal(err)
	}
	// Rewind the remote to an ancestor of the expected base. A fast-forward push
	// would happily overwrite this branch unless the exact old head is checked.
	if err := origin.UpdateRef(ctx, base, root); err != nil {
		t.Fatal(err)
	}
	next, err := local.CreateCommit(ctx, writeTree(t, local, "next"), base, "next")
	if err != nil {
		t.Fatal(err)
	}
	err = PushCommit(ctx, local.path, origin.path, "main", base, next, "")
	if !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("rewound remote accepted: %v", err)
	}
	if head, err := origin.Head(ctx); err != nil || head != root {
		t.Fatalf("rewound remote changed: %s, %v", head, err)
	}
}

func TestPushCommitValidatesRefInputs(t *testing.T) {
	origin, local, base := pushFixture(t)
	for _, tc := range []struct {
		remote, branch string
		old, next      domain.RepositoryHead
	}{
		{"--mirror", "main", base, base},
		{origin.path, "main:other", "", base},
		{origin.path, "main", "HEAD", base},
		{origin.path, "main", base, "+HEAD"},
		{origin.path, "main", base, ""},
	} {
		if err := PushCommit(t.Context(), local.path, tc.remote, tc.branch, tc.old, tc.next, ""); err == nil {
			t.Fatalf("accepted invalid push: %+v", tc)
		}
	}
	if head, err := origin.Head(t.Context()); err != nil || head != base {
		t.Fatalf("remote changed: %s, %v", head, err)
	}
}

func TestPushCommitRedactsRemoteError(t *testing.T) {
	ctx := t.Context()
	origin, local, base := pushFixture(t)
	next, err := local.CreateCommit(ctx, writeTree(t, local, "file"), base, "publish")
	if err != nil {
		t.Fatal(err)
	}
	const token = "private-test-credential"
	hook := "#!/bin/sh\necho rejected: " + token + " >&2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(origin.path, "hooks", "pre-receive"), []byte(hook), 0700); err != nil {
		t.Fatal(err)
	}
	err = PushCommit(ctx, local.path, origin.path, "main", base, next, token)
	if err == nil || strings.Contains(err.Error(), token) || !strings.Contains(err.Error(), "rejected: [redacted]") {
		t.Fatalf("expected redacted rejection, got %v", err)
	}
}

func TestPushCommitCheckoutFailureDoesNotUndoPush(t *testing.T) {
	ctx := t.Context()
	origin, local, base := pushFixture(t)
	next, err := local.CreateCommit(ctx, writeTree(t, local, "file"), base, "publish")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(local.path, ".git", "index.lock"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := PushCommit(ctx, local.path, origin.path, "main", base, next, ""); err != nil {
		t.Fatal(err)
	}
	if head, err := origin.Head(ctx); err != nil || head != next {
		t.Fatalf("remote head = %s, %v", head, err)
	}
}
