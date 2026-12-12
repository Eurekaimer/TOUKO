package webview

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Eurekaimer/TOUKO/internal/app"
	"github.com/Eurekaimer/TOUKO/internal/domain"
	"github.com/Eurekaimer/TOUKO/internal/repository"
)

type writeGitHub struct {
	read    *cloudflareGitHub
	block   chan struct{}
	started chan struct{}
}

func (a *writeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		a.read.ServeHTTP(w, r)
		return
	}
	if a.block != nil && strings.HasSuffix(r.URL.Path, "/git/blobs") {
		select {
		case a.started <- struct{}{}:
		default:
		}
		select {
		case <-a.block:
		case <-r.Context().Done():
			return
		}
	}
	respond := func(v any, err error) {
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	switch {
	case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/git/blobs"):
		var in struct {
			Content string `json:"content"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			respond(nil, err)
			return
		}
		data, err := base64.StdEncoding.DecodeString(in.Content)
		if err != nil {
			respond(nil, err)
			return
		}
		id, err := a.read.git.CreateBlob(r.Context(), bytes.NewReader(data), int64(len(data)))
		respond(map[string]any{"sha": id}, err)
	case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/git/trees"):
		var in struct {
			Base repository.TreeID `json:"base_tree"`
			Tree []struct {
				Path string             `json:"path"`
				SHA  *repository.BlobID `json:"sha"`
			} `json:"tree"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			respond(nil, err)
			return
		}
		changes := make([]repository.TreeChange, 0, len(in.Tree))
		for _, v := range in.Tree {
			changes = append(changes, repository.TreeChange{Path: v.Path, Blob: v.SHA})
		}
		id, err := a.read.git.CreateTree(r.Context(), in.Base, changes)
		respond(map[string]any{"sha": id}, err)
	case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/git/commits"):
		var in struct {
			Tree    repository.TreeID       `json:"tree"`
			Parents []domain.RepositoryHead `json:"parents"`
			Message string                  `json:"message"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			respond(nil, err)
			return
		}
		id, err := a.read.git.CreateCommit(r.Context(), in.Tree, in.Parents[0], in.Message)
		respond(map[string]any{"sha": id}, err)
	case r.Method == "PATCH":
		var in struct {
			SHA domain.RepositoryHead `json:"sha"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			respond(nil, err)
			return
		}
		head, err := a.read.git.Head(r.Context())
		if err == nil {
			err = a.read.git.UpdateRef(r.Context(), head, in.SHA)
		}
		respond(map[string]any{}, err)
	default:
		http.Error(w, "unexpected request", 404)
	}
}
func streamRequest(t *testing.T, f *fixture, body string) []map[string]json.RawMessage {
	t.Helper()
	out := cloudflareRequest(t, f, "POST", "/api/commit", body, func(r *http.Request) { r.Header.Set("Accept", "application/x-ndjson") })
	if out.Code != 200 {
		t.Fatalf("stream: %d %s", out.Code, out.Body.String())
	}
	dec := json.NewDecoder(out.Body)
	var records []map[string]json.RawMessage
	for {
		var v map[string]json.RawMessage
		err := dec.Decode(&v)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		records = append(records, v)
	}
	return records
}
func TestPublishWorkspaceAndLibraryRoutes(t *testing.T) {
	f := newFixture(t)
	f.setup()
	config, err := f.server.spaces.loadViews()
	if err != nil {
		t.Fatal(err)
	}
	lib := libraryView{ID: "0123456789abcdef0123456789abcdef", Name: "Gallery", Workspaces: []string{"default"}}
	config.Libraries = append(config.Libraries, lib)
	if err := f.server.spaces.saveViews(config); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/w/default/api/publish/status", libraryURL(lib.ID) + "api/publish/status"} {
		out := f.request("GET", path, nil, 200)
		if !strings.Contains(out.Body.String(), `"workspace_id":"default"`) || !strings.Contains(out.Body.String(), `"state":"idle"`) {
			t.Fatalf("status %s: %s", path, out.Body.String())
		}
	}
	csrf, err := f.server.spaces.libraryCSRF(lib.ID)
	if err != nil {
		t.Fatal(err)
	}
	out := libraryCall(t, f, "POST", libraryURL(lib.ID)+"api/publish/retry", map[string]any{}, csrf)
	if out.Code != 200 || !strings.Contains(out.Body.String(), `"members"`) {
		t.Fatalf("retry: %s", out.Body.String())
	}
}

func TestStreamCommitDirect(t *testing.T) {
	f := newFixture(t)
	f.setup()
	f.add()
	records := streamRequest(t, f, `{"message":"direct","prefer_cloudflare":false}`)
	if len(records) < 2 {
		t.Fatalf("missing progress: %v", records)
	}
	var result struct {
		Mode       string `json:"mode"`
		AssetCount int    `json:"asset_count"`
	}
	if err := json.Unmarshal(records[len(records)-1]["data"], &result); err != nil || result.Mode != "direct" || result.AssetCount != 1 {
		t.Fatalf("result %+v %v", result, err)
	}
}
func TestStreamCloudflareFastAndBackground(t *testing.T) {
	f := newCloudflareFixture(t, false)
	backend := http.DefaultTransport.(cloudflareTransport).handler.(*cloudflareGitHub)
	writer := &writeGitHub{read: backend, block: make(chan struct{}), started: make(chan struct{}, 8)}
	http.DefaultTransport = cloudflareTransport{handler: writer, fallback: http.DefaultTransport.(cloudflareTransport).fallback}
	_, err := f.service.Add(t.Context(), []app.Input{{Reader: bytes.NewReader(cloudflareImageBytes(t, 9)), Name: "new.png"}}, app.AddOptions{Namespace: "images"})
	if err != nil {
		t.Fatal(err)
	}
	records := streamRequest(t, f.fixture, `{"message":"archive"}`)
	var result struct {
		Mode string                  `json:"mode"`
		URLs map[string]string       `json:"urls"`
		Job  BackgroundPublishStatus `json:"background_job"`
	}
	if err := json.Unmarshal(records[len(records)-1]["data"], &result); err != nil || result.Mode != "cloudflare_fast" || len(result.URLs) != 1 || result.Job.State != "running" {
		t.Fatalf("result %+v %v", result, err)
	}
	select {
	case <-writer.started:
	case <-time.After(5 * time.Second):
		t.Fatal("archive did not start")
	}
	state := f.request("GET", "/api/publish/status", nil, 200)
	if !strings.Contains(state.Body.String(), `"state":"running"`) {
		t.Fatal(state.Body.String())
	}
	for id := range result.URLs {
		out := f.request("GET", "/api/assets/"+id+"/url?provider=cloudflare", nil, 200)
		if !strings.Contains(out.Body.String(), result.URLs[id]) {
			t.Fatal(out.Body.String())
		}
	}
	close(writer.block)
	f.server.publish.wg.Wait()
	state = f.request("GET", "/api/publish/status", nil, 200)
	if !strings.Contains(state.Body.String(), `"state":"succeeded"`) {
		t.Fatal(state.Body.String())
	}
	f.mirror.mu.Lock()
	puts := f.mirror.seq
	f.mirror.mu.Unlock()
	if puts != 1 {
		t.Fatalf("R2 duplicate puts: %d", puts)
	}
}
func TestHostCloseJoinsBlockedArchive(t *testing.T) {
	f := newCloudflareFixture(t, false)
	transport := http.DefaultTransport.(cloudflareTransport)
	writer := &writeGitHub{read: transport.handler.(*cloudflareGitHub), block: make(chan struct{}), started: make(chan struct{}, 1)}
	http.DefaultTransport = cloudflareTransport{handler: writer, fallback: transport.fallback}
	f.add()
	host, err := Listen(t.Context(), f.service, "sentinel-private-token", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	if err := host.handler.startPublish("cancel on close", false); err != nil {
		t.Fatal(err)
	}
	select {
	case <-writer.started:
	case <-time.After(5 * time.Second):
		t.Fatal("archive did not start")
	}
	if err := host.Close(); err != nil {
		t.Fatal(err)
	}
	if status := host.handler.publish.snapshot("default"); status.State != "failed" || status.Error == "" {
		t.Fatalf("job not joined on close: %+v", status)
	}
	st, err := f.service.Store.Load(t.Context())
	if err != nil || len(st.Changes) != 1 {
		t.Fatalf("canceled staging: %v %v", st.Changes, err)
	}
}

func TestPublishRetryAndClose(t *testing.T) {
	f := newFixture(t)
	f.setup()
	f.add()
	f.server.publish.mu.Lock()
	f.server.publish.status = BackgroundPublishStatus{State: "failed", CommitMsg: "retry"}
	f.server.publish.mu.Unlock()
	f.server.workMu.Lock()
	out := f.request("POST", "/api/publish/retry", map[string]any{}, 200)
	if !strings.Contains(out.Body.String(), `"state":"running"`) {
		t.Fatal(out.Body.String())
	}
	status := f.request("GET", "/api/publish/status", nil, 200)
	if !strings.Contains(status.Body.String(), `"state":"running"`) {
		t.Fatal(status.Body.String())
	}
	f.server.workMu.Unlock()
	f.server.publish.wg.Wait()
	if got := f.server.publish.snapshot("default").State; got != "succeeded" {
		t.Fatalf("retry: %s", got)
	}
	f.server.workMu.Lock()
	if err := f.server.startPublish("cancel", false); err != nil {
		t.Fatal(err)
	}
	f.server.spaces.cancelPublishes()
	done := make(chan struct{})
	go func() { f.server.publish.close(); close(done) }()
	f.server.workMu.Unlock()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("close did not join job")
	}
	if got := f.server.publish.snapshot("default").State; got != "failed" {
		t.Fatal(fmt.Sprintf("canceled job: %s", got))
	}
}
