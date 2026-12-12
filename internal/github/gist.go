package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Eurekaimer/TOUKO/internal/credential"
	"github.com/Eurekaimer/TOUKO/internal/r2"
)

const vaultFilename = "touko-r2-vault-v1.json"
const vaultDescription = "TOUKO Private R2 Configuration Vault"
const maxVaultSize = 1 << 20

var errInvalidVault = errors.New("invalid private R2 vault")

// GistClient only uses the authenticated user's Gists API. Never follow raw
// URLs, redirects or pagination links with a token or vault request body.
type GistClient struct{ BaseURL string }

type R2Vault struct {
	Version int                           `json:"version"`
	Repos   map[string]R2VaultRepoEntry   `json:"repos"`
	Buckets map[string]R2VaultBucketEntry `json:"buckets"`
}

type R2VaultRepoEntry struct {
	r2.Config
	R2VaultBucketEntry
}

type R2VaultBucketEntry struct {
	AccessKeyID     string    `json:"access_key_id"`
	SecretAccessKey string    `json:"secret_access_key"`
	UpdatedAt       time.Time `json:"updated_at"`
}

func (e R2VaultBucketEntry) Pair() credential.R2Pair {
	return credential.R2Pair{AccessKeyID: e.AccessKeyID, SecretAccessKey: e.SecretAccessKey}
}

func ValidR2RepoSlug(slug string) bool {
	owner, repo, ok := strings.Cut(slug, "/")
	return ok && validName(owner) && validName(repo) && slug == strings.ToLower(slug)
}

func (v R2Vault) valid() bool {
	if v.Version != 1 || v.Repos == nil || v.Buckets == nil {
		return false
	}
	for slug, e := range v.Repos {
		if !ValidR2RepoSlug(slug) || e.UpdatedAt.IsZero() || (e.Enabled && e.Config.Validate() != nil) {
			return false
		}
		if e.Pair() != (credential.R2Pair{}) && credential.ValidateR2Pair(e.Pair()) != nil {
			return false
		}
	}
	for key, e := range v.Buckets {
		endpoint, bucket, ok := strings.Cut(key, "|")
		if !ok || key != credential.R2BucketKey(endpoint, bucket) || e.UpdatedAt.IsZero() || credential.ValidateR2Pair(e.Pair()) != nil {
			return false
		}
	}
	return true
}

type gistFile struct {
	Content   string `json:"content"`
	Truncated bool   `json:"truncated,omitempty"`
}
type gist struct {
	ID        string              `json:"id"`
	Public    *bool               `json:"public"`
	Truncated bool                `json:"truncated"`
	Files     map[string]gistFile `json:"files"`
}

func (c GistClient) request(ctx context.Context, token, method, path string, body []byte, result any) (bool, error) {
	if strings.TrimSpace(token) == "" {
		return false, errors.New("GitHub authentication required")
	}
	base := strings.TrimRight(c.BaseURL, "/")
	if base == "" {
		base = "https://api.github.com"
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, bytes.NewReader(body))
	if err != nil {
		return false, errors.New("invalid Gist request")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-GitHub-Api-Version", apiVersion)
	req.Header.Set("Accept", jsonAccept)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := http.Client{Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return false, errors.New("GitHub Gist request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, fmt.Errorf("GitHub Gist HTTP %d", resp.StatusCode)
	}
	if result != nil {
		decoder := json.NewDecoder(io.LimitReader(resp.Body, 8<<20))
		if decoder.Decode(result) != nil || decoder.Decode(&struct{}{}) != io.EOF {
			return false, errInvalidVault
		}
	}
	return strings.Contains(resp.Header.Get("Link"), `rel="next"`), nil
}

// LoadR2Vault returns an empty ID only if no private vault exists.
func (c GistClient) LoadR2Vault(ctx context.Context, token string) (R2Vault, string, error) {
	for page := 1; ; page++ {
		path := "/gists?per_page=100"
		if page > 1 {
			path += fmt.Sprintf("&page=%d", page)
		}
		var list []gist
		more, err := c.request(ctx, token, http.MethodGet, path, nil, &list)
		if err != nil {
			return R2Vault{}, "", err
		}
		if list == nil {
			return R2Vault{}, "", errInvalidVault
		}
		for _, g := range list {
			file, ok := g.Files[vaultFilename]
			if !ok || g.Public == nil || *g.Public {
				continue
			}
			if !validName(g.ID) {
				return R2Vault{}, "", errInvalidVault
			}
			if g.Truncated || file.Truncated || file.Content == "" {
				var full gist
				if _, err := c.request(ctx, token, http.MethodGet, "/gists/"+g.ID, nil, &full); err != nil {
					return R2Vault{}, "", err
				}
				if full.Public == nil || *full.Public {
					continue
				}
				file = full.Files[vaultFilename]
				if full.ID != g.ID || full.Truncated || file.Truncated {
					return R2Vault{}, "", errInvalidVault
				}
			}
			if len(file.Content) > maxVaultSize {
				return R2Vault{}, "", errInvalidVault
			}
			var vault R2Vault
			decoder := json.NewDecoder(strings.NewReader(file.Content))
			decoder.DisallowUnknownFields()
			if decoder.Decode(&vault) != nil || decoder.Decode(&struct{}{}) != io.EOF || !vault.valid() {
				return R2Vault{}, "", errInvalidVault
			}
			return vault, g.ID, nil
		}
		if !more && len(list) < 100 {
			break
		}
	}
	return R2Vault{Version: 1, Repos: make(map[string]R2VaultRepoEntry), Buckets: make(map[string]R2VaultBucketEntry)}, "", nil
}

func (c GistClient) UpsertR2Vault(ctx context.Context, token, repoSlug string, cfg r2.Config, pair credential.R2Pair) error {
	slug := strings.ToLower(repoSlug)
	if !ValidR2RepoSlug(slug) || (pair != (credential.R2Pair{}) && credential.ValidateR2Pair(pair) != nil) {
		return errInvalidVault
	}
	vault, id, err := c.LoadR2Vault(ctx, token)
	if err != nil {
		return err
	}
	entry := R2VaultBucketEntry{AccessKeyID: pair.AccessKeyID, SecretAccessKey: pair.SecretAccessKey, UpdatedAt: time.Now().UTC()}
	vault.Repos[slug] = R2VaultRepoEntry{Config: cfg, R2VaultBucketEntry: entry}
	if key := credential.R2BucketKey(cfg.Endpoint, cfg.Bucket); key != "" && pair.AccessKeyID != "" {
		vault.Buckets[key] = entry
	}
	if !vault.valid() {
		return errInvalidVault
	}
	content, err := json.Marshal(vault)
	if err != nil || len(content) > maxVaultSize {
		return errInvalidVault
	}
	payload := map[string]any{"description": vaultDescription, "files": map[string]gistFile{vaultFilename: {Content: string(content)}}}
	method, path := http.MethodPatch, "/gists/"+id
	if id == "" {
		method, path = http.MethodPost, "/gists"
		payload["public"] = false
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return errInvalidVault
	}
	_, err = c.request(ctx, token, method, path, body, nil)
	return err
}
