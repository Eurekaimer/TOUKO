package webview

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/Eurekaimer/TOUKO/internal/app"
	"github.com/Eurekaimer/TOUKO/internal/credential"
	"github.com/Eurekaimer/TOUKO/internal/github"
	"github.com/Eurekaimer/TOUKO/internal/r2"
)

// cloudflareSync mirrors the authoritative GitHub snapshot. The request body is
// exactly {"dry_run":bool}; no endpoint, bucket or credential is accepted from
// the browser. lazyGit keeps the same GitHub API backend as other writes while
// deferring credential resolution until a configured mirror needs HEAD.
func (s *Server) cloudflareSync(w http.ResponseWriter, r *http.Request) (any, error) {
	var input struct {
		DryRun bool `json:"dry_run"`
	}
	if err := decodeJSON(w, r, &input); err != nil {
		return nil, err
	}
	s.tryRestoreCloudflareFromGist(r.Context())
	return s.service.CloudflareSync(r.Context(), &lazyGit{server: s}, app.CloudflareOptions{DryRun: input.DryRun})
}

// cloudflareCredentials returns this member's effective R2 pair for masked
// settings autofill. The body must be exactly {}; the route is POST-only and
// inherits the exact Host/Origin/CSRF, no-store and workMu protections. A saved
// workspace pair wins over a complete environment pair, and neither source is
// mixed. This is the only response that intentionally carries the values.
func (s *Server) cloudflareCredentials(w http.ResponseWriter, r *http.Request) (any, error) {
	if err := decodeJSON(w, r, &struct{}{}); err != nil {
		return nil, err
	}
	s.tryRestoreCloudflareFromGist(r.Context())
	return s.service.CloudflareCredentials(r.Context())
}

// cloudflareConfig reads or replaces only this member's optional Cloudflare
// settings. GET never returns credentials, only whether a usable pair exists.
// POST accepts credentials but stores them in the workspace's private 0600
// credential file, never in config.json, and never echoes them back. A private
// vault update is best-effort and never changes the local save result.
func (s *Server) cloudflareConfig(w http.ResponseWriter, r *http.Request) (any, error) {
	if r.Method == http.MethodGet {
		s.tryRestoreCloudflareFromGist(r.Context())
		return s.service.CloudflareSettings(r.Context())
	}
	var input struct {
		Enabled         bool   `json:"enabled"`
		Endpoint        string `json:"endpoint"`
		Bucket          string `json:"bucket"`
		PublicBaseURL   string `json:"public_base_url"`
		AccessKeyID     string `json:"access_key_id"`
		SecretAccessKey string `json:"secret_access_key"`
	}
	if err := decodeJSON(w, r, &input); err != nil {
		return nil, err
	}
	view, err := s.service.UpdateCloudflareSettings(r.Context(), app.CloudflareConfigInput{
		Enabled:         input.Enabled,
		Endpoint:        input.Endpoint,
		Bucket:          input.Bucket,
		PublicBaseURL:   input.PublicBaseURL,
		AccessKeyID:     input.AccessKeyID,
		SecretAccessKey: input.SecretAccessKey,
	})
	if err == nil {
		s.syncCloudflareToGist(r.Context(), view)
	}
	return view, err
}

func (s *Server) gistIdentity(ctx context.Context) (slug, token string) {
	loc, err := s.location(ctx)
	if err != nil || loc == nil || loc.Backend != "github" {
		return "", ""
	}
	slug = strings.ToLower(loc.Owner + "/" + loc.Name)
	if !github.ValidR2RepoSlug(slug) {
		return "", ""
	}
	token, _, err = s.credentials(ctx, false)
	if err != nil || token == "" {
		return "", ""
	}
	// Do not send placeholder credentials to production GitHub.
	if s.authOwner().gistBaseURL == "" && !strings.HasPrefix(token, "ghp_") && !strings.HasPrefix(token, "gho_") && !strings.HasPrefix(token, "ghu_") && !strings.HasPrefix(token, "github_pat_") {
		return "", ""
	}
	return slug, token
}

func (s *Server) syncCloudflareToGist(ctx context.Context, view app.CloudflareConfigView) {
	// Environment overrides belong to the process, not the saved settings.
	saved, err := s.service.CloudflareCredentials(ctx)
	if err != nil || saved.Source != "saved" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	slug, token := s.gistIdentity(ctx)
	if token == "" {
		return
	}
	root := s.authOwner()
	root.gistWriteMu.Lock()
	defer root.gistWriteMu.Unlock()
	cfg := r2.Config{Enabled: view.Enabled, Endpoint: view.Endpoint, Bucket: view.Bucket, PublicBaseURL: view.PublicBaseURL}
	pair := credential.R2Pair{AccessKeyID: saved.AccessKeyID, SecretAccessKey: saved.SecretAccessKey}
	client := github.GistClient{BaseURL: root.gistBaseURL}
	_ = client.UpsertR2Vault(ctx, token, slug, cfg, pair)
}

func (s *Server) tryRestoreCloudflareFromGist(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	local, err := s.service.CloudflareSettings(ctx)
	if err != nil || local.CredentialsConfigured {
		return
	}
	if _, found, err := credential.EnvironmentR2(); err != nil || found {
		return
	}
	if _, found, err := credential.LoadR2(ctx, s.service.Dir); err != nil || found {
		return
	}
	slug, token := s.gistIdentity(ctx)
	if token == "" {
		return
	}
	s.gistRestore.Do(func() {
		client := github.GistClient{BaseURL: s.authOwner().gistBaseURL}
		vault, _, err := client.LoadR2Vault(ctx, token)
		if err != nil {
			return
		}
		in, ok := restoredCloudflareSettings(local, slug, vault)
		if ok {
			_ = s.service.RestoreCloudflareSettings(ctx, in, local)
		}
	})
}

func restoredCloudflareSettings(local app.CloudflareConfigView, slug string, vault github.R2Vault) (app.CloudflareConfigInput, bool) {
	entry, matched := vault.Repos[slug]
	in := app.CloudflareConfigInput{Enabled: local.Enabled, Endpoint: local.Endpoint, Bucket: local.Bucket, PublicBaseURL: local.PublicBaseURL}
	var pair credential.R2Pair
	if matched {
		if in.Endpoint == "" {
			in.Endpoint = entry.Endpoint
		}
		if in.Bucket == "" {
			in.Bucket = entry.Bucket
		}
		if local == (app.CloudflareConfigView{}) {
			in.Enabled = entry.Enabled
		}
		// A repository may have changed buckets on another machine. Do
		// not mix that target's credentials or public URL into this one.
		key := credential.R2BucketKey(in.Endpoint, in.Bucket)
		if (local.Endpoint == "" && local.Bucket == "") || (key != "" && key == credential.R2BucketKey(entry.Endpoint, entry.Bucket)) {
			pair = entry.Pair()
			if in.PublicBaseURL == "" {
				in.PublicBaseURL = entry.PublicBaseURL
			}
		}
	}
	if pair.AccessKeyID == "" {
		key := credential.R2BucketKey(in.Endpoint, in.Bucket)
		pair = vault.Buckets[key].Pair()
	}
	in.AccessKeyID, in.SecretAccessKey = pair.AccessKeyID, pair.SecretAccessKey
	return in, credential.ValidateR2Pair(pair) == nil
}
