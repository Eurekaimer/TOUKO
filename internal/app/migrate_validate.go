package app

import (
	"bytes"
	"context"
	"fmt"

	"github.com/Eurekaimer/TOUKO/internal/domain"
	"github.com/Eurekaimer/TOUKO/internal/repository"
)

// migrationUpdates derives the exact per-asset moves a plan promises for the
// current metadata. Assets whose metadata already points at the recorded target
// have no update; anything else must match the recorded source exactly.
func migrationUpdates(base repository.Snapshot, plan migrationPlan) (map[domain.AssetID]migrationUpdate, error) {
	updates := make(map[domain.AssetID]migrationUpdate, len(plan.Items))
	for _, item := range plan.Items {
		id, err := domain.ParseAssetID(item.AssetID)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid migration mapping asset id", domain.ErrRepositoryCorrupt)
		}
		asset, ok := base.Assets[id]
		if !ok {
			continue
		}
		if item.Namespace != asset.Namespace || item.Object != asset.Object {
			return nil, fmt.Errorf("%w: migration mapping does not match asset %s", domain.ErrRepositoryCorrupt, id)
		}
		if asset.Path == item.NewPath {
			continue
		}
		fromPath := repository.ObjectPath(asset)
		if fromPath != item.OldPath {
			return nil, fmt.Errorf("%w: migration mapping records old path %s for asset %s, but metadata uses %s", domain.ErrRepositoryCorrupt, item.OldPath, id, fromPath)
		}
		updates[id] = migrationUpdate{AssetID: id, FromPath: fromPath, ToPath: item.NewPath, Item: item}
	}
	return updates, nil
}

// verifyMigrationOperationProofs re-proves the exact source/copy relationship
// from the durable mapping.
func verifyMigrationOperationProofs(ctx context.Context, r repository.Reader, base, candidate repository.Snapshot, updates map[domain.AssetID]migrationUpdate) error {
	for id, update := range updates {
		item := update.Item
		source, ok := entryAt(base.Entries, update.FromPath)
		if !ok || source.SHA != item.Blob {
			return fmt.Errorf("%w: source blob for %s differs from the mapping", domain.ErrRepositoryCorrupt, id)
		}
		if item.SHA256 != "" {
			if err := verifyEntrySHA256(ctx, r, source, item.SHA256); err != nil {
				return err
			}
		}
		target, ok := entryAt(candidate.Entries, update.ToPath)
		if !ok || target.SHA != item.Blob {
			return fmt.Errorf("%w: target blob for %s differs from the mapping", domain.ErrRepositoryCorrupt, id)
		}
		if item.SHA256 != "" {
			if err := verifyEntrySHA256(ctx, r, target, item.SHA256); err != nil {
				return err
			}
		}
	}
	return nil
}

func planObjects(base repository.Snapshot, plan migrationPlan) map[string]migrationPlanItem {
	allowed := make(map[string]migrationPlanItem)
	for _, item := range plan.Items {
		id, err := domain.ParseAssetID(item.AssetID)
		if err != nil {
			continue
		}
		asset, ok := base.Assets[id]
		if !ok || item.Namespace != asset.Namespace || item.Object != asset.Object {
			continue
		}
		// Prune recovery sees the post-migration metadata the journal promised.
		if item.NewPath != asset.Path {
			continue
		}
		allowed[item.OldPath] = item
		for _, prior := range item.PriorPaths {
			allowed[prior] = item
		}
	}
	return allowed
}

// ---------------------------------------------------------------------------
// Candidate validation. These run before a journal is saved and again during
// recovery, so a corrupt journal cannot publish an arbitrary tree.

func validateMigrationObjects(ctx context.Context, r repository.Reader, base, candidate repository.Snapshot, updates map[domain.AssetID]migrationUpdate) error {
	if err := sameManifest(base.Manifest, candidate.Manifest); err != nil {
		return err
	}
	if err := sameAssetMetadata(base.Assets, candidate.Assets); err != nil {
		return err
	}
	expected, err := leafEntries(base.Entries)
	if err != nil {
		return err
	}
	for _, update := range updates {
		source, ok := entryAt(base.Entries, update.FromPath)
		if !ok {
			return fmt.Errorf("%w: base object %s is missing", domain.ErrRepositoryCorrupt, update.FromPath)
		}
		if err := verifyMappedObject(ctx, r, source, update.Item); err != nil {
			return err
		}
		entry, existed := expected[update.ToPath]
		if !existed {
			entry, ok = entryAt(candidate.Entries, update.ToPath)
			if !ok {
				return fmt.Errorf("%w: new object %s is missing", domain.ErrRepositoryCorrupt, update.ToPath)
			}
			expected[update.ToPath] = entry
		}
		// A new path must point at the exact immutable source blob.
		if entry.SHA != source.SHA {
			return fmt.Errorf("%w: new object %s does not reuse the source blob", domain.ErrRepositoryCorrupt, update.ToPath)
		}
		if err := verifyMappedObject(ctx, r, entry, update.Item); err != nil {
			return err
		}
	}
	return compareLeafEntries(expected, candidate.Entries)
}

func validateMigrationMetadata(ctx context.Context, r repository.Reader, base, candidate repository.Snapshot, updates map[domain.AssetID]migrationUpdate) error {
	wantManifest := base.Manifest
	wantManifest.FormatVersion = 3
	if err := sameManifest(wantManifest, candidate.Manifest); err != nil {
		return err
	}
	expectedAssets := make(map[domain.AssetID]domain.Asset, len(base.Assets))
	for id, asset := range base.Assets {
		expectedAssets[id] = asset
	}
	expectedEntries, err := leafEntries(base.Entries)
	if err != nil {
		return err
	}
	if base.Manifest.FormatVersion != 3 {
		encoded, err := repository.EncodeManifest(wantManifest)
		if err != nil {
			return err
		}
		entry, ok := entryAt(candidate.Entries, repository.ManifestPath)
		if !ok {
			return fmt.Errorf("%w: upgraded manifest is missing", domain.ErrRepositoryCorrupt)
		}
		if err := verifyEntryBytes(ctx, r, entry, encoded); err != nil {
			return err
		}
		expectedEntries[repository.ManifestPath] = entry
	}
	for id, update := range updates {
		asset, ok := expectedAssets[id]
		if !ok {
			return fmt.Errorf("%w: migration mapping names missing asset %s", domain.ErrRepositoryCorrupt, id)
		}
		updated := asset
		updated.Path = update.ToPath
		encoded, err := repository.EncodeAsset(updated)
		if err != nil {
			return err
		}
		entry, ok := entryAt(candidate.Entries, repository.AssetPath(id))
		if !ok {
			return fmt.Errorf("%w: migrated metadata %s is missing", domain.ErrRepositoryCorrupt, id)
		}
		if err := verifyEntryBytes(ctx, r, entry, encoded); err != nil {
			return err
		}
		expectedEntries[repository.AssetPath(id)] = entry
		objectEntry, ok := entryAt(candidate.Entries, update.ToPath)
		if !ok {
			return fmt.Errorf("%w: new object %s is missing", domain.ErrRepositoryCorrupt, update.ToPath)
		}
		if err := verifyMappedObject(ctx, r, objectEntry, update.Item); err != nil {
			return err
		}
		expectedEntries[update.ToPath] = objectEntry
		expectedAssets[id] = updated
	}
	if err := sameAssetMetadata(expectedAssets, candidate.Assets); err != nil {
		return err
	}
	return compareLeafEntries(expectedEntries, candidate.Entries)
}

func validatePruneCandidate(ctx context.Context, r repository.Reader, base, candidate repository.Snapshot, allowed map[string]migrationPlanItem, retention []byte) error {
	if err := sameManifest(base.Manifest, candidate.Manifest); err != nil {
		return err
	}
	if err := sameAssetMetadata(base.Assets, candidate.Assets); err != nil {
		return err
	}
	expected, err := leafEntries(base.Entries)
	if err != nil {
		return err
	}
	if len(retention) > 0 {
		entry, ok := entryAt(candidate.Entries, migrationRetentionPath)
		if !ok {
			return fmt.Errorf("%w: prune retention marker is missing", domain.ErrRepositoryCorrupt)
		}
		if err := verifyEntryBytes(ctx, r, entry, retention); err != nil {
			return err
		}
		expected[migrationRetentionPath] = entry
	}
	actual, err := leafEntries(candidate.Entries)
	if err != nil {
		return err
	}
	for path, entry := range actual {
		if _, ok := expected[path]; !ok {
			return fmt.Errorf("%w: prune added unrelated path %s", domain.ErrRepositoryCorrupt, path)
		}
		if expected[path] != entry {
			return fmt.Errorf("%w: prune changed path %s", domain.ErrRepositoryCorrupt, path)
		}
	}
	for path := range expected {
		if _, ok := actual[path]; ok {
			continue
		}
		item, ok := allowed[path]
		if !ok {
			return fmt.Errorf("%w: prune removed unmapped path %s", domain.ErrRepositoryCorrupt, path)
		}
		entry, exists := entryAt(base.Entries, path)
		if !exists {
			return fmt.Errorf("%w: prune removed a missing path %s", domain.ErrRepositoryCorrupt, path)
		}
		if err := verifyMappedObject(ctx, r, entry, item); err != nil {
			return err
		}
	}
	byID := make(map[domain.AssetID]migrationPlanItem, len(allowed))
	for _, item := range allowed {
		id, err := domain.ParseAssetID(item.AssetID)
		if err != nil {
			return fmt.Errorf("%w: invalid migration mapping asset id", domain.ErrRepositoryCorrupt)
		}
		byID[id] = item
	}
	for _, asset := range base.Assets {
		livePath := repository.ObjectPath(asset)
		entry, ok := entryAt(candidate.Entries, livePath)
		if !ok {
			return fmt.Errorf("%w: prune removed a live object %s", domain.ErrRepositoryCorrupt, livePath)
		}
		if item, ok := byID[asset.ID]; ok && item.NewPath == livePath && item.Object == asset.Object {
			if err := verifyMappedObject(ctx, r, entry, item); err != nil {
				return err
			}
		} else if err := verifyEntryObject(ctx, r, entry, asset.Object); err != nil {
			return err
		}
	}
	return nil
}

func sameManifest(a, b domain.Repository) error {
	left, err := repository.EncodeManifest(a)
	if err != nil {
		return err
	}
	right, err := repository.EncodeManifest(b)
	if err != nil {
		return err
	}
	if !bytes.Equal(left, right) {
		return fmt.Errorf("%w: migration changed the repository manifest", domain.ErrRepositoryCorrupt)
	}
	return nil
}

func sameAssetMetadata(a, b map[domain.AssetID]domain.Asset) error {
	if len(a) != len(b) {
		return fmt.Errorf("%w: asset set differs", domain.ErrRepositoryCorrupt)
	}
	for id, left := range a {
		right, ok := b[id]
		if !ok {
			return fmt.Errorf("%w: asset %s is missing", domain.ErrRepositoryCorrupt, id)
		}
		lb, err := repository.EncodeAsset(left)
		if err != nil {
			return err
		}
		rb, err := repository.EncodeAsset(right)
		if err != nil {
			return err
		}
		if !bytes.Equal(lb, rb) {
			return fmt.Errorf("%w: asset %s metadata differs", domain.ErrRepositoryCorrupt, id)
		}
	}
	return nil
}

func leafEntries(entries []repository.GitEntry) (map[string]repository.GitEntry, error) {
	out := make(map[string]repository.GitEntry, len(entries))
	for _, entry := range entries {
		if entry.Type == "tree" {
			continue
		}
		if previous, ok := out[entry.Path]; ok && previous != entry {
			return nil, fmt.Errorf("%w: contradictory entries for %s", domain.ErrRepositoryCorrupt, entry.Path)
		}
		out[entry.Path] = entry
	}
	return out, nil
}

func compareLeafEntries(expected map[string]repository.GitEntry, entries []repository.GitEntry) error {
	actual, err := leafEntries(entries)
	if err != nil {
		return err
	}
	if len(expected) != len(actual) {
		return fmt.Errorf("%w: candidate contains unexpected or missing paths", domain.ErrRepositoryCorrupt)
	}
	for path, want := range expected {
		got, ok := actual[path]
		if !ok {
			return fmt.Errorf("%w: candidate is missing path %s", domain.ErrRepositoryCorrupt, path)
		}
		if got != want {
			return fmt.Errorf("%w: candidate changed unrelated path %s", domain.ErrRepositoryCorrupt, path)
		}
	}
	return nil
}
