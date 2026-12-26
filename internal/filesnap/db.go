// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package filesnap

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
	_ "github.com/mattn/go-sqlite3"
)

// DBName is the file a snapshot directory holds.
const DBName = "snapshots.db"

const schema = `
CREATE TABLE IF NOT EXISTS blobs (
	id     INTEGER PRIMARY KEY,
	sha    BLOB NOT NULL UNIQUE,
	size   INTEGER NOT NULL,
	z      BLOB NOT NULL
);
-- A tree is one git work tree, or one configured root for the files in it
-- that belong to no work tree. verified_at is when the last whole scan
-- began. It vouches for the versions with seen_at 0: that scan found each
-- of them still on disk, and fixed the end of every other.
CREATE TABLE IF NOT EXISTS trees (
	id          INTEGER PRIMARY KEY,
	path        TEXT NOT NULL UNIQUE,
	git         INTEGER NOT NULL,
	head        TEXT NOT NULL DEFAULT '',
	verified_at INTEGER NOT NULL DEFAULT 0,
	waiting     INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS files (
	id   INTEGER PRIMARY KEY,
	path TEXT NOT NULL UNIQUE,
	tree INTEGER NOT NULL REFERENCES trees(id)
);
CREATE INDEX IF NOT EXISTS idx_files_tree ON files(tree);
-- One row per state a file was seen in. The bytes were on disk from
-- changed_at (the inode's change time, or later) to seen_at. seen_at is 0
-- on a row the last scan of its tree found to hold, whose end is the later
-- of read_at and the tree's verified_at. ctime is 0 when the disk gave no
-- change time: then changed_at is the read, and nothing is known between
-- two sightings.
CREATE TABLE IF NOT EXISTS versions (
	id         INTEGER PRIMARY KEY,
	file       INTEGER NOT NULL REFERENCES files(id),
	state      TEXT NOT NULL,
	blob       INTEGER REFERENCES blobs(id),
	reason     TEXT NOT NULL DEFAULT '',
	changed_at INTEGER NOT NULL,
	read_at    INTEGER NOT NULL,
	seen_at    INTEGER NOT NULL DEFAULT 0,
	size       INTEGER NOT NULL DEFAULT 0,
	mtime      INTEGER NOT NULL DEFAULT 0,
	ctime      INTEGER NOT NULL DEFAULT 0,
	ino        INTEGER NOT NULL DEFAULT 0,
	mode       INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_versions_file ON versions(file, id);
CREATE INDEX IF NOT EXISTS idx_versions_blob ON versions(blob) WHERE blob IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_versions_read ON versions(read_at);
`

// State is what a scan found at a path.
type State string

const (
	Content  State = "content"  // the bytes are kept
	Absent   State = "absent"   // no file was there
	Withheld State = "withheld" // refused as a credential, bytes never kept
	TooLarge State = "toolarge" // over the size limit, bytes not kept
	Unread   State = "unread"   // could not be read, or never held still
)

// DB is one snapshot store.
type DB struct {
	db   *sql.DB
	path string
	enc  *zstd.Encoder
}

var decoder = sync.OnceValues(func() (*zstd.Decoder, error) { return zstd.NewReader(nil) })

func dsn(path, query string) string {
	p := filepath.ToSlash(path)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return (&url.URL{Scheme: "file", Path: p, RawQuery: query}).String()
}

// walLimit is the size the write-ahead log is cut back to once its content
// is in the store proper. One scan can write Limits.MaxNew through it.
const walLimit = 8 << 20

// Create opens the store in dir for writing, making dir (but never its
// parent) if needed: a missing parent means an unmounted volume, and
// making it would put the store on the disk under the mount point.
func Create(dir string) (*DB, error) {
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	path := filepath.Join(dir, DBName)
	if err := makePrivate(dir, path); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite3", dsn(path, "_auto_vacuum=incremental&_journal_mode=WAL&_synchronous=NORMAL&_busy_timeout=10000&_txlock=immediate&_foreign_keys=1"))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(fmt.Sprintf("PRAGMA journal_size_limit = %d;", walLimit) + schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("snapshot store %s: %w", path, err)
	}
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault), zstd.WithEncoderConcurrency(1))
	if err != nil {
		db.Close()
		return nil, err
	}
	return &DB{db: db, path: path, enc: enc}, nil
}

// makePrivate makes the store the owner's alone, whoever made its folder
// and files and with what mode: it holds copies of private source. SQLite
// gives the files it adds the mode of the database.
func makePrivate(dir, path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	f.Close()
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		if err := os.Chmod(p, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	// A folder with other things in it is not only the store's to close.
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), DBName) {
			return nil
		}
	}
	return os.Chmod(dir, 0o700)
}

// OpenRead opens the store in dir read-only. A directory with no store
// gives an error for which errors.Is(err, os.ErrNotExist) holds.
func OpenRead(dir string) (*DB, error) {
	path := filepath.Join(dir, DBName)
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite3", dsn(path, "mode=ro&_query_only=1&_busy_timeout=10000"))
	if err != nil {
		return nil, err
	}
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM trees").Scan(&n); err != nil {
		db.Close()
		return nil, fmt.Errorf("snapshot store %s: %w", path, err)
	}
	return &DB{db: db, path: path}, nil
}

// Path is the store's file.
func (d *DB) Path() string { return d.path }

// Close closes the store.
func (d *DB) Close() error { return d.db.Close() }

// Version is one state of one file.
type Version struct {
	Path   string
	State  State
	Reason string
	// The state held from ChangedAt to SeenAt, as far as the disk's own
	// change times can say.
	ChangedAt, SeenAt time.Time
	// Proven says the disk's change times were there to say it. If not, the
	// state was found at ChangedAt and again at SeenAt, and may have been
	// another in between; for content the two are then the same moment.
	Proven bool
	Size   int64
	Mode   os.FileMode
	Store  string

	blob int64
	db   *DB
}

// Bytes returns the kept content, checked against its hash.
func (v Version) Bytes() ([]byte, error) {
	var z, sum []byte
	if err := v.db.db.QueryRow("SELECT z, sha FROM blobs WHERE id = ?", v.blob).Scan(&z, &sum); err != nil {
		return nil, fmt.Errorf("snapshot of %s: %w", v.Path, err)
	}
	dec, err := decoder()
	if err != nil {
		return nil, err
	}
	b, err := dec.DecodeAll(z, nil)
	if err != nil {
		return nil, fmt.Errorf("snapshot of %s: %w", v.Path, err)
	}
	if got := sha256.Sum256(b); string(got[:]) != string(sum) {
		return nil, fmt.Errorf("snapshot of %s does not match its hash", v.Path)
	}
	return b, nil
}

// History returns every version of the paths, oldest first. No paths
// means every file with a version that begins at or after since.
func (d *DB) History(paths []string, since time.Time) (map[string][]Version, error) {
	const q = `SELECT f.path, v.state, v.reason, v.changed_at,
	CASE WHEN v.seen_at != 0 THEN v.seen_at ELSE MAX(v.read_at, t.verified_at) END,
	v.ctime != 0, v.size, v.mode, COALESCE(v.blob, 0)
	FROM files f JOIN trees t ON t.id = f.tree JOIN versions v ON v.file = f.id `
	out := map[string][]Version{}
	read := func(where string, args ...any) error {
		rows, err := d.db.Query(q+where+" ORDER BY v.id", args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var v Version
			var from, to int64
			if err := rows.Scan(&v.Path, &v.State, &v.Reason, &from, &to, &v.Proven, &v.Size, &v.Mode, &v.blob); err != nil {
				return err
			}
			v.ChangedAt, v.SeenAt, v.db, v.Store = time.Unix(0, from), time.Unix(0, to), d, d.path
			out[v.Path] = append(out[v.Path], v)
		}
		return rows.Err()
	}
	if len(paths) == 0 {
		var from int64
		if !since.IsZero() {
			from = since.UnixNano()
		}
		// Only files that changed in the window: a file untouched since
		// before it needs no rebuilding from here.
		return out, read(`WHERE f.id IN (SELECT file FROM versions WHERE changed_at >= ?)`, from)
	}
	for _, p := range paths {
		if err := read("WHERE f.path = ?", p); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Usage is what the store holds.
type Usage struct {
	Path     string    `json:"path"`
	Bytes    int64     `json:"bytes"` // on disk, the write-ahead log included
	Trees    int       `json:"trees"`
	Files    int       `json:"files"`
	Versions int       `json:"versions"`
	Withheld int       `json:"withheld"`
	TooLarge int       `json:"too_large"`
	Waiting  int       `json:"waiting"`
	Oldest   time.Time `json:"oldest"`
	Newest   time.Time `json:"newest"`
}

// Usage measures the store.
func (d *DB) Usage() (Usage, error) {
	u := Usage{Path: d.path}
	var oldest, newest int64
	err := d.db.QueryRow(`SELECT
	(SELECT page_count FROM pragma_page_count) * (SELECT page_size FROM pragma_page_size),
	(SELECT COUNT(*) FROM trees), (SELECT COUNT(*) FROM files), (SELECT COUNT(*) FROM versions),
	(SELECT COUNT(DISTINCT file) FROM versions WHERE state = 'withheld'),
	(SELECT COUNT(DISTINCT file) FROM versions WHERE state = 'toolarge'),
	(SELECT COALESCE(SUM(waiting), 0) FROM trees),
	COALESCE((SELECT MIN(read_at) FROM versions), 0), COALESCE((SELECT MAX(read_at) FROM versions), 0)`).
		Scan(&u.Bytes, &u.Trees, &u.Files, &u.Versions, &u.Withheld, &u.TooLarge, &u.Waiting, &oldest, &newest)
	if fi, err := os.Stat(d.path + "-wal"); err == nil {
		u.Bytes += fi.Size()
	}
	if oldest != 0 {
		u.Oldest, u.Newest = time.Unix(0, oldest), time.Unix(0, newest)
	}
	return u, err
}

// Prune drops versions read before cutoff that a later one replaced, then
// the oldest versions of all until the store fits in maxBytes. The newest
// version of a file goes only for space, never for age: it may be the
// last copy of a file nobody has touched since.
//
// Scans may run meanwhile: they check what they add against what is left.
func (d *DB) Prune(cutoff time.Time, maxBytes int64) (dropped int64, err error) {
	// Freed pages and all they moved went through the write-ahead log.
	defer func() {
		_, cerr := d.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
		err = errors.Join(err, cerr)
	}()
	drop := func(where string, args ...any) (int64, error) {
		tx, err := d.db.Begin()
		if err != nil {
			return 0, err
		}
		defer tx.Rollback()
		res, err := tx.Exec("DELETE FROM versions WHERE id IN (SELECT v.id FROM versions v WHERE "+where+")", args...)
		if err != nil {
			return 0, err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return 0, nil
		}
		if _, err := tx.Exec("DELETE FROM blobs WHERE NOT EXISTS (SELECT 1 FROM versions v WHERE v.blob = blobs.id)"); err != nil {
			return 0, err
		}
		if _, err := tx.Exec("DELETE FROM files WHERE NOT EXISTS (SELECT 1 FROM versions v WHERE v.file = files.id)"); err != nil {
			return 0, err
		}
		if err := tx.Commit(); err != nil {
			return 0, err
		}
		// Each step of the pragma frees one page, so its rows must be read.
		rows, err := d.db.Query("PRAGMA incremental_vacuum")
		if err != nil {
			return n, err
		}
		for rows.Next() {
		}
		return n, errors.Join(rows.Err(), rows.Close())
	}
	const superseded = "EXISTS (SELECT 1 FROM versions w WHERE w.file = v.file AND w.id > v.id)"
	// A deletion must not make the last content expire as "replaced".
	const kept = "NOT (v.state = 'content' AND NOT EXISTS (SELECT 1 FROM versions w WHERE w.file = v.file AND w.id > v.id AND w.state = 'content'))"
	if dropped, err = drop("v.read_at < ? AND "+superseded+" AND "+kept, cutoff.UnixNano()); err != nil || maxBytes <= 0 {
		return dropped, err
	}
	for _, where := range []string{superseded + " AND " + kept, "1"} {
		for {
			var size int64
			if err := d.db.QueryRow("SELECT (SELECT page_count FROM pragma_page_count) * (SELECT page_size FROM pragma_page_size)").Scan(&size); err != nil {
				return dropped, err
			}
			if size <= maxBytes {
				return dropped, nil
			}
			n, err := drop(where + " ORDER BY v.read_at, v.id LIMIT 500")
			dropped += n
			if err != nil {
				return dropped, err
			}
			if n == 0 {
				break
			}
		}
	}
	return dropped, nil
}
