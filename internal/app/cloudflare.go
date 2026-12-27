package app

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"

	"github.com/Eurekaimer/TOUKO/internal/credential"
	"github.com/Eurekaimer/TOUKO/internal/delivery"
	"github.com/Eurekaimer/TOUKO/internal/domain"
	ingest "github.com/Eurekaimer/TOUKO/internal/image"
	"github.com/Eurekaimer/TOUKO/internal/index"
	"github.com/Eurekaimer/TOUKO/internal/r2"
	"github.com/Eurekaimer/TOUKO/internal/repository"
	"github.com/Eurekaimer/TOUKO/internal/staging"
)

// Cloudflare mirror ledger states. These strings are the durable contract of
// <state>/cloudflare/<target>.json.
const (
	cloudflarePending       = "pending"
	cloudflareSynced        = "synced"
	cloudflareFailed        = "failed"
	cloudflareDeletePending = "delete_pending"
	cloudflareDeleteFailed  = "delete_failed"
	cloudflareDeleted       = "deleted"
)

// Application-level codes. R2 adapter codes are enumerated separately so a
// fake or future adapter cannot inject arbitrary text into a receipt.
const (
	cloudflareCodeMirrorStateInvalid   = "mirror_state_invalid"
	cloudflareCodeMirrorStateWrite     = "mirror_state_write_failed"
	cloudflareCodeSourceChanged        = "source_changed"
	cloudflareCodeSourceUnavailable    = "source_unavailable"
	cloudflareCodeHashMismatch         = "hash_mismatch"
	cloudflareCodeDeferredPutFailure   = "deferred_put_failure"
	cloudflareCodeNotPublished         = "not_published"
	cloudflareCodeNotSynced            = "not_synced"
	cloudflareCodeLocalRepository      = "local_repository"
	cloudflareCodeConfigurationInvalid = "configuration_invalid"
	cloudflareCodeCredentialsMissing   = "credentials_missing"
	cloudflareCodeObjectConflict       = "object_conflict"
	cloudflareCodeNetwork              = "network"
	cloudflareCodeTimeout              = "timeout"
	cloudflareCodeCanceled             = "canceled"
	cloudflareCodeBucketUnavailable    = "bucket_unavailable"
	cloudflareCodeAccessDenied         = "access_denied"
	cloudflareCodeNotFound             = "not_found"
	cloudflareCodePreconditionFailed   = "precondition_failed"
)

type CloudflareOptions struct {
	DryRun bool
	// SuppressDeletes performs upload-only reconciliation. Migration uses it so
	// old keys are never removed while metadata still points at them.
	SuppressDeletes bool
	// ExtraAssets adds canonical destinations that are not yet referenced by
	// asset metadata. Phase one of migration publishes them in Git first and
	// uploads them here before metadata switches. Each asset carries its exact
	// destination in Path, so a hashless target is never guessed from an ID.
	ExtraAssets []domain.Asset
	// OnlyExtra reconciles just ExtraAssets. Migration uses it so a pending
	// legacy key cannot block uploading the new targets; deletes are suppressed.
	OnlyExtra bool
}

type CloudflareItem struct {
	ObjectPath string `json:"object_path"`
	Action     string `json:"action"`
	Status     string `json:"status"`
	ErrorCode  string `json:"error_code,omitempty"`
}

type CloudflareResult struct {
	Status    string           `json:"status"`
	DryRun    bool             `json:"dry_run"`
	Uploaded  int              `json:"uploaded"`
	Skipped   int              `json:"skipped"`
	Deleted   int              `json:"deleted"`
	Pending   int              `json:"pending"`
	Failed    int              `json:"failed"`
	Items     []CloudflareItem `json:"items"`
	ErrorCode string           `json:"error_code,omitempty"`
}

// CloudflareSyncError reports an incomplete mirror reconciliation. Result is
// the structured, sanitized outcome. cause is retained only for errors.Is/As
// (notably context cancellation) and is never rendered by Error.
type CloudflareSyncError struct {
	Result CloudflareResult
	cause  error
}

func (e *CloudflareSyncError) Error() string {
	var b strings.Builder
	b.WriteString("cloudflare sync ")
	b.WriteString(e.Result.Status)
	if e.Result.ErrorCode != "" {
		b.WriteString(": ")
		b.WriteString(e.Result.ErrorCode)
	}
	if len(e.Result.Items) > 0 {
		fmt.Fprintf(&b, " (%d items)", len(e.Result.Items))
	}
	return b.String()
}

func (e *CloudflareSyncError) Unwrap() error { return e.cause }

type CloudflareAssetStatus struct {
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
}

type CloudflareStatus struct {
	Enabled        bool                             `json:"enabled"`
	Configured     bool                             `json:"configured"`
	ErrorCode      string                           `json:"error_code,omitempty"`
	PendingDeletes int                              `json:"pending_deletes"`
	Assets         map[string]CloudflareAssetStatus `json:"assets"`
}

type cloudflareRef struct {
	object domain.ContentObject
	entry  repository.GitEntry
}

type cloudflareReconcile struct {
	service    *Service
	repo       repository.Git
	cfg        r2.Config
	mirror     r2.Mirror
	repository domain.RepositoryID
	sourceID   string
	head       domain.RepositoryHead
	refs       map[string]cloudflareRef
	entries    map[string]index.MirrorEntry
	uploads    map[string]bool
	deletes    map[string]bool
	payloads   map[string]string
	dryRun     bool
	ledger     index.MirrorLedger

	result CloudflareResult
	cause  error
	stop   string
}

// CloudflareSync reconciles the full authoritative committed snapshot with the
// configured bucket. It never commits, resets, refreshes a clone or rewrites
// the committed cache.
func (s *Service) CloudflareSync(ctx context.Context, r repository.Git, opts CloudflareOptions) (CloudflareResult, error) {
	if err := ctx.Err(); err != nil {
		return cloudflareUnavailable("", err), err
	}
	unlock, err := s.Lock(ctx)
	if err != nil {
		return cloudflareUnavailable("", err), err
	}
	defer unlock()
	return s.cloudflareSyncLocked(ctx, r, opts)
}

// cloudflareSyncLocked is CloudflareSync without taking the service lock. Only
// callers that already hold it (migration) may use it.
func (s *Service) cloudflareSyncLocked(ctx context.Context, r repository.Git, opts CloudflareOptions) (CloudflareResult, error) {
	st, err := s.Store.Load(ctx)
	if err != nil {
		return cloudflareUnavailable("", err), err
	}
	if st.Publication != nil {
		return cloudflareUnavailable(cloudflareCodeNotPublished, nil),
			fmt.Errorf("%w: publication journal pending; run sync before cloudflare sync", domain.ErrConflict)
	}
	cfg, err := s.CloudflareConfig(ctx)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return cloudflareUnavailable("", err), err
		}
		code := cloudflareConfigCode(err)
		return cloudflareUnavailable(code, nil), cloudflareDeliveryError(code)
	}
	if !cfg.Enabled {
		return cloudflareUnavailable("", nil), cloudflareDeliveryError("")
	}
	location, err := s.Location(ctx)
	if err != nil {
		return cloudflareUnavailable(cloudflareCodeConfigurationInvalid, nil), cloudflareDeliveryError(cloudflareCodeConfigurationInvalid)
	}
	if location.Backend != "github" {
		return cloudflareUnavailable(cloudflareCodeLocalRepository, nil), cloudflareDeliveryError(cloudflareCodeLocalRepository)
	}
	head, err := r.Head(ctx)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return cloudflareUnavailable(cloudflareCodeSourceUnavailable, err), err
		}
		return cloudflareUnavailable(cloudflareCodeSourceUnavailable, nil), cloudflareDeliveryError(cloudflareCodeSourceUnavailable)
	}
	snapshot, err := repository.ReadSnapshot(ctx, r, head)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return cloudflareUnavailable(cloudflareCodeSourceUnavailable, err), err
		}
		return cloudflareUnavailable(cloudflareCodeSourceUnavailable, nil), err
	}
	if err = sameRepository(st, snapshot); err != nil {
		return cloudflareUnavailable(cloudflareCodeNotPublished, nil), err
	}
	if snapshot.Manifest.ID == (domain.RepositoryID{}) {
		return cloudflareUnavailable(cloudflareCodeNotPublished, nil), cloudflareDeliveryError(cloudflareCodeNotPublished)
	}
	refs, err := cloudflareSnapshotRefs(snapshot)
	if err != nil {
		return cloudflareUnavailable(cloudflareCodeSourceUnavailable, nil), err
	}
	if err = mergeExtraRefs(refs, snapshot, opts.ExtraAssets); err != nil {
		return cloudflareUnavailable(cloudflareCodeSourceUnavailable, nil), err
	}
	if opts.OnlyExtra {
		extra := make(map[string]bool, len(opts.ExtraAssets))
		for _, asset := range opts.ExtraAssets {
			extra[repository.ObjectPath(asset)] = true
		}
		for path := range refs {
			if !extra[path] {
				delete(refs, path)
			}
		}
	}
	ledger, entries, err := s.cloudflareLedger(ctx, cfg, snapshot.Manifest.ID, cloudflareSourceID(location))
	if err != nil {
		return cloudflareInternalResult(cloudflareCodeMirrorStateInvalid), &CloudflareSyncError{
			Result: cloudflareInternalResult(cloudflareCodeMirrorStateInvalid), cause: err,
		}
	}
	uploads := cloudflareUploadKeys(refs, nil, entries, false)
	deletes := cloudflareDeleteKeys(refs, entries)
	retained, err := s.retainedR2Keys(ctx, r, snapshot)
	if err != nil {
		result := cloudflareInternalResult(cloudflareCodeMirrorStateInvalid)
		return result, &CloudflareSyncError{Result: result, cause: err}
	}
	for key := range retained {
		delete(deletes, key)
	}
	if opts.SuppressDeletes {
		deletes = map[string]bool{}
	}
	base := cloudflareNewReconcile(s, r, cfg, nil, snapshot.Manifest.ID, cloudflareSourceID(location), snapshot.Head, refs, entries, uploads, deletes, ledger, opts.DryRun)
	if s.NewCloudflare == nil {
		return cloudflareUnavailable(cloudflareCodeConfigurationInvalid, nil), cloudflareDeliveryError(cloudflareCodeConfigurationInvalid)
	}
	if len(uploads) == 0 && len(deletes) == 0 {
		return cloudflareEmptyResult(ctx, s.Dir, opts.DryRun)
	}
	mirror, err := s.cloudflareMirror(ctx, cfg)
	if err != nil {
		code := cloudflareConfigCode(err)
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return cloudflareUnavailable("", err), err
		}
		return cloudflareUnavailable(code, nil), cloudflareDeliveryError(code)
	}
	base.mirror = mirror
	result, cause := base.run(ctx)
	return cloudflareCompleted(result, cause, opts.DryRun)
}

var uploadCopyBufPool = sync.Pool{New: func() any {
	buf := make([]byte, 32<<10)
	return &buf
}}

func copyUpload(dst io.Writer, src io.Reader) (int64, error) {
	buf := uploadCopyBufPool.Get().(*[]byte)
	defer uploadCopyBufPool.Put(buf)
	return io.CopyBuffer(dst, src, *buf)
}

// CloudflarePrePublish publishes staged additions without modifying the staging
// journal. A Git blob digest gives hashless objects immutable byte identity too.
func (s *Service) CloudflarePrePublish(ctx context.Context) (*CloudflareResult, map[string]string, error) {
	cfg, err := s.CloudflareConfig(ctx)
	if err != nil || !cfg.Enabled {
		return nil, nil, ctx.Err()
	}
	location, err := s.Location(ctx)
	if err != nil || location.Backend != "github" {
		return nil, nil, ctx.Err()
	}
	if s.NewCloudflare == nil {
		return nil, nil, nil
	}
	unlock, err := s.Lock(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer unlock()
	st, err := s.Store.Load(ctx)
	if err != nil {
		return nil, nil, err
	}
	if st.Publication != nil || st.Manifest == nil {
		return nil, nil, nil
	}
	assets := make(map[string]domain.Asset)
	urls := make(map[string]string)
	for _, c := range stagedChanges(st).Changes {
		if c.Kind != domain.Add || c.Asset == nil {
			continue
		}
		path := repository.ObjectPath(*c.Asset)
		url, err := delivery.BuildCloudflareURL(cfg.PublicBaseURL, path)
		if err != nil {
			return nil, nil, err
		}
		assets[path] = *c.Asset
		urls[c.AssetID.String()] = url
	}
	if len(assets) == 0 {
		return nil, nil, nil
	}
	sourceID := cloudflareSourceID(location)
	ledger, entries, err := s.cloudflareLedger(ctx, cfg, st.Manifest.ID, sourceID)
	if err != nil {
		return nil, nil, err
	}
	mirror, err := s.cloudflareMirror(ctx, cfg)
	if err != nil {
		if cloudflareConfigCode(err) == cloudflareCodeCredentialsMissing {
			return nil, nil, ctx.Err()
		}
		return nil, nil, err
	}
	keys := make([]string, 0, len(assets))
	batch := &publishBatch{progress: PublishProgress{Phase: "cloudflare", Total: len(assets)}}
	for key, asset := range assets {
		keys = append(keys, key)
		batch.progress.BytesTotal += asset.Object.Size
	}
	sort.Strings(keys)
	for _, key := range keys {
		batch.item(ctx, assets[key], key, "queued", "")
	}
	type outcome struct {
		entry  index.MirrorEntry
		action string
		done   bool
	}
	results := make([]outcome, len(keys))
	err = parallelPublish(ctx, len(keys), func(ctx context.Context, i int) error {
		key := keys[i]
		asset := assets[key]
		batch.item(ctx, asset, key, "uploading", "")
		entry, action, err := s.cloudflarePrePublishObject(ctx, mirror, st.Manifest.ID, sourceID, key, asset)
		if err != nil {
			batch.item(ctx, asset, key, "failed", "")
			return err
		}
		results[i] = outcome{entry: entry, action: action, done: true}
		return nil
	})
	// Successful uploads are still recorded when a sibling fails. One ledger
	// replacement replaces a durable write per object in the batch; "done" is
	// reported only after the receipt is durable.
	changed := false
	for i, key := range keys {
		if !results[i].done {
			continue
		}
		entries[key] = results[i].entry
		changed = true
	}
	var saveErr error
	if changed {
		ledger.Entries = cloudflareSortedEntries(entries)
		saveErr = index.SaveMirror(ctx, s.Dir, ledger)
	}
	if saveErr != nil && err == nil {
		err = saveErr
	}
	if err != nil {
		for i, key := range keys {
			if !results[i].done {
				continue
			}
			if saveErr == nil {
				batch.item(ctx, assets[key], key, "done", urls[assets[key].ID.String()])
			} else {
				batch.item(ctx, assets[key], key, "failed", "")
			}
		}
		return nil, nil, err
	}
	for i, key := range keys {
		if results[i].done {
			asset := assets[key]
			batch.item(ctx, asset, key, "done", urls[asset.ID.String()])
		}
	}
	result := cloudflareResultShell(false)
	for i, key := range keys {
		if results[i].entry.State == cloudflareSynced {
			result.Items = append(result.Items, CloudflareItem{ObjectPath: key, Action: results[i].action, Status: "synced"})
			if results[i].action == "skip" {
				result.Skipped++
			} else {
				result.Uploaded++
			}
		}
	}
	result.Status = "synced"
	return &result, urls, nil
}

func (s *Service) cloudflarePrePublishObject(ctx context.Context, mirror r2.Mirror, repositoryID domain.RepositoryID, sourceID, key string, asset domain.Asset) (index.MirrorEntry, string, error) {
	file, err := os.Open(staging.PayloadPath(s.Dir, asset))
	if err != nil {
		return index.MirrorEntry{}, "", err
	}
	defer file.Close()
	if !stagedPayloadReady(file, asset.Object.Size) {
		return index.MirrorEntry{}, "", fmt.Errorf("%w: staged object %s", domain.ErrHashMismatch, key)
	}
	if err = ingest.VerifyHeader(ctx, io.NewSectionReader(file, 0, asset.Object.Size), asset.Object); err != nil {
		return index.MirrorEntry{}, "", err
	}
	blobHash := sha1.New()
	_, _ = fmt.Fprintf(blobHash, "blob %d\x00", asset.Object.Size)
	reader := &stagedReader{ctx: ctx, source: io.LimitReader(file, asset.Object.Size+1)}
	if asset.Object.HasHash() {
		reader.digest = sha256.New()
	}
	n, err := copyUpload(blobHash, reader)
	if err != nil {
		return index.MirrorEntry{}, "", err
	}
	if n != asset.Object.Size || (reader.digest != nil && hex.EncodeToString(reader.digest.Sum(nil)) != asset.Object.Hash.String()) {
		return index.MirrorEntry{}, "", fmt.Errorf("%w: staged object %s", domain.ErrHashMismatch, key)
	}
	blob := hex.EncodeToString(blobHash.Sum(nil))
	if _, err = file.Seek(0, io.SeekStart); err != nil {
		return index.MirrorEntry{}, "", err
	}
	opts := r2.PutOptions{Object: asset.Object, RepositoryID: repositoryID, SourceID: sourceID, BlobSHA: blob, TrustPutResponse: true}
	etag, err := mirror.PutObject(ctx, key, file, opts)
	action := "put"
	if err != nil {
		if cloudflareAdapterCode(err) != cloudflareCodePreconditionFailed {
			return index.MirrorEntry{}, "", err
		}
		info, exists, headErr := mirror.HeadObject(ctx, key)
		ref := cloudflareRef{object: asset.Object, entry: repository.GitEntry{SHA: blob}}
		if headErr != nil {
			return index.MirrorEntry{}, "", headErr
		}
		if !exists || !cloudflareObjectMatches(info, ref, repositoryID.String(), sourceID) {
			return index.MirrorEntry{}, "", cloudflareDeliveryError(cloudflareCodeObjectConflict)
		}
		etag, action = info.ETag, "skip"
	}
	if !cloudflareValidETag(etag) {
		return index.MirrorEntry{}, "", cloudflareDeliveryError(cloudflareCodeObjectConflict)
	}
	return index.MirrorEntry{Key: key, Object: asset.Object, Blob: blob, ETag: etag, State: cloudflareSynced}, action, nil
}

// After Git publication, reconcile additions and outstanding mirror intents.
// Recovery has no publishedBlobs proof, so it cannot reuse hashless staging.
func (s *Service) cloudflarePublication(ctx context.Context, r repository.Git, st index.State, snap repository.Snapshot, publishedBlobs map[string]repository.BlobID) *CloudflareResult {
	if err := ctx.Err(); err != nil {
		result := cloudflareInternalResult(cloudflareCodeCanceled)
		return &result
	}
	cfg, err := s.CloudflareConfig(ctx)
	if err != nil {
		result := cloudflareUnavailable(cloudflareConfigCode(err), err)
		return &result
	}
	if !cfg.Enabled {
		return nil
	}
	location, err := s.Location(ctx)
	if err != nil {
		result := cloudflareUnavailable(cloudflareCodeConfigurationInvalid, err)
		return &result
	}
	if location.Backend != "github" {
		return nil
	}
	if snap.Manifest.ID == (domain.RepositoryID{}) {
		result := cloudflareUnavailable(cloudflareCodeNotPublished, nil)
		return &result
	}
	refs, err := cloudflareSnapshotRefs(snap)
	if err != nil {
		result := cloudflareInternalResult(cloudflareCodeSourceUnavailable)
		return &result
	}
	ledger, entries, err := s.cloudflareLedger(ctx, cfg, snap.Manifest.ID, cloudflareSourceID(location))
	if err != nil {
		result := cloudflareInternalResult(cloudflareCodeMirrorStateInvalid)
		return &result
	}
	candidates := make(map[string]bool)
	payloads := make(map[string]string)
	for id, change := range st.Changes {
		if change.Kind != domain.Add || change.Asset == nil {
			continue
		}
		final, ok := snap.Assets[id]
		if !ok || final.Object != change.Asset.Object || final.Path != change.Asset.Path || final.Namespace != change.Asset.Namespace {
			continue
		}
		path := repository.ObjectPath(final)
		candidates[path] = true
		if final.Object.HasHash() {
			// The staged bytes are usable only because ingest re-verifies them
			// against this digest before the PUT.
			payloads[path] = staging.PayloadPath(s.Dir, final)
			continue
		}
		// A hashless object has no digest to re-verify, so staged reuse needs a
		// separate proof: this commit created exactly the blob now referenced by
		// the published tree from that staged payload. Without it (journal
		// recovery, a reused object, an unplanned path) the mirror must read the
		// authoritative Git blob instead.
		published, ok := publishedBlobs[path]
		ref, referenced := refs[path]
		if ok && published != "" && referenced && string(published) == ref.entry.SHA {
			payloads[path] = staging.PayloadPath(s.Dir, final)
		}
	}
	uploads := cloudflareUploadKeys(refs, candidates, entries, true)
	for key := range candidates {
		ref := refs[key]
		entry, ok := entries[key]
		if ok && entry.State == cloudflareSynced && entry.Object == ref.object &&
			entry.Blob == ref.entry.SHA && cloudflareValidETag(entry.ETag) {
			delete(uploads, key)
		}
	}
	deletes := cloudflareDeleteKeys(refs, entries)
	retained, err := s.retainedR2Keys(ctx, r, snap)
	if err != nil {
		result := cloudflareInternalResult(cloudflareCodeMirrorStateInvalid)
		return &result
	}
	for key := range retained {
		delete(deletes, key)
	}
	if s.NewCloudflare == nil {
		result := cloudflareUnavailable(cloudflareCodeConfigurationInvalid, nil)
		return &result
	}
	if len(uploads) == 0 && len(deletes) == 0 {
		result, _ := cloudflareEmptyResult(ctx, s.Dir, false)
		return &result
	}
	mirror, err := s.cloudflareMirror(ctx, cfg)
	if err != nil {
		result := cloudflareUnavailable(cloudflareConfigCode(err), err)
		return &result
	}
	run := cloudflareNewReconcile(s, r, cfg, mirror, snap.Manifest.ID, cloudflareSourceID(location), snap.Head, refs, entries, uploads, deletes, ledger, false)
	run.payloads = payloads
	result, _ := run.run(ctx)
	return &result
}

func cloudflareNewReconcile(s *Service, repo repository.Git, cfg r2.Config, mirror r2.Mirror, repositoryID domain.RepositoryID, sourceID string, head domain.RepositoryHead, refs map[string]cloudflareRef, entries map[string]index.MirrorEntry, uploads, deletes map[string]bool, ledger index.MirrorLedger, dryRun bool) *cloudflareReconcile {
	return &cloudflareReconcile{
		service: s, repo: repo, cfg: cfg, mirror: mirror,
		repository: repositoryID, sourceID: sourceID, head: head,
		refs: refs, entries: entries, uploads: uploads, deletes: deletes,
		dryRun: dryRun, ledger: ledger,
		result: cloudflareResultShell(dryRun),
	}
}

func cloudflareResultShell(dryRun bool) CloudflareResult {
	status := "synced"
	if dryRun {
		status = "dry_run"
	}
	return CloudflareResult{Status: status, DryRun: dryRun, Items: []CloudflareItem{}}
}

func cloudflareEmptyResult(ctx context.Context, dir string, dryRun bool) (CloudflareResult, error) {
	if _, err := credential.ResolveR2(ctx, dir); err != nil {
		if ctx.Err() != nil {
			return cloudflareUnavailable(cloudflareAdapterCode(err), nil), err
		}
		return cloudflareUnavailable(cloudflareCodeCredentialsMissing, nil), cloudflareDeliveryError(cloudflareCodeCredentialsMissing)
	}
	return cloudflareResultShell(dryRun), nil
}

func cloudflareUnavailable(code string, cause error) CloudflareResult {
	r := CloudflareResult{Status: "unavailable", ErrorCode: code, Items: []CloudflareItem{}}
	_ = cause
	return r
}

func cloudflareInternalResult(code string) CloudflareResult {
	return CloudflareResult{Status: "failed", ErrorCode: code, Items: []CloudflareItem{}}
}

func cloudflareDeliveryError(code string) error {
	switch code {
	case "":
		return fmt.Errorf("%w: Cloudflare mirror is disabled or unavailable", domain.ErrDeliveryUnavailable)
	case cloudflareCodeNotSynced, cloudflareCodeNotPublished:
		return fmt.Errorf("%w: %s; run touko cloudflare sync", domain.ErrDeliveryUnavailable, code)
	default:
		return fmt.Errorf("%w: %s", domain.ErrDeliveryUnavailable, code)
	}
}

func cloudflareCompleted(result CloudflareResult, cause error, dryRun bool) (CloudflareResult, error) {
	if dryRun {
		if result.Failed == 0 {
			return result, nil
		}
		return result, &CloudflareSyncError{Result: result, cause: cause}
	}
	if result.Status == "synced" {
		return result, nil
	}
	return result, &CloudflareSyncError{Result: result, cause: cause}
}

func cloudflareConfigCode(err error) string {
	if err == nil {
		return ""
	}
	var settings *CloudflareConfigError
	if errors.As(err, &settings) {
		return settings.Code
	}
	switch r2.ErrorCode(err) {
	case cloudflareCodeConfigurationInvalid:
		return cloudflareCodeConfigurationInvalid
	case cloudflareCodeCredentialsMissing:
		return cloudflareCodeCredentialsMissing
	default:
		return cloudflareCodeConfigurationInvalid
	}
}

func cloudflareAdapterCode(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.Canceled) {
		return cloudflareCodeCanceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return cloudflareCodeTimeout
	}
	switch r2.ErrorCode(err) {
	case cloudflareCodeNetwork, cloudflareCodeTimeout, cloudflareCodeCanceled,
		cloudflareCodeBucketUnavailable, cloudflareCodeAccessDenied,
		cloudflareCodeCredentialsMissing, cloudflareCodeConfigurationInvalid,
		cloudflareCodeNotFound, cloudflareCodePreconditionFailed, cloudflareCodeObjectConflict:
		return r2.ErrorCode(err)
	default:
		return cloudflareCodeNetwork
	}
}

func cloudflareTargetWide(code string) bool {
	switch code {
	case cloudflareCodeNetwork, cloudflareCodeTimeout, cloudflareCodeBucketUnavailable,
		cloudflareCodeAccessDenied, cloudflareCodeCredentialsMissing,
		cloudflareCodeConfigurationInvalid, cloudflareCodeCanceled, cloudflareCodeSourceUnavailable:
		return true
	}
	return false
}

func cloudflareSourceID(location repository.Location) string {
	raw, err := json.Marshal([]string{strings.ToLower(location.Owner), strings.ToLower(location.Name), location.Branch})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// NewCloudflareMirror is the production mirror factory. Credentials are always
// resolved by the workspace-scoped Service before this point, so the adapter
// never reads the process environment on its own.
func NewCloudflareMirror(_ context.Context, cfg r2.Config, pair credential.R2Pair) (r2.Mirror, error) {
	return r2.New(cfg, pair.AccessKeyID, pair.SecretAccessKey)
}

func (s *Service) cloudflareMirror(ctx context.Context, cfg r2.Config) (r2.Mirror, error) {
	if s.NewCloudflare == nil {
		return nil, fmt.Errorf("%w: Cloudflare mirror factory is not configured", domain.ErrDeliveryUnavailable)
	}
	pair, err := credential.ResolveR2(ctx, s.Dir)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, &r2.Error{Op: "config", Code: cloudflareCodeCredentialsMissing, Cause: err}
	}
	mirror, err := s.NewCloudflare(ctx, cfg, pair)
	if err != nil {
		return nil, err
	}
	if mirror == nil {
		return nil, fmt.Errorf("%w: Cloudflare mirror factory returned no client", domain.ErrDeliveryUnavailable)
	}
	return mirror, nil
}

func cloudflareSnapshotRefs(snapshot repository.Snapshot) (map[string]cloudflareRef, error) {
	entries := make(map[string]repository.GitEntry, len(snapshot.Entries))
	for _, entry := range snapshot.Entries {
		if entry.Type == "blob" {
			entries[entry.Path] = entry
		}
	}
	refs := make(map[string]cloudflareRef, len(snapshot.Assets))
	for _, asset := range snapshot.Assets {
		if err := asset.Object.Validate(); err != nil {
			return nil, fmt.Errorf("%w: %v", domain.ErrRepositoryCorrupt, err)
		}
		path := repository.ObjectPath(asset)
		entry, ok := entries[path]
		if !ok || entry.Size != asset.Object.Size {
			return nil, fmt.Errorf("%w: missing object entry %s", domain.ErrRepositoryCorrupt, path)
		}
		if previous, ok := refs[path]; ok {
			if previous.object != asset.Object {
				return nil, fmt.Errorf("%w: contradictory descriptions for %s", domain.ErrRepositoryCorrupt, path)
			}
			continue
		}
		refs[path] = cloudflareRef{object: asset.Object, entry: entry}
	}
	return refs, nil
}

// mergeExtraRefs adds canonical destinations that a migration has published
// in Git but that asset metadata does not reference yet. Every entry must
// already exist with the exact size; the migration phase validates bytes.
func mergeExtraRefs(refs map[string]cloudflareRef, snapshot repository.Snapshot, assets []domain.Asset) error {
	if len(assets) == 0 {
		return nil
	}
	entries := make(map[string]repository.GitEntry, len(snapshot.Entries))
	for _, entry := range snapshot.Entries {
		if entry.Type == "blob" {
			entries[entry.Path] = entry
		}
	}
	for _, asset := range assets {
		if err := asset.Object.Validate(); err != nil {
			return fmt.Errorf("%w: %v", domain.ErrRepositoryCorrupt, err)
		}
		if !asset.Object.HasHash() && asset.Path == "" {
			return fmt.Errorf("%w: extra hashless object %s has no explicit path", domain.ErrRepositoryCorrupt, asset.ID)
		}
		// changedAssets() carries the exact published destination in Path; a
		// hashless migration target has no asset-id fallback that could name it.
		path := repository.ObjectPath(asset)
		entry, ok := entries[path]
		if !ok || entry.Size != asset.Object.Size {
			return fmt.Errorf("%w: extra migration object %s is missing", domain.ErrRepositoryCorrupt, path)
		}
		if previous, ok := refs[path]; ok && previous.object != asset.Object {
			return fmt.Errorf("%w: contradictory descriptions for %s", domain.ErrRepositoryCorrupt, path)
		}
		refs[path] = cloudflareRef{object: asset.Object, entry: entry}
	}
	return nil
}

func cloudflareEntryMap(ledger index.MirrorLedger) map[string]index.MirrorEntry {
	out := make(map[string]index.MirrorEntry, len(ledger.Entries))
	for _, entry := range ledger.Entries {
		out[entry.Key] = entry
	}
	return out
}

func cloudflareSortedEntries(entries map[string]index.MirrorEntry) []index.MirrorEntry {
	keys := make([]string, 0, len(entries))
	for key := range entries {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]index.MirrorEntry, 0, len(keys))
	for _, key := range keys {
		out = append(out, entries[key])
	}
	return out
}

func cloudflareUploadKeys(refs map[string]cloudflareRef, candidates map[string]bool, entries map[string]index.MirrorEntry, automatic bool) map[string]bool {
	out := make(map[string]bool)
	for key := range refs {
		if !automatic || candidates[key] {
			out[key] = true
		}
	}
	if automatic {
		for key, entry := range entries {
			switch entry.State {
			case cloudflarePending, cloudflareFailed, cloudflareDeletePending, cloudflareDeleteFailed, cloudflareDeleted:
			default:
				continue
			}
			if _, ok := refs[key]; ok {
				out[key] = true
			}
		}
	}
	return out
}

func cloudflareDeleteKeys(refs map[string]cloudflareRef, entries map[string]index.MirrorEntry) map[string]bool {
	out := make(map[string]bool)
	for key := range entries {
		if _, ok := refs[key]; !ok {
			out[key] = true
		}
	}
	return out
}

func cloudflareKeys(values map[string]bool) []string {
	out := make([]string, 0, len(values))
	for key := range values {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

// cloudflareLedger loads and validates the target ledger. Missing is a zero
// ledger; a ledger for another repository/source is corruption and fails the
// target closed.
func (s *Service) cloudflareLedger(ctx context.Context, cfg r2.Config, repositoryID domain.RepositoryID, sourceID string) (index.MirrorLedger, map[string]index.MirrorEntry, error) {
	ledger, err := index.LoadMirror(ctx, s.Dir, cfg.TargetID())
	if err != nil {
		return index.MirrorLedger{}, nil, err
	}
	if ledger.Version == 0 {
		ledger = index.MirrorLedger{
			Version: 1, TargetID: cfg.TargetID(), Endpoint: cfg.Endpoint,
			Bucket: cfg.Bucket, RepositoryID: repositoryID, SourceID: sourceID,
			Entries: []index.MirrorEntry{},
		}
		return ledger, make(map[string]index.MirrorEntry), nil
	}
	if ledger.TargetID != cfg.TargetID() || ledger.Bucket != cfg.Bucket ||
		ledger.RepositoryID != repositoryID || ledger.SourceID != sourceID {
		return index.MirrorLedger{}, nil, fmt.Errorf("%w: mirror ledger identity differs from configuration", domain.ErrRepositoryCorrupt)
	}
	return ledger, cloudflareEntryMap(ledger), nil
}
