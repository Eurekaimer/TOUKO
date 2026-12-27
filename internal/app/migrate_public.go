package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/Eurekaimer/TOUKO/internal/atomicfile"
	"github.com/Eurekaimer/TOUKO/internal/domain"
	toukoimage "github.com/Eurekaimer/TOUKO/internal/image"
	"github.com/Eurekaimer/TOUKO/internal/repository"
)

// ---------------------------------------------------------------------------
// Public target verification.

func verifyPublicObject(ctx context.Context, raw string, object domain.ContentObject) error {
	var last error
	for attempt := range 3 {
		if attempt > 0 {
			timer := time.NewTimer(time.Duration(attempt) * 500 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return fmt.Errorf("%w: %v", domain.ErrDeliveryUnavailable, ctx.Err())
			case <-timer.C:
			}
		}
		last = fetchPublicObject(ctx, raw, object)
		if last == nil {
			return nil
		}
	}
	return fmt.Errorf("%w: %s: %v", domain.ErrDeliveryUnavailable, raw, last)
}

func fetchPublicObject(ctx context.Context, raw string, object domain.ContentObject) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept-Encoding", "identity")
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %s", resp.Status)
	}
	body := io.LimitReader(resp.Body, object.Size+1)
	if !object.HasHash() {
		// No digest was recorded. Verify the declared size, format and
		// dimensions; a zero hash is never compared as an observed digest.
		if err := toukoimage.VerifyDescription(ctx, body, object); err != nil {
			return err
		}
		return nil
	}
	digest := sha256.New()
	size, err := io.Copy(digest, body)
	if err != nil {
		return err
	}
	if size != object.Size {
		return fmt.Errorf("size %d, want %d", size, object.Size)
	}
	if !bytes.Equal(digest.Sum(nil), object.Hash[:]) {
		return fmt.Errorf("sha256 differs")
	}
	return nil
}

// migrationRetentionPath is committed with prune so every workspace/device
// observes the same R2 retention set. It is not asset metadata and readSnapshot
// ignores it.
const migrationRetentionPath = ".touko/migration-retained.json"

type migrationRetention struct {
	Version      int      `json:"version"`
	RepositoryID string   `json:"repository_id"`
	Keys         []string `json:"keys"`
}

func encodeMigrationRetention(repositoryID domain.RepositoryID, keys []string) ([]byte, error) {
	keys = uniqueSorted(append([]string(nil), keys...))
	data, err := json.MarshalIndent(migrationRetention{Version: 1, RepositoryID: repositoryID.String(), Keys: keys}, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

func snapshotRetentionKeys(ctx context.Context, r repository.Reader, snap repository.Snapshot, repositoryID domain.RepositoryID) (map[string]bool, error) {
	out := make(map[string]bool)
	entry, ok := entryAt(snap.Entries, migrationRetentionPath)
	if !ok {
		return out, nil
	}
	if entry.Type != "blob" || entry.Mode != "100644" || entry.Size < 0 || entry.Size > 1<<20 {
		return nil, fmt.Errorf("%w: invalid migration retention entry", domain.ErrRepositoryCorrupt)
	}
	body, err := r.OpenBlob(ctx, repository.BlobID(entry.SHA))
	if err != nil {
		return nil, err
	}
	data, readErr := io.ReadAll(io.LimitReader(body, 1<<20+1))
	closeErr := body.Close()
	if readErr != nil {
		return nil, readErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	var retention migrationRetention
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&retention); err != nil {
		return nil, fmt.Errorf("%w: invalid migration retention: %v", domain.ErrRepositoryCorrupt, err)
	}
	if retention.Version != 1 || (retention.RepositoryID != "" && retention.RepositoryID != repositoryID.String()) {
		return nil, fmt.Errorf("%w: migration retention belongs to another repository", domain.ErrRepositoryCorrupt)
	}
	for _, key := range retention.Keys {
		if err := domain.ValidateRepositoryPath(key); err != nil {
			return nil, fmt.Errorf("%w: retention key: %v", domain.ErrRepositoryCorrupt, err)
		}
		out[key] = true
	}
	return out, nil
}

// retainedR2Keys is deliberately conservative and cross-device: any blob that
// still exists in the authoritative tree is retained, and the committed prune
// marker protects paths removed from Git. The local plan is an extra guard.
func (s *Service) retainedR2Keys(ctx context.Context, r repository.Reader, snap repository.Snapshot) (map[string]bool, error) {
	out, err := snapshotRetentionKeys(ctx, r, snap, snap.Manifest.ID)
	if err != nil {
		return nil, err
	}
	for _, entry := range snap.Entries {
		if entry.Type == "blob" {
			out[entry.Path] = true
		}
	}
	plan, found, err := s.readMigrationPlan(ctx)
	if err != nil {
		return nil, err
	}
	if found {
		for _, item := range plan.Items {
			if item.OldPath != item.NewPath {
				out[item.OldPath] = true
			}
			for _, prior := range item.PriorPaths {
				out[prior] = true
			}
		}
	}
	return out, nil
}

func retentionForPrune(ctx context.Context, r repository.Reader, base repository.Snapshot, repositoryID domain.RepositoryID, plan migrationPlan) ([]byte, error) {
	keys, err := snapshotRetentionKeys(ctx, r, base, repositoryID)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(keys)+len(plan.Items))
	for key := range keys {
		out = append(out, key)
	}
	for _, item := range plan.Items {
		out = append(out, item.OldPath)
		out = append(out, item.PriorPaths...)
	}
	if len(out) == 0 {
		return nil, nil
	}
	return encodeMigrationRetention(repositoryID, out)
}

// ---------------------------------------------------------------------------
// Durable migration plan.

func (s *Service) migrationPlanPath() string {
	return filepath.Join(s.Dir, "migration", "plan.json")
}

func (s *Service) readMigrationPlan(ctx context.Context) (migrationPlan, bool, error) {
	if err := ctx.Err(); err != nil {
		return migrationPlan{}, false, err
	}
	data, err := os.ReadFile(s.migrationPlanPath())
	if errors.Is(err, os.ErrNotExist) {
		return migrationPlan{Version: migrationPlanVersion, Items: []migrationPlanItem{}}, false, nil
	}
	if err != nil {
		return migrationPlan{}, false, err
	}
	var plan migrationPlan
	if err = json.Unmarshal(data, &plan); err != nil {
		return migrationPlan{}, false, fmt.Errorf("%w: invalid migration mapping: %v", domain.ErrRepositoryCorrupt, err)
	}
	if err = validateMigrationPlan(plan); err != nil {
		return migrationPlan{}, false, err
	}
	return plan, true, nil
}

func validateMigrationPlan(plan migrationPlan) error {
	if plan.Version != migrationPlanVersion {
		return fmt.Errorf("%w: unsupported migration mapping version %d", domain.ErrRepositoryCorrupt, plan.Version)
	}
	if _, err := domain.ParseRepositoryID(plan.RepositoryID); err != nil {
		return fmt.Errorf("%w: invalid migration mapping repository id", domain.ErrRepositoryCorrupt)
	}
	seen := make(map[string]bool, len(plan.Items))
	for _, item := range plan.Items {
		id, err := domain.ParseAssetID(item.AssetID)
		if err != nil {
			return fmt.Errorf("%w: invalid migration mapping asset id", domain.ErrRepositoryCorrupt)
		}
		if seen[item.AssetID] {
			return fmt.Errorf("%w: duplicate migration mapping for %s", domain.ErrRepositoryCorrupt, item.AssetID)
		}
		seen[item.AssetID] = true
		if err := domain.ValidateRepositoryPath(item.OldPath); err != nil {
			return fmt.Errorf("%w: %v", domain.ErrRepositoryCorrupt, err)
		}
		if err := domain.ValidateRepositoryPath(item.NewPath); err != nil {
			return fmt.Errorf("%w: %v", domain.ErrRepositoryCorrupt, err)
		}
		if string(item.Namespace) == "" || item.OldPath == item.NewPath {
			return fmt.Errorf("%w: inconsistent migration mapping for %s", domain.ErrRepositoryCorrupt, item.AssetID)
		}
		// New mappings use the readable root timestamp name. Earlier timestamp
		// and asset-id mappings stay readable so a resumed run can finish and
		// their old aliases keep protecting R2 keys.
		if !repository.IsTimestampObjectPath(item.NewPath, item.Object.Ext) &&
			!repository.IsLegacyTimestampObjectPath(item.NewPath, item.Object.Ext) &&
			item.NewPath != repository.AssetObjectPath(item.Namespace, id, item.Object.Ext) {
			return fmt.Errorf("%w: inconsistent migration mapping for %s", domain.ErrRepositoryCorrupt, item.AssetID)
		}
		if err := item.Object.Validate(); err != nil {
			return fmt.Errorf("%w: migration mapping object: %v", domain.ErrRepositoryCorrupt, err)
		}
		if item.Object.HasHash() {
			if item.SHA256 != item.Object.Hash.String() {
				return fmt.Errorf("%w: migration mapping for %s has an inconsistent source proof", domain.ErrRepositoryCorrupt, item.AssetID)
			}
		} else if item.SHA256 != "" {
			return fmt.Errorf("%w: migration mapping for %s has an inconsistent source proof", domain.ErrRepositoryCorrupt, item.AssetID)
		}
		if item.Blob == "" {
			return fmt.Errorf("%w: migration mapping for %s has no source proof", domain.ErrRepositoryCorrupt, item.AssetID)
		}
		if item.SHA256 != "" {
			if len(item.SHA256) != 64 {
				return fmt.Errorf("%w: migration mapping for %s has an invalid source proof", domain.ErrRepositoryCorrupt, item.AssetID)
			}
			if _, err := hex.DecodeString(item.SHA256); err != nil {
				return fmt.Errorf("%w: migration mapping for %s has an invalid source proof", domain.ErrRepositoryCorrupt, item.AssetID)
			}
		}
		seenPrior := make(map[string]bool, len(item.PriorPaths))
		for _, prior := range item.PriorPaths {
			if err := domain.ValidateRepositoryPath(prior); err != nil {
				return fmt.Errorf("%w: %v", domain.ErrRepositoryCorrupt, err)
			}
			if prior == item.NewPath || prior == item.OldPath || seenPrior[prior] {
				return fmt.Errorf("%w: inconsistent migration mapping for %s", domain.ErrRepositoryCorrupt, item.AssetID)
			}
			seenPrior[prior] = true
		}
	}
	return nil
}

func (s *Service) mergeMigrationPlan(ctx context.Context, repositoryID domain.RepositoryID, additions []migrationPlanItem) (migrationPlan, error) {
	existing, found, err := s.readMigrationPlan(ctx)
	if err != nil {
		return migrationPlan{}, err
	}
	if !found {
		existing = migrationPlan{Version: migrationPlanVersion}
	}
	if existing.RepositoryID != "" && existing.RepositoryID != repositoryID.String() {
		return migrationPlan{}, fmt.Errorf("%w: migration mapping belongs to another repository", domain.ErrConflict)
	}
	existing.RepositoryID = repositoryID.String()
	items := make(map[string]migrationPlanItem, len(existing.Items)+len(additions))
	for _, item := range existing.Items {
		items[item.AssetID] = item
	}
	for _, item := range additions {
		if previous, ok := items[item.AssetID]; ok {
			if previous.Object != item.Object || previous.Namespace != item.Namespace {
				return migrationPlan{}, fmt.Errorf("%w: migration mapping for %s changed identity", domain.ErrConflict, item.AssetID)
			}
			// Never lose an older alias when this run supersedes its target.
			item.PriorPaths = mergeMigrationPriorPaths(item, previous)
		}
		items[item.AssetID] = item
	}
	merged := migrationPlan{Version: migrationPlanVersion, RepositoryID: existing.RepositoryID, Items: make([]migrationPlanItem, 0, len(items))}
	for _, item := range items {
		merged.Items = append(merged.Items, item)
	}
	sort.Slice(merged.Items, func(i, j int) bool { return merged.Items[i].AssetID < merged.Items[j].AssetID })
	if err = validateMigrationPlan(merged); err != nil {
		return migrationPlan{}, err
	}
	return merged, nil
}

func (s *Service) writeMigrationPlan(ctx context.Context, plan migrationPlan) error {
	if err := validateMigrationPlan(plan); err != nil {
		return err
	}
	dir := filepath.Dir(s.migrationPlanPath())
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(plan, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.Write(ctx, s.migrationPlanPath(), append(data, '\n'), 0o600)
}
