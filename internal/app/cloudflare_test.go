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
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eurekaimer/TOUKO/internal/credential"
	"github.com/Eurekaimer/TOUKO/internal/domain"
	ingest "github.com/Eurekaimer/TOUKO/internal/image"
	"github.com/Eurekaimer/TOUKO/internal/index"
	"github.com/Eurekaimer/TOUKO/internal/r2"
	"github.com/Eurekaimer/TOUKO/internal/repository"
	"github.com/Eurekaimer/TOUKO/internal/staging"
)

// fakeStoredObject is one key in the fake bucket. Metadata is owned by the
// uploader and is what the reconciliation code must verify, not trust.
type fakeStoredObject struct {
	data         []byte
	etag         string
	repositoryID string
	sourceID     string
	sha256       string
	blob         string
	size         int64
}

type fakePut struct {
	key  string
	data []byte
	opts r2.PutOptions
}

// fakeMirror implements r2.Mirror with real bytes, conditional create/update
// and controllable failures. It deliberately performs no verification of its
// own: the application must HEAD the result before issuing a receipt.
type fakeMirror struct {
	mu       sync.Mutex
	objects  map[string]fakeStoredObject
	puts     []fakePut
	deletes  []string
	heads    []string
	ops      []string
	nextETag int

	headErr   error
	putErr    map[string]error
	deleteErr map[string]error

	headHook func(key string) (r2.ObjectInfo, bool, error)
	afterPut func(key string)

	putRaceAdopt     bool
	putRaceForeign   bool
	putStoreMismatch bool
	blockPut         bool
	putStarted       chan struct{}
	startedOnce      sync.Once
}

func newFakeMirror() *fakeMirror {
	return &fakeMirror{
		objects:    make(map[string]fakeStoredObject),
		putErr:     make(map[string]error),
		deleteErr:  make(map[string]error),
		putStarted: make(chan struct{}),
	}
}

func (f *fakeMirror) HeadObject(ctx context.Context, key string) (r2.ObjectInfo, bool, error) {
	if err := ctx.Err(); err != nil {
		return r2.ObjectInfo{}, false, &r2.Error{Op: "head", Key: key, Code: "canceled", Cause: err}
	}
	f.mu.Lock()
	f.heads = append(f.heads, key)
	hook := f.headHook
	headErr := f.headErr
	stored, exists := f.objects[key]
	f.mu.Unlock()
	if hook != nil {
		return hook(key)
	}
	if headErr != nil {
		return r2.ObjectInfo{}, false, headErr
	}
	if !exists {
		return r2.ObjectInfo{}, false, nil
	}
	return r2.ObjectInfo{
		ETag:         stored.etag,
		RepositoryID: stored.repositoryID,
		SourceID:     stored.sourceID,
		SHA256:       stored.sha256,
		BlobSHA:      stored.blob,
		Size:         stored.size,
	}, true, nil
}

func (f *fakeMirror) PutObject(ctx context.Context, key string, body io.ReadSeeker, opts r2.PutOptions) (string, error) {
	data, err := io.ReadAll(body)
	if err != nil {
		return "", &r2.Error{Op: "put", Key: key, Code: "network", Cause: err}
	}
	f.mu.Lock()
	f.puts = append(f.puts, fakePut{key: key, data: append([]byte(nil), data...), opts: opts})
	f.ops = append(f.ops, "put:"+key)
	block := f.blockPut
	started := f.putStarted
	putErr := f.putErr[key]
	raceAdopt := f.putRaceAdopt
	raceForeign := f.putRaceForeign
	mismatch := f.putStoreMismatch
	current, exists := f.objects[key]
	f.mu.Unlock()
	if block {
		f.startedOnce.Do(func() { close(started) })
		<-ctx.Done()
		return "", &r2.Error{Op: "put", Key: key, Code: "canceled", Cause: ctx.Err()}
	}
	if putErr != nil {
		return "", putErr
	}
	if opts.IfMatch == "" {
		if exists {
			return "", &r2.Error{Op: "put", Key: key, Code: "precondition_failed"}
		}
	} else if !exists || current.etag != opts.IfMatch {
		return "", &r2.Error{Op: "put", Key: key, Code: "precondition_failed"}
	}
	repositoryID, sourceID := opts.RepositoryID.String(), opts.SourceID
	if raceAdopt || raceForeign {
		if raceForeign {
			repositoryID = "00000000-0000-0000-0000-000000000001"
			sourceID = strings.Repeat("f", 64)
		}
		f.mu.Lock()
		f.nextETag++
		storedSHA := ""
		if opts.Object.HasHash() {
			storedSHA = opts.Object.Hash.String()
		}
		f.objects[key] = fakeStoredObject{
			data: append([]byte(nil), data...), etag: fmt.Sprintf("etag-%d", f.nextETag),
			repositoryID: repositoryID, sourceID: sourceID,
			sha256: storedSHA, blob: opts.BlobSHA, size: opts.Object.Size,
		}
		f.putRaceAdopt, f.putRaceForeign = false, false
		f.mu.Unlock()
		return "", &r2.Error{Op: "put", Key: key, Code: "precondition_failed"}
	}
	sha := ""
	if opts.Object.HasHash() {
		sha = opts.Object.Hash.String()
	}
	if mismatch {
		sha = strings.Repeat("0", 64)
	}
	f.mu.Lock()
	f.nextETag++
	etag := fmt.Sprintf("etag-%d", f.nextETag)
	f.objects[key] = fakeStoredObject{
		data: append([]byte(nil), data...), etag: etag,
		repositoryID: repositoryID, sourceID: sourceID,
		sha256: sha, blob: opts.BlobSHA, size: opts.Object.Size,
	}
	f.mu.Unlock()
	if f.afterPut != nil {
		f.afterPut(key)
	}
	return etag, nil
}

func (f *fakeMirror) DeleteObject(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return &r2.Error{Op: "delete", Key: key, Code: "canceled", Cause: err}
	}
	f.mu.Lock()
	f.deletes = append(f.deletes, key)
	f.ops = append(f.ops, "delete:"+key)
	err := f.deleteErr[key]
	f.mu.Unlock()
	if err != nil {
		return err
	}
	f.mu.Lock()
	delete(f.objects, key)
	f.mu.Unlock()
	return nil
}

func (f *fakeMirror) putKeys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.puts))
	for _, p := range f.puts {
		out = append(out, p.key)
	}
	return out
}

func (f *fakeMirror) lastPut() (fakePut, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.puts) == 0 {
		return fakePut{}, false
	}
	return f.puts[len(f.puts)-1], true
}

func (f *fakeMirror) deleteKeys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.deletes...)
}

func (f *fakeMirror) headCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.heads)
}

func (f *fakeMirror) putCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.puts)
}

func (f *fakeMirror) operationIndex(want string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, op := range f.ops {
		if op == want {
			return i
		}
	}
	return -1
}

func (f *fakeMirror) object(key string) (fakeStoredObject, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o, ok := f.objects[key]
	return o, ok
}

func (f *fakeMirror) removeObject(key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.objects, key)
}

func (f *fakeMirror) clearBucket() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects = make(map[string]fakeStoredObject)
}

func (f *fakeMirror) setOwned(key string, data []byte, repositoryID, sourceID, etag string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sum := sha256.Sum256(data)
	f.objects[key] = fakeStoredObject{
		data: append([]byte(nil), data...), etag: etag,
		repositoryID: repositoryID, sourceID: sourceID,
		sha256: hex.EncodeToString(sum[:]), size: int64(len(data)),
	}
}

// setOwnedBlob stores an object owned by this repository whose byte evidence is
// an immutable Git blob rather than a content digest.
func (f *fakeMirror) setOwnedBlob(key string, data []byte, repositoryID, sourceID, etag, blob string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects[key] = fakeStoredObject{
		data: append([]byte(nil), data...), etag: etag,
		repositoryID: repositoryID, sourceID: sourceID,
		blob: blob, size: int64(len(data)),
	}
}

type prePublishMirror struct {
	*fakeMirror
	active  atomic.Int32
	maximum atomic.Int32
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (m *prePublishMirror) PutObject(ctx context.Context, key string, body io.ReadSeeker, opts r2.PutOptions) (string, error) {
	n := m.active.Add(1)
	defer m.active.Add(-1)
	for old := m.maximum.Load(); n > old && !m.maximum.CompareAndSwap(old, n); old = m.maximum.Load() {
	}
	if n >= 2 {
		m.once.Do(func() { close(m.started) })
	}
	select {
	case <-m.release:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	return m.fakeMirror.PutObject(ctx, key, body, opts)
}
func TestCloudflarePrePublishParallel(t *testing.T) {
	ctx, _, s := realRepository(t)
	fake := newFakeMirror()
	enableTestCloudflare(t, s, fake, testCloudflareConfig())
	mirror := &prePublishMirror{fakeMirror: fake, started: make(chan struct{}), release: make(chan struct{})}
	s.NewCloudflare = func(context.Context, r2.Config, credential.R2Pair) (r2.Mirror, error) { return mirror, nil }
	var inputs []Input
	for i := range 4 {
		inputs = append(inputs, Input{Reader: bytes.NewReader(batchPNG(t, i+40)), Name: fmt.Sprintf("%d.png", i)})
	}
	if _, err := s.Add(ctx, inputs, AddOptions{Namespace: "blog"}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, _, err := s.CloudflarePrePublish(ctx); done <- err }()
	select {
	case <-mirror.started:
	case <-time.After(5 * time.Second):
		t.Fatal("R2 uploads did not overlap")
	}
	close(mirror.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if mirror.maximum.Load() < 2 || mirror.maximum.Load() > 8 {
		t.Fatalf("R2 concurrency %d", mirror.maximum.Load())
	}
}

func TestCloudflarePrePublishReceiptsAndCommitReuse(t *testing.T) {
	ctx, git, s := realRepository(t)
	fake := newFakeMirror()
	enableTestCloudflare(t, s, fake, testCloudflareConfig())
	var inputs []Input
	for i := range 4 {
		inputs = append(inputs, Input{Reader: bytes.NewReader(batchPNG(t, i+20)), Name: fmt.Sprintf("%d.png", i)})
	}
	views, err := s.Add(ctx, inputs, AddOptions{Namespace: "blog"})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var done int
	ctx = WithPublishProgress(ctx, func(p PublishProgress) {
		if p.Phase == "cloudflare" && p.ItemStatus == "done" {
			mu.Lock()
			done++
			mu.Unlock()
		}
	})
	result, urls, err := s.CloudflarePrePublish(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if result.Uploaded != 4 || len(urls) != 4 || done != 4 || fake.headCount() != 0 {
		t.Fatalf("prepublish = %+v urls=%v done=%d heads=%d", result, urls, done, fake.headCount())
	}
	st, visible, err := s.ReadView(ctx)
	if err != nil {
		t.Fatal(err)
	}
	status := s.CloudflareStatus(ctx, st, visible)
	for _, v := range views {
		url, err := s.CloudflareURL(ctx, v.Asset.ID.String())
		if err != nil || url != urls[v.Asset.ID.String()] {
			t.Fatalf("URL = %q, %v", url, err)
		}
		if status.Assets[v.Asset.ID.String()].State != "synced" {
			t.Fatalf("not synced: %+v", status)
		}
	}
	if len(st.Changes) != 4 {
		t.Fatal("prepublish cleared staged changes")
	}
	again, _, err := s.CloudflarePrePublish(ctx)
	if err != nil || again.Skipped != 4 {
		t.Fatalf("adoption = %+v, %v", again, err)
	}
	if _, err = s.Commit(ctx, git, "archive"); err != nil {
		t.Fatal(err)
	}
	if fake.putCount() != 8 {
		t.Fatalf("duplicate R2 puts during commit: %d", fake.putCount())
	}
}

const (
	fakeCFEndpoint  = "https://acct.r2.cloudflarestorage.com"
	fakeCFBucket    = "touko-images"
	fakeCFPublicURL = "https://img.eurekaimer.test"
)

func testCloudflareConfig() r2.Config {
	return r2.Config{Enabled: true, Endpoint: fakeCFEndpoint, Bucket: fakeCFBucket, PublicBaseURL: fakeCFPublicURL}
}

func writeTestCloudflareConfig(t *testing.T, dir string, cfg r2.Config, private bool) {
	t.Helper()
	content := fmt.Sprintf(`{"backend":"github","branch":"main","owner":"Owner","name":"Gallery","private":%t,"cloudflare":{"enabled":%t,"endpoint":%q,"bucket":%q,"public_base_url":%q}}`+"\n",
		private, cfg.Enabled, cfg.Endpoint, cfg.Bucket, cfg.PublicBaseURL)
	writeCloudflareConfigTestFile(t, dir, content)
}

func enableTestCloudflare(t *testing.T, s *Service, fake *fakeMirror, cfg r2.Config) {
	t.Helper()
	t.Setenv("TOUKO_R2_ACCESS_KEY_ID", "fixture-access-key")
	t.Setenv("TOUKO_R2_SECRET_ACCESS_KEY", "fixture-secret-key")
	writeTestCloudflareConfig(t, s.Dir, cfg, false)
	s.NewCloudflare = func(context.Context, r2.Config, credential.R2Pair) (r2.Mirror, error) { return fake, nil }
}

func testSourceID() string {
	raw, err := json.Marshal([]string{"owner", "gallery", "main"})
	if err != nil {
		panic(err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func testLedger(t *testing.T, ctx context.Context, s *Service, cfg r2.Config) index.MirrorLedger {
	t.Helper()
	ledger, err := index.LoadMirror(ctx, s.Dir, cfg.TargetID())
	if err != nil {
		t.Fatalf("load mirror ledger: %v", err)
	}
	return ledger
}

func ledgerEntry(t *testing.T, ledger index.MirrorLedger, key string) index.MirrorEntry {
	t.Helper()
	for _, entry := range ledger.Entries {
		if entry.Key == key {
			return entry
		}
	}
	t.Fatalf("mirror ledger has no entry for %s: %+v", key, ledger)
	return index.MirrorEntry{}
}

func testR2Failure(op, code string) error {
	return &r2.Error{Op: op, Code: code, Cause: errors.New("synthetic transport failure")}
}

func testRepositoryID(t *testing.T, ctx context.Context, s *Service) domain.RepositoryID {
	t.Helper()
	st, err := s.Store.Load(ctx)
	if err != nil || st.Manifest == nil {
		t.Fatalf("load repository identity: %v", err)
	}
	return st.Manifest.ID
}

func assertOwnedObject(t *testing.T, fake *fakeMirror, key string, data []byte, object domain.ContentObject, repositoryID domain.RepositoryID) {
	t.Helper()
	stored, ok := fake.object(key)
	if !ok {
		t.Fatalf("fake bucket has no object %s", key)
	}
	want := sha256.Sum256(data)
	if !bytes.Equal(stored.data, data) {
		t.Fatalf("object bytes differ for %s", key)
	}
	if stored.size != object.Size ||
		stored.repositoryID != repositoryID.String() || stored.sourceID != testSourceID() || stored.etag == "" {
		t.Fatalf("object metadata differs for %s: %+v", key, stored)
	}
	if object.HasHash() {
		if stored.sha256 != hex.EncodeToString(want[:]) {
			t.Fatalf("object digest differs for %s: %+v", key, stored)
		}
		return
	}
	if stored.sha256 != "" || stored.blob == "" {
		t.Fatalf("hashless object lacks blob evidence or carries a digest for %s: %+v", key, stored)
	}
}

func TestCloudflareSyncUploadsSkipsAndBuildsURL(t *testing.T) {
	ctx, r, s := realRepository(t)
	asset := stageImage(t, ctx, s)
	payload, err := os.ReadFile(staging.PayloadPath(s.Dir, asset))
	if err != nil {
		t.Fatal(err)
	}
	mustCommit(t, ctx, s, r)
	fake := newFakeMirror()
	cfg := testCloudflareConfig()
	enableTestCloudflare(t, s, fake, cfg)

	before, err := s.Store.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	head, _ := r.Head(ctx)
	result, err := s.CloudflareSync(ctx, r, CloudflareOptions{})
	if err != nil {
		t.Fatalf("CloudflareSync failed: %v", err)
	}
	key := repository.ObjectPath(asset)
	if result.Status != "synced" || result.DryRun || result.Uploaded != 1 || result.Failed != 0 || result.Pending != 0 {
		t.Fatalf("unexpected result: %+v", result)
	}
	if len(result.Items) != 1 || result.Items[0].ObjectPath != key || result.Items[0].Action != "put" || result.Items[0].Status != "synced" {
		t.Fatalf("unexpected items: %+v", result.Items)
	}
	assertOwnedObject(t, fake, key, payload, asset.Object, testRepositoryID(t, ctx, s))
	ledger := testLedger(t, ctx, s, cfg)
	if ledger.TargetID != cfg.TargetID() || ledger.Endpoint != cfg.Endpoint || ledger.Bucket != cfg.Bucket || ledger.SourceID != testSourceID() {
		t.Fatalf("unexpected ledger identity: %+v", ledger)
	}
	entry := ledgerEntry(t, ledger, key)
	if entry.State != "synced" || entry.ETag == "" || entry.Object != asset.Object || entry.ErrorCode != "" {
		t.Fatalf("unexpected receipt: %+v", entry)
	}
	gotURL, err := s.CloudflareURL(ctx, asset.ID.String())
	if err != nil || gotURL != fakeCFPublicURL+"/"+key {
		t.Fatalf("CloudflareURL = %q, %v; want %q", gotURL, err, fakeCFPublicURL+"/"+key)
	}

	after, err := s.Store.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatal("explicit Cloudflare sync changed the committed cache or staged work")
	}
	if current, _ := r.Head(ctx); current != head {
		t.Fatal("explicit Cloudflare sync changed the Git ref")
	}

	result, err = s.CloudflareSync(ctx, r, CloudflareOptions{})
	if err != nil {
		t.Fatalf("second CloudflareSync failed: %v", err)
	}
	if result.Uploaded != 0 || result.Skipped != 1 || fake.putCount() != 1 {
		t.Fatalf("repeat sync rewrote objects: %+v puts=%d", result, fake.putCount())
	}
	stored, _ := fake.object(key)
	if stored.etag != entry.ETag {
		t.Fatal("repeat sync changed the object ETag")
	}
}

func TestCloudflareAutoPublishesAddsOnly(t *testing.T) {
	ctx, r, s := realRepository(t)
	oldAsset := stageImage(t, ctx, s)
	mustCommit(t, ctx, s, r)
	fake := newFakeMirror()
	enableTestCloudflare(t, s, fake, testCloudflareConfig())

	newBytes := batchPNG(t, 7)
	views, err := s.Add(ctx, []Input{{Reader: bytes.NewReader(newBytes), Name: "new.png"}}, AddOptions{Namespace: "blog"})
	if err != nil {
		t.Fatal(err)
	}
	newAsset := views[0].Asset
	result := mustCommit(t, ctx, s, r)
	if result.Cloudflare == nil || result.Cloudflare.Status != "synced" || result.Cloudflare.Uploaded != 1 {
		t.Fatalf("automatic mirror result: %+v", result.Cloudflare)
	}
	newKey := repository.ObjectPath(newAsset)
	if keys := fake.putKeys(); len(keys) != 1 || keys[0] != newKey {
		t.Fatalf("automatic mirror uploaded %v; want only %s", keys, newKey)
	}
	assertOwnedObject(t, fake, newKey, newBytes, newAsset.Object, testRepositoryID(t, ctx, s))
	if _, ok := fake.object(repository.ObjectPath(oldAsset)); ok {
		t.Fatal("automatic mirror backfilled an old unrelated asset")
	}
	ledger := testLedger(t, ctx, s, testCloudflareConfig())
	if len(ledger.Entries) != 1 || ledgerEntry(t, ledger, newKey).State != "synced" {
		t.Fatalf("unexpected ledger: %+v", ledger)
	}

	title := "metadata only"
	if err := s.Edit(ctx, newAsset.ID.String(), EditOptions{Title: &title}); err != nil {
		t.Fatal(err)
	}
	before := fake.putCount()
	edited := mustCommit(t, ctx, s, r)
	if fake.putCount() != before {
		t.Fatal("metadata-only edit retriggered an upload")
	}
	if edited.Cloudflare != nil && edited.Cloudflare.Status != "synced" {
		t.Fatalf("metadata edit reported a mirror failure: %+v", edited.Cloudflare)
	}
}

func TestCloudflareAutoFailureKeepsPublicationAndRecovers(t *testing.T) {
	ctx, r, s := realRepository(t)
	fake := newFakeMirror()
	fake.headErr = testR2Failure("head", "network")
	enableTestCloudflare(t, s, fake, testCloudflareConfig())
	asset := stageImage(t, ctx, s)
	result := mustCommit(t, ctx, s, r)
	if result.Cloudflare == nil || result.Cloudflare.Status != "failed" || result.Cloudflare.ErrorCode != "network" {
		t.Fatalf("unexpected mirror result: %+v", result.Cloudflare)
	}
	head, err := r.Head(ctx)
	if err != nil || head != result.Head {
		t.Fatal(head, result.Head, err)
	}
	snap, err := repository.ReadSnapshot(ctx, r, head)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Assets[asset.ID].Object != asset.Object {
		t.Fatal("GitHub publication differs after mirror failure")
	}
	verified := false
	for _, entry := range snap.Entries {
		if entry.Path == repository.ObjectPath(asset) {
			verified = true
			if err := repository.VerifyObject(ctx, r, repository.BlobID(entry.SHA), asset.Object); err != nil {
				t.Fatal(err)
			}
		}
	}
	if !verified {
		t.Fatal("published object entry missing")
	}
	st, err := s.Store.Load(ctx)
	if err != nil || len(st.Changes) != 0 || st.Publication != nil || st.Head != result.Head {
		t.Fatalf("publication was rolled back or staging retained: %+v %v", st, err)
	}
	key := repository.ObjectPath(asset)
	ledger := testLedger(t, ctx, s, testCloudflareConfig())
	entry := ledgerEntry(t, ledger, key)
	if entry.State != "failed" || entry.ErrorCode != "network" {
		t.Fatalf("target-wide failure did not leave a replayable receipt: %+v", entry)
	}

	fake.mu.Lock()
	fake.headErr = nil
	fake.mu.Unlock()
	recovered, err := s.CloudflareSync(ctx, r, CloudflareOptions{})
	if err != nil || recovered.Status != "synced" || recovered.Uploaded != 1 {
		t.Fatalf("recovery sync = %+v, %v", recovered, err)
	}
	if entry := ledgerEntry(t, testLedger(t, ctx, s, testCloudflareConfig()), key); entry.State != "synced" {
		t.Fatalf("receipt not recovered: %+v", entry)
	}
}

func TestCloudflareAutoDeletesOnlyUnreferencedKeys(t *testing.T) {
	ctx, r, s := realRepository(t)
	fake := newFakeMirror()
	enableTestCloudflare(t, s, fake, testCloudflareConfig())
	first := stageImage(t, ctx, s)
	result := mustCommit(t, ctx, s, r)
	if result.Cloudflare == nil || result.Cloudflare.Uploaded != 1 {
		t.Fatalf("first automatic upload: %+v", result.Cloudflare)
	}
	secondViews, err := s.Add(ctx, []Input{{Reader: bytes.NewReader(batchPNG(t, 8)), Name: "second.png"}}, AddOptions{Namespace: "blog"})
	if err != nil {
		t.Fatal(err)
	}
	second := secondViews[0].Asset
	mustCommit(t, ctx, s, r)
	if err := s.Remove(ctx, []string{first.ID.String()}); err != nil {
		t.Fatal(err)
	}
	result = mustCommit(t, ctx, s, r)
	if result.Cloudflare == nil || result.Cloudflare.Deleted != 1 {
		t.Fatalf("delete was not mirrored: %+v", result.Cloudflare)
	}
	firstKey, secondKey := repository.ObjectPath(first), repository.ObjectPath(second)
	if deletes := fake.deleteKeys(); len(deletes) != 1 || deletes[0] != firstKey {
		t.Fatalf("deleted keys = %v; want [%s]", deletes, firstKey)
	}
	if _, ok := fake.object(secondKey); !ok {
		t.Fatal("still-referenced object was deleted")
	}
	ledger := testLedger(t, ctx, s, testCloudflareConfig())
	if ledgerEntry(t, ledger, firstKey).State != "deleted" {
		t.Fatal("delete tombstone missing")
	}
	if ledgerEntry(t, ledger, secondKey).State != "synced" {
		t.Fatal("remaining receipt changed")
	}
}

func testPNGAsset(t *testing.T, data []byte, assetPath string) domain.Asset {
	t.Helper()
	id, err := domain.NewAssetID()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 5, 6, 7, 8, 9, 0, time.UTC)
	return domain.Asset{
		ID: id, Namespace: "blog",
		Object:       domain.ContentObject{Hash: sha256.Sum256(data), MIME: "image/png", Ext: "png", Size: int64(len(data)), Width: 64, Height: 48},
		Path:         assetPath,
		OriginalName: "shared.png", Title: "shared", Tags: []string{}, Collections: []string{},
		CreatedAt: now, UpdatedAt: now,
	}
}

func testHashlessPNGAsset(t *testing.T, data []byte, assetPath string) domain.Asset {
	t.Helper()
	asset := testPNGAsset(t, data, assetPath)
	asset.Object.Hash = domain.ObjectHash{}
	return asset
}

// TestCloudflareHashlessAssetSyncsWithGitBlobEvidence proves a hashless asset
// is published and addressed by its immutable Git blob without any application
// SHA-256, that its public URL is served from that receipt, and that a repeat
// reconciliation does not rewrite it.
func TestCloudflareHashlessAssetSyncsWithGitBlobEvidence(t *testing.T) {
	ctx, r, s := realRepository(t)
	data := batchPNG(t, 71)
	key := "1750000000000000000.png"
	asset := testHashlessPNGAsset(t, data, key)
	head := publishV2Assets(t, ctx, r, s, []domain.Asset{asset}, map[string][]byte{key: data})
	snap, err := repository.ReadSnapshot(ctx, r, head)
	if err != nil {
		t.Fatal(err)
	}
	var blobID string
	for _, entry := range snap.Entries {
		if entry.Path == key {
			blobID = entry.SHA
		}
	}
	if blobID == "" {
		t.Fatal("published hashless object has no Git blob")
	}

	fake := newFakeMirror()
	cfg := testCloudflareConfig()
	enableTestCloudflare(t, s, fake, cfg)
	result, err := s.CloudflareSync(ctx, r, CloudflareOptions{})
	if err != nil || result.Status != "synced" || result.Uploaded != 1 || result.Failed != 0 {
		t.Fatalf("hashless sync = %+v, %v", result, err)
	}
	stored, ok := fake.object(key)
	if !ok {
		t.Fatal("hashless object was not uploaded")
	}
	if !bytes.Equal(stored.data, data) || stored.sha256 != "" || stored.blob != blobID {
		t.Fatalf("hashless object evidence = %+v; want bytes and blob %s with no digest", stored, blobID)
	}
	entry := ledgerEntry(t, testLedger(t, ctx, s, cfg), key)
	if entry.State != "synced" || entry.ETag == "" || entry.Object != asset.Object ||
		entry.Blob != blobID || entry.Object.HasHash() {
		t.Fatalf("unexpected hashless receipt: %+v", entry)
	}
	url, err := s.CloudflareURL(ctx, asset.ID.String())
	if err != nil || url != cfg.PublicBaseURL+"/"+key {
		t.Fatalf("hashless public URL = %q, %v; want %q", url, err, cfg.PublicBaseURL+"/"+key)
	}
	if _, err := s.CloudflareSync(ctx, r, CloudflareOptions{}); err != nil {
		t.Fatal(err)
	}
	if fake.putCount() != 1 {
		t.Fatalf("repeat sync rewrote a hashless object: %d puts", fake.putCount())
	}
}

// TestCloudflareHashlessOwnershipChanges proves the mirror never adopts or
// removes a foreign object, and removes the object only while the recorded
// immutable blob still describes it.
func TestCloudflareHashlessOwnershipChanges(t *testing.T) {
	t.Run("foreign object is not overwritten", func(t *testing.T) {
		ctx, r, s := realRepository(t)
		data := batchPNG(t, 72)
		key := "1750000000000000001.png"
		asset := testHashlessPNGAsset(t, data, key)
		publishV2Assets(t, ctx, r, s, []domain.Asset{asset}, map[string][]byte{key: data})
		fake := newFakeMirror()
		foreign := domain.RepositoryID{0, 1, 2}
		fake.setOwned(key, data, foreign.String(), strings.Repeat("f", 64), "etag-foreign")
		enableTestCloudflare(t, s, fake, testCloudflareConfig())
		result, err := s.CloudflareSync(ctx, r, CloudflareOptions{})
		var syncErr *CloudflareSyncError
		if !errors.As(err, &syncErr) || result.Status != "failed" || result.Failed != 1 {
			t.Fatalf("foreign hashless object = %+v, %v", result, err)
		}
		if len(result.Items) != 1 || result.Items[0].ErrorCode != "object_conflict" {
			t.Fatalf("unexpected items: %+v", result.Items)
		}
		if fake.putCount() != 0 {
			t.Fatal("foreign object was conditionally overwritten")
		}
		stored, _ := fake.object(key)
		if stored.etag != "etag-foreign" || !bytes.Equal(stored.data, data) {
			t.Fatal("foreign object changed")
		}
	})

	t.Run("deletion follows the recorded blob", func(t *testing.T) {
		ctx, r, s := realRepository(t)
		data := batchPNG(t, 73)
		key := "1750000000000000002.png"
		asset := testHashlessPNGAsset(t, data, key)
		publishV2Assets(t, ctx, r, s, []domain.Asset{asset}, map[string][]byte{key: data})
		fake := newFakeMirror()
		cfg := testCloudflareConfig()
		enableTestCloudflare(t, s, fake, cfg)
		if _, err := s.CloudflareSync(ctx, r, CloudflareOptions{}); err != nil {
			t.Fatal(err)
		}
		blobID := ledgerEntry(t, testLedger(t, ctx, s, cfg), key).Blob
		if blobID == "" {
			t.Fatal("hashless receipt has no blob evidence")
		}
		s.NewCloudflare = nil
		if err := s.Remove(ctx, []string{asset.ID.String()}); err != nil {
			t.Fatal(err)
		}
		mustCommit(t, ctx, s, r)
		s.NewCloudflare = func(context.Context, r2.Config, credential.R2Pair) (r2.Mirror, error) { return fake, nil }

		repositoryID := testRepositoryID(t, ctx, s).String()
		// A same-size object with a digest instead of the recorded blob is not
		// provably ours and must not be deleted.
		fake.setOwned(key, data, repositoryID, testSourceID(), "etag-forged")
		result, err := s.CloudflareSync(ctx, r, CloudflareOptions{})
		var syncErr *CloudflareSyncError
		if !errors.As(err, &syncErr) || result.Failed != 1 || len(fake.deleteKeys()) != 0 {
			t.Fatalf("forged evidence delete = %+v, %v deletes=%v", result, err, fake.deleteKeys())
		}
		if _, ok := fake.object(key); !ok {
			t.Fatal("unproven object was deleted")
		}
		if entry := ledgerEntry(t, testLedger(t, ctx, s, cfg), key); entry.State != "delete_failed" || entry.ErrorCode != "object_conflict" {
			t.Fatalf("forged evidence receipt: %+v", entry)
		}

		fake.setOwnedBlob(key, data, repositoryID, testSourceID(), "etag-owned", blobID)
		result, err = s.CloudflareSync(ctx, r, CloudflareOptions{})
		if err != nil || result.Deleted != 1 {
			t.Fatalf("blob-verified delete = %+v, %v", result, err)
		}
		if _, ok := fake.object(key); ok {
			t.Fatal("blob-verified object still exists")
		}
	})
}

// TestMergeExtraRefsUsesPublishedDestination pins the migration bridge
// contract: a changed asset carries its target in Path, and that exact path is
// the R2 key, never an asset-id fallback.
func TestMergeExtraRefsUsesPublishedDestination(t *testing.T) {
	data := batchPNG(t, 76)
	asset := testHashlessPNGAsset(t, data, "1750000000000000004.png")
	snapshot := repository.Snapshot{Entries: []repository.GitEntry{{
		Path: asset.Path, Mode: "100644", Type: "blob",
		SHA: strings.Repeat("a", 40), Size: asset.Object.Size,
	}}}
	refs := map[string]cloudflareRef{}
	if err := mergeExtraRefs(refs, snapshot, []domain.Asset{asset}); err != nil {
		t.Fatalf("mergeExtraRefs: %v", err)
	}
	ref, ok := refs[asset.Path]
	if !ok || ref.object != asset.Object || ref.entry.SHA == "" {
		t.Fatalf("published destination missing from refs: %+v", refs)
	}
	if _, ok := refs[repository.AssetObjectPath(asset.Namespace, asset.ID, asset.Object.Ext)]; ok {
		t.Fatal("bridge invented an asset-id destination")
	}

	fallback := repository.AssetObjectPath(asset.Namespace, asset.ID, asset.Object.Ext)
	if fallback == asset.Path {
		t.Fatal("test asset must distinguish the destination from the fallback")
	}
	snapshot.Entries[0].Path = fallback
	if err := mergeExtraRefs(map[string]cloudflareRef{}, snapshot, []domain.Asset{asset}); err == nil {
		t.Fatal("bridge accepted an object that is not at the published destination")
	}
}

// TestCloudflareHashlessPayloadDirectStream covers the hashless source paths:
// a proven staged payload streams straight to the put without a Git blob read,
// while a missing or unusable payload falls back to the authoritative blob.
func TestCloudflareHashlessPayloadDirectStream(t *testing.T) {
	ctx, git, s := realRepository(t)
	data := batchPNG(t, 74)
	ingested, err := ingest.Ingest(ctx, bytes.NewReader(data), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	object := ingested.Object
	object.Hash = domain.ObjectHash{}
	const key = "1750000000000000003.png"
	stagedPath := filepath.Join(t.TempDir(), "staged.png")
	if err := os.WriteFile(stagedPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	ref := cloudflareRef{
		object: object,
		entry:  repository.GitEntry{Path: key, Type: "blob", SHA: strings.Repeat("a", 40)},
	}
	newRun := func(payloads map[string]string) (*cloudflareReconcile, *countedBlobGit, *fakeMirror) {
		source := &countedBlobGit{Git: git, data: data}
		mirror := newFakeMirror()
		return &cloudflareReconcile{service: s, repo: source, mirror: mirror, payloads: payloads}, source, mirror
	}
	assertStored := func(t *testing.T, mirror *fakeMirror) {
		t.Helper()
		stored, ok := mirror.object(key)
		if !ok || !bytes.Equal(stored.data, data) {
			t.Fatalf("hashless upload did not use the expected bytes: %+v", stored)
		}
		if stored.sha256 != "" || stored.blob != ref.entry.SHA {
			t.Fatalf("hashless upload evidence: %+v", stored)
		}
	}

	t.Run("proven staged payload", func(t *testing.T) {
		run, source, mirror := newRun(map[string]string{key: stagedPath})
		if _, _, err := run.putBlob(ctx, key, ref, ""); err != nil {
			t.Fatalf("hashless putBlob: %v", err)
		}
		if source.calls != 0 {
			t.Fatalf("Git blob reads = %d, want 0 for a proven staged payload", source.calls)
		}
		assertStored(t, mirror)
	})

	t.Run("no staged payload", func(t *testing.T) {
		run, source, mirror := newRun(nil)
		if _, _, err := run.putBlob(ctx, key, ref, ""); err != nil {
			t.Fatalf("hashless putBlob: %v", err)
		}
		if source.calls != 1 {
			t.Fatalf("Git blob reads = %d, want 1", source.calls)
		}
		assertStored(t, mirror)
	})

	t.Run("wrong-size staged payload falls back", func(t *testing.T) {
		short := filepath.Join(t.TempDir(), "short.png")
		if err := os.WriteFile(short, data[:len(data)-1], 0600); err != nil {
			t.Fatal(err)
		}
		run, source, mirror := newRun(map[string]string{key: short})
		if _, _, err := run.putBlob(ctx, key, ref, ""); err != nil {
			t.Fatalf("hashless putBlob: %v", err)
		}
		if source.calls != 1 {
			t.Fatalf("Git blob reads = %d, want authoritative fallback", source.calls)
		}
		assertStored(t, mirror)
	})
}
