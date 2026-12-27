package webview

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Eurekaimer/TOUKO/internal/app"
	"github.com/Eurekaimer/TOUKO/internal/credential"
	"github.com/Eurekaimer/TOUKO/internal/repository"
)

func TestCloudflareGistSaveAndRestore(t *testing.T) {
	t.Setenv("TOUKO_R2_ACCESS_KEY_ID", "")
	t.Setenv("TOUKO_R2_SECRET_ACCESS_KEY", "")
	const filename = "touko-r2-vault-v1.json"
	var content atomic.Value
	var writes atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sentinel-private-token" {
			t.Error("missing account token")
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /gists":
			if value := content.Load(); value != nil {
				fmt.Fprintf(w, `[{"id":"abc","public":false,"files":{"%s":{"content":%q}}}]`, filename, value.(string))
			} else {
				fmt.Fprint(w, "[]")
			}
		case "POST /gists", "PATCH /gists/abc":
			var doc struct {
				Public *bool
				Files  map[string]struct{ Content string }
			}
			if json.NewDecoder(r.Body).Decode(&doc) != nil || r.Method == "POST" && (doc.Public == nil || *doc.Public) {
				t.Error("expected secret gist")
			}
			content.Store(doc.Files[filename].Content)
			writes.Add(1)
		default:
			t.Error("unexpected API request")
			w.WriteHeader(400)
		}
	}))
	defer api.Close()
	fresh := func() *fixture {
		f := newFixture(t)
		configureGitHubWorkspace(t, f.service.Dir)
		f.server.gistBaseURL = api.URL
		return f
	}
	origin := fresh()
	input := map[string]any{"enabled": false, "endpoint": "https://acct.example", "bucket": "images", "public_base_url": "https://cdn.example", "access_key_id": "id-SENTINEL", "secret_access_key": "secret-SENTINEL"}
	origin.request("POST", "/api/cloudflare/config", input, 200)
	delete(input, "access_key_id")
	delete(input, "secret_access_key")
	input["public_base_url"] = "https://updated.example"
	origin.request("POST", "/api/cloudflare/config", input, 200)
	if writes.Load() != 2 {
		t.Fatal("did not sync saved pair")
	}
	for _, trigger := range []string{"config", "credentials", "sync", "bucket"} {
		t.Run(trigger, func(t *testing.T) {
			f := fresh()
			switch trigger {
			case "config":
				f.request("GET", "/api/cloudflare/config", nil, 200)
			case "credentials":
				f.request("POST", "/api/cloudflare/credentials", map[string]any{}, 200)
			case "sync":
				f.request("POST", "/api/cloudflare/sync", map[string]any{"dry_run": true}, 400)
			case "bucket":
				if err := os.WriteFile(filepath.Join(f.service.Dir, "config.json"), []byte(`{"backend":"github","owner":"other","name":"gallery","branch":"main","cloudflare":{"enabled":true,"endpoint":"https://ACCT.example/","bucket":"images","public_base_url":"https://local.example"}}`), 0600); err != nil {
					t.Fatal(err)
				}
				f.request("GET", "/api/cloudflare/config", nil, 200)
			}
			got, found, err := credential.LoadR2(t.Context(), f.service.Dir)
			if err != nil || !found || got.SecretAccessKey != "secret-SENTINEL" {
				t.Fatalf("restore failed: %v", err)
			}
			if pair, ok, err := credential.LoadSharedR2(t.Context(), f.service.Dir, "https://acct.example", "images"); err != nil || !ok || pair != got {
				t.Fatal("missing shared credentials")
			}
			cfg, err := f.service.CloudflareSettings(t.Context())
			if err != nil || !cfg.CredentialsConfigured || cfg.Bucket != "images" {
				t.Fatal("missing restored settings")
			}
			if trigger == "bucket" {
				if !cfg.Enabled || cfg.PublicBaseURL != "https://local.example" || cfg.Endpoint != "https://ACCT.example/" {
					t.Error("overwrote local settings")
				}
			} else if cfg.Enabled || cfg.PublicBaseURL != "https://updated.example" {
				t.Error("missing repo settings")
			}
			data, err := os.ReadFile(filepath.Join(f.service.Dir, "config.json"))
			if err != nil || bytes.Contains(data, []byte("SENTINEL")) {
				t.Error("unsafe config")
			}
		})
	}
}

func TestCloudflareGistFailureDoesNotBreakLocalSettings(t *testing.T) {
	t.Setenv("TOUKO_R2_ACCESS_KEY_ID", "")
	t.Setenv("TOUKO_R2_SECRET_ACCESS_KEY", "")
	for _, status := range []int{401, 403, 404, 500} {
		f := newFixture(t)
		configureGitHubWorkspace(t, f.service.Dir)
		var calls atomic.Int32
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			http.Error(w, "secret-SENTINEL", status)
		}))
		f.server.gistBaseURL = api.URL
		f.request("GET", "/api/cloudflare/config", nil, 200)
		f.request("POST", "/api/cloudflare/credentials", map[string]any{}, 200)
		if calls.Load() != 1 {
			t.Error("restore did not run exactly once")
		}
		out := f.request("POST", "/api/cloudflare/config", map[string]any{"access_key_id": "local", "secret_access_key": "secret-SENTINEL"}, 200)
		api.Close()
		if calls.Load() != 2 || strings.Contains(out.Body.String(), "SENTINEL") {
			t.Error("unsafe Gist failure")
		}
		if pair, ok, err := credential.LoadR2(t.Context(), f.service.Dir); err != nil || !ok || pair.AccessKeyID != "local" {
			t.Error("lost saved credentials")
		}
	}
}

func TestCloudflareGistOfflineAndTimeout(t *testing.T) {
	t.Setenv("TOUKO_R2_ACCESS_KEY_ID", "")
	t.Setenv("TOUKO_R2_SECRET_ACCESS_KEY", "")
	f := newFixture(t)
	configureGitHubWorkspace(t, f.service.Dir)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cancel()
		<-r.Context().Done()
	}))
	f.server.gistBaseURL = api.URL
	f.server.tryRestoreCloudflareFromGist(ctx)
	api.Close()
	if _, ok, err := credential.LoadR2(t.Context(), f.service.Dir); ok || err != nil {
		t.Error("unexpected credentials after interrupted restore")
	}
	f.request("POST", "/api/cloudflare/config", map[string]any{"access_key_id": "local", "secret_access_key": "stored"}, 200)
	if pair, ok, err := credential.LoadR2(t.Context(), f.service.Dir); !ok || err != nil || pair.AccessKeyID != "local" {
		t.Error("offline save failed")
	}
}

func TestCloudflareGistRestoreCannotReplaceConcurrentSave(t *testing.T) {
	t.Setenv("TOUKO_R2_ACCESS_KEY_ID", "")
	t.Setenv("TOUKO_R2_SECRET_ACCESS_KEY", "")
	f := newFixture(t)
	configureGitHubWorkspace(t, f.service.Dir)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := credential.SaveR2(r.Context(), f.service.Dir, credential.R2Pair{AccessKeyID: "local", SecretAccessKey: "saved"}); err != nil {
			t.Error(err)
		}
		fmt.Fprintf(w, `[{"id":"abc","public":false,"files":{"touko-r2-vault-v1.json":{"content":%q}}}]`, `{"version":1,"repos":{"owner/gallery":{"enabled":false,"endpoint":"https://acct.example","bucket":"photos","public_base_url":"","access_key_id":"remote","secret_access_key":"remote-secret","updated_at":"2026-01-01T00:00:00Z"}},"buckets":{}}`)
	}))
	defer api.Close()
	f.server.gistBaseURL = api.URL
	got := decodeCloudflareCredentials(t, f.request("POST", "/api/cloudflare/credentials", map[string]any{}, 200))
	if got.AccessKeyID != "local" {
		t.Fatal("restore replaced a local save")
	}
}

func TestCloudflareConfigEndpointRoundTrip(t *testing.T) {
	t.Setenv("TOUKO_R2_ACCESS_KEY_ID", "")
	t.Setenv("TOUKO_R2_SECRET_ACCESS_KEY", "")
	f := newFixture(t)
	f.setup()

	out := f.request("GET", "/api/cloudflare/config", nil, 200)
	value := cloudflareSettingsJSON(t, out.Body)
	for _, field := range []string{"enabled", "endpoint", "bucket", "public_base_url", "credentials_configured"} {
		if _, ok := value[field]; !ok {
			t.Fatalf("GET response lacks %q: %v", field, value)
		}
	}
	if value["enabled"] != false || value["credentials_configured"] != false {
		t.Fatalf("initial settings = %v", value)
	}
	for _, field := range []string{"access_key_id", "secret_access_key"} {
		if _, ok := value[field]; ok {
			t.Fatalf("GET response exposes %q", field)
		}
	}

	out = f.request("POST", "/api/cloudflare/config", map[string]any{
		"enabled":           true,
		"endpoint":          "https://acct.r2.cloudflarestorage.com",
		"bucket":            "touko-images",
		"public_base_url":   "https://img.example.test",
		"access_key_id":     "access-SENTINEL",
		"secret_access_key": "secret-SENTINEL",
	}, 200)
	if strings.Contains(out.Body.String(), "SENTINEL") {
		t.Fatalf("POST response leaked credentials: %s", out.Body.String())
	}
	value = cloudflareSettingsJSON(t, out.Body)
	if value["enabled"] != true || value["credentials_configured"] != true || value["bucket"] != "touko-images" {
		t.Fatalf("saved settings = %v", value)
	}

	config, err := os.ReadFile(filepath.Join(f.service.Dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(config, []byte("SENTINEL")) {
		t.Fatal("config.json contains credentials")
	}
	credentialPath := filepath.Join(f.service.Dir, "cloudflare", "credentials.json")
	info, err := os.Stat(credentialPath)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("credential file: %v %v", info, err)
	}
	pair, found, err := credential.LoadR2(t.Context(), f.service.Dir)
	if err != nil || !found || pair.AccessKeyID != "access-SENTINEL" || pair.SecretAccessKey != "secret-SENTINEL" {
		t.Fatalf("stored credentials missing or mismatched: found=%t, err=%v", found, err)
	}
	before, err := os.ReadFile(credentialPath)
	if err != nil {
		t.Fatal(err)
	}

	// Blank credential fields keep the saved pair and a disabled toggle keeps
	// the target fields readable.
	f.request("POST", "/api/cloudflare/config", map[string]any{
		"enabled":           false,
		"endpoint":          "https://acct.r2.cloudflarestorage.com",
		"bucket":            "touko-images",
		"public_base_url":   "https://img.example.test",
		"access_key_id":     "",
		"secret_access_key": "",
	}, 200)
	after, err := os.ReadFile(credentialPath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("blank credentials rewrote the stored pair: %v", err)
	}
	value = cloudflareSettingsJSON(t, f.request("GET", "/api/cloudflare/config", nil, 200).Body)
	if value["enabled"] != false || value["endpoint"] != "https://acct.r2.cloudflarestorage.com" || value["credentials_configured"] != true {
		t.Fatalf("disabled settings were not retained: %v", value)
	}

	// A partial pair and an unsafe public base are rejected without touching
	// the saved settings or credentials.
	configBefore, err := os.ReadFile(filepath.Join(f.service.Dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []map[string]any{
		{"enabled": false, "access_key_id": "only-access-SENTINEL", "secret_access_key": ""},
		{"enabled": false, "access_key_id": "", "secret_access_key": "only-secret-SENTINEL"},
		{"enabled": true, "endpoint": "https://acct.r2.cloudflarestorage.com", "bucket": "touko-images", "public_base_url": "https://img.example.test/%2e%2e/secret"},
	} {
		out := f.request("POST", "/api/cloudflare/config", body, 400)
		var failure struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(out.Body.Bytes(), &failure); err != nil {
			t.Fatal(err)
		}
		if failure.Error.Code != "configuration_invalid" || failure.Error.Message == "" {
			t.Fatalf("settings rejection = %s", out.Body.String())
		}
		if strings.Contains(out.Body.String(), "SENTINEL") {
			t.Fatalf("settings rejection leaked a credential: %s", out.Body.String())
		}
	}
	configAfter, err := os.ReadFile(filepath.Join(f.service.Dir, "config.json"))
	if err != nil || !bytes.Equal(configBefore, configAfter) {
		t.Fatal("rejected settings rewrote config.json")
	}
	after, err = os.ReadFile(credentialPath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("rejected settings rewrote the stored pair")
	}

	// The endpoint requires the exact same CSRF and Origin protections as the
	// other member mutations.
	req := httptest.NewRequest("POST", testOrigin+"/api/cloudflare/config", strings.NewReader(`{"enabled":false}`))
	req.Header.Set("Origin", testOrigin)
	req.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	f.server.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("missing CSRF status = %d", recorder.Code)
	}
}

func TestCloudflareConfigEndpointIsMemberScoped(t *testing.T) {
	t.Setenv("TOUKO_R2_ACCESS_KEY_ID", "")
	t.Setenv("TOUKO_R2_SECRET_ACCESS_KEY", "")
	f := newFixture(t)
	f.setup()
	location := repository.Location{Backend: "localgit", Path: filepath.Join(f.root, "second.git"), Branch: "main"}
	target, err := f.server.spaces.selectLocation(t.Context(), location)
	if err != nil {
		t.Fatal(err)
	}
	memberPath := workspaceURL(target.workspaceID) + "api/cloudflare/config"
	post := func(body any) *httptest.ResponseRecorder {
		t.Helper()
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest("POST", testOrigin+memberPath, bytes.NewReader(data))
		req.Header.Set("Origin", testOrigin)
		req.Header.Set("X-Touko-CSRF", target.csrf)
		req.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		f.server.ServeHTTP(recorder, req)
		if recorder.Code != http.StatusOK {
			t.Fatalf("member POST status %d: %s", recorder.Code, recorder.Body.String())
		}
		return recorder
	}
	post(map[string]any{
		"enabled":           true,
		"endpoint":          "https://member.r2.cloudflarestorage.com",
		"bucket":            "member-bucket",
		"public_base_url":   "https://member.example.test",
		"access_key_id":     "member-access-SENTINEL",
		"secret_access_key": "member-secret-SENTINEL",
	})

	req := httptest.NewRequest("GET", testOrigin+memberPath, nil)
	recorder := httptest.NewRecorder()
	f.server.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("member GET status %d: %s", recorder.Code, recorder.Body.String())
	}
	var member map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &member); err != nil {
		t.Fatal(err)
	}
	if member["bucket"] != "member-bucket" || member["credentials_configured"] != true {
		t.Fatalf("member settings = %v", member)
	}

	root := cloudflareSettingsJSON(t, f.request("GET", "/api/cloudflare/config", nil, 200).Body)
	if root["enabled"] != false || root["credentials_configured"] != false || root["bucket"] != "" {
		t.Fatalf("member settings leaked into the root workspace: %v", root)
	}
	if _, err := os.Stat(filepath.Join(f.service.Dir, "cloudflare", "credentials.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("root workspace gained member credentials: %v", err)
	}
	if _, found, err := credential.LoadSharedR2(t.Context(), f.service.Dir, "https://member.r2.cloudflarestorage.com", "member-bucket"); err != nil || !found {
		t.Fatalf("missing shared bucket credentials: %v", err)
	}
	memberPair, found, err := credential.LoadR2(t.Context(), target.service.Dir)
	if err != nil || !found || memberPair.AccessKeyID != "member-access-SENTINEL" {
		t.Fatalf("member credentials missing or mismatched: found=%t, err=%v", found, err)
	}
	if strings.Contains(recorder.Body.String(), "SENTINEL") {
		t.Fatal("member response leaked credentials")
	}
}

func TestCloudflareFailRedactsSavedWorkspaceCredentials(t *testing.T) {
	f := newFixture(t)
	f.setup()
	t.Setenv("TOUKO_R2_ACCESS_KEY_ID", "")
	t.Setenv("TOUKO_R2_SECRET_ACCESS_KEY", "")
	if _, err := f.service.UpdateCloudflareSettings(t.Context(), app.CloudflareConfigInput{
		AccessKeyID: "saved-access-SENTINEL", SecretAccessKey: "saved-secret-SENTINEL",
	}); err != nil {
		t.Fatal(err)
	}
	out := httptest.NewRecorder()
	f.server.fail(out, http.StatusBadRequest, "usage", "access=saved-access-SENTINEL secret=saved-secret-SENTINEL")
	body := out.Body.String()
	if strings.Contains(body, "saved-access-SENTINEL") || strings.Contains(body, "saved-secret-SENTINEL") {
		t.Fatalf("saved credential exposed: %s", body)
	}
	if !strings.Contains(body, "[redacted]") {
		t.Fatalf("saved credentials not replaced: %s", body)
	}
}

type cloudflareCredentialsJSON struct {
	AccessKeyID     string `json:"access_key_id"`
	SecretAccessKey string `json:"secret_access_key"`
	Source          string `json:"source"`
}

func decodeCloudflareCredentials(t *testing.T, out *httptest.ResponseRecorder) cloudflareCredentialsJSON {
	t.Helper()
	if out.Code != http.StatusOK {
		t.Fatalf("credentials status %d: %s", out.Code, out.Body.String())
	}
	if out.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("credentials response is cacheable: %q", out.Header().Get("Cache-Control"))
	}
	var value cloudflareCredentialsJSON
	if err := json.Unmarshal(out.Body.Bytes(), &value); err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(out.Body.Bytes(), &fields); err != nil {
		t.Fatal(err)
	}
	if len(fields) != 3 {
		t.Fatalf("credentials response fields = %v", fields)
	}
	return value
}

func TestCloudflareCredentialsEndpointIsPostOnlyAndProtected(t *testing.T) {
	t.Setenv("TOUKO_R2_ACCESS_KEY_ID", "")
	t.Setenv("TOUKO_R2_SECRET_ACCESS_KEY", "")
	f := newFixture(t)
	f.setup()
	path := "/api/cloudflare/credentials"

	value := decodeCloudflareCredentials(t, cloudflareRequest(t, f, http.MethodPost, path, `{}`, nil))
	if value.Source != "none" || value.AccessKeyID != "" || value.SecretAccessKey != "" {
		t.Fatalf("unconfigured credentials = %+v", value)
	}

	out := cloudflareRequest(t, f, http.MethodGet, path, "", nil)
	if out.Code != http.StatusMethodNotAllowed || out.Header().Get("Allow") != "POST" {
		t.Fatalf("GET credentials: status=%d allow=%q", out.Code, out.Header().Get("Allow"))
	}

	for _, body := range []string{`{"access_key_id":"unexpected"}`, `null`, `[]`, ``, `{} {}`} {
		out := cloudflareRequest(t, f, http.MethodPost, path, body, nil)
		if out.Code != http.StatusBadRequest {
			t.Fatalf("body %q status = %d: %s", body, out.Code, out.Body.String())
		}
	}

	for name, mutate := range map[string]func(*http.Request){
		"missing csrf": func(req *http.Request) { req.Header.Del("X-Touko-CSRF") },
		"wrong csrf":   func(req *http.Request) { req.Header.Set("X-Touko-CSRF", "wrong-token") },
		"missing origin": func(req *http.Request) {
			req.Header.Del("Origin")
		},
		"wrong origin": func(req *http.Request) { req.Header.Set("Origin", "https://evil.example") },
	} {
		out := cloudflareRequest(t, f, http.MethodPost, path, `{}`, mutate)
		if out.Code != http.StatusForbidden {
			t.Fatalf("%s status = %d: %s", name, out.Code, out.Body.String())
		}
	}
}

func TestCloudflareCredentialsAreWorkspaceScopedAndNeverMixed(t *testing.T) {
	t.Setenv("TOUKO_R2_ACCESS_KEY_ID", "")
	t.Setenv("TOUKO_R2_SECRET_ACCESS_KEY", "")
	f := newFixture(t)
	f.setup()
	location := repository.Location{Backend: "localgit", Path: filepath.Join(f.root, "credentials-member.git"), Branch: "main"}
	target, err := f.server.spaces.selectLocation(t.Context(), location)
	if err != nil {
		t.Fatal(err)
	}
	memberPath := workspaceURL(target.workspaceID) + "api/cloudflare/credentials"
	memberGet := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, testOrigin+path, nil)
		recorder := httptest.NewRecorder()
		f.server.ServeHTTP(recorder, req)
		return recorder
	}
	memberCredentials := func() cloudflareCredentialsJSON {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, testOrigin+memberPath, strings.NewReader(`{}`))
		req.Header.Set("Origin", testOrigin)
		req.Header.Set("X-Touko-CSRF", target.csrf)
		req.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		f.server.ServeHTTP(recorder, req)
		return decodeCloudflareCredentials(t, recorder)
	}

	memberPair := credential.R2Pair{AccessKeyID: "member-access-SENTINEL", SecretAccessKey: "member-secret-SENTINEL"}
	if err := credential.SaveR2(t.Context(), target.service.Dir, memberPair); err != nil {
		t.Fatal(err)
	}
	value := memberCredentials()
	if value.Source != "saved" || value.AccessKeyID != memberPair.AccessKeyID || value.SecretAccessKey != memberPair.SecretAccessKey {
		t.Fatalf("member credentials = %+v", value)
	}
	root := decodeCloudflareCredentials(t, f.request("POST", "/api/cloudflare/credentials", map[string]any{}, 200))
	if root.Source != "none" || root.AccessKeyID != "" || root.SecretAccessKey != "" {
		t.Fatalf("member credentials leaked into the root workspace: %+v", root)
	}

	rootPair := credential.R2Pair{AccessKeyID: "root-access-SENTINEL", SecretAccessKey: "root-secret-SENTINEL"}
	if err := credential.SaveR2(t.Context(), f.service.Dir, rootPair); err != nil {
		t.Fatal(err)
	}
	value = memberCredentials()
	if value.Source != "saved" || value.AccessKeyID != memberPair.AccessKeyID {
		t.Fatalf("root credentials replaced the member pair: %+v", value)
	}
	root = decodeCloudflareCredentials(t, f.request("POST", "/api/cloudflare/credentials", map[string]any{}, 200))
	if root.Source != "saved" || root.AccessKeyID != rootPair.AccessKeyID || root.SecretAccessKey != rootPair.SecretAccessKey {
		t.Fatalf("root credentials = %+v", root)
	}

	// A complete environment pair is used only when the workspace has no saved
	// file, and a saved pair always wins instead of mixing both sources.
	envPair := credential.R2Pair{AccessKeyID: "env-access-SENTINEL", SecretAccessKey: "env-secret-SENTINEL"}
	t.Setenv("TOUKO_R2_ACCESS_KEY_ID", envPair.AccessKeyID)
	t.Setenv("TOUKO_R2_SECRET_ACCESS_KEY", envPair.SecretAccessKey)
	value = memberCredentials()
	if value.Source != "saved" || value.AccessKeyID != memberPair.AccessKeyID {
		t.Fatalf("environment overrode a saved member pair: %+v", value)
	}
	if err := os.Remove(filepath.Join(target.service.Dir, "cloudflare", "credentials.json")); err != nil {
		t.Fatal(err)
	}
	value = memberCredentials()
	if value.Source != "environment" || value.AccessKeyID != envPair.AccessKeyID || value.SecretAccessKey != envPair.SecretAccessKey {
		t.Fatalf("environment fallback = %+v", value)
	}
	root = decodeCloudflareCredentials(t, f.request("POST", "/api/cloudflare/credentials", map[string]any{}, 200))
	if root.Source != "saved" || root.AccessKeyID != rootPair.AccessKeyID {
		t.Fatalf("environment overrode the saved root pair: %+v", root)
	}
	if err := os.Remove(filepath.Join(f.service.Dir, "cloudflare", "credentials.json")); err != nil {
		t.Fatal(err)
	}
	// A partial environment pair is not a usable source and is never completed
	// with a saved value.
	t.Setenv("TOUKO_R2_SECRET_ACCESS_KEY", "")
	root = decodeCloudflareCredentials(t, f.request("POST", "/api/cloudflare/credentials", map[string]any{}, 200))
	if root.Source != "none" || root.AccessKeyID != "" || root.SecretAccessKey != "" {
		t.Fatalf("partial environment pair was mixed: %+v", root)
	}

	for _, path := range []string{"/api/cloudflare/config", "/api/state"} {
		out := f.request("GET", path, nil, 200)
		for _, secret := range []string{memberPair.AccessKeyID, memberPair.SecretAccessKey, rootPair.AccessKeyID, rootPair.SecretAccessKey, envPair.AccessKeyID, envPair.SecretAccessKey} {
			if strings.Contains(out.Body.String(), secret) {
				t.Fatalf("GET %s exposed %q: %s", path, secret, out.Body.String())
			}
		}
	}
	for _, path := range []string{"api/cloudflare/config", "api/state"} {
		out := memberGet(workspaceURL(target.workspaceID) + path)
		if out.Code != http.StatusOK {
			t.Fatalf("member GET %s status = %d: %s", path, out.Code, out.Body.String())
		}
		for _, secret := range []string{memberPair.AccessKeyID, memberPair.SecretAccessKey, rootPair.AccessKeyID, rootPair.SecretAccessKey, envPair.AccessKeyID, envPair.SecretAccessKey} {
			if strings.Contains(out.Body.String(), secret) {
				t.Fatalf("member GET %s exposed %q: %s", path, secret, out.Body.String())
			}
		}
	}
}

func TestCloudflareCredentialsCorruptSavedFileIsControlled(t *testing.T) {
	t.Setenv("TOUKO_R2_ACCESS_KEY_ID", "")
	t.Setenv("TOUKO_R2_SECRET_ACCESS_KEY", "")
	f := newFixture(t)
	f.setup()
	dir := filepath.Join(f.service.Dir, "cloudflare")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	corrupt := `{"version":1,"access_key_id":"corrupt-access-SENTINEL","secret_access_key":""}`
	if err := os.WriteFile(filepath.Join(dir, "credentials.json"), []byte(corrupt), 0600); err != nil {
		t.Fatal(err)
	}
	out := f.request("POST", "/api/cloudflare/credentials", map[string]any{}, 500)
	if out.Code != http.StatusInternalServerError || strings.Contains(out.Body.String(), "corrupt-access-SENTINEL") {
		t.Fatalf("corrupt credentials response = %d: %s", out.Code, out.Body.String())
	}
	config := f.request("GET", "/api/cloudflare/config", nil, 200)
	if strings.Contains(config.Body.String(), "corrupt-access-SENTINEL") {
		t.Fatalf("config exposed corrupt credentials: %s", config.Body.String())
	}
	var settings map[string]any
	if err := json.Unmarshal(config.Body.Bytes(), &settings); err != nil || settings["credentials_configured"] != false {
		t.Fatalf("config readiness = %v, err=%v", settings, err)
	}
}
