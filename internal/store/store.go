// Package store keeps the media index, thumbnails, timeline previews and
// login sessions in a SQLite database.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path"
	"strings"
	"time"

	_ "modernc.org/sqlite" // pure-Go SQLite driver
)

// Kinds of media.
const (
	KindImage = "image"
	KindVideo = "video"
)

// Thumbnail states.
const (
	ThumbPending = 0
	ThumbOK      = 1
	ThumbFailed  = 2
)

// Media is one indexed file. Path is relative to the media root and uses '/'.
type Media struct {
	ID          int64
	Path        string
	Dir         string
	Name        string
	Kind        string
	Size        int64
	MTime       int64
	Duration    float64
	Width       int
	Height      int
	VCodec      string
	ACodec      string
	PixFmt      string
	Format      string
	Probed      bool
	ThumbStatus int
}

// Modified returns the file's modification time.
func (m Media) Modified() time.Time { return time.Unix(m.MTime, 0) }

// IsVideo reports whether the item is a video.
func (m Media) IsVideo() bool { return m.Kind == KindVideo }

// Dir is a folder that contains media somewhere below it.
type Dir struct {
	Path  string
	Name  string
	Count int
	Cover int64
	// CoverMTime is used to cache-bust the cover thumbnail URL.
	CoverMTime int64
}

// Store wraps the database.
type Store struct {
	db *sql.DB
}

const schema = `
CREATE TABLE IF NOT EXISTS media (
	id           INTEGER PRIMARY KEY,
	path         TEXT NOT NULL UNIQUE,
	dir          TEXT NOT NULL,
	name         TEXT NOT NULL,
	kind         TEXT NOT NULL,
	size         INTEGER NOT NULL,
	mtime        INTEGER NOT NULL,
	duration     REAL NOT NULL DEFAULT 0,
	width        INTEGER NOT NULL DEFAULT 0,
	height       INTEGER NOT NULL DEFAULT 0,
	vcodec       TEXT NOT NULL DEFAULT '',
	acodec       TEXT NOT NULL DEFAULT '',
	pix_fmt      TEXT NOT NULL DEFAULT '',
	format       TEXT NOT NULL DEFAULT '',
	probed       INTEGER NOT NULL DEFAULT 0,
	thumb_status INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS media_dir ON media(dir, name COLLATE NOCASE);
CREATE INDEX IF NOT EXISTS media_pending ON media(thumb_status, probed);

CREATE TABLE IF NOT EXISTS dirs (
	path   TEXT PRIMARY KEY,
	parent TEXT,
	name   TEXT NOT NULL,
	count  INTEGER NOT NULL,
	cover  INTEGER
);
CREATE INDEX IF NOT EXISTS dirs_parent ON dirs(parent);

CREATE TABLE IF NOT EXISTS thumbs (
	media_id INTEGER PRIMARY KEY REFERENCES media(id) ON DELETE CASCADE,
	data     BLOB NOT NULL
);

CREATE TABLE IF NOT EXISTS previews (
	media_id INTEGER NOT NULL REFERENCES media(id) ON DELETE CASCADE,
	idx      INTEGER NOT NULL,
	count    INTEGER NOT NULL,
	data     BLOB NOT NULL,
	PRIMARY KEY (media_id, idx, count)
);

CREATE TABLE IF NOT EXISTS sessions (
	token   TEXT PRIMARY KEY,
	expires INTEGER NOT NULL
);
`

// Open opens (creating if needed) the database at file.
func Open(file string) (*Store, error) {
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(10000)")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "synchronous(NORMAL)")
	q.Add("_pragma", "foreign_keys(1)")
	q.Set("_txlock", "immediate")
	db, err := sql.Open("sqlite", "file:"+file+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(8)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("initialise database: %w", err)
	}
	return &Store{db: db}, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

const mediaCols = `id, path, dir, name, kind, size, mtime, duration, width, height, vcodec, acodec, pix_fmt, format, probed, thumb_status`

type scanner interface{ Scan(...any) error }

func scanMedia(r scanner) (Media, error) {
	var m Media
	err := r.Scan(&m.ID, &m.Path, &m.Dir, &m.Name, &m.Kind, &m.Size, &m.MTime, &m.Duration,
		&m.Width, &m.Height, &m.VCodec, &m.ACodec, &m.PixFmt, &m.Format, &m.Probed, &m.ThumbStatus)
	return m, err
}

func (s *Store) queryMedia(ctx context.Context, query string, args ...any) ([]Media, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Media
	for rows.Next() {
		m, err := scanMedia(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ErrNotFound is returned when an item does not exist.
var ErrNotFound = errors.New("not found")

// Get returns one media item.
func (s *Store) Get(ctx context.Context, id int64) (Media, error) {
	m, err := scanMedia(s.db.QueryRowContext(ctx, `SELECT `+mediaCols+` FROM media WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return m, ErrNotFound
	}
	return m, err
}

// FileStamp identifies the indexed version of a file.
type FileStamp struct {
	ID    int64
	Size  int64
	MTime int64
}

// Stamps returns the size and mtime of every indexed file, keyed by path.
func (s *Store) Stamps(ctx context.Context) (map[string]FileStamp, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, path, size, mtime FROM media`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]FileStamp)
	for rows.Next() {
		var p string
		var st FileStamp
		if err := rows.Scan(&st.ID, &p, &st.Size, &st.MTime); err != nil {
			return nil, err
		}
		out[p] = st
	}
	return out, rows.Err()
}

// FoundFile is a file seen during a scan.
type FoundFile struct {
	Path  string
	Kind  string
	Size  int64
	MTime int64
}

// ApplyScan records the results of a directory walk: new and changed files are
// (re)inserted with their derived data reset, missing files are removed, and the
// folder tree is rebuilt. It reports how many items were added, updated and removed.
func (s *Store) ApplyScan(ctx context.Context, found []FoundFile) (added, updated, removed int, err error) {
	existing, err := s.Stamps(ctx)
	if err != nil {
		return 0, 0, 0, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, 0, err
	}
	defer tx.Rollback()

	ins, err := tx.PrepareContext(ctx, `INSERT INTO media (path, dir, name, kind, size, mtime) VALUES (?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return 0, 0, 0, err
	}
	defer ins.Close()
	upd, err := tx.PrepareContext(ctx, `UPDATE media SET kind = ?, size = ?, mtime = ?, duration = 0, width = 0, height = 0,
		vcodec = '', acodec = '', pix_fmt = '', format = '', probed = 0, thumb_status = 0 WHERE id = ?`)
	if err != nil {
		return 0, 0, 0, err
	}
	defer upd.Close()

	seen := make(map[string]bool, len(found))
	for _, f := range found {
		seen[f.Path] = true
		old, ok := existing[f.Path]
		switch {
		case !ok:
			dir := path.Dir(f.Path)
			if dir == "." {
				dir = ""
			}
			if _, err := ins.ExecContext(ctx, f.Path, dir, path.Base(f.Path), f.Kind, f.Size, f.MTime); err != nil {
				return 0, 0, 0, err
			}
			added++
		case old.Size != f.Size || old.MTime != f.MTime:
			if _, err := upd.ExecContext(ctx, f.Kind, f.Size, f.MTime, old.ID); err != nil {
				return 0, 0, 0, err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM thumbs WHERE media_id = ?`, old.ID); err != nil {
				return 0, 0, 0, err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM previews WHERE media_id = ?`, old.ID); err != nil {
				return 0, 0, 0, err
			}
			updated++
		}
	}
	for p, old := range existing {
		if !seen[p] {
			if _, err := tx.ExecContext(ctx, `DELETE FROM media WHERE id = ?`, old.ID); err != nil {
				return 0, 0, 0, err
			}
			removed++
		}
	}
	if err := rebuildDirs(ctx, tx); err != nil {
		return 0, 0, 0, err
	}
	return added, updated, removed, tx.Commit()
}

// rebuildDirs recomputes the folder table from the media table.
func rebuildDirs(ctx context.Context, tx *sql.Tx) error {
	type agg struct {
		count int
		cover int64
		// coverRank prefers images, then videos, then items without a thumbnail.
		coverRank int
	}
	dirs := map[string]*agg{"": {}}
	rows, err := tx.QueryContext(ctx, `SELECT id, dir, kind, thumb_status FROM media ORDER BY dir, name COLLATE NOCASE`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id int64
		var dir, kind string
		var ts int
		if err := rows.Scan(&id, &dir, &kind, &ts); err != nil {
			rows.Close()
			return err
		}
		rank := 1
		if ts == ThumbFailed {
			rank = 3
		} else if kind == KindVideo {
			rank = 2
		}
		for d := dir; ; d = parentDir(d) {
			a := dirs[d]
			if a == nil {
				a = &agg{}
				dirs[d] = a
			}
			a.count++
			if a.cover == 0 || rank < a.coverRank {
				a.cover, a.coverRank = id, rank
			}
			if d == "" {
				break
			}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM dirs`); err != nil {
		return err
	}
	ins, err := tx.PrepareContext(ctx, `INSERT INTO dirs (path, parent, name, count, cover) VALUES (?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer ins.Close()
	for d, a := range dirs {
		var parent any
		if d != "" {
			parent = parentDir(d)
		}
		var cover any
		if a.cover != 0 {
			cover = a.cover
		}
		if _, err := ins.ExecContext(ctx, d, parent, path.Base(d), a.count, cover); err != nil {
			return err
		}
	}
	return nil
}

func parentDir(d string) string {
	p := path.Dir(d)
	if p == "." || p == "/" {
		return ""
	}
	return p
}

// DirExists reports whether a folder is known.
func (s *Store) DirExists(ctx context.Context, dir string) bool {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM dirs WHERE path = ?`, dir).Scan(&n)
	return err == nil
}

// SubDirs lists the folders directly inside dir.
func (s *Store) SubDirs(ctx context.Context, dir string) ([]Dir, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT d.path, d.name, d.count, COALESCE(d.cover, 0), COALESCE(m.mtime, 0)
		FROM dirs d LEFT JOIN media m ON m.id = d.cover
		WHERE d.parent = ? ORDER BY d.name COLLATE NOCASE`, dir)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Dir
	for rows.Next() {
		var d Dir
		if err := rows.Scan(&d.Path, &d.Name, &d.Count, &d.Cover, &d.CoverMTime); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// ListOptions controls listing and searching.
type ListOptions struct {
	Kind   string // "", KindImage or KindVideo
	Sort   string // "name", "newest", "oldest", "largest"
	Limit  int
	Offset int
}

func orderBy(sort string) string {
	switch sort {
	case "newest":
		return "mtime DESC, name COLLATE NOCASE"
	case "oldest":
		return "mtime ASC, name COLLATE NOCASE"
	case "largest":
		return "size DESC, name COLLATE NOCASE"
	default:
		return "name COLLATE NOCASE, id"
	}
}

func (s *Store) list(ctx context.Context, where string, args []any, o ListOptions) ([]Media, int, error) {
	if o.Kind != "" {
		where += " AND kind = ?"
		args = append(args, o.Kind)
	}
	var total int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM media WHERE `+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	q := `SELECT ` + mediaCols + ` FROM media WHERE ` + where + ` ORDER BY ` + orderBy(o.Sort)
	if o.Limit > 0 {
		q += fmt.Sprintf(" LIMIT %d OFFSET %d", o.Limit, o.Offset)
	}
	items, err := s.queryMedia(ctx, q, args...)
	return items, total, err
}

// ListDir lists the media directly inside dir.
func (s *Store) ListDir(ctx context.Context, dir string, o ListOptions) ([]Media, int, error) {
	return s.list(ctx, "dir = ?", []any{dir}, o)
}

// Search finds media whose relative path contains every word in query.
func (s *Store) Search(ctx context.Context, query string, o ListOptions) ([]Media, int, error) {
	where := "1"
	var args []any
	for _, w := range strings.Fields(query) {
		w = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(w)
		where += ` AND path LIKE ? ESCAPE '\'`
		args = append(args, "%"+w+"%")
	}
	if len(args) == 0 {
		return nil, 0, nil
	}
	return s.list(ctx, where, args, o)
}

// Neighbours returns the previous and next items around id in the same folder
// using the given sort, along with id's 1-based position and the folder total.
func (s *Store) Neighbours(ctx context.Context, m Media, o ListOptions) (prev, next int64, pos, total int, err error) {
	where := "dir = ?"
	args := []any{m.Dir}
	if o.Kind != "" {
		where += " AND kind = ?"
		args = append(args, o.Kind)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM media WHERE `+where+` ORDER BY `+orderBy(o.Sort), args...)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return 0, 0, 0, 0, err
		}
		ids = append(ids, id)
	}
	for i, id := range ids {
		if id == m.ID {
			if i > 0 {
				prev = ids[i-1]
			}
			if i+1 < len(ids) {
				next = ids[i+1]
			}
			return prev, next, i + 1, len(ids), rows.Err()
		}
	}
	return 0, 0, 0, len(ids), rows.Err()
}

// Pending returns items that still need probing or a thumbnail.
func (s *Store) Pending(ctx context.Context, limit int) ([]Media, error) {
	return s.queryMedia(ctx, `SELECT `+mediaCols+` FROM media
		WHERE thumb_status = 0 OR (kind = 'video' AND probed = 0)
		ORDER BY dir, name COLLATE NOCASE LIMIT ?`, limit)
}

// PendingCount returns how many items still need processing.
func (s *Store) PendingCount(ctx context.Context) int {
	var n int
	s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM media WHERE thumb_status = 0 OR (kind = 'video' AND probed = 0)`).Scan(&n)
	return n
}

// Counts returns the number of images and videos indexed.
func (s *Store) Counts(ctx context.Context) (images, videos int) {
	s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(kind = 'image'), 0), COALESCE(SUM(kind = 'video'), 0) FROM media`).Scan(&images, &videos)
	return
}

// ProbeResult is technical information about a file.
type ProbeResult struct {
	Duration float64
	Width    int
	Height   int
	VCodec   string
	ACodec   string
	PixFmt   string
	Format   string
}

// SetProbe stores probe results and marks the item probed.
func (s *Store) SetProbe(ctx context.Context, id int64, p ProbeResult) error {
	_, err := s.db.ExecContext(ctx, `UPDATE media SET duration = ?, width = ?, height = ?, vcodec = ?, acodec = ?,
		pix_fmt = ?, format = ?, probed = 1 WHERE id = ?`,
		p.Duration, p.Width, p.Height, p.VCodec, p.ACodec, p.PixFmt, p.Format, id)
	return err
}

// SetThumb stores a thumbnail, or marks it failed when data is nil.
func (s *Store) SetThumb(ctx context.Context, id int64, data []byte) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	status := ThumbFailed
	if data != nil {
		status = ThumbOK
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO thumbs (media_id, data) VALUES (?, ?)`, id, data); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE media SET thumb_status = ? WHERE id = ?`, status, id); err != nil {
		return err
	}
	return tx.Commit()
}

// ResetFailed marks failed thumbnails as pending again. When ffmpeg is
// available it also re-probes videos that were indexed without codec details.
func (s *Store) ResetFailed(ctx context.Context, ffmpeg bool) error {
	if !ffmpeg {
		return nil
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE media SET thumb_status = 0 WHERE thumb_status = 2`); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE media SET probed = 0 WHERE kind = 'video' AND vcodec = '' AND probed = 1`)
	return err
}

// Thumb returns a stored thumbnail.
func (s *Store) Thumb(ctx context.Context, id int64) ([]byte, error) {
	var b []byte
	err := s.db.QueryRowContext(ctx, `SELECT data FROM thumbs WHERE media_id = ?`, id).Scan(&b)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return b, err
}

// Preview returns a cached timeline frame.
func (s *Store) Preview(ctx context.Context, id int64, idx, count int) ([]byte, error) {
	var b []byte
	err := s.db.QueryRowContext(ctx, `SELECT data FROM previews WHERE media_id = ? AND idx = ? AND count = ?`, id, idx, count).Scan(&b)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return b, err
}

// PreviewIndexes returns which timeline frames are already cached.
func (s *Store) PreviewIndexes(ctx context.Context, id int64, count int) (map[int]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT idx FROM previews WHERE media_id = ? AND count = ?`, id, count)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int]bool{}
	for rows.Next() {
		var i int
		if err := rows.Scan(&i); err != nil {
			return nil, err
		}
		out[i] = true
	}
	return out, rows.Err()
}

// PutPreview caches a timeline frame.
func (s *Store) PutPreview(ctx context.Context, id int64, idx, count int, data []byte) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR REPLACE INTO previews (media_id, idx, count, data) VALUES (?, ?, ?, ?)`, id, idx, count, data)
	return err
}

// CreateSession stores a login session.
func (s *Store) CreateSession(ctx context.Context, token string, expires time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO sessions (token, expires) VALUES (?, ?)`, token, expires.Unix())
	return err
}

// SessionExpiry returns when a session expires, or ErrNotFound.
func (s *Store) SessionExpiry(ctx context.Context, token string) (time.Time, error) {
	var exp int64
	err := s.db.QueryRowContext(ctx, `SELECT expires FROM sessions WHERE token = ?`, token).Scan(&exp)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, ErrNotFound
	}
	return time.Unix(exp, 0), err
}

// DeleteSession removes a session.
func (s *Store) DeleteSession(ctx context.Context, token string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE token = ?`, token)
	return err
}

// PurgeSessions removes expired sessions.
func (s *Store) PurgeSessions(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE expires < ?`, time.Now().Unix())
	return err
}
