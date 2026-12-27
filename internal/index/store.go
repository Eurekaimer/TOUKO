package index

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sync"

	"github.com/Eurekaimer/TOUKO/internal/domain"
	"github.com/Eurekaimer/TOUKO/internal/repository"
	_ "modernc.org/sqlite"
)

type Publication struct {
	BaseHead      domain.RepositoryHead
	CandidateHead domain.RepositoryHead
	CandidateTree string
	// Operation marks journals that are not rebuildable from a staged batch.
	// Migration owns its validation and recovery for these values.
	Operation string   `json:",omitempty"`
	Deletions []string `json:",omitempty"`
}

type State struct {
	Head        domain.RepositoryHead
	Tree        string
	Manifest    *domain.Repository
	BaseHead    domain.RepositoryHead
	Assets      map[domain.AssetID]domain.Asset
	ImageBlobs  map[domain.AssetID]repository.BlobID
	Changes     map[domain.AssetID]domain.Change
	Publication *Publication
}

type Store struct {
	DB  *sql.DB
	dir string
	mu  sync.Mutex
}

const schema = `
CREATE TABLE repository_state (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    head TEXT NOT NULL,
    tree TEXT NOT NULL,
    manifest BLOB
);
INSERT INTO repository_state (singleton, head, tree, manifest) VALUES (1, '', '', NULL);
CREATE TABLE assets (id TEXT PRIMARY KEY, metadata BLOB NOT NULL);
PRAGMA user_version = 2;
`

// The tree key keeps these optional cache entries valid even if an older
// process updates the main index without maintaining image_blobs.
const imageBlobSchema = `CREATE TABLE IF NOT EXISTS image_blobs (
    asset_id TEXT PRIMARY KEY,
    tree TEXT NOT NULL,
    blob TEXT NOT NULL
);`

func Open(ctx context.Context, stateDir string) (*Store, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		return nil, fmt.Errorf("create state directory: %w", err)
	}
	if err := os.Chmod(stateDir, 0700); err != nil {
		return nil, fmt.Errorf("secure state directory: %w", err)
	}
	path, err := filepath.Abs(filepath.Join(stateDir, "index.db"))
	if err != nil {
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, fmt.Errorf("create index: %w", err)
	}
	if err := file.Chmod(0600); err != nil {
		file.Close()
		return nil, fmt.Errorf("secure index: %w", err)
	}
	if err := file.Close(); err != nil {
		return nil, err
	}
	uriPath := filepath.ToSlash(path)
	if filepath.VolumeName(path) != "" && uriPath[0] != '/' {
		uriPath = "/" + uriPath
	}
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: uriPath}).String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	s := &Store{DB: db, dir: filepath.Dir(path)}
	if err := s.initialize(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("open index: %w", err)
	}
	return s, nil
}

func (s *Store) initialize(ctx context.Context) error {
	var version int
	if err := s.DB.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version < 0 || version > 2 {
		return corrupt("unsupported SQLite user_version %d", version)
	}
	for _, pragma := range []string{"PRAGMA journal_mode = WAL", "PRAGMA foreign_keys = ON"} {
		if _, err := s.DB.ExecContext(ctx, pragma); err != nil {
			return err
		}
	}
	if _, err := s.DB.ExecContext(ctx, imageBlobSchema); err != nil {
		return err
	}
	if version == 1 {
		return s.migrate(ctx)
	}
	if version == 2 {
		_, err := LoadWorkspace(ctx, s.dir)
		return err
	}
	if _, err := os.Stat(filepath.Join(s.dir, workspaceName)); errors.Is(err, os.ErrNotExist) {
		if err := saveWorkspace(ctx, s.dir, State{}); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else if _, err := LoadWorkspace(ctx, s.dir); err != nil {
		return err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, schema); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) Close() error { return s.DB.Close() }

func corrupt(format string, args ...any) error {
	return fmt.Errorf("%w: %s", domain.ErrRepositoryCorrupt, fmt.Sprintf(format, args...))
}

func (s *Store) Load(ctx context.Context) (State, error) {
	return s.load(ctx, nil)
}

// LoadForPreview projects a single committed row from the same transaction
// as Load. The returned state is read-only and must never be saved.
func (s *Store) LoadForPreview(ctx context.Context, id domain.AssetID) (State, error) {
	return s.load(ctx, &id)
}

func (s *Store) load(ctx context.Context, only *domain.AssetID) (State, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state, err := LoadWorkspace(ctx, s.dir)
	if err != nil {
		return State{}, err
	}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return State{}, err
	}
	defer tx.Rollback()
	var manifest []byte
	err = tx.QueryRowContext(ctx, "SELECT head, tree, manifest FROM repository_state WHERE singleton = 1").Scan(&state.Head, &state.Tree, &manifest)
	if errors.Is(err, sql.ErrNoRows) {
		return State{}, corrupt("missing repository state")
	}
	if err != nil {
		return State{}, err
	}
	identity := state.Manifest
	state.Manifest = nil
	if manifest != nil {
		m, err := repository.DecodeManifest(manifest)
		if err != nil {
			return State{}, err
		}
		state.Manifest = &m
		if identity != nil && identity.ID != m.ID {
			return State{}, corrupt("cache repository identity differs from durable workspace")
		}
	}
	if err := loadAssets(ctx, tx, &state, only); err != nil {
		return State{}, err
	}
	// Old indexes without blob IDs need the full placement set so one Git
	// tree scan can populate the legacy preview cache for the entire gallery.
	if only != nil && state.ImageBlobs[*only] == "" {
		if _, committed := state.Assets[*only]; committed {
			if err := loadAssets(ctx, tx, &state, nil); err != nil {
				return State{}, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return State{}, err
	}
	return state, nil
}

func loadAssets(ctx context.Context, tx *sql.Tx, state *State, only *domain.AssetID) error {
	const query = `SELECT a.id, a.metadata, b.blob FROM assets a
LEFT JOIN image_blobs b ON b.asset_id = a.id AND b.tree = ?`
	var rows *sql.Rows
	var err error
	if only == nil {
		rows, err = tx.QueryContext(ctx, query, state.Tree)
	} else {
		rows, err = tx.QueryContext(ctx, query+" WHERE a.id = ?", state.Tree, only.String())
	}
	if err != nil {
		return err
	}
	defer rows.Close()
	var batch []assetRow
	var size int
	for rows.Next() {
		var row assetRow
		if err := rows.Scan(&row.id, &row.metadata, &row.blob); err != nil {
			return err
		}
		batch = append(batch, row)
		size += len(row.metadata)
		if len(batch) == 256 || size >= 1<<20 {
			if err := decodeRows(state, batch); err != nil {
				return err
			}
			clear(batch)
			batch, size = batch[:0], 0
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return decodeRows(state, batch)
}

type assetRow struct {
	id       string
	metadata []byte
	blob     sql.NullString
	asset    domain.Asset
	err      error
}

// SQLite owns one cursor. Decode bounded groups away from that cursor, then
// update the maps in scan order, preserving the first validation error.
func decodeRows(state *State, rows []assetRow) error {
	var wg sync.WaitGroup
	workers := min(runtime.GOMAXPROCS(0), 4, 1+len(rows)/32)
	decode := func(group []assetRow) {
		for i := range group {
			row := &group[i]
			row.asset, row.err = repository.DecodeAsset(row.metadata, row.id+".json")
			if row.err != nil {
				return
			}
		}
	}
	for n := 1; n < workers; n++ {
		wg.Go(func() { decode(rows[(n-1)*len(rows)/workers : n*len(rows)/workers]) })
	}
	decode(rows[(workers-1)*len(rows)/workers:])
	wg.Wait()
	for i := range rows {
		row := &rows[i]
		if row.err != nil {
			return row.err
		}
		state.Assets[row.asset.ID] = row.asset
		if row.blob.Valid {
			if state.ImageBlobs == nil {
				state.ImageBlobs = make(map[domain.AssetID]repository.BlobID, len(rows))
			}
			state.ImageBlobs[row.asset.ID] = repository.BlobID(row.blob.String)
		}
	}
	return nil
}

// SaveWorkspace persists an operation that changed only unpublished work.
// The caller holds the workspace lock from Load through this atomic rename.
func (s *Store) SaveWorkspace(ctx context.Context, state State) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return saveWorkspace(ctx, s.dir, state)
}

func (s *Store) Save(ctx context.Context, state State) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Validate both halves before changing either. The committed cache is written
	// first: a failed final workspace rename must leave the publication journal
	// and its staged batch intact, even if the new committed HEAD is already cached.
	workspaceData, err := encodeWorkspace(state)
	if err != nil {
		return err
	}
	var manifest []byte
	if state.Manifest != nil {
		manifest, err = repository.EncodeManifest(*state.Manifest)
		if err != nil {
			return err
		}
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "DELETE FROM assets"); err != nil {
		return err
	}
	insert, err := tx.PrepareContext(ctx, "INSERT INTO assets (id, metadata) VALUES (?, ?)")
	if err != nil {
		return err
	}
	defer insert.Close()
	for id, a := range state.Assets {
		if id != a.ID {
			return corrupt("asset map key differs from metadata ID")
		}
		metadata, err := repository.EncodeAsset(a)
		if err != nil {
			return err
		}
		if _, err := insert.ExecContext(ctx, id.String(), metadata); err != nil {
			return err
		}
	}
	if err := saveImageBlobs(ctx, tx, state); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO repository_state (singleton, head, tree, manifest) VALUES (1, ?, ?, ?)
ON CONFLICT(singleton) DO UPDATE SET head = excluded.head, tree = excluded.tree, manifest = excluded.manifest`, string(state.Head), state.Tree, manifest); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return writeWorkspace(ctx, s.dir, workspaceData)
}

func saveImageBlobs(ctx context.Context, tx *sql.Tx, state State) error {
	if len(state.ImageBlobs) == 0 {
		return nil
	}
	var cachedTree string
	err := tx.QueryRowContext(ctx, "SELECT tree FROM image_blobs LIMIT 1").Scan(&cachedTree)
	if err == nil && cachedTree == state.Tree {
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM image_blobs"); err != nil {
		return err
	}
	stmt, err := tx.PrepareContext(ctx, "INSERT INTO image_blobs (asset_id, tree, blob) VALUES (?, ?, ?)")
	if err != nil {
		return err
	}
	defer stmt.Close()
	for id, blob := range state.ImageBlobs {
		if _, err := stmt.ExecContext(ctx, id.String(), state.Tree, blob); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) SavePublication(ctx context.Context, publication *Publication) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	state, err := LoadWorkspace(ctx, s.dir)
	if err != nil {
		return err
	}
	state.Publication = publication
	return saveWorkspace(ctx, s.dir, state)
}
