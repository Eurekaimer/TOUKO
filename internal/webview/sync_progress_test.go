package webview

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSyncStreamReportsRealStagesAndResult(t *testing.T) {
	f := newFixture(t)
	f.setup()
	server := httptest.NewServer(f.server)
	defer server.Close()
	req, err := http.NewRequest(http.MethodPost, server.URL+"/api/sync", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	req.Host = strings.TrimPrefix(testOrigin, "http://")
	req.Header.Set("Origin", testOrigin)
	req.Header.Set("X-Touko-CSRF", f.csrf)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/x-ndjson")
	out, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Body.Close()
	if out.StatusCode != http.StatusOK || !strings.Contains(out.Header.Get("Content-Type"), "application/x-ndjson") {
		t.Fatalf("unexpected stream response: %d %q", out.StatusCode, out.Header.Get("Content-Type"))
	}
	body, err := io.ReadAll(out.Body)
	if err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	var stages []string
	var status int
	var data map[string]any
	for {
		var event struct {
			Type     string `json:"type"`
			Progress struct {
				Phase string `json:"phase"`
			} `json:"progress"`
			Status int            `json:"status"`
			Data   map[string]any `json:"data"`
		}
		if err := decoder.Decode(&event); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if event.Type == "progress" {
			stages = append(stages, event.Progress.Phase)
		}
		if event.Type == "result" {
			status, data = event.Status, event.Data
		}
	}
	if strings.Join(stages, ",") != "preparing,local-copy,indexing" {
		t.Fatalf("unexpected actual sync stages: %v", stages)
	}
	if status != http.StatusOK || data["head"] == nil {
		t.Fatalf("sync result missing or failed: status=%d data=%v", status, data)
	}
	if strings.Contains(string(body), "sentinel-private-token") {
		t.Fatal("stream exposed a credential")
	}
}
