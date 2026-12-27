package domain

import (
	"fmt"
	"path"
	"strings"
	"time"
	"unicode"
)

type Namespace string

func validNamespace(s string) bool {
	if len(s) == 0 || len(s) > 63 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || i > 0 && (c == '_' || c == '-') {
			continue
		}
		return false
	}
	return true
}

func ParseNamespace(s string) (Namespace, error) {
	if s == "" {
		s = "default"
	}
	if !validNamespace(s) {
		return "", fmt.Errorf("invalid namespace %q: use a single lowercase ASCII slug", s)
	}
	return Namespace(s), nil
}

type Repository struct {
	FormatVersion int          `json:"format_version"`
	ID            RepositoryID `json:"repository_id"`
	HashAlgorithm string       `json:"hash_algorithm"`
}

// ContentObject describes immutable image bytes and their SHA-256 digest.
// An optional digest is omitted from JSON entirely when absent, so a hashless
// upload never advertises an all-zero hash as if it were a real digest.
type ContentObject struct {
	Hash   ObjectHash `json:"hash,omitzero"`
	MIME   string     `json:"mime"`
	Ext    string     `json:"ext"`
	Size   int64      `json:"size"`
	Width  int        `json:"width"`
	Height int        `json:"height"`
}

func (o ContentObject) HasHash() bool { return o.Hash != (ObjectHash{}) }

type Asset struct {
	ID           AssetID       `json:"id"`
	Namespace    Namespace     `json:"namespace"`
	Object       ContentObject `json:"object"`
	Path         string        `json:"path,omitempty"`
	OriginalName string        `json:"original_name"`
	Title        string        `json:"title"`
	Tags         []string      `json:"tags"`
	Collections  []string      `json:"collections"`
	CreatedAt    time.Time     `json:"created_at"`
	UpdatedAt    time.Time     `json:"updated_at"`
}

func (o ContentObject) Validate() error {
	mime := map[string]string{
		"png": "image/png", "jpg": "image/jpeg", "gif": "image/gif", "webp": "image/webp",
	}[o.Ext]
	if mime == "" || mime != o.MIME || o.Size <= 0 || o.Size > 100_000_000 || o.Width <= 0 || o.Height <= 0 {
		return fmt.Errorf("invalid content object description")
	}
	return nil
}

// Asset.Validate accepts a missing content hash only for an asset that owns an
// explicit, safe repository path. Exact-byte verification is then unavailable,
// so the path itself must be the identity: the per-upload timestamp name is
// never reused and the published Git blob is immutable. A zero hash is never an
// equality signal.
func (a Asset) Validate() error {
	if a.ID == (AssetID{}) || !validNamespace(string(a.Namespace)) || a.CreatedAt.IsZero() || a.UpdatedAt.IsZero() || a.UpdatedAt.Before(a.CreatedAt) {
		return fmt.Errorf("invalid asset identity, namespace or timestamps")
	}
	if a.Path != "" {
		if err := ValidateRepositoryPath(a.Path); err != nil {
			return err
		}
	}
	if !a.Object.HasHash() && a.Path == "" {
		return fmt.Errorf("asset has no content hash")
	}
	return a.Object.Validate()
}

// ValidateRepositoryPath accepts only normalized relative POSIX paths outside
// Git internals and TOUKO metadata. It applies to both files and directories.
func ValidateRepositoryPath(value string) error {
	if value == "" || value == "." || path.Clean(value) != value || strings.HasPrefix(value, "/") || strings.Contains(value, "\\") {
		return fmt.Errorf("invalid repository path %q", value)
	}
	for _, part := range strings.Split(value, "/") {
		if part == ".." || strings.EqualFold(part, ".git") || strings.EqualFold(part, ".touko") {
			return fmt.Errorf("reserved or unsafe repository path %q", value)
		}
	}
	for _, r := range value {
		if unicode.IsControl(r) {
			return fmt.Errorf("control character in repository path %q", value)
		}
	}
	return nil
}
