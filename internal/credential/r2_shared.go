package credential

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Eurekaimer/TOUKO/internal/atomicfile"
	"github.com/Eurekaimer/TOUKO/internal/r2"
	"github.com/gofrs/flock"
)

// R2BucketKey uses the same target identity as the mirror, excluding its public URL.
func R2BucketKey(endpoint, bucket string) string {
	cfg := r2.Config{Endpoint: strings.TrimSpace(endpoint), Bucket: strings.TrimSpace(bucket)}
	host := cfg.NormalizedEndpoint()
	if host == "" || r2.ValidateBucket(cfg.Bucket) != nil || strings.Contains(cfg.Bucket, "|") {
		return ""
	}
	return host + "|" + cfg.Bucket
}

func sharedR2Path(dir string) string {
	dir = filepath.Clean(dir)
	id, parent := filepath.Base(dir), filepath.Dir(dir)
	if filepath.Base(parent) == "workspaces" && len(id) == 64 && strings.Trim(id, "0123456789abcdef") == "" {
		dir = filepath.Dir(parent)
	}
	return filepath.Join(dir, "cloudflare", "shared-credentials.json")
}

const sharedR2Limit = 1 << 20

type sharedPairs map[string]r2CredentialsFile

func readSharedR2(path string) (sharedPairs, error) {
	var pairs sharedPairs
	found, err := readR2File(path, sharedR2Limit, &pairs)
	if err != nil || !found {
		return nil, err
	}
	if pairs == nil {
		return nil, errors.New("invalid shared Cloudflare credentials")
	}
	for _, record := range pairs {
		if !record.valid() {
			return nil, errors.New("invalid shared Cloudflare credentials")
		}
	}
	return pairs, nil
}

func LoadSharedR2(ctx context.Context, stateDir, endpoint, bucket string) (R2Pair, bool, error) {
	if err := ctx.Err(); err != nil {
		return R2Pair{}, false, err
	}
	key := R2BucketKey(endpoint, bucket)
	if key == "" {
		return R2Pair{}, false, nil
	}
	pairs, err := readSharedR2(sharedR2Path(stateDir))
	record, found := pairs[key]
	return R2Pair{AccessKeyID: record.AccessKeyID, SecretAccessKey: record.SecretAccessKey}, found, err
}

func SaveSharedR2(ctx context.Context, stateDir, endpoint, bucket string, pair R2Pair) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ValidateR2Pair(pair); err != nil {
		return err
	}
	key := R2BucketKey(endpoint, bucket)
	if key == "" {
		return errors.New("invalid Cloudflare credential target")
	}
	path := sharedR2Path(stateDir)
	if err := secureR2Directory(filepath.Dir(path)); err != nil {
		return err
	}
	// Workspace locks are independent. Serialize the shared read-modify-write across processes.
	lock := flock.New(path+".lock", flock.SetPermissions(0600))
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if _, err := lock.TryLockContext(ctx, 10*time.Millisecond); err != nil {
		return err
	}
	defer lock.Unlock()
	pairs, err := readSharedR2(path)
	if err != nil {
		return err
	}
	if pairs == nil {
		pairs = make(sharedPairs)
	}
	pairs[key] = r2CredentialsFile{Version: r2CredentialsVersion, AccessKeyID: pair.AccessKeyID, SecretAccessKey: pair.SecretAccessKey}
	data, err := json.Marshal(pairs)
	if err != nil || len(data) >= sharedR2Limit {
		return errors.New("cannot encode shared Cloudflare credentials")
	}
	return atomicfile.Write(ctx, path, append(data, '\n'), 0600)
}

// ResolveR2 callers (including CLI sync) only have a state directory. Read the
// target lazily, and only if neither higher-priority source supplied a pair.
func sharedR2ForWorkspace(ctx context.Context, dir string) (R2Pair, bool, error) {
	var config struct {
		Cloudflare r2.Config `json:"cloudflare"`
	}
	data, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if errors.Is(err, os.ErrNotExist) {
		return R2Pair{}, false, nil
	}
	if err != nil || json.Unmarshal(data, &config) != nil {
		return R2Pair{}, false, errors.New("cannot read Cloudflare credential target")
	}
	return LoadSharedR2(ctx, dir, config.Cloudflare.Endpoint, config.Cloudflare.Bucket)
}
