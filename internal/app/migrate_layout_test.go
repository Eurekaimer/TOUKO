package app

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Eurekaimer/TOUKO/internal/domain"
	"github.com/Eurekaimer/TOUKO/internal/repository"
)

// stageHashedImage stages an asset whose SHA-256 is recorded, as every asset
// written before hashes became optional.
func stageHashedImage(t *testing.T, ctx context.Context, s *Service) domain.Asset {
	t.Helper()
	v, err := s.Add(ctx, []Input{{Reader: bytes.NewReader(batchPNG(t, 99)), Name: "hashed.png"}}, AddOptions{Namespace: "blog", ComputeHash: true})
	if err != nil {
		t.Fatal(err)
	}
	return v[0].Asset
}

// moveToAssetIDLayout rewrites one committed asset to the pre-timestamp
// objects/<namespace>/<asset-id>.<ext> layout.
func moveToAssetIDLayout(t *testing.T, ctx context.Context, r repository.Git, s *Service, id domain.AssetID) domain.Asset {
	t.Helper()
	snap := snapshotAt(t, ctx, r)
	asset := snap.Assets[id]
	target := repository.AssetObjectPath(asset.Namespace, asset.ID, asset.Object.Ext)
	if asset.Path == target {
		return asset
	}
	source, err := findEntry(ctx, r, repository.ObjectPath(asset))
	if err != nil {
		t.Fatal(err)
	}
	updated := asset
	updated.Path = target
	metadata, err := repository.EncodeAsset(updated)
	if err != nil {
		t.Fatal(err)
	}
	metaBlob, err := r.CreateBlob(ctx, bytes.NewReader(metadata), int64(len(metadata)))
	if err != nil {
		t.Fatal(err)
	}
	blobID := repository.BlobID(source.SHA)
	changes := []repository.TreeChange{
		{Path: target, Blob: &blobID},
		{Path: repository.AssetPath(asset.ID), Blob: &metaBlob},
	}
	if asset.Path != "" && asset.Path != target {
		changes = append(changes, repository.TreeChange{Path: asset.Path})
	}
	publishRaw(t, ctx, r, changes)
	if _, err := s.Sync(ctx, r); err != nil {
		t.Fatal(err)
	}
	return updated
}

func TestMigratePathsRewritesAssetIDLayoutToTimestampName(t *testing.T) {
	ctx, r, s := realRepository(t)
	view := stageHashedImage(t, ctx, s)
	mustCommit(t, ctx, s, r)
	asset := moveToAssetIDLayout(t, ctx, r, s, view.ID)
	oldPath := repository.ObjectPath(asset)
	if oldPath != repository.AssetObjectPath(asset.Namespace, asset.ID, asset.Object.Ext) {
		t.Fatalf("fixture is not the asset-id layout: %#v", asset)
	}
	want := repository.TimestampObjectPath(asset.CreatedAt.UTC(), asset.Object.Ext, 0)

	result, err := s.MigratePaths(ctx, r, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if result.Migrated != 1 || len(result.Items) != 1 {
		t.Fatalf("migration = %#v", result)
	}
	if item := result.Items[0]; item.OldPath != oldPath || item.NewPath != want {
		t.Fatalf("mapping row = %#v, want %s -> %s", item, oldPath, want)
	}
	final := snapshotAt(t, ctx, r)
	if final.Assets[view.ID].Path != want {
		t.Fatalf("asset path = %q, want %q", final.Assets[view.ID].Path, want)
	}
	// The immutable source blob is reused, not re-uploaded, and the old path
	// survives until an explicit prune.
	source, err := findEntry(ctx, r, oldPath)
	if err != nil {
		t.Fatal(err)
	}
	target, err := findEntry(ctx, r, want)
	if err != nil || target.SHA != source.SHA {
		t.Fatalf("target does not reuse the source blob: %v %#v", err, target)
	}
	plan, found, err := s.readMigrationPlan(ctx)
	if err != nil || !found || len(plan.Items) != 1 {
		t.Fatalf("durable mapping = %#v, %v, %v", plan, found, err)
	}
	if item := plan.Items[0]; item.OldPath != oldPath || item.NewPath != want || len(item.PriorPaths) != 0 {
		t.Fatalf("durable mapping row = %#v", item)
	}

	pruned, err := s.MigratePaths(ctx, r, false, true)
	if err != nil || pruned.Pruned != 1 {
		t.Fatalf("prune = %#v, %v", pruned, err)
	}
	if _, err := findEntry(ctx, r, oldPath); err == nil {
		t.Fatal("prune left the asset-id object behind")
	}
	if _, err := findEntry(ctx, r, want); err != nil {
		t.Fatalf("prune removed the live timestamp object: %v", err)
	}
}

func TestMigratePathsCollisionSuffixIsDeterministic(t *testing.T) {
	ctx, r, s := realRepository(t)
	for _, n := range []int{81, 82} {
		if _, err := s.Add(ctx, []Input{{Reader: bytes.NewReader(batchPNG(t, n)), Name: fmt.Sprintf("%d.png", n)}}, AddOptions{Namespace: "blog", ComputeHash: true}); err != nil {
			t.Fatal(err)
		}
	}
	mustCommit(t, ctx, s, r)
	legacyGallery(t, ctx, r, s)
	at := time.Date(2026, 1, 2, 3, 4, 5, 123456789, time.UTC)
	snap := snapshotAt(t, ctx, r)
	changes := make([]repository.TreeChange, 0, len(snap.Assets))
	for _, asset := range snap.Assets {
		updated := asset
		updated.CreatedAt = at
		data, err := repository.EncodeAsset(updated)
		if err != nil {
			t.Fatal(err)
		}
		changes = append(changes, repository.TreeChange{Path: repository.AssetPath(asset.ID), Blob: blob(t, ctx, r, data)})
	}
	publishRaw(t, ctx, r, changes)
	if _, err := s.Sync(ctx, r); err != nil {
		t.Fatal(err)
	}

	ids := make([]domain.AssetID, 0, len(snap.Assets))
	for id := range snap.Assets {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i].String() < ids[j].String() })
	ext := snap.Assets[ids[0]].Object.Ext
	first := repository.TimestampObjectPath(at, ext, 0)
	second := repository.TimestampObjectPath(at, ext, 1)

	result, err := s.MigratePaths(ctx, r, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if result.Migrated != 2 {
		t.Fatalf("migration = %#v", result)
	}
	final := snapshotAt(t, ctx, r)
	if final.Assets[ids[0]].Path != first || final.Assets[ids[1]].Path != second {
		t.Fatalf("collision assignment = %q, %q; want %q, %q",
			final.Assets[ids[0]].Path, final.Assets[ids[1]].Path, first, second)
	}
	// A resumed run must keep the same deterministic names.
	resumed, err := s.MigratePaths(ctx, r, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if resumed.Migrated != 0 || resumed.Head != result.Head {
		t.Fatalf("resume changed the collision mapping: %#v", resumed)
	}
	plan, found, err := s.readMigrationPlan(ctx)
	if err != nil || !found {
		t.Fatalf("durable mapping = %#v, %v, %v", plan, found, err)
	}
	byAsset := make(map[string]string, len(plan.Items))
	for _, item := range plan.Items {
		byAsset[item.AssetID] = item.NewPath
	}
	if byAsset[ids[0].String()] != first || byAsset[ids[1].String()] != second {
		t.Fatalf("durable mapping = %#v", byAsset)
	}
}

func TestMigratePathsNeverClobbersOccupiedTimestampPath(t *testing.T) {
	ctx, r, s := realRepository(t)
	view := stageHashedImage(t, ctx, s)
	mustCommit(t, ctx, s, r)
	legacyGallery(t, ctx, r, s)
	asset := snapshotAt(t, ctx, r).Assets[view.ID]
	occupied := repository.TimestampObjectPath(asset.CreatedAt.UTC(), asset.Object.Ext, 0)
	occupiedBlob := blob(t, ctx, r, []byte("unrelated occupant"))
	publishRaw(t, ctx, r, []repository.TreeChange{{Path: occupied, Blob: occupiedBlob}})
	if _, err := s.Sync(ctx, r); err != nil {
		t.Fatal(err)
	}

	want := repository.TimestampObjectPath(asset.CreatedAt.UTC(), asset.Object.Ext, 1)
	result, err := s.MigratePaths(ctx, r, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if result.Migrated != 1 || result.Items[0].NewPath != want {
		t.Fatalf("migration = %#v, want target %q", result, want)
	}
	entry, err := findEntry(ctx, r, occupied)
	if err != nil || entry.SHA != string(*occupiedBlob) {
		t.Fatalf("occupied target was clobbered: %v %#v", err, entry)
	}
	if final := snapshotAt(t, ctx, r); final.Assets[view.ID].Path != want {
		t.Fatalf("asset path = %q, want %q", final.Assets[view.ID].Path, want)
	}

	pruned, err := s.MigratePaths(ctx, r, false, true)
	if err != nil || pruned.Pruned != 1 {
		t.Fatalf("prune = %#v, %v", pruned, err)
	}
	if _, err := findEntry(ctx, r, occupied); err != nil {
		t.Fatalf("prune removed an unrelated occupant: %v", err)
	}
}

func TestMigratePathsPreservesOldUUIDMigrationPlan(t *testing.T) {
	ctx, r, s := realRepository(t)
	fake := newFakeMirror()
	enableTestCloudflare(t, s, fake, testCloudflareConfig())
	s.VerifyURL = func(ctx context.Context, raw string, object domain.ContentObject) error { return nil }
	if _, err := s.Add(ctx, []Input{{Reader: bytes.NewReader(batchPNG(t, 91)), Name: "one.png"}}, AddOptions{Namespace: "blog", ComputeHash: true}); err != nil {
		t.Fatal(err)
	}
	mustCommit(t, ctx, s, r)
	legacyGallery(t, ctx, r, s)
	legacy := snapshotAt(t, ctx, r)
	var asset domain.Asset
	var oldPath string
	for _, a := range legacy.Assets {
		asset = a
		oldPath = repository.LegacyObjectPath(a.Namespace, a.Object)
	}
	// Mirror the legacy key so the old link exists before the earlier migration.
	if _, err := s.CloudflareSync(ctx, r, CloudflareOptions{}); err != nil {
		t.Fatal(err)
	}

	// Simulate the previous asset-id migration exactly as the installed state:
	// object copy at the UUID path, metadata switched, and its durable plan.
	uuidPath := repository.AssetObjectPath(asset.Namespace, asset.ID, asset.Object.Ext)
	oldEntry, err := findEntry(ctx, r, oldPath)
	if err != nil {
		t.Fatal(err)
	}
	blobID := repository.BlobID(oldEntry.SHA)
	updated := asset
	updated.Path = uuidPath
	metadata, err := repository.EncodeAsset(updated)
	if err != nil {
		t.Fatal(err)
	}
	metaBlob, err := r.CreateBlob(ctx, bytes.NewReader(metadata), int64(len(metadata)))
	if err != nil {
		t.Fatal(err)
	}
	publishRaw(t, ctx, r, []repository.TreeChange{
		{Path: uuidPath, Blob: &blobID},
		{Path: repository.AssetPath(asset.ID), Blob: &metaBlob},
	})
	if _, err := s.Sync(ctx, r); err != nil {
		t.Fatal(err)
	}
	// The installed workspace is already format v3 with this UUID mapping.
	manifest := legacy.Manifest
	manifest.FormatVersion = 3
	manifestData, err := repository.EncodeManifest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	publishRaw(t, ctx, r, []repository.TreeChange{{Path: repository.ManifestPath, Blob: blob(t, ctx, r, manifestData)}})
	if _, err := s.Sync(ctx, r); err != nil {
		t.Fatal(err)
	}
	oldPlan := migrationPlan{Version: migrationPlanVersion, RepositoryID: legacy.Manifest.ID.String(), Items: []migrationPlanItem{{
		AssetID: asset.ID.String(), Namespace: asset.Namespace, OldPath: oldPath, NewPath: uuidPath,
		Object: asset.Object, SHA256: asset.Object.Hash.String(), Blob: oldEntry.SHA,
	}}}
	if err := s.writeMigrationPlan(ctx, oldPlan); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CloudflareSync(ctx, r, CloudflareOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, ok := fake.object(oldPath); !ok {
		t.Fatal("fixture did not mirror the legacy key")
	}

	result, err := s.MigratePaths(ctx, r, false, false)
	if err != nil {
		t.Fatal(err)
	}
	newPath := repository.TimestampObjectPath(asset.CreatedAt.UTC(), asset.Object.Ext, 0)
	if result.Migrated != 1 || snapshotAt(t, ctx, r).Assets[asset.ID].Path != newPath {
		t.Fatalf("migration = %#v, want %q", result, newPath)
	}
	plan, found, err := s.readMigrationPlan(ctx)
	if err != nil || !found || len(plan.Items) != 1 {
		t.Fatalf("durable mapping = %#v, %v, %v", plan, found, err)
	}
	if item := plan.Items[0]; item.OldPath != uuidPath || item.NewPath != newPath ||
		len(item.PriorPaths) != 1 || item.PriorPaths[0] != oldPath {
		t.Fatalf("durable mapping row = %#v", item)
	}

	pruned, err := s.MigratePaths(ctx, r, false, true)
	if err != nil {
		t.Fatal(err)
	}
	if pruned.Pruned != 2 || pruned.R2Retained != 2 {
		t.Fatalf("prune = %#v", pruned)
	}
	after := snapshotAt(t, ctx, r)
	keys, err := snapshotRetentionKeys(ctx, r, after, after.Manifest.ID)
	if err != nil || !keys[oldPath] || !keys[uuidPath] {
		t.Fatalf("retention marker lost an old link: %v %#v", err, keys)
	}
	if _, err := s.CloudflareSync(ctx, r, CloudflareOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, ok := fake.object(oldPath); !ok {
		t.Fatal("legacy R2 key disappeared after timestamp migration")
	}
	if _, ok := fake.object(uuidPath); !ok {
		t.Fatal("UUID R2 key disappeared after timestamp migration")
	}
}

func TestMigrationPlanAllowsMissingKnownSHA(t *testing.T) {
	repositoryID, err := domain.NewRepositoryID()
	if err != nil {
		t.Fatal(err)
	}
	assetID, err := domain.NewAssetID()
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 3, 4, 5, 6, 7, 8, time.UTC)
	object := domain.ContentObject{MIME: "image/png", Ext: "png", Size: 64, Width: 1, Height: 1}
	plan := migrationPlan{Version: migrationPlanVersion, RepositoryID: repositoryID.String(), Items: []migrationPlanItem{{
		AssetID: assetID.String(), Namespace: "blog",
		OldPath: "objects/blog/" + assetID.String() + ".png",
		NewPath: repository.TimestampObjectPath(at, "png", 0),
		Object:  object,
		Blob:    "0123456789abcdef0123456789abcdef01234567",
	}}}
	if err := validateMigrationPlan(plan); err != nil {
		t.Fatalf("mapping without a digest was rejected: %v", err)
	}
	// A digest that the metadata cannot confirm is still a contradiction.
	plan.Items[0].SHA256 = strings.Repeat("0", 64)
	if err := validateMigrationPlan(plan); err == nil {
		t.Fatal("mapping invented a digest for an asset that has none")
	}
}

func TestWriteURLMapping(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "migration")
	items := []MigrateItem{
		{AssetID: "a", OldPath: "objects/x/sha256/aa/bb/h.png", NewPath: "objects/x/a.png", OldGitHub: "u1", NewGitHub: "u2", OldR2: "r1", NewR2: "r2", SHA256: "abc", SizeBytes: 12, Status: "migrated",
			Aliases: []MigrateAlias{{Path: "objects/x/old.png", GitHub: "u0", R2: "r0"}}},
		{AssetID: "b", OldPath: "objects/x/b.png", NewPath: "objects/x/b.png", Status: "unchanged"},
	}
	csvPath, jsonPath, err := WriteURLMapping(context.Background(), dir, items)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(csvPath)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := csv.NewReader(bytes.NewReader(data)).ReadAll()
	if err != nil || len(rows) != 4 {
		t.Fatalf("csv rows = %d: %v", len(rows), err)
	}
	if rows[0][0] != "asset_id" || rows[1][8] != "migrated" || rows[1][7] != "12" || rows[3][8] != "unchanged" || rows[0][10] != "sha256" || rows[2][1] != "objects/x/old.png" {
		t.Fatalf("csv content: %#v", rows)
	}
	raw, err := os.ReadFile(jsonPath)
	if err != nil || !bytes.Contains(raw, []byte(`"migrated"`)) {
		t.Fatalf("json mapping: %v %s", err, raw)
	}
	var decoded []MigrateItem
	if err := json.Unmarshal(raw, &decoded); err != nil || len(decoded) != 3 {
		t.Fatalf("json mapping: %v %#v", err, decoded)
	}
}
