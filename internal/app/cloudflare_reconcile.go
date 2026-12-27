package app

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Eurekaimer/TOUKO/internal/credential"
	"github.com/Eurekaimer/TOUKO/internal/delivery"
	"github.com/Eurekaimer/TOUKO/internal/domain"
	ingest "github.com/Eurekaimer/TOUKO/internal/image"
	"github.com/Eurekaimer/TOUKO/internal/index"
	"github.com/Eurekaimer/TOUKO/internal/r2"
	"github.com/Eurekaimer/TOUKO/internal/repository"
)

func (r *cloudflareReconcile) addItem(path, action, status, code string) {
	r.result.Items = append(r.result.Items, CloudflareItem{ObjectPath: path, Action: action, Status: status, ErrorCode: code})
	switch status {
	case "synced":
		if action == "skip" {
			r.result.Skipped++
		} else {
			r.result.Uploaded++
		}
	case "deleted":
		r.result.Deleted++
	case "pending":
		r.result.Pending++
	case "failed":
		r.result.Failed++
	}
}

func (r *cloudflareReconcile) markEntry(key string, mutate func(*index.MirrorEntry)) {
	entry, ok := r.entries[key]
	if !ok {
		entry = index.MirrorEntry{Key: key}
	}
	mutate(&entry)
	r.entries[key] = entry
}

func (r *cloudflareReconcile) saveLedger(ctx context.Context) error {
	r.ledger.Entries = cloudflareSortedEntries(r.entries)
	return index.SaveMirror(ctx, r.service.Dir, r.ledger)
}

func (r *cloudflareReconcile) run(ctx context.Context) (CloudflareResult, error) {
	if !r.dryRun {
		if err := r.writeIntent(ctx); err != nil {
			r.result.Status = "failed"
			r.result.ErrorCode = cloudflareCodeMirrorStateWrite
			r.cause = err
			return r.result, err
		}
	}
	uploads := cloudflareKeys(r.uploads)
	deletes := cloudflareKeys(r.deletes)
	putsIncomplete := false
	type uploadResult struct {
		status, action, code, stop string
		cause                      error
		entry                      index.MirrorEntry
		hasEntry                   bool
	}
	for start := 0; start < len(uploads); start += 4 {
		if ctx.Err() != nil && r.stop == "" {
			r.stop = cloudflareCodeCanceled
			if r.cause == nil {
				r.cause = ctx.Err()
			}
		}
		if r.stop != "" {
			for _, key := range uploads[start:] {
				if !r.dryRun {
					r.markEntry(key, func(e *index.MirrorEntry) {
						e.State = cloudflarePending
						e.ErrorCode = r.stop
					})
				}
				r.addItem(key, "put", "pending", r.stop)
			}
			putsIncomplete = true
			break
		}
		end := min(start+4, len(uploads))
		results := make([]uploadResult, end-start)
		var wg sync.WaitGroup
		for i, key := range uploads[start:end] {
			child := *r
			child.entries = make(map[string]index.MirrorEntry, 1)
			if entry, ok := r.entries[key]; ok {
				child.entries[key] = entry
			}
			wg.Add(1)
			go func(i int, key string) {
				defer wg.Done()
				result := &results[i]
				if child.dryRun {
					result.status, result.action, result.code, result.stop, result.cause = child.reconcileUploadDry(ctx, key)
				} else {
					result.status, result.action, result.code, result.stop, result.cause = child.reconcileUpload(ctx, key)
					result.entry, result.hasEntry = child.entries[key]
				}
			}(i, key)
		}
		wg.Wait()
		for i, key := range uploads[start:end] {
			result := results[i]
			if result.hasEntry {
				r.entries[key] = result.entry
			}
			if result.cause != nil && r.cause == nil {
				r.cause = result.cause
			}
			if result.stop != "" && r.stop == "" {
				r.stop = result.stop
			}
			if result.status != "synced" && !(r.dryRun && (result.status == "exists" || result.status == "would_upload")) {
				putsIncomplete = true
			}
			r.addItem(key, result.action, result.status, result.code)
		}
	}
	if r.dryRun {
		if putsIncomplete {
			for _, key := range deletes {
				r.addItem(key, "delete", "pending", cloudflareCodeDeferredPutFailure)
			}
		} else {
			r.reconcileDeletesDry(ctx, deletes)
		}
	} else {
		if putsIncomplete {
			for _, key := range deletes {
				r.markEntry(key, func(e *index.MirrorEntry) {
					e.State = cloudflareDeletePending
					e.ErrorCode = cloudflareCodeDeferredPutFailure
				})
				r.addItem(key, "delete", "pending", cloudflareCodeDeferredPutFailure)
			}
		} else {
			r.reconcileDeletes(ctx, deletes)
		}
	}

	r.result.Uploaded = 0
	r.result.Skipped = 0
	r.result.Deleted = 0
	r.result.Pending = 0
	r.result.Failed = 0
	for _, item := range r.result.Items {
		switch item.Status {
		case "synced":
			if item.Action == "skip" {
				r.result.Skipped++
			} else {
				r.result.Uploaded++
			}
		case "exists":
			r.result.Skipped++
		case "deleted":
			r.result.Deleted++
		case "pending":
			r.result.Pending++
		case "failed":
			r.result.Failed++
		}
	}
	if r.dryRun {
		r.result.Status = "dry_run"
	} else if r.result.Failed > 0 {
		r.result.Status = "failed"
	} else if r.result.Pending > 0 {
		r.result.Status = "pending"
	} else {
		r.result.Status = "synced"
	}
	if r.result.ErrorCode == "" {
		if r.stop != "" {
			r.result.ErrorCode = r.stop
		} else {
			for _, item := range r.result.Items {
				if item.Status == "failed" && item.ErrorCode != "" {
					r.result.ErrorCode = item.ErrorCode
					break
				}
			}
		}
	}
	if r.dryRun {
		return r.result, r.cause
	}
	if err := r.saveResultLedger(ctx); err != nil {
		r.result.Status = "failed"
		r.result.ErrorCode = cloudflareCodeMirrorStateWrite
		r.cause = err
		return r.result, err
	}
	return r.result, r.cause
}

func (r *cloudflareReconcile) writeIntent(ctx context.Context) error {
	for key := range r.uploads {
		ref := r.refs[key]
		r.markEntry(key, func(e *index.MirrorEntry) {
			e.Key = key
			e.Object = ref.object
			e.Blob = ref.entry.SHA
			// Keep the last known ETag, but a pending entry is never a receipt.
			e.State = cloudflarePending
			e.ErrorCode = ""
		})
	}
	for key := range r.deletes {
		entry, ok := r.entries[key]
		if !ok {
			continue
		}
		entry.State = cloudflareDeletePending
		entry.ErrorCode = ""
		r.entries[key] = entry
	}
	return r.saveLedger(ctx)
}

func (r *cloudflareReconcile) saveResultLedger(ctx context.Context) error {
	saveContext := ctx
	if errors.Is(ctx.Err(), context.Canceled) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		// Only the local durable write is completed after cancellation.
		var cancel context.CancelFunc
		saveContext, cancel = context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
	}
	return r.saveLedger(saveContext)
}

func (r *cloudflareReconcile) reconcileUploadDry(ctx context.Context, key string) (status, action, code, stop string, cause error) {
	ref := r.refs[key]
	info, exists, err := r.mirror.HeadObject(ctx, key)
	if err != nil {
		code = cloudflareAdapterCode(err)
		status, action = "failed", "put"
		if cloudflareTargetWide(code) {
			stop = code
		}
		return status, action, code, stop, err
	}
	if !exists {
		return "would_upload", "put", "", "", nil
	}
	if cloudflareObjectMatches(info, ref, r.repository.String(), r.sourceID) {
		return "exists", "skip", "", "", nil
	}
	if cloudflareOwnedMetadata(info, r.repository.String(), r.sourceID) {
		return "would_upload", "put", "", "", nil
	}
	return "failed", "put", cloudflareCodeObjectConflict, "", nil
}

func (r *cloudflareReconcile) reconcileUpload(ctx context.Context, key string) (status, action, code, stop string, cause error) {
	ref := r.refs[key]
	info, exists, err := r.mirror.HeadObject(ctx, key)
	if err != nil {
		code = cloudflareAdapterCode(err)
		status, action = "failed", "put"
		if cloudflareTargetWide(code) {
			r.markEntry(key, func(e *index.MirrorEntry) {
				e.State = cloudflareFailed
				e.ErrorCode = code
			})
			return "failed", "put", code, code, err
		}
		r.markEntry(key, func(e *index.MirrorEntry) {
			e.State = cloudflareFailed
			e.ErrorCode = code
		})
		return status, action, code, "", err
	}
	ifMatch := ""
	if exists {
		if cloudflareObjectMatches(info, ref, r.repository.String(), r.sourceID) {
			r.markEntry(key, func(e *index.MirrorEntry) {
				e.Object = ref.object
				e.Blob = ref.entry.SHA
				e.ETag = info.ETag
				e.State = cloudflareSynced
				e.ErrorCode = ""
			})
			return "synced", "skip", "", "", nil
		}
		if !cloudflareOwnedMetadata(info, r.repository.String(), r.sourceID) {
			r.markEntry(key, func(e *index.MirrorEntry) {
				e.State = cloudflareFailed
				e.ErrorCode = cloudflareCodeObjectConflict
			})
			return "failed", "put", cloudflareCodeObjectConflict, "", nil
		}
		ifMatch = info.ETag
	}
	etag, localCode, err := r.putBlob(ctx, key, ref, ifMatch)
	if err != nil {
		code = localCode
		if code == "" {
			code = cloudflareAdapterCode(err)
		}
		if code == cloudflareCodePreconditionFailed {
			return r.recoverPrecondition(ctx, key, ref)
		}
		if cloudflareTargetWide(code) {
			r.markEntry(key, func(e *index.MirrorEntry) {
				e.State = cloudflareFailed
				e.ErrorCode = code
			})
			return "failed", "put", code, code, err
		}
		r.markEntry(key, func(e *index.MirrorEntry) {
			e.State = cloudflareFailed
			e.ErrorCode = code
		})
		return "failed", "put", code, "", err
	}
	confirmed, exists, err := r.mirror.HeadObject(ctx, key)
	if err != nil {
		code = cloudflareAdapterCode(err)
		if cloudflareTargetWide(code) {
			r.markEntry(key, func(e *index.MirrorEntry) {
				e.State = cloudflareFailed
				e.ErrorCode = code
			})
			return "failed", "put", code, code, err
		}
		r.markEntry(key, func(e *index.MirrorEntry) {
			e.State = cloudflareFailed
			e.ErrorCode = code
		})
		return "failed", "put", code, "", err
	}
	// Unlike an older object, a fresh write must carry the requested blob ID.
	if !exists || !cloudflareObjectMatches(confirmed, ref, r.repository.String(), r.sourceID) ||
		(ref.entry.SHA != "" && confirmed.BlobSHA != ref.entry.SHA) {
		r.markEntry(key, func(e *index.MirrorEntry) {
			e.State = cloudflareFailed
			e.ErrorCode = cloudflareCodeObjectConflict
		})
		return "failed", "put", cloudflareCodeObjectConflict, "", nil
	}
	if etag == "" {
		etag = confirmed.ETag
	}
	if etag == "" {
		r.markEntry(key, func(e *index.MirrorEntry) {
			e.State = cloudflareFailed
			e.ErrorCode = cloudflareCodeObjectConflict
		})
		return "failed", "put", cloudflareCodeObjectConflict, "", nil
	}
	r.markEntry(key, func(e *index.MirrorEntry) {
		e.Object = ref.object
		e.Blob = ref.entry.SHA
		e.ETag = etag
		e.State = cloudflareSynced
		e.ErrorCode = ""
	})
	return "synced", "put", "", "", nil
}

func (r *cloudflareReconcile) recoverPrecondition(ctx context.Context, key string, ref cloudflareRef) (status, action, code, stop string, cause error) {
	info, exists, err := r.mirror.HeadObject(ctx, key)
	if err != nil {
		code = cloudflareAdapterCode(err)
		if cloudflareTargetWide(code) {
			r.markEntry(key, func(e *index.MirrorEntry) {
				e.State = cloudflareFailed
				e.ErrorCode = code
			})
			return "failed", "put", code, code, err
		}
		r.markEntry(key, func(e *index.MirrorEntry) {
			e.State = cloudflareFailed
			e.ErrorCode = code
		})
		return "failed", "put", code, "", err
	}
	if !exists || !cloudflareObjectMatches(info, ref, r.repository.String(), r.sourceID) || !cloudflareValidETag(info.ETag) {
		r.markEntry(key, func(e *index.MirrorEntry) {
			e.State = cloudflareFailed
			e.ErrorCode = cloudflareCodeObjectConflict
		})
		return "failed", "put", cloudflareCodeObjectConflict, "", nil
	}
	r.markEntry(key, func(e *index.MirrorEntry) {
		e.Object = ref.object
		e.Blob = ref.entry.SHA
		e.ETag = info.ETag
		e.State = cloudflareSynced
		e.ErrorCode = ""
	})
	return "synced", "put", "", "", nil
}

// cloudflareObjectMatches is the strict current-state proof for one expected
// object. A hashless object is identified only by its immutable Git blob: it
// must carry no SHA-256 metadata at all, and the remote blob must equal the
// published one. A zero object hash is never treated as a digest.
func cloudflareObjectMatches(info r2.ObjectInfo, ref cloudflareRef, repositoryID, sourceID string) bool {
	if info.RepositoryID != repositoryID || info.SourceID != sourceID ||
		info.Size != ref.object.Size || !cloudflareValidETag(info.ETag) {
		return false
	}
	if ref.object.HasHash() {
		if info.SHA256 != ref.object.Hash.String() {
			return false
		}
		// Older receipts and objects carry no blob metadata; when both sides
		// know the blob it must still agree.
		return ref.entry.SHA == "" || info.BlobSHA == "" || info.BlobSHA == ref.entry.SHA
	}
	return info.SHA256 == "" && cloudflareValidBlob(ref.entry.SHA) && info.BlobSHA == ref.entry.SHA
}

// stagedPayloadReady guards the direct hashless stream: the advertised file
// must still be the regular file of the expected length. Content proof comes
// from the commit's published-blob mapping, not from hashing again.
func stagedPayloadReady(file *os.File, size int64) bool {
	info, err := file.Stat()
	return err == nil && info.Mode().IsRegular() && info.Size() == size
}

const cloudflareMaxObjectSize int64 = 100_000_000

func cloudflareValidSHA256(value string) bool {
	if len(value) != 64 || strings.ToLower(value) != value {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func cloudflareValidETag(value string) bool {
	if value == "" || len(value) > 256 {
		return false
	}
	for _, r := range value {
		if r < 0x21 || r > 0x7e || r == '"' || r == '\\' {
			return false
		}
	}
	return true
}

func cloudflareValidBlob(value string) bool {
	if (len(value) != 40 && len(value) != 64) || strings.ToLower(value) != value {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

// cloudflareOwnedMetadata decides whether a conditional overwrite is allowed.
// Ownership requires both identities plus at least one well-formed byte-level
// evidence field: a content digest or an immutable Git blob. A hashless object
// is still owned, so its key may be conditionally replaced; an unmarked foreign
// object is never touched.
func cloudflareOwnedMetadata(info r2.ObjectInfo, repositoryID, sourceID string) bool {
	return info.RepositoryID == repositoryID && info.SourceID == sourceID &&
		(cloudflareValidSHA256(info.SHA256) || cloudflareValidBlob(info.BlobSHA)) &&
		info.Size > 0 && info.Size <= cloudflareMaxObjectSize &&
		cloudflareValidETag(info.ETag)
}

func (r *cloudflareReconcile) putBlob(ctx context.Context, key string, ref cloudflareRef, ifMatch string) (string, string, error) {
	if ref.entry.Type != "blob" || ref.entry.SHA == "" {
		return "", cloudflareCodeSourceUnavailable, fmt.Errorf("%w: object entry %s is unavailable", domain.ErrRepositoryCorrupt, key)
	}
	putOptions := r2.PutOptions{
		Object: ref.object, RepositoryID: r.repository, SourceID: r.sourceID,
		IfMatch: ifMatch, BlobSHA: ref.entry.SHA,
		// Reconciliation performs its own strict HEAD before saving a receipt.
		CallerVerifies: true,
	}
	var body io.ReadCloser
	var err error
	// A staged payload is private and replayable. For a hashful object the
	// ingest pass below re-verifies it against the digest. For a hashless object
	// cloudflarePublication only advertises a payload when this commit created
	// the referenced Git blob from it; a size and regular-file check then lets
	// the exact bytes stream straight to the put without a GitHub blob read.
	if payload := r.payloads[key]; payload != "" {
		file, openErr := os.Open(payload)
		if openErr == nil {
			if ref.object.HasHash() {
				defer file.Close()
				if !stagedPayloadReady(file, ref.object.Size) {
					return "", cloudflareCodeHashMismatch, fmt.Errorf("%w: staged object %s", domain.ErrHashMismatch, key)
				}
				if verifyErr := ingest.Verify(ctx, io.NewSectionReader(file, 0, ref.object.Size), ref.object); verifyErr != nil {
					code := cloudflareCodeHashMismatch
					if errors.Is(verifyErr, context.Canceled) || errors.Is(verifyErr, context.DeadlineExceeded) {
						code = cloudflareCodeCanceled
					}
					return "", code, verifyErr
				}
				etag, putErr := r.mirror.PutObject(ctx, key, file, putOptions)
				return etag, "", putErr
			}
			if stagedPayloadReady(file, ref.object.Size) {
				defer file.Close()
				etag, putErr := r.mirror.PutObject(ctx, key, file, putOptions)
				return etag, "", putErr
			}
			_ = file.Close()
		} else if !errors.Is(openErr, os.ErrNotExist) {
			return "", cloudflareCodeSourceUnavailable, openErr
		}
	}
	if body == nil {
		// Authoritative fallback and recovery source: the committed blob named
		// by the published tree.
		body, err = r.repo.OpenBlob(ctx, repository.BlobID(ref.entry.SHA))
		if err != nil {
			return "", cloudflareCodeSourceUnavailable, err
		}
	}
	tempDir, err := os.MkdirTemp(r.service.Dir, "cloudflare-upload-")
	if err != nil {
		_ = body.Close()
		return "", cloudflareCodeMirrorStateWrite, err
	}
	defer os.RemoveAll(tempDir)
	ingested, ingestErr := ingest.IngestWithOptions(ctx, body, tempDir, ingest.Options{
		ComputeHash:  ref.object.HasHash(),
		SkipSync:     true,
		SkipDirSetup: true,
	})
	closeErr := body.Close()
	if ingestErr != nil {
		code := cloudflareCodeHashMismatch
		if errors.Is(ingestErr, context.Canceled) || errors.Is(ingestErr, context.DeadlineExceeded) {
			code = cloudflareCodeCanceled
		}
		return "", code, ingestErr
	}
	if closeErr != nil {
		return "", cloudflareCodeSourceUnavailable, closeErr
	}
	defer os.Remove(ingested.TempPath)
	if ingested.Object != ref.object {
		return "", cloudflareCodeHashMismatch, fmt.Errorf("%w: object %s does not match the committed description", domain.ErrHashMismatch, key)
	}
	file, err := os.Open(ingested.TempPath)
	if err != nil {
		return "", cloudflareCodeSourceUnavailable, err
	}
	defer file.Close()
	etag, err := r.mirror.PutObject(ctx, key, file, putOptions)
	if err != nil {
		return "", "", err
	}
	return etag, "", nil
}

func (r *cloudflareReconcile) reconcileDeletesDry(ctx context.Context, keys []string) {
	for i, key := range keys {
		entry, ok := r.entries[key]
		if !ok {
			continue
		}
		info, exists, err := r.mirror.HeadObject(ctx, key)
		if err != nil {
			code := cloudflareAdapterCode(err)
			r.addItem(key, "delete", "failed", code)
			if cloudflareTargetWide(code) {
				r.stop = code
				for _, remaining := range keys[i+1:] {
					r.addItem(remaining, "delete", "failed", code)
				}
			}
			if r.stop != "" {
				return
			}
			continue
		}
		if !exists || cloudflareOwnedForDelete(info, entry, r.repository.String(), r.sourceID) {
			r.addItem(key, "delete", "would_delete", "")
			continue
		}
		r.addItem(key, "delete", "failed", cloudflareCodeObjectConflict)
	}
}

func (r *cloudflareReconcile) reconcileDeletes(ctx context.Context, keys []string) {
	for i, key := range keys {
		entry, ok := r.entries[key]
		if !ok {
			continue
		}
		info, exists, err := r.mirror.HeadObject(ctx, key)
		if err != nil {
			code := cloudflareAdapterCode(err)
			if cloudflareTargetWide(code) {
				if r.cause == nil {
					r.cause = err
				}
				r.failDeleteAttempt(key, code)
				r.failRemainingDeletes(keys[i+1:], "pending", code)
				return
			}
			r.markEntry(key, func(e *index.MirrorEntry) {
				e.State = cloudflareDeleteFailed
				e.ErrorCode = code
			})
			r.addItem(key, "delete", "failed", code)
			continue
		}
		if !exists {
			r.markEntry(key, func(e *index.MirrorEntry) {
				e.State = cloudflareDeleted
				e.ErrorCode = ""
			})
			r.addItem(key, "delete", "deleted", "")
			continue
		}
		if !cloudflareOwnedForDelete(info, entry, r.repository.String(), r.sourceID) {
			r.markEntry(key, func(e *index.MirrorEntry) {
				e.State = cloudflareDeleteFailed
				e.ErrorCode = cloudflareCodeObjectConflict
			})
			r.addItem(key, "delete", "failed", cloudflareCodeObjectConflict)
			continue
		}
		// The authoritative source may move between any two deletes. Re-check
		// immediately before each destructive call, never from a shallow clone.
		if r.repo == nil {
			r.failRemainingDeletes(keys[i:], "pending", cloudflareCodeSourceUnavailable)
			return
		}
		current, err := r.repo.Head(ctx)
		if err != nil {
			if r.cause == nil {
				r.cause = err
			}
			r.failRemainingDeletes(keys[i:], "pending", cloudflareCodeSourceUnavailable)
			return
		}
		if current != r.head {
			r.failRemainingDeletes(keys[i:], "pending", cloudflareCodeSourceChanged)
			return
		}
		if err := r.mirror.DeleteObject(ctx, key); err != nil {
			code := cloudflareAdapterCode(err)
			if cloudflareTargetWide(code) {
				if r.cause == nil {
					r.cause = err
				}
				r.failDeleteAttempt(key, code)
				r.failRemainingDeletes(keys[i+1:], "pending", code)
				return
			}
			r.markEntry(key, func(e *index.MirrorEntry) {
				e.State = cloudflareDeleteFailed
				e.ErrorCode = code
			})
			r.addItem(key, "delete", "failed", code)
			continue
		}
		r.markEntry(key, func(e *index.MirrorEntry) {
			e.State = cloudflareDeleted
			e.ErrorCode = ""
		})
		r.addItem(key, "delete", "deleted", "")
	}
}

func cloudflareOwnedForDelete(info r2.ObjectInfo, entry index.MirrorEntry, repositoryID, sourceID string) bool {
	if info.RepositoryID != repositoryID || info.SourceID != sourceID ||
		info.Size <= 0 || info.Size > cloudflareMaxObjectSize ||
		info.Size != entry.Object.Size {
		return false
	}
	if entry.Object.HasHash() {
		return cloudflareValidSHA256(info.SHA256) && info.SHA256 == entry.Object.Hash.String()
	}
	return info.SHA256 == "" && cloudflareValidBlob(entry.Blob) && info.BlobSHA == entry.Blob
}

func (r *cloudflareReconcile) failDeleteAttempt(key, code string) {
	r.markEntry(key, func(e *index.MirrorEntry) {
		e.State = cloudflareDeleteFailed
		e.ErrorCode = code
	})
	r.addItem(key, "delete", "failed", code)
}

func (r *cloudflareReconcile) failRemainingDeletes(keys []string, status, code string) {
	if r.result.ErrorCode == "" {
		r.result.ErrorCode = code
	}
	for _, key := range keys {
		r.markEntry(key, func(e *index.MirrorEntry) {
			e.State = cloudflareDeletePending
			e.ErrorCode = code
		})
		r.addItem(key, "delete", status, code)
	}
}

// CloudflareURL requires a synced receipt and a live HEAD confirmation.
func (s *Service) CloudflareURL(ctx context.Context, selector string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	cfg, err := s.CloudflareConfig(ctx)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return "", err
		}
		return "", cloudflareDeliveryError(cloudflareConfigCode(err))
	}
	if !cfg.Enabled {
		return "", cloudflareDeliveryError("")
	}
	location, err := s.Location(ctx)
	if err != nil {
		return "", cloudflareDeliveryError(cloudflareCodeConfigurationInvalid)
	}
	if location.Backend != "github" {
		return "", cloudflareDeliveryError(cloudflareCodeLocalRepository)
	}
	st, err := s.Store.Load(ctx)
	if err != nil {
		return "", err
	}
	if st.Manifest == nil {
		return "", cloudflareDeliveryError(cloudflareCodeNotPublished)
	}
	if _, err := credential.ResolveR2(ctx, s.Dir); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return "", err
		}
		return "", cloudflareDeliveryError(cloudflareCodeCredentialsMissing)
	}
	assets := union(st)
	id, err := domain.ResolveAsset(assets, selector)
	if err != nil {
		return "", err
	}
	asset := assets[id]
	_, committed := st.Assets[id]
	objectPath := repository.ObjectPath(asset)
	sourceID := cloudflareSourceID(location)
	_, entries, err := s.cloudflareLedger(ctx, cfg, st.Manifest.ID, sourceID)
	if err != nil {
		return "", cloudflareDeliveryError(cloudflareCodeMirrorStateInvalid)
	}
	entry, ok := entries[objectPath]
	if !ok || entry.State != cloudflareSynced || entry.Object != asset.Object || entry.ETag == "" {
		return "", cloudflareDeliveryError(cloudflareCodeNotSynced)
	}
	// The receipt must describe the bytes currently published, not merely an
	// equal-looking content description. For a hashless object the Git blob is
	// the only identity, so a stale blob means the receipt is out of date.
	if (committed && !cloudflareBlobCurrent(st.ImageBlobs, asset, entry)) || (!committed && !cloudflareValidBlob(entry.Blob)) {
		return "", cloudflareDeliveryError(cloudflareCodeNotSynced)
	}
	mirror, err := s.cloudflareMirror(ctx, cfg)
	if err != nil {
		return "", cloudflareDeliveryError(cloudflareConfigCode(err))
	}
	info, exists, err := mirror.HeadObject(ctx, objectPath)
	if err != nil {
		code := cloudflareAdapterCode(err)
		s.invalidateCloudflareURL(ctx, cfg, st.Manifest.ID, sourceID, objectPath, cloudflareFailed, code)
		return "", cloudflareDeliveryError(code)
	}
	if !exists {
		s.invalidateCloudflareURL(ctx, cfg, st.Manifest.ID, sourceID, objectPath, cloudflarePending, cloudflareCodeNotFound)
		return "", cloudflareDeliveryError(cloudflareCodeNotSynced)
	}
	ref := cloudflareRef{
		object: asset.Object,
		entry:  repository.GitEntry{Path: objectPath, Type: "blob", SHA: entry.Blob},
	}
	if !cloudflareObjectMatches(info, ref, st.Manifest.ID.String(), sourceID) {
		s.invalidateCloudflareURL(ctx, cfg, st.Manifest.ID, sourceID, objectPath, cloudflareFailed, cloudflareCodeObjectConflict)
		return "", cloudflareDeliveryError(cloudflareCodeObjectConflict)
	}
	url, err := delivery.BuildCloudflareURL(cfg.PublicBaseURL, objectPath)
	if err != nil {
		return "", cloudflareDeliveryError(cloudflareCodeConfigurationInvalid)
	}
	return url, nil
}

// A concurrent commit owns the ledger lock; in that case avoid overwriting its
// newer receipt with the result of an earlier network probe.
func (s *Service) invalidateCloudflareURL(ctx context.Context, cfg r2.Config, id domain.RepositoryID, sourceID, key, state, code string) {
	unlock, err := s.Lock(ctx)
	if err != nil {
		return
	}
	defer unlock()
	ledger, entries, err := s.cloudflareLedger(ctx, cfg, id, sourceID)
	if err == nil {
		_ = s.cloudflareURLReceipt(ctx, ledger, entries, key, state, code)
	}
}

func (s *Service) cloudflareURLReceipt(ctx context.Context, ledger index.MirrorLedger, entries map[string]index.MirrorEntry, key, state, code string) error {
	entry, ok := entries[key]
	if !ok {
		return nil
	}
	entry.State = state
	entry.ErrorCode = code
	entries[key] = entry
	ledger.Entries = cloudflareSortedEntries(entries)
	if err := index.SaveMirror(ctx, s.Dir, ledger); err != nil {
		return fmt.Errorf("invalidate mirror receipt: %w", err)
	}
	return nil
}

// cloudflareBlobCurrent checks receipt evidence against the committed blob
// index. An empty Blob is a legacy known-SHA receipt and carries no blob claim;
// a hashless receipt must match the blob currently published.
func cloudflareBlobCurrent(blobs map[domain.AssetID]repository.BlobID, asset domain.Asset, entry index.MirrorEntry) bool {
	if entry.Blob == "" {
		return asset.Object.HasHash()
	}
	current, ok := blobs[asset.ID]
	return ok && string(current) == entry.Blob
}

// CloudflareStatus derives UI state from the caller's single ReadView and the
// local ledger. It never probes the network or constructs an R2 client.
func (s *Service) CloudflareStatus(ctx context.Context, st index.State, views []AssetView) *CloudflareStatus {
	cfg, err := s.CloudflareConfig(ctx)
	if err != nil {
		return &CloudflareStatus{
			Enabled: true, Configured: false, ErrorCode: cloudflareConfigCode(err),
			Assets: map[string]CloudflareAssetStatus{},
		}
	}
	if !cfg.Enabled {
		return nil
	}
	status := &CloudflareStatus{Enabled: true, Assets: map[string]CloudflareAssetStatus{}}
	if st.Manifest == nil {
		status.ErrorCode = cloudflareCodeNotPublished
		return status
	}
	location, err := s.Location(ctx)
	if err != nil || location.Backend != "github" {
		status.ErrorCode = cloudflareCodeLocalRepository
		return status
	}
	if _, err := credential.ResolveR2(ctx, s.Dir); err != nil {
		status.ErrorCode = cloudflareCodeCredentialsMissing
		return status
	}
	sourceID := cloudflareSourceID(location)
	ledger, entries, err := s.cloudflareLedger(ctx, cfg, st.Manifest.ID, sourceID)
	if err != nil {
		status.ErrorCode = cloudflareCodeMirrorStateInvalid
		return status
	}
	status.Configured = true
	for _, entry := range ledger.Entries {
		if entry.State == cloudflareDeletePending || entry.State == cloudflareDeleteFailed {
			status.PendingDeletes++
		}
	}
	for _, view := range views {
		committed, committedOK := st.Assets[view.Asset.ID]
		objectPath := repository.ObjectPath(view.Asset)
		entry, hasEntry := entries[objectPath]
		state := cloudflarePending
		reason := ""
		if hasEntry && entry.State == cloudflareSynced && entry.Object == view.Asset.Object &&
			cloudflareValidETag(entry.ETag) &&
			((committedOK && committed.Object == view.Asset.Object && cloudflareBlobCurrent(st.ImageBlobs, view.Asset, entry)) ||
				(!committedOK && view.State == "added" && cloudflareValidBlob(entry.Blob))) {
			state = cloudflareSynced
		} else if hasEntry && entry.State == cloudflareFailed {
			state = cloudflareFailed
			reason = entry.ErrorCode
		}
		status.Assets[view.Asset.ID.String()] = CloudflareAssetStatus{State: state, Reason: reason}
	}
	return status
}
