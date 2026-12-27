package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/Eurekaimer/TOUKO/internal/domain"
	"github.com/Eurekaimer/TOUKO/internal/repository"
)

// Publication journal operations owned by migration. Ordinary commits leave
// Operation empty; recovery branches on these values instead of rebuilding a
// staged batch that migration never creates.
const (
	migrationObjectsOperation  = "migrate_objects"
	migrationMetadataOperation = "migrate_metadata"
	migrationPruneOperation    = "prune_objects"

	migrationPlanVersion = 1
)

// MigrateItem records one asset's old and new location plus the public URLs the
// operator has to rewrite. It is written to migration/url-mapping.{csv,json}.
type MigrateAlias struct {
	Path   string `json:"path"`
	GitHub string `json:"github_url,omitempty"`
	R2     string `json:"r2_url,omitempty"`
}

type MigrateItem struct {
	AssetID   string `json:"asset_id"`
	OldPath   string `json:"old_path"`
	NewPath   string `json:"new_path"`
	OldGitHub string `json:"old_github_url,omitempty"`
	NewGitHub string `json:"new_github_url,omitempty"`
	OldR2     string `json:"old_r2_url,omitempty"`
	NewR2     string `json:"new_r2_url,omitempty"`
	SHA256    string `json:"sha256,omitempty"`
	SizeBytes int64  `json:"size_bytes"`
	Status    string `json:"status"`
	Error     string `json:"error,omitempty"`
	// Aliases are older public paths for the same bytes. They are expanded into
	// extra mapping rows so link rewriting does not miss a previously used URL.
	Aliases []MigrateAlias `json:"aliases,omitempty"`
}

type MigrateResult struct {
	Head       domain.RepositoryHead `json:"head"`
	DryRun     bool                  `json:"dry_run"`
	Prune      bool                  `json:"prune"`
	Migrated   int                   `json:"migrated"`
	Unchanged  int                   `json:"unchanged"`
	Failed     int                   `json:"failed"`
	Pruned     int                   `json:"pruned"`
	R2Retained int                   `json:"r2_retained,omitempty"`
	Items      []MigrateItem         `json:"items"`
	Cloudflare *CloudflareResult     `json:"cloudflare,omitempty"`
}

// migrationPlan is the durable exact old→new mapping. Prune and every later R2
// reconciliation consume it, so custom old paths and shared legacy objects are
// handled without guessing from current metadata.
type migrationPlan struct {
	Version      int                 `json:"version"`
	RepositoryID string              `json:"repository_id"`
	Items        []migrationPlanItem `json:"items"`
}

type migrationPlanItem struct {
	AssetID   string               `json:"asset_id"`
	Namespace domain.Namespace     `json:"namespace"`
	OldPath   string               `json:"old_path"`
	NewPath   string               `json:"new_path"`
	Object    domain.ContentObject `json:"object"`
	// PriorPaths are older aliases superseded by an earlier migration of the
	// same asset. They are never published and are kept only so prune and R2
	// retention keep honoring URLs that predate this run.
	PriorPaths []string `json:"prior_paths,omitempty"`
	// SHA256 and Blob preserve the exact source proof across recovery. SHA256
	// is empty only when the asset was recorded without a digest; Blob then
	// carries the immutable Git identity instead.
	SHA256 string `json:"sha256"`
	Blob   string `json:"blob"`
}

// migrationUpdate is the exact move of one asset: the bytes at FromPath must
// be re-published at ToPath without another upload.
type migrationUpdate struct {
	AssetID  domain.AssetID
	FromPath string
	ToPath   string
	Item     migrationPlanItem
}

type migrationProof struct {
	SHA256 string
	Blob   string
}

// migrationAnalysis is the read-only view of what a migration run would do.
type migrationAnalysis struct {
	items       []MigrateItem
	planItems   []migrationPlanItem
	assets      []domain.Asset
	oldEntries  map[domain.AssetID]repository.GitEntry
	changed     map[domain.AssetID]bool
	missing     map[domain.AssetID]bool
	updates     map[domain.AssetID]migrationUpdate
	needObjects bool
	needMeta    bool
}

// MigratePaths rewrites every managed legacy asset to its root timestamp name
// in two published phases. Phase one adds the new object entries while metadata
// still points at the old paths; phase two switches metadata in one commit.
// Old objects and old URLs therefore survive every failure, and only prune can
// remove the exact entries recorded in the durable migration plan. Assets
// that already use a timestamp name keep their current path.
func (s *Service) MigratePaths(ctx context.Context, r repository.Git, dryRun, prune bool) (MigrateResult, error) {
	unlock, err := s.Lock(ctx)
	if err != nil {
		return MigrateResult{}, err
	}
	defer unlock()
	st, err := s.Store.Load(ctx)
	if err != nil {
		return MigrateResult{}, err
	}
	if err = mutable(st); err != nil {
		return MigrateResult{}, err
	}
	// Migration is not a user batch. Refuse instead of replacing or clearing
	// staged work that a later commit still owns.
	if len(st.Changes) > 0 {
		return MigrateResult{}, &domain.ConflictError{Base: st.BaseHead, Remote: st.Head, Reason: "staged_changes"}
	}
	head, err := r.Head(ctx)
	if err != nil {
		return MigrateResult{}, err
	}
	if head != st.Head {
		return MigrateResult{}, &domain.ConflictError{Base: st.Head, Remote: head, Reason: "head_changed"}
	}
	base, err := repository.ReadSnapshot(ctx, r, head)
	if err != nil {
		return MigrateResult{}, err
	}
	if err = sameRepository(st, base); err != nil {
		return MigrateResult{}, err
	}
	location, locationErr := s.Location(ctx)
	if locationErr != nil {
		if _, statErr := os.Stat(filepath.Join(s.Dir, "config.json")); !errors.Is(statErr, os.ErrNotExist) {
			return MigrateResult{}, locationErr
		}
	}
	cfg, err := s.CloudflareConfig(ctx)
	if err != nil {
		return MigrateResult{}, err
	}
	helpers := urlBuilder{location: location, r2Base: cfg.PublicBaseURL}
	analysis, err := s.analyzeMigration(ctx, r, base, helpers)
	if err != nil {
		return MigrateResult{}, err
	}
	result := MigrateResult{Head: head, DryRun: dryRun, Prune: prune, Items: analysis.items}
	if prune {
		// Prune is a separate, explicitly destructive step. Never mix it with a
		// metadata switch that has not been verified yet.
		if analysis.needObjects || analysis.needMeta {
			return result, fmt.Errorf("%w: prune requires every managed asset to use its timestamp name; run migrate paths first", domain.ErrConflict)
		}
		return s.pruneObjects(ctx, r, st, base, result, dryRun)
	}
	if dryRun {
		for i := range result.Items {
			if result.Items[i].Status == "planned" {
				result.Items[i].Status = "would_migrate"
				result.Migrated++
			} else {
				result.Unchanged++
			}
		}
		return result, nil
	}
	if len(analysis.planItems) > 0 {
		merged, err := s.mergeMigrationPlan(ctx, st.Manifest.ID, analysis.planItems)
		if err != nil {
			return result, err
		}
		if err = s.writeMigrationPlan(ctx, merged); err != nil {
			return result, err
		}
	}
	if analysis.needObjects {
		base, err = s.publishMigrationObjects(ctx, r, st, base, analysis)
		if err != nil {
			return result, err
		}
		head = base.Head
		result.Head = head
		// Re-derive the plan from the authoritative snapshot; a concurrent
		// descendant must not be silently mixed into the metadata switch.
		analysis, err = s.analyzeMigration(ctx, r, base, helpers)
		if err != nil {
			return result, err
		}
		if analysis.needObjects {
			return result, &domain.ConflictError{Base: head, Remote: head, Reason: "head_changed"}
		}
		result.Items = analysis.items
	}
	if analysis.needMeta {
		// New GitHub objects are visible after phase one. Do not expose metadata
		// until the exact public targets and the R2 mirror can be read back.
		targets := analysis.changedAssets()
		if base.Manifest.FormatVersion != 3 {
			targets = analysis.targetAssets()
		}
		mirror, verifyErr := s.verifyMigrationTargets(ctx, r, base, targets, location, cfg)
		result.Cloudflare = mirror
		if verifyErr != nil {
			return result, verifyErr
		}
		base, err = s.publishMigrationMetadata(ctx, r, st, base, analysis)
		if err != nil {
			return result, err
		}
		head = base.Head
		result.Head = head
	}
	published, err := repository.ReadSnapshot(ctx, r, result.Head)
	if err != nil {
		return result, err
	}
	if err = s.verifyPublishedTargets(ctx, r, published, analysis); err != nil {
		return result, err
	}
	result.Items = analysis.items
	for i := range result.Items {
		if result.Items[i].Status != "planned" {
			result.Unchanged++
			continue
		}
		result.Items[i].Status = "migrated"
		result.Migrated++
	}
	// A rerun with no metadata work still re-checks published targets: GitHub
	// bytes when the backend has public URLs and, when enabled, a partial R2
	// mirror that an earlier failure left behind.
	if !analysis.needMeta && !analysis.needObjects && (cfg.Enabled || location.Backend == "github") {
		mirror, verifyErr := s.verifyMigrationTargets(ctx, r, published, analysis.assets, location, cfg)
		result.Cloudflare = mirror
		if verifyErr != nil {
			return result, verifyErr
		}
	}
	return result, nil
}

// changedAssets returns the assets whose object must be published at a new
// path before metadata switches. Each copy carries its target in Path so the
// Cloudflare bridge mirrors the exact destination.
func (a migrationAnalysis) changedAssets() []domain.Asset {
	out := make([]domain.Asset, 0, len(a.changed))
	for _, asset := range a.assets {
		if a.changed[asset.ID] {
			asset.Path = a.updates[asset.ID].ToPath
			out = append(out, asset)
		}
	}
	return out
}

// targetAssets returns every asset with its final path in Path. Verification
// of a full gallery needs the destinations, not the metadata that is about to
// be replaced.
func (a migrationAnalysis) targetAssets() []domain.Asset {
	out := make([]domain.Asset, 0, len(a.assets))
	for _, asset := range a.assets {
		if update, ok := a.updates[asset.ID]; ok {
			asset.Path = update.ToPath
		}
		out = append(out, asset)
	}
	return out
}

func (s *Service) analyzeMigration(ctx context.Context, r repository.Reader, base repository.Snapshot, helpers urlBuilder) (migrationAnalysis, error) {
	a := migrationAnalysis{
		items:      []MigrateItem{},
		planItems:  []migrationPlanItem{},
		oldEntries: make(map[domain.AssetID]repository.GitEntry),
		changed:    make(map[domain.AssetID]bool),
		missing:    make(map[domain.AssetID]bool),
		updates:    make(map[domain.AssetID]migrationUpdate),
	}
	plan, found, err := s.readMigrationPlan(ctx)
	if err != nil {
		return a, err
	}
	planByID := make(map[domain.AssetID]migrationPlanItem)
	if found {
		if plan.RepositoryID != base.Manifest.ID.String() {
			return a, fmt.Errorf("%w: migration mapping belongs to another repository", domain.ErrConflict)
		}
		for _, item := range plan.Items {
			id, err := domain.ParseAssetID(item.AssetID)
			if err != nil {
				return a, fmt.Errorf("%w: invalid migration mapping asset id", domain.ErrRepositoryCorrupt)
			}
			planByID[id] = item
		}
	}
	ids := make([]domain.AssetID, 0, len(base.Assets))
	for id := range base.Assets {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i].String() < ids[j].String() })
	if base.Manifest.FormatVersion != 3 {
		// Older clients could delete legacy R2 keys. Any run is the right moment
		// to install the barrier, even when no path moves.
		a.needMeta = true
	}
	targets := make(map[domain.AssetID]string, len(ids))
	reserved := make(map[string]domain.AssetID, len(ids))
	// Timestamp names are final. Reserve them first so a generated filename can
	// never collide with a live asset.
	for _, id := range ids {
		asset := base.Assets[id]
		a.assets = append(a.assets, asset)
		if !repository.IsTimestampObjectPath(asset.Path, asset.Object.Ext) {
			continue
		}
		if other, ok := reserved[asset.Path]; ok && other != id {
			return a, fmt.Errorf("%w: two assets share target path %s", domain.ErrRepositoryCorrupt, asset.Path)
		}
		reserved[asset.Path] = id
		targets[id] = asset.Path
	}
	// Assign one deterministic root filename per legacy placement.
	for _, id := range ids {
		if _, final := targets[id]; final {
			continue
		}
		asset := base.Assets[id]
		oldPath, managed, err := migrationSourcePath(asset)
		if err != nil {
			return a, err
		}
		if !managed {
			targets[id] = asset.Path
			continue
		}
		source, hasSource := entryAt(base.Entries, oldPath)
		target := ""
		if planned, ok := planByID[id]; ok &&
			planned.Namespace == asset.Namespace && planned.Object == asset.Object &&
			planned.OldPath == oldPath &&
			repository.IsTimestampObjectPath(planned.NewPath, asset.Object.Ext) &&
			migrationTargetAvailable(planned.NewPath, id, reserved, base.Entries, source, hasSource) {
			// An interrupted run already recorded this exact target.
			target = planned.NewPath
		}
		if target == "" {
			target, err = migrationTimestampTarget(asset, id, reserved, base.Entries, source, hasSource)
			if err != nil {
				return a, err
			}
		}
		if other, ok := reserved[target]; ok && other != id {
			return a, fmt.Errorf("%w: two assets share target path %s", domain.ErrRepositoryCorrupt, target)
		}
		reserved[target] = id
		targets[id] = target
	}
	for _, id := range ids {
		asset := base.Assets[id]
		target := targets[id]
		planned, hasPlan := planByID[id]
		if hasPlan && (planned.Namespace != asset.Namespace || planned.Object != asset.Object) {
			return a, fmt.Errorf("%w: migration mapping does not match asset %s", domain.ErrConflict, id)
		}
		item := MigrateItem{
			AssetID: asset.ID.String(), OldPath: target, NewPath: target,
			SizeBytes: asset.Object.Size, Status: "unchanged", SHA256: objectSHA(asset.Object),
		}
		if asset.Path != target {
			oldPath := repository.ObjectPath(asset)
			if hasPlan && planned.OldPath != oldPath && planned.NewPath != asset.Path {
				return a, fmt.Errorf("%w: migration mapping records old path %s for asset %s, but metadata uses %s", domain.ErrConflict, planned.OldPath, id, oldPath)
			}
			source, ok := entryAt(base.Entries, oldPath)
			if !ok {
				return a, fmt.Errorf("%w: base object %s is missing", domain.ErrRepositoryCorrupt, oldPath)
			}
			if err := checkBlobEntry(source, asset.Object.Size); err != nil {
				return a, err
			}
			proof, err := sourceProof(ctx, r, source, asset.Object)
			if err != nil {
				return a, err
			}
			// The row reports the oldest URL this asset ever had so an operator
			// rewriting documents does not miss the link that is actually out
			// there; immediate source aliases are kept in the plan.
			item.OldPath = migrationEarliestPath(planned, hasPlan, oldPath)
			plannedItem := migrationPlanItem{
				AssetID: id.String(), Namespace: asset.Namespace, OldPath: oldPath, NewPath: target,
				Object: asset.Object, PriorPaths: migrationPriorPaths(planned, hasPlan, oldPath),
				SHA256: proof.SHA256, Blob: proof.Blob,
			}
			item.SHA256 = proof.SHA256
			a.oldEntries[id] = source
			a.changed[id] = true
			a.planItems = append(a.planItems, plannedItem)
			a.updates[id] = migrationUpdate{AssetID: id, FromPath: oldPath, ToPath: target, Item: plannedItem}
			if existing, ok := entryAt(base.Entries, target); ok {
				// A resumed phase one must reuse the exact same immutable blob.
				// Same-size wrong bytes are never accepted as a completed target.
				if err := checkBlobEntry(existing, asset.Object.Size); err != nil {
					return a, err
				}
				if existing.SHA != source.SHA {
					return a, fmt.Errorf("%w: target path %s is occupied by different bytes", domain.ErrConflict, target)
				}
			} else {
				a.missing[id] = true
				a.needObjects = true
			}
			a.needMeta = true
			item.Status = "planned"
		} else if hasPlan {
			// A resumed run whose metadata already points at the timestamp name
			// reconstructs the original row from the durable mapping.
			if planned.NewPath != target {
				return a, fmt.Errorf("%w: migration mapping does not match asset %s", domain.ErrConflict, id)
			}
			if earliest := migrationEarliestPath(planned, true, target); earliest != target {
				item.OldPath = earliest
				item.Status = "migrated"
			}
		}
		item.OldGitHub, item.NewGitHub = helpers.github(item.OldPath), helpers.github(item.NewPath)
		item.OldR2, item.NewR2 = helpers.r2(item.OldPath), helpers.r2(item.NewPath)
		aliases := []string{item.OldPath}
		if a.changed[id] {
			aliases = append(aliases, repository.ObjectPath(asset))
		}
		if hasPlan {
			aliases = append(aliases, planned.OldPath)
			aliases = append(aliases, planned.PriorPaths...)
		}
		seenAliases := make(map[string]bool, len(aliases))
		for _, alias := range aliases {
			if alias == "" || alias == target || seenAliases[alias] {
				continue
			}
			seenAliases[alias] = true
			item.Aliases = append(item.Aliases, MigrateAlias{Path: alias, GitHub: helpers.github(alias), R2: helpers.r2(alias)})
		}
		a.items = append(a.items, item)
	}
	return a, nil
}

// migrationSourcePath reports the current placement and whether its filename
// still needs a timestamp.
func migrationSourcePath(asset domain.Asset) (string, bool, error) {
	if asset.Path == "" {
		if !asset.Object.HasHash() {
			return "", false, fmt.Errorf("%w: asset %s has neither a path nor a SHA-256", domain.ErrRepositoryCorrupt, asset.ID)
		}
		return repository.LegacyObjectPath(asset.Namespace, asset.Object), true, nil
	}
	return asset.Path, !repository.IsTimestampObjectPath(asset.Path, asset.Object.Ext), nil
}

// migrationTargetAvailable accepts a planned or generated filename only when no
// other asset owns it and the tree either has no entry there or already holds
// this asset's exact source blob (a resumed phase one).
func migrationTargetAvailable(candidate string, id domain.AssetID, reserved map[string]domain.AssetID, entries []repository.GitEntry, source repository.GitEntry, hasSource bool) bool {
	if candidate == "" {
		return false
	}
	if other, ok := reserved[candidate]; ok && other != id {
		return false
	}
	entry, exists := entryAt(entries, candidate)
	if !exists {
		return true
	}
	return hasSource && entry.Type == "blob" && entry.SHA == source.SHA && entry.Size == source.Size
}

const migrationTimestampAttempts = 10_000

// migrationTimestampTarget derives the root filename from the asset's creation
// time plus a stable collision suffix. An occupied path with different bytes is
// never clobbered; the next suffix is tried instead.
func migrationTimestampTarget(asset domain.Asset, id domain.AssetID, reserved map[string]domain.AssetID, entries []repository.GitEntry, source repository.GitEntry, hasSource bool) (string, error) {
	at := asset.CreatedAt.UTC()
	if at.IsZero() {
		return "", fmt.Errorf("%w: asset %s has no creation time", domain.ErrRepositoryCorrupt, id)
	}
	for collision := range migrationTimestampAttempts {
		candidate := repository.TimestampObjectPath(at, asset.Object.Ext, collision)
		if migrationTargetAvailable(candidate, id, reserved, entries, source, hasSource) {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("%w: no free timestamp path for asset %s", domain.ErrConflict, id)
}

// migrationPriorPaths keeps every older alias the durable mapping recorded, so
// prune and R2 retention still honor links that predate this run.
func migrationPriorPaths(planned migrationPlanItem, ok bool, current string) []string {
	if !ok {
		return nil
	}
	out := make([]string, 0, len(planned.PriorPaths)+1)
	seen := make(map[string]bool, len(planned.PriorPaths)+1)
	appendPath := func(p string) {
		if p == "" || p == current || seen[p] {
			return
		}
		seen[p] = true
		out = append(out, p)
	}
	for _, p := range planned.PriorPaths {
		appendPath(p)
	}
	appendPath(planned.OldPath)
	if len(out) == 0 {
		return nil
	}
	return out
}

func migrationEarliestPath(planned migrationPlanItem, ok bool, fallback string) string {
	if !ok {
		return fallback
	}
	if len(planned.PriorPaths) > 0 {
		return planned.PriorPaths[0]
	}
	if planned.OldPath != "" {
		return planned.OldPath
	}
	return fallback
}

// mergeMigrationPriorPaths folds a superseded mapping into its replacement
// without dropping any URL an earlier run promised.
func mergeMigrationPriorPaths(item, previous migrationPlanItem) []string {
	out := make([]string, 0, len(item.PriorPaths)+len(previous.PriorPaths)+1)
	seen := make(map[string]bool, len(item.PriorPaths)+len(previous.PriorPaths)+1)
	appendPath := func(p string) {
		if p == "" || p == item.NewPath || p == item.OldPath || seen[p] {
			return
		}
		seen[p] = true
		out = append(out, p)
	}
	for _, prior := range item.PriorPaths {
		appendPath(prior)
	}
	for _, prior := range previous.PriorPaths {
		appendPath(prior)
	}
	appendPath(previous.OldPath)
	if len(out) == 0 {
		return nil
	}
	return out
}
