package github

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Eurekaimer/TOUKO/internal/credential"
	"github.com/Eurekaimer/TOUKO/internal/r2"
)

func TestR2VaultPrivateMerge(t *testing.T) {
	cfg := r2.Config{Enabled: true, Endpoint: "https://R2.example/", Bucket: "photos", PublicBaseURL: "https://cdn.example"}
	pair := credential.R2Pair{AccessKeyID: "id", SecretAccessKey: "secret"}
	// Only the authenticated API may receive credentials, including on pagination.
	var mu sync.Mutex
	var content string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer token" {
			t.Error("missing auth")
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /gists":
			if r.URL.Query().Get("per_page") != "100" {
				t.Error("wrong page size")
			}
			if r.URL.Query().Get("page") == "" {
				w.Header().Set("Link", `<https://untrusted.invalid/>; rel="next"`)
				fmt.Fprintf(w, `[{"id":"public","public":true,"files":{%q:{"content":"invalid"}}},{"id":"unknown","files":{%q:{}}}]`, vaultFilename, vaultFilename)
			} else if content == "" {
				fmt.Fprint(w, `[]`)
			} else {
				fmt.Fprintf(w, `[{"id":"private","public":false,"files":{%q:{"truncated":true}}}]`, vaultFilename)
			}
		case "GET /gists/private":
			fmt.Fprintf(w, `{"id":"private","public":false,"files":{%q:{"content":%q}}}`, vaultFilename, content)
		case "POST /gists", "PATCH /gists/private":
			var payload struct {
				Public      *bool
				Description string
				Files       map[string]gistFile
			}
			if json.NewDecoder(r.Body).Decode(&payload) != nil || payload.Description != vaultDescription {
				t.Error("invalid payload")
			}
			if r.Method == "POST" && (payload.Public == nil || *payload.Public || content != "") {
				t.Error("not a new secret Gist")
			}
			content = payload.Files[vaultFilename].Content
		default:
			t.Errorf("unexpected API operation %s %s", r.Method, r.URL.Path)
			w.WriteHeader(400)
		}
	}))
	defer api.Close()
	c := GistClient{BaseURL: api.URL}
	for _, repo := range []string{"One", "Two"} {
		if err := c.UpsertR2Vault(t.Context(), "token", "Owner/"+repo, cfg, pair); err != nil {
			t.Fatal(err)
		}
	}
	v, id, err := c.LoadR2Vault(t.Context(), "token")
	if err != nil || id != "private" || v.Repos["owner/one"].Config != cfg || v.Repos["owner/two"].Pair() != pair || v.Buckets["https://r2.example|photos"].Pair() != pair {
		t.Fatalf("merge failed: %v", err)
	}
}

func TestR2VaultRejectsMalformedAndPublicDetail(t *testing.T) {
	for _, content := range []string{`{"version":2,"repos":{},"buckets":{}}`, `{"version":1,"repos":{},"buckets":{},"SENTINEL":1}`, `{"version":1,"repos":{},"buckets":{}} {}`, `{"version":1,"repos":{"a/b":{"access_key_id":"SENTINEL","updated_at":"2026-05-01T00:00:00Z"}},"buckets":{}}`, "public"} {
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "GET" {
				t.Error("unexpected write")
			}
			if r.URL.Path == "/gists" {
				fmt.Fprintf(w, `[{"id":"a","public":false,"files":{%q:{}}}]`, vaultFilename)
				return
			}
			fmt.Fprintf(w, `{"id":"a","public":%t,"files":{%q:{"content":%q}}}`, content == "public", vaultFilename, content)
		}))
		c := GistClient{BaseURL: api.URL}
		_, id, err := c.LoadR2Vault(t.Context(), "token")
		api.Close()
		if id != "" || (err == nil) != (content == "public") || strings.Contains(fmt.Sprint(err), "SENTINEL") {
			t.Errorf("invalid vault accepted or disclosed: %v", err)
		}
	}
}
