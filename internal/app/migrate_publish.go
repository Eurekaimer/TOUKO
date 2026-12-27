package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/Eurekaimer/TOUKO/internal/domain"
	"github.com/Eurekaimer/TOUKO/internal/index"
	"github.com/Eurekaimer/TOUKO/internal/r2"
	"github.com/Eurekaimer/TOUKO/internal/repository"
)

// objectSHA keeps a missing digest empty instead of rendering zero bytes as if
// they were an observed hash.
func objectSHA(object domain.ContentObject) string {
	if !object.HasHash() {
		return ""
	}
	return object.Hash.String()
}

func (s *Service) publishMigrationObjects(ctx context.Context, r repository.Git, st index.State, base repository.Snapshot, a migrationAnalysis) (repository.Snapshot, error) {
	changes := make([]repository.TreeChange, 0, len(a.missing))
	for _, id := range sortedIDs(a.missing) {
		asset := base.Assets[id]
		oldEntry, ok := a.oldEntries[id]
		if !ok {
			return repository.Snapshot{}, fmt.Errorf("%w: migration source for %s is unknown", domain.ErrRepositoryCorrupt, asset.ID)
		}
		update := a.updates[id]
		if update.ToPath == "" {
			return repository.Snapshot{}, fmt.Errorf("%w: migration target for %s is unknown", domain.ErrRepositoryCorrupt, asset.ID)
		}
		// Git blobs are immutable and content addressed: the new path can point
		// at the already verified old blob without another upload.
		blob := repository.BlobID(oldEntry.SHA)
		changes = append(changes, repository.TreeChange{
			Path: update.ToPath,
			Blob: &blob,
		})
	}
	if len(changes) == 0 {
		return base, nil
	}
	tree, err := r.CreateTree(ctx, base.Tree, changes)
	if err != nil {
		return repository.Snapshot{}, err
	}
	candidateHead, err := r.CreateCommit(ctx, tree, base.Head, "migrate: add timestamped object copies")
	if err != nil {
		return repository.Snapshot{}, err
	}
	candidate, err := repository.ReadSnapshot(ctx, r, candidateHead)
	if err != nil {
		return repository.Snapshot{}, err
	}
	if err = validateMigrationObjects(ctx, r, base, candidate, a.updates); err != nil {
		return repository.Snapshot{}, err
	}
	pub := &index.Publication{
		BaseHead: base.Head, CandidateHead: candidateHead, CandidateTree: string(tree),
		Operation: migrationObjectsOperation,
	}
	st.Publication = pub
	if err = s.Store.SavePublication(ctx, pub); err != nil {
		return repository.Snapshot{}, err
	}
	published, err := s.publish(ctx, r, st, candidate, nil)
	if err != nil {
		return repository.Snapshot{}, err
	}
	if published.Head != candidateHead {
		return repository.Snapshot{}, &domain.ConflictError{Base: candidateHead, Remote: published.Head, Reason: "head_changed"}
	}
	// Re-read the published tree; the journal is not cleared until this hold.
	return repository.ReadSnapshot(ctx, r, published.Head)
}

func (s *Service) publishMigrationMetadata(ctx context.Context, r repository.Git, st index.State, base repository.Snapshot, a migrationAnalysis) (repository.Snapshot, error) {
	writes := make([]repository.MetadataWrite, 0, len(a.changed))
	blobs := make(map[string]repository.BlobID, len(a.changed))
	for _, id := range sortedIDs(a.changed) {
		asset := base.Assets[id]
		updated := asset
		updated.Path = a.updates[id].ToPath
		data, err := repository.EncodeAsset(updated)
		if err != nil {
			return repository.Snapshot{}, err
		}
		blob, err := r.CreateBlob(ctx, bytes.NewReader(data), int64(len(data)))
		if err != nil {
			return repository.Snapshot{}, err
		}
		blobs[repository.AssetPath(id)] = blob
		writes = append(writes, repository.MetadataWrite{Path: repository.AssetPath(id), Data: data})
	}
	// Older clients could delete legacy R2 keys after the metadata switch.
	if base.Manifest.FormatVersion != 3 {
		manifest := base.Manifest
		manifest.FormatVersion = 3
		data, err := repository.EncodeManifest(manifest)
		if err != nil {
			return repository.Snapshot{}, err
		}
		blob, err := r.CreateBlob(ctx, bytes.NewReader(data), int64(len(data)))
		if err != nil {
			return repository.Snapshot{}, err
		}
		blobs[repository.ManifestPath] = blob
		writes = append(writes, repository.MetadataWrite{Path: repository.ManifestPath, Data: data})
	}
	if len(writes) == 0 {
		return base, nil
	}
	changes := make([]repository.TreeChange, 0, len(writes))
	for _, write := range writes {
		blob := blobs[write.Path]
		changes = append(changes, repository.TreeChange{Path: write.Path, Blob: &blob})
	}
	tree, err := r.CreateTree(ctx, base.Tree, changes)
	if err != nil {
		return repository.Snapshot{}, err
	}
	candidateHead, err := r.CreateCommit(ctx, tree, base.Head, "migrate: use timestamp names in object paths")
	if err != nil {
		return repository.Snapshot{}, err
	}
	candidate, err := repository.ReadSnapshot(ctx, r, candidateHead)
	if err != nil {
		return repository.Snapshot{}, err
	}
	if err = validateMigrationMetadata(ctx, r, base, candidate, a.updates); err != nil {
		return repository.Snapshot{}, err
	}
	pub := &index.Publication{
		BaseHead: base.Head, CandidateHead: candidateHead, CandidateTree: string(tree),
		Operation: migrationMetadataOperation,
	}
	st.Publication = pub
	if err = s.Store.SavePublication(ctx, pub); err != nil {
		return repository.Snapshot{}, err
	}
	published, err := s.publish(ctx, r, st, candidate, nil)
	if err != nil {
		return repository.Snapshot{}, err
	}
	return repository.ReadSnapshot(ctx, r, published.Head)
}

// verifyMigrationTargets requires every target to be a real GitHub object at
// the published head and, when URLs exist, readable with the exact bytes at
// the public URL. R2 is reconciled upload-only first so old mirrored keys are
// never deleted by a metadata migration.
func (s *Service) verifyMigrationTargets(ctx context.Context, r repository.Git, snap repository.Snapshot, assets []domain.Asset, location repository.Location, cfg r2.Config) (*CloudflareResult, error) {
	var result *CloudflareResult
	if cfg.Enabled {
		mirror, err := s.cloudflareSyncLocked(ctx, r, CloudflareOptions{SuppressDeletes: true, OnlyExtra: true, ExtraAssets: assets})
		result = &mirror
		if err != nil {
			return result, err
		}
	}
	verifier := s.VerifyURL
	if verifier == nil {
		verifier = verifyPublicObject
	}
	plan, err := s.planProofItems(ctx)
	if err != nil {
		return result, err
	}
	helpers := urlBuilder{location: location, r2Base: cfg.PublicBaseURL}
	for _, asset := range assets {
		newPath := repository.ObjectPath(asset)
		entry, ok := entryAt(snap.Entries, newPath)
		if !ok {
			return result, fmt.Errorf("%w: new object %s is not published", domain.ErrRepositoryCorrupt, newPath)
		}
		proof, err := s.assetProof(ctx, r, snap, asset, plan)
		if err != nil {
			return result, err
		}
		if err := verifyTargetWithProof(ctx, r, entry, asset.Object, proof); err != nil {
			return result, err
		}
		if location.Backend == "github" {
			if location.Private {
				return result, fmt.Errorf("%w: public URL verification requires a public GitHub repository", domain.ErrDeliveryUnavailable)
			}
			url := helpers.github(newPath)
			if url == "" {
				return result, fmt.Errorf("%w: cannot build GitHub URL for %s", domain.ErrDeliveryUnavailable, newPath)
			}
			if err := verifier(ctx, url, asset.Object); err != nil {
				return result, err
			}
		}
		if cfg.Enabled {
			url := helpers.r2(newPath)
			if url == "" {
				return result, fmt.Errorf("%w: cannot build R2 URL for %s", domain.ErrDeliveryUnavailable, newPath)
			}
			if err := verifier(ctx, url, asset.Object); err != nil {
				return result, err
			}
		}
	}
	return result, nil
}

func (s *Service) verifyPublishedTargets(ctx context.Context, r repository.Reader, snap repository.Snapshot, a migrationAnalysis) error {
	plan, err := s.planProofItems(ctx)
	if err != nil {
		return err
	}
	for id := range a.changed {
		asset, ok := snap.Assets[id]
		if !ok {
			return fmt.Errorf("%w: migrated asset %s disappeared", domain.ErrRepositoryCorrupt, id)
		}
		newPath := a.updates[id].ToPath
		if asset.Path != newPath {
			return fmt.Errorf("%w: asset %s does not use its migrated path", domain.ErrRepositoryCorrupt, id)
		}
		entry, ok := entryAt(snap.Entries, newPath)
		if !ok {
			return fmt.Errorf("%w: new object %s is not published", domain.ErrRepositoryCorrupt, newPath)
		}
		proof, err := s.assetProof(ctx, r, snap, asset, plan)
		if err != nil {
			return err
		}
		if err := verifyTargetWithProof(ctx, r, entry, asset.Object, proof); err != nil {
			return err
		}
	}
	return nil
}

func verifyTargetWithProof(ctx context.Context, r repository.Reader, entry repository.GitEntry, object domain.ContentObject, proof migrationProof) error {
	if err := checkBlobEntry(entry, object.Size); err != nil {
		return err
	}
	if proof.Blob == "" {
		return fmt.Errorf("%w: target %s has no immutable source blob", domain.ErrRepositoryCorrupt, entry.Path)
	}
	if entry.SHA != proof.Blob {
		return fmt.Errorf("%w: target %s is not the recorded source blob", domain.ErrRepositoryCorrupt, entry.Path)
	}
	if object.HasHash() {
		if proof.SHA256 != object.Hash.String() {
			return fmt.Errorf("%w: recorded source proof differs from metadata", domain.ErrRepositoryCorrupt)
		}
		return repository.VerifyObject(ctx, r, repository.BlobID(entry.SHA), object)
	}
	if proof.SHA256 != "" {
		return fmt.Errorf("%w: recorded source proof differs from metadata", domain.ErrRepositoryCorrupt)
	}
	// Without a recorded digest the immutable blob identity, the checked size
	// and the verified image description are the proof; a zero hash is never
	// treated as a digest.
	return repository.VerifyObject(ctx, r, repository.BlobID(entry.SHA), object)
}

func (s *Service) assetProof(ctx context.Context, r repository.Reader, snap repository.Snapshot, asset domain.Asset, plan map[domain.AssetID]migrationPlanItem) (migrationProof, error) {
	newPath := repository.ObjectPath(asset)
	if item, ok := plan[asset.ID]; ok {
		if item.NewPath != newPath || item.Object != asset.Object {
			return migrationProof{}, fmt.Errorf("%w: durable mapping does not match asset %s", domain.ErrRepositoryCorrupt, asset.ID)
		}
		return migrationProof{SHA256: item.SHA256, Blob: item.Blob}, nil
	}
	entry, ok := entryAt(snap.Entries, newPath)
	if !ok {
		return migrationProof{}, fmt.Errorf("%w: new object %s is not published", domain.ErrRepositoryCorrupt, newPath)
	}
	if err := checkBlobEntry(entry, asset.Object.Size); err != nil {
		return migrationProof{}, err
	}
	return migrationProof{SHA256: objectSHA(asset.Object), Blob: entry.SHA}, nil
}

func (s *Service) planProofItems(ctx context.Context) (map[domain.AssetID]migrationPlanItem, error) {
	plan, found, err := s.readMigrationPlan(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[domain.AssetID]migrationPlanItem)
	if !found {
		return out, nil
	}
	for _, item := range plan.Items {
		id, err := domain.ParseAssetID(item.AssetID)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid migration mapping asset id", domain.ErrRepositoryCorrupt)
		}
		out[id] = item
	}
	return out, nil
}

// pruneObjects removes only the exact old paths recorded in the durable plan,
// after every managed asset uses a verified timestamp placement. It never
// derives candidates from hashes and never touches metadata or unrelated
// objects.
func (s *Service) pruneObjects(ctx context.Context, r repository.Git, st index.State, base repository.Snapshot, result MigrateResult, dryRun bool) (MigrateResult, error) {
	plan, found, err := s.readMigrationPlan(ctx)
	if err != nil {
		return result, err
	}
	if !found {
		return result, fmt.Errorf("%w: no durable migration mapping; run migrate paths first", domain.ErrConflict)
	}
	if st.Manifest == nil || plan.RepositoryID != st.Manifest.ID.String() {
		return result, fmt.Errorf("%w: migration mapping belongs to another repository", domain.ErrConflict)
	}
	planByID := make(map[string]migrationPlanItem, len(plan.Items))
	for _, item := range plan.Items {
		planByID[item.AssetID] = item
	}
	// Every managed asset must already use a verified timestamp placement.
	// Custom upload directories are not migration's to move or judge.
	referenced := make(map[string]bool, len(base.Assets))
	for id, asset := range base.Assets {
		_, managed, err := migrationSourcePath(asset)
		if err != nil {
			return result, err
		}
		if managed {
			return result, fmt.Errorf("%w: asset %s is not migrated; run migrate paths first", domain.ErrConflict, id)
		}
		livePath := repository.ObjectPath(asset)
		entry, ok := entryAt(base.Entries, livePath)
		if !ok {
			return result, fmt.Errorf("%w: live object %s is missing", domain.ErrRepositoryCorrupt, livePath)
		}
		if item, ok := planByID[id.String()]; ok && item.NewPath == livePath && item.Object == asset.Object {
			if err := verifyMappedObject(ctx, r, entry, item); err != nil {
				return result, err
			}
		} else if err := verifyEntryObject(ctx, r, entry, asset.Object); err != nil {
			return result, err
		}
		referenced[livePath] = true
	}
	entries := make(map[string]repository.GitEntry, len(base.Entries))
	for _, entry := range base.Entries {
		entries[entry.Path] = entry
	}
	allowed := make(map[string]migrationPlanItem, len(plan.Items))
	gitDeletions := make([]string, 0, len(plan.Items))
	r2Keys := make([]string, 0, len(plan.Items))
	for _, item := range plan.Items {
		id, err := domain.ParseAssetID(item.AssetID)
		if err != nil {
			return result, fmt.Errorf("%w: invalid migration mapping asset id", domain.ErrRepositoryCorrupt)
		}
		asset, ok := base.Assets[id]
		if !ok {
			// The asset no longer exists; keep the mapping and never delete an
			// object that no current asset can vouch for.
			continue
		}
		if item.Namespace != asset.Namespace || item.Object != asset.Object || item.NewPath != asset.Path {
			return result, fmt.Errorf("%w: migration mapping does not match asset %s", domain.ErrConflict, id)
		}
		if item.OldPath == item.NewPath {
			return result, fmt.Errorf("%w: migration mapping has an empty move for %s", domain.ErrRepositoryCorrupt, id)
		}
		// Prior aliases from earlier migrations are deleted only under this
		// explicit prune, never by a normal run, and only when verified.
		for _, oldPath := range append([]string{item.OldPath}, item.PriorPaths...) {
			if oldPath == item.NewPath {
				return result, fmt.Errorf("%w: migration mapping has an empty move for %s", domain.ErrRepositoryCorrupt, id)
			}
			if referenced[oldPath] {
				return result, fmt.Errorf("%w: old path %s is still live", domain.ErrConflict, oldPath)
			}
			if entry, ok := entries[oldPath]; ok {
				if err := verifyMappedObject(ctx, r, entry, item); err != nil {
					return result, err
				}
				gitDeletions = append(gitDeletions, oldPath)
			}
			allowed[oldPath] = item
			r2Keys = append(r2Keys, oldPath)
		}
	}
	gitDeletions = uniqueSorted(gitDeletions)
	r2Keys = uniqueSorted(r2Keys)
	cfg, err := s.CloudflareConfig(ctx)
	if err != nil {
		return result, err
	}
	if dryRun {
		result.Pruned = len(gitDeletions)
		if cfg.Enabled {
			// R2 has no conditional delete (a mismatched If-Match was observed
			// to delete anyway), so migration never removes mirror keys. The
			// committed retention marker keeps them excluded for every device.
			result.R2Retained = len(r2Keys)
		}
		return result, nil
	}
	location, locationErr := s.Location(ctx)
	if locationErr != nil {
		if _, statErr := os.Stat(filepath.Join(s.Dir, "config.json")); !errors.Is(statErr, os.ErrNotExist) {
			return result, locationErr
		}
	}
	assets := make([]domain.Asset, 0, len(base.Assets))
	for _, asset := range base.Assets {
		assets = append(assets, asset)
	}
	mirror, err := s.verifyMigrationTargets(ctx, r, base, assets, location, cfg)
	result.Cloudflare = mirror
	if err != nil {
		return result, err
	}
	retention, err := retentionForPrune(ctx, r, base, st.Manifest.ID, plan)
	if err != nil {
		return result, err
	}
	var retentionBlob *repository.BlobID
	if len(retention) > 0 {
		existing, ok := entryAt(base.Entries, migrationRetentionPath)
		changed := true
		if ok {
			data, readErr := entryBytes(ctx, r, existing)
			if readErr != nil {
				return result, readErr
			}
			changed = !bytes.Equal(data, retention)
		}
		if changed {
			blob, err := r.CreateBlob(ctx, bytes.NewReader(retention), int64(len(retention)))
			if err != nil {
				return result, err
			}
			retentionBlob = &blob
		}
	}
	if len(gitDeletions) > 0 || retentionBlob != nil {
		changes := make([]repository.TreeChange, 0, len(gitDeletions)+1)
		for _, path := range gitDeletions {
			changes = append(changes, repository.TreeChange{Path: path})
		}
		if retentionBlob != nil {
			changes = append(changes, repository.TreeChange{Path: migrationRetentionPath, Blob: retentionBlob})
		}
		tree, err := r.CreateTree(ctx, base.Tree, changes)
		if err != nil {
			return result, err
		}
		candidateHead, err := r.CreateCommit(ctx, tree, base.Head, "migrate: remove superseded object paths")
		if err != nil {
			return result, err
		}
		candidate, err := repository.ReadSnapshot(ctx, r, candidateHead)
		if err != nil {
			return result, err
		}
		if err = validatePruneCandidate(ctx, r, base, candidate, allowed, retention); err != nil {
			return result, err
		}
		pub := &index.Publication{
			BaseHead: base.Head, CandidateHead: candidateHead, CandidateTree: string(tree),
			Operation: migrationPruneOperation, Deletions: gitDeletions,
		}
		st.Publication = pub
		if err = s.Store.SavePublication(ctx, pub); err != nil {
			return result, err
		}
		published, err := s.publish(ctx, r, st, candidate, nil)
		if err != nil {
			return result, err
		}
		result.Head = published.Head
	}
	result.Pruned = len(gitDeletions)
	if cfg.Enabled {
		result.R2Retained = len(r2Keys)
	}
	// The durable plan intentionally survives prune: it is the only exact
	// record of old mirror keys and must keep protecting them from later
	// unconditional reconciliation.
	return result, nil
}

// ---------------------------------------------------------------------------
// Journal recovery for operation publications.

func (s *Service) publishOperationJournal(ctx context.Context, r repository.Git, st index.State, base *repository.Snapshot) (SyncResult, error) {
	if len(st.Changes) > 0 {
		return SyncResult{}, fmt.Errorf("%w: migration journal cannot coexist with staged changes", domain.ErrConflict)
	}
	candidate, err := s.operationCandidate(ctx, r, st, base)
	if err != nil {
		return SyncResult{}, err
	}
	return s.publish(ctx, r, st, candidate, nil)
}

func (s *Service) finalizeOperationPublished(ctx context.Context, r repository.Git, st index.State, head domain.RepositoryHead) (SyncResult, error) {
	if len(st.Changes) > 0 {
		return SyncResult{}, fmt.Errorf("%w: migration journal cannot coexist with staged changes", domain.ErrConflict)
	}
	candidate, err := s.operationCandidate(ctx, r, st, nil)
	if err != nil {
		return SyncResult{}, err
	}
	snap, err := currentSnapshot(ctx, r, candidate, head)
	if err != nil {
		return SyncResult{}, err
	}
	return s.finalizeSnapshot(ctx, r, st, snap, nil)
}

func (s *Service) operationCandidate(ctx context.Context, r repository.Reader, st index.State, trusted *repository.Snapshot) (repository.Snapshot, error) {
	p := st.Publication
	if p == nil {
		return repository.Snapshot{}, fmt.Errorf("%w: missing publication journal", domain.ErrRepositoryCorrupt)
	}
	var base repository.Snapshot
	var err error
	if trusted != nil {
		base = *trusted
	} else {
		base, err = repository.ReadSnapshot(ctx, r, p.BaseHead)
		if err != nil {
			return repository.Snapshot{}, err
		}
	}
	if base.Head != p.BaseHead {
		return repository.Snapshot{}, fmt.Errorf("%w: journal base differs", domain.ErrRepositoryCorrupt)
	}
	candidate, err := repository.ReadSnapshot(ctx, r, p.CandidateHead)
	if err != nil {
		return repository.Snapshot{}, err
	}
	commit, err := r.Commit(ctx, p.CandidateHead)
	if err != nil {
		return repository.Snapshot{}, err
	}
	if len(commit.Parents) != 1 || commit.Parents[0] != p.BaseHead || string(candidate.Tree) != p.CandidateTree {
		return repository.Snapshot{}, fmt.Errorf("%w: operation candidate has an unexpected shape", domain.ErrRepositoryCorrupt)
	}
	if err = sameRepository(st, candidate); err != nil {
		return repository.Snapshot{}, err
	}
	switch p.Operation {
	case migrationObjectsOperation, migrationMetadataOperation:
		var plan migrationPlan
		var found bool
		plan, found, err = s.readMigrationPlan(ctx)
		if err == nil && !found {
			err = fmt.Errorf("%w: migration journal has no durable mapping", domain.ErrRepositoryCorrupt)
		}
		if err == nil {
			var updates map[domain.AssetID]migrationUpdate
			updates, err = migrationUpdates(base, plan)
			if err == nil && p.Operation == migrationObjectsOperation {
				err = validateMigrationObjects(ctx, r, base, candidate, updates)
			} else if err == nil {
				err = validateMigrationMetadata(ctx, r, base, candidate, updates)
			}
			if err == nil {
				err = verifyMigrationOperationProofs(ctx, r, base, candidate, updates)
			}
		}
	case migrationPruneOperation:
		var plan migrationPlan
		var found bool
		plan, found, err = s.readMigrationPlan(ctx)
		if err == nil && !found {
			err = fmt.Errorf("%w: prune journal has no durable mapping", domain.ErrRepositoryCorrupt)
		}
		if err == nil {
			var retention []byte
			retention, err = retentionForPrune(ctx, r, base, base.Manifest.ID, plan)
			if err == nil {
				err = validatePruneCandidate(ctx, r, base, candidate, planObjects(base, plan), retention)
			}
		}
	default:
		err = fmt.Errorf("%w: unknown publication operation %q", domain.ErrRepositoryCorrupt, p.Operation)
	}
	if err != nil {
		return repository.Snapshot{}, err
	}
	return candidate, nil
}
