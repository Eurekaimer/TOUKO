package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"

	"github.com/Eurekaimer/TOUKO/internal/atomicfile"
	"github.com/Eurekaimer/TOUKO/internal/delivery"
	"github.com/Eurekaimer/TOUKO/internal/domain"
	"github.com/Eurekaimer/TOUKO/internal/repository"
)

// ---------------------------------------------------------------------------
// Shared helpers.

func sourceProof(ctx context.Context, r repository.Reader, entry repository.GitEntry, object domain.ContentObject) (migrationProof, error) {
	if err := checkBlobEntry(entry, object.Size); err != nil {
		return migrationProof{}, err
	}
	if object.HasHash() {
		if err := repository.VerifyObject(ctx, r, repository.BlobID(entry.SHA), object); err != nil {
			return migrationProof{}, err
		}
		return migrationProof{SHA256: object.Hash.String(), Blob: entry.SHA}, nil
	}
	// No digest was recorded. Verify the image description and keep the
	// immutable Git blob id as the proof; a missing digest is never compared as
	// a zero digest.
	if err := repository.VerifyObject(ctx, r, repository.BlobID(entry.SHA), object); err != nil {
		return migrationProof{}, err
	}
	return migrationProof{Blob: entry.SHA}, nil
}

func blobSHA256(ctx context.Context, r repository.Reader, entry repository.GitEntry) (string, error) {
	body, err := r.OpenBlob(ctx, repository.BlobID(entry.SHA))
	if err != nil {
		return "", err
	}
	digest := sha256.New()
	size, err := io.Copy(digest, io.LimitReader(body, entry.Size+1))
	closeErr := body.Close()
	if err != nil {
		return "", err
	}
	if closeErr != nil {
		return "", closeErr
	}
	if size != entry.Size {
		return "", fmt.Errorf("%w: blob %s size differs", domain.ErrRepositoryCorrupt, entry.Path)
	}
	return fmt.Sprintf("%x", digest.Sum(nil)), nil
}

func verifyEntrySHA256(ctx context.Context, r repository.Reader, entry repository.GitEntry, want string) error {
	got, err := blobSHA256(ctx, r, entry)
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("%w: blob %s bytes differ from the recorded source", domain.ErrRepositoryCorrupt, entry.Path)
	}
	return nil
}

func verifyMappedObject(ctx context.Context, r repository.Reader, entry repository.GitEntry, item migrationPlanItem) error {
	if err := checkBlobEntry(entry, item.Object.Size); err != nil {
		return err
	}
	if item.Blob == "" || entry.SHA != item.Blob {
		return fmt.Errorf("%w: mapped object %s is a different Git blob", domain.ErrRepositoryCorrupt, entry.Path)
	}
	if item.SHA256 != "" {
		if err := verifyEntrySHA256(ctx, r, entry, item.SHA256); err != nil {
			return err
		}
	}
	return repository.VerifyObject(ctx, r, repository.BlobID(entry.SHA), item.Object)
}

func checkBlobEntry(entry repository.GitEntry, size int64) error {
	if entry.Type != "blob" || (entry.Mode != "100644" && entry.Mode != "100755") || entry.Size != size {
		return fmt.Errorf("%w: invalid object entry %s", domain.ErrRepositoryCorrupt, entry.Path)
	}
	return nil
}

func verifyEntryObject(ctx context.Context, r repository.Reader, entry repository.GitEntry, object domain.ContentObject) error {
	if err := checkBlobEntry(entry, object.Size); err != nil {
		return err
	}
	return repository.VerifyObject(ctx, r, repository.BlobID(entry.SHA), object)
}

func entryBytes(ctx context.Context, r repository.Reader, entry repository.GitEntry) ([]byte, error) {
	if entry.Type != "blob" || entry.Size < 0 || entry.Size > 1<<20 {
		return nil, fmt.Errorf("%w: invalid metadata entry %s", domain.ErrRepositoryCorrupt, entry.Path)
	}
	body, err := r.OpenBlob(ctx, repository.BlobID(entry.SHA))
	if err != nil {
		return nil, err
	}
	data, readErr := io.ReadAll(io.LimitReader(body, entry.Size+1))
	closeErr := body.Close()
	if readErr != nil {
		return nil, readErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	if int64(len(data)) != entry.Size {
		return nil, fmt.Errorf("%w: metadata length differs at %s", domain.ErrRepositoryCorrupt, entry.Path)
	}
	return data, nil
}

func verifyEntryBytes(ctx context.Context, r repository.Reader, entry repository.GitEntry, want []byte) error {
	if err := checkBlobEntry(entry, int64(len(want))); err != nil {
		return err
	}
	data, err := entryBytes(ctx, r, entry)
	if err != nil {
		return err
	}
	if !bytes.Equal(data, want) {
		return fmt.Errorf("%w: metadata bytes differ at %s", domain.ErrRepositoryCorrupt, entry.Path)
	}
	return nil
}

func entryAt(entries []repository.GitEntry, path string) (repository.GitEntry, bool) {
	for _, entry := range entries {
		if entry.Path == path {
			return entry, true
		}
	}
	return repository.GitEntry{}, false
}

func sortedIDs(values map[domain.AssetID]bool) []domain.AssetID {
	out := make([]domain.AssetID, 0, len(values))
	for id := range values {
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out
}

func uniqueSorted(values []string) []string {
	sort.Strings(values)
	out := values[:0]
	for _, value := range values {
		if len(out) == 0 || out[len(out)-1] != value {
			out = append(out, value)
		}
	}
	return out
}

type urlBuilder struct {
	location repository.Location
	r2Base   string
}

func (b urlBuilder) github(objectPath string) string {
	url, err := delivery.BuildURL(b.location, objectPath, delivery.GitHub)
	if err != nil {
		return ""
	}
	return url
}

func (b urlBuilder) r2(objectPath string) string {
	if b.r2Base == "" {
		return ""
	}
	url, err := delivery.BuildCloudflareURL(b.r2Base, objectPath)
	if err != nil {
		return ""
	}
	return url
}

// urlMappingRows expands each asset's historical aliases into independent
// rows; the rewrite script matches one old path at a time.
func urlMappingRows(items []MigrateItem) []MigrateItem {
	rows := make([]MigrateItem, 0, len(items))
	for _, item := range items {
		seen := map[string]bool{}
		add := func(path, github, r2 string, primary bool) {
			if path == "" || seen[path] || (!primary && path == item.NewPath) {
				return
			}
			seen[path] = true
			row := item
			row.OldPath, row.OldGitHub, row.OldR2 = path, github, r2
			row.Aliases = nil
			rows = append(rows, row)
		}
		add(item.OldPath, item.OldGitHub, item.OldR2, true)
		for _, alias := range item.Aliases {
			add(alias.Path, alias.GitHub, alias.R2, false)
		}
	}
	return rows
}

// WriteURLMapping writes migration/url-mapping.csv and .json under dir. Both
// files are replaced atomically so a crash never leaves a half-written mapping.
func WriteURLMapping(ctx context.Context, dir string, items []MigrateItem) (string, string, error) {
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", err
	}
	csvPath := filepath.Join(dir, "url-mapping.csv")
	jsonPath := filepath.Join(dir, "url-mapping.json")
	rows := urlMappingRows(items)
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	header := []string{"asset_id", "old_path", "new_path", "old_github_url", "new_github_url", "old_r2_url", "new_r2_url", "size_bytes", "status", "error", "sha256"}
	if err := w.Write(header); err != nil {
		return "", "", err
	}
	for _, item := range rows {
		row := []string{item.AssetID, item.OldPath, item.NewPath, item.OldGitHub, item.NewGitHub, item.OldR2, item.NewR2, strconv.FormatInt(item.SizeBytes, 10), item.Status, item.Error, item.SHA256}
		if err := w.Write(row); err != nil {
			return "", "", err
		}
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return "", "", err
	}
	if err := atomicfile.Write(ctx, csvPath, buf.Bytes(), 0o600); err != nil {
		return "", "", err
	}
	data, err := json.MarshalIndent(rows, "", "  ")
	if err != nil {
		return "", "", err
	}
	if err := atomicfile.Write(ctx, jsonPath, append(data, '\n'), 0o600); err != nil {
		return "", "", err
	}
	return csvPath, jsonPath, nil
}
