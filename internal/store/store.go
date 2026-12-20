// Package store is the PC's only persistent state: the scanned library, one
// playlist per day, and per-track preference/play state. Everything the
// player needs can be derived from these five tables.
package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	_ "modernc.org/sqlite"
)

var (
	ErrNotFound = errors.New("not found")
	ErrExists   = errors.New("already exists")
)

type Store struct {
	db       *sql.DB
	coverDir string
}

const schemaVersion = 1

const schema = `
CREATE TABLE IF NOT EXISTS tracks (
  id TEXT PRIMARY KEY,
  path TEXT NOT NULL UNIQUE,
  norm_key TEXT NOT NULL DEFAULT '',
  title TEXT NOT NULL DEFAULT '',
  artist TEXT NOT NULL DEFAULT '',
  album TEXT NOT NULL DEFAULT '',
  duration_ms INTEGER NOT NULL DEFAULT 0,
  mime TEXT NOT NULL DEFAULT 'audio/mpeg',
  size INTEGER NOT NULL DEFAULT 0,
  modified_at INTEGER NOT NULL DEFAULT 0,
  cover_hash TEXT NOT NULL DEFAULT '',
  cover_mime TEXT NOT NULL DEFAULT '',
  cover_sig TEXT NOT NULL DEFAULT '',
  first_seen_at INTEGER NOT NULL,
  last_seen_at INTEGER NOT NULL,
  status TEXT NOT NULL DEFAULT 'active'
);
CREATE INDEX IF NOT EXISTS idx_tracks_norm ON tracks(norm_key);

CREATE TABLE IF NOT EXISTS daily_playlists (
  date TEXT PRIMARY KEY,
  created_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS playlist_items (
  date TEXT NOT NULL,
  track_id TEXT NOT NULL,
  rank INTEGER NOT NULL,
  PRIMARY KEY(date, track_id)
);
CREATE INDEX IF NOT EXISTS idx_playlist_items_track ON playlist_items(track_id);

CREATE TABLE IF NOT EXISTS track_prefs (
  track_id TEXT PRIMARY KEY,
  preference TEXT NOT NULL DEFAULT 'neutral',
  preference_at INTEGER NOT NULL DEFAULT 0,
  play_count INTEGER NOT NULL DEFAULT 0,
  last_played_at INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS plays (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  track_id TEXT NOT NULL,
  played_at INTEGER NOT NULL,
  UNIQUE(track_id, played_at)
);
CREATE INDEX IF NOT EXISTS idx_plays_at ON plays(played_at);
`

func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	dsn := "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// A single connection serializes SQLite writes; the workload is tiny.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	s := &Store{db: db, coverDir: filepath.Join(filepath.Dir(path), "covers")}
	if err := s.init(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error {
	// Leaving a large WAL behind makes the data directory look bigger than it
	// is and hides committed pages from anyone copying the .db file. Fold it
	// back into the main database on a clean shutdown.
	_, _ = s.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	return s.db.Close()
}

func (s *Store) init() error {
	var version int
	_ = s.db.QueryRow(`PRAGMA user_version`).Scan(&version)
	if version != schemaVersion {
		if err := s.reset(); err != nil {
			return err
		}
	}
	if _, err := s.db.Exec(schema); err != nil {
		return err
	}
	if err := os.MkdirAll(s.coverDir, 0o755); err != nil {
		return err
	}
	// Older builds kept immutable audio copies in data/audio_versions. The
	// current model streams library files directly, so the directory is dead
	// weight; remove it on every start so leftovers from an old version do
	// not linger once the schema number already matches.
	_ = os.RemoveAll(filepath.Join(filepath.Dir(s.coverDir), "audio_versions"))
	_, err := s.db.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, schemaVersion))
	return err
}

// reset drops everything from the earlier account/batch prototype and removes
// its copied media. The library is simply rescanned on next start, so nothing
// the scanner cannot rebuild is lost.
func (s *Store) reset() error {
	_, _ = s.db.Exec(`PRAGMA foreign_keys = OFF`)
	rows, err := s.db.Query(`SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		return err
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		names = append(names, name)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, name := range names {
		if _, err := s.db.Exec(`DROP TABLE IF EXISTS "` + strings.ReplaceAll(name, `"`, `""`) + `"`); err != nil {
			return err
		}
	}
	_, _ = s.db.Exec(`PRAGMA foreign_keys = ON`)
	_ = os.RemoveAll(filepath.Join(filepath.Dir(s.coverDir), "audio_versions"))
	_ = os.RemoveAll(s.coverDir)
	return nil
}

// ---------------------------------------------------------------- library

// ScannedTrack is one inspected audio file. CoverSig records the sidecar
// cover signature seen during inspection so an unchanged audio file can still
// notice artwork changes on the next scan.
type ScannedTrack struct {
	Path       string
	Title      string
	Artist     string
	Album      string
	MIME       string
	DurationMS int64
	Size       int64
	ModifiedAt int64
	Cover      []byte
	CoverMIME  string
	CoverSig   string
	Unchanged  bool
}

// KnownTrack is what the scanner needs to skip an unchanged file.
type KnownTrack struct {
	Size       int64
	ModifiedAt int64
	CoverSig   string
}

func (s *Store) KnownTracks() (map[string]KnownTrack, error) {
	rows, err := s.db.Query(`SELECT path, size, modified_at, cover_sig FROM tracks WHERE status='active'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]KnownTrack)
	for rows.Next() {
		var path string
		var k KnownTrack
		if err := rows.Scan(&path, &k.Size, &k.ModifiedAt, &k.CoverSig); err != nil {
			return nil, err
		}
		out[path] = k
	}
	return out, rows.Err()
}

type trackRow struct {
	id, path, norm, title, artist, album string
	durationMS, size, modifiedAt         int64
	mime, coverHash, coverMime, coverSig string
	status                               string
}

// ApplyScan reconciles the library snapshot in one transaction. Unchanged
// files only refresh last_seen_at; new files get a UUID; a vanished track is
// reused when exactly one missing track has the same normalized metadata and
// a similar size, which keeps likes across file moves.
func (s *Store) ApplyScan(items []ScannedTrack) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	rows, err := tx.Query(`SELECT id, path, norm_key, title, artist, album, duration_ms, mime, size,
		modified_at, cover_hash, cover_mime, cover_sig, status FROM tracks`)
	if err != nil {
		return err
	}
	var all []trackRow
	for rows.Next() {
		var r trackRow
		if err := rows.Scan(&r.id, &r.path, &r.norm, &r.title, &r.artist, &r.album, &r.durationMS,
			&r.mime, &r.size, &r.modifiedAt, &r.coverHash, &r.coverMime, &r.coverSig, &r.status); err != nil {
			rows.Close()
			return err
		}
		all = append(all, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	byPath := make(map[string]int, len(all))
	byNorm := make(map[string][]int)
	for i := range all {
		byPath[all[i].path] = i
		byNorm[all[i].norm] = append(byNorm[all[i].norm], i)
	}

	seen := make(map[string]bool, len(items))
	for _, it := range items {
		seen[it.Path] = true
	}
	consumed := make(map[int]bool)
	now := time.Now().UnixMilli()

	for _, it := range items {
		key := normalize(it.Title + " " + it.Artist + " " + it.Album)
		if key == "" {
			key = normalize(it.Path)
		}
		if idx, ok := byPath[it.Path]; ok {
			r := &all[idx]
			if it.Unchanged {
				if _, err := tx.Exec(`UPDATE tracks SET last_seen_at=?, status='active' WHERE id=?`, now, r.id); err != nil {
					return err
				}
				continue
			}
			coverHash, coverMime, err := s.storeCover(r.id, r.coverHash, it.Cover, it.CoverMIME)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE tracks SET norm_key=?, title=?, artist=?, album=?, duration_ms=?, mime=?,
				size=?, modified_at=?, cover_hash=?, cover_mime=?, cover_sig=?, last_seen_at=?, status='active'
				WHERE id=?`,
				key, it.Title, it.Artist, it.Album, it.DurationMS, it.MIME, it.Size, it.ModifiedAt,
				coverHash, coverMime, it.CoverSig, now, r.id); err != nil {
				return err
			}
			r.norm, r.title, r.artist, r.album = key, it.Title, it.Artist, it.Album
			r.durationMS, r.mime, r.size, r.modifiedAt = it.DurationMS, it.MIME, it.Size, it.ModifiedAt
			r.coverHash, r.coverMime, r.coverSig, r.status = coverHash, coverMime, it.CoverSig, "active"
			continue
		}

		// Never seen at this path: reuse the identity of one vanished track
		// with the same metadata; anything ambiguous becomes a new track.
		matched := -1
		if cands := byNorm[key]; len(cands) == 1 {
			i := cands[0]
			c := &all[i]
			if !seen[c.path] && !consumed[i] {
				ratio := 1.0
				if c.size > 0 {
					ratio = float64(it.Size) / float64(c.size)
				}
				if ratio >= 0.8 && ratio <= 1.25 {
					matched = i
				}
			}
		}
		if matched >= 0 {
			c := &all[matched]
			consumed[matched] = true
			coverHash, coverMime, err := s.storeCover(c.id, c.coverHash, it.Cover, it.CoverMIME)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE tracks SET path=?, norm_key=?, title=?, artist=?, album=?, duration_ms=?,
				mime=?, size=?, modified_at=?, cover_hash=?, cover_mime=?, cover_sig=?, last_seen_at=?, status='active'
				WHERE id=?`,
				it.Path, key, it.Title, it.Artist, it.Album, it.DurationMS, it.MIME, it.Size, it.ModifiedAt,
				coverHash, coverMime, it.CoverSig, now, c.id); err != nil {
				return err
			}
			delete(byPath, c.path)
			c.path, c.norm, c.title, c.artist, c.album = it.Path, key, it.Title, it.Artist, it.Album
			c.durationMS, c.mime, c.size, c.modifiedAt = it.DurationMS, it.MIME, it.Size, it.ModifiedAt
			c.coverHash, c.coverMime, c.coverSig, c.status = coverHash, coverMime, it.CoverSig, "active"
			byPath[it.Path] = matched
			continue
		}

		id := uuid.NewString()
		coverHash, coverMime, err := s.storeCover(id, "", it.Cover, it.CoverMIME)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO tracks(id, path, norm_key, title, artist, album, duration_ms, mime,
			size, modified_at, cover_hash, cover_mime, cover_sig, first_seen_at, last_seen_at, status)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,'active')`,
			id, it.Path, key, it.Title, it.Artist, it.Album, it.DurationMS, it.MIME, it.Size, it.ModifiedAt,
			coverHash, coverMime, it.CoverSig, now, now); err != nil {
			return err
		}
		all = append(all, trackRow{id: id, path: it.Path, norm: key, title: it.Title, artist: it.Artist,
			album: it.Album, durationMS: it.DurationMS, mime: it.MIME, size: it.Size, modifiedAt: it.ModifiedAt,
			coverHash: coverHash, coverMime: coverMime, coverSig: it.CoverSig, status: "active"})
		byPath[it.Path] = len(all) - 1
	}

	for i := range all {
		r := &all[i]
		if !seen[r.path] && r.status != "missing" {
			if _, err := tx.Exec(`UPDATE tracks SET status='missing' WHERE id=?`, r.id); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// storeCover keeps one cover file per track in the data directory. When the
// bytes are unchanged nothing is written; the returned hash is the ETag.
func (s *Store) storeCover(trackID, oldHash string, data []byte, mime string) (string, string, error) {
	dest := filepath.Join(s.coverDir, trackID+".cover")
	if len(data) == 0 {
		if oldHash != "" {
			_ = os.Remove(dest)
		}
		return "", "", nil
	}
	sum := sha256.Sum256(data)
	hash := hex.EncodeToString(sum[:])
	if hash == oldHash && fileExists(dest) {
		return hash, mime, nil
	}
	tmp, err := os.CreateTemp(s.coverDir, trackID+".*.part")
	if err != nil {
		return "", "", err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return "", "", err
	}
	if err := tmp.Close(); err != nil {
		return "", "", err
	}
	if err := os.Rename(name, dest); err != nil {
		return "", "", err
	}
	return hash, mime, nil
}

func fileExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

type Track struct {
	ID, Path, Title, Artist, Album, MIME string
	DurationMS, Size, ModifiedAt         int64
	CoverHash, CoverMIME, Status         string
}

func (s *Store) GetTrack(id string) (Track, error) {
	var t Track
	err := s.db.QueryRow(`SELECT id, path, title, artist, album, duration_ms, size, mime, modified_at,
		cover_hash, cover_mime, status FROM tracks WHERE id=?`, id).
		Scan(&t.ID, &t.Path, &t.Title, &t.Artist, &t.Album, &t.DurationMS, &t.Size, &t.MIME, &t.ModifiedAt,
			&t.CoverHash, &t.CoverMIME, &t.Status)
	if errors.Is(err, sql.ErrNoRows) {
		return Track{}, ErrNotFound
	}
	return t, err
}

// CoverFile is the materialized cover location for a track.
func (s *Store) CoverFile(id string) string { return filepath.Join(s.coverDir, id+".cover") }

func normalize(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r >= '\u4e00' && r <= '\u9fff' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// Normalize is exported so the recommender compares artists/albums the same
// way the store does.
func Normalize(s string) string { return normalize(s) }

var placeholders = map[string]bool{
	"未知艺人": true, "未知专辑": true, "未归类": true,
	"unknown artist": true, "unknown album": true, "unknown": true, "various artists": true,
}

func IsPlaceholder(s string) bool {
	return placeholders[strings.ToLower(strings.TrimSpace(s))]
}

// --------------------------------------------------------------- playlists

type PlaylistTrack struct {
	ID, Title, Artist, Album, MIME string
	DurationMS, Size               int64
}

func (s *Store) PlaylistExists(date string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM daily_playlists WHERE date=?`, date).Scan(&n)
	return n > 0, err
}

// PlaylistTracks returns today's (or any day's) songs in rank order. Tracks
// whose file has disappeared are left out rather than advertised as playable.
func (s *Store) PlaylistTracks(date string) ([]PlaylistTrack, error) {
	exists, err := s.PlaylistExists(date)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, ErrNotFound
	}
	rows, err := s.db.Query(`SELECT t.id, t.title, t.artist, t.album, t.duration_ms, t.size, t.mime
		FROM playlist_items pi JOIN tracks t ON t.id = pi.track_id
		WHERE pi.date = ? AND t.status = 'active' ORDER BY pi.rank`, date)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]PlaylistTrack, 0, 20)
	for rows.Next() {
		var it PlaylistTrack
		if err := rows.Scan(&it.ID, &it.Title, &it.Artist, &it.Album, &it.DurationMS, &it.Size, &it.MIME); err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

func (s *Store) PlaylistTrackIDs(date string) (map[string]bool, error) {
	rows, err := s.db.Query(`SELECT track_id FROM playlist_items WHERE date=?`, date)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

func (s *Store) PlaylistTrackIDsBetween(from, to string) (map[string]bool, error) {
	rows, err := s.db.Query(`SELECT DISTINCT track_id FROM playlist_items WHERE date >= ? AND date <= ?`, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

func (s *Store) RecentPlayedSince(since int64) (map[string]bool, error) {
	rows, err := s.db.Query(`SELECT DISTINCT track_id FROM plays WHERE played_at >= ?`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

// SavePlaylist writes one day's playlist. With replace=false it fails with
// ErrExists when the day already has a playlist, so repeated triggers never
// produce a second one.
func (s *Store) SavePlaylist(date string, trackIDs []string, createdAt int64, replace bool) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if replace {
		if _, err := tx.Exec(`INSERT INTO daily_playlists(date, created_at) VALUES(?,?)
			ON CONFLICT(date) DO UPDATE SET created_at=excluded.created_at`, date, createdAt); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM playlist_items WHERE date=?`, date); err != nil {
			return err
		}
	} else {
		res, err := tx.Exec(`INSERT OR IGNORE INTO daily_playlists(date, created_at) VALUES(?,?)`, date, createdAt)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrExists
		}
	}
	for i, id := range trackIDs {
		if _, err := tx.Exec(`INSERT INTO playlist_items(date, track_id, rank) VALUES(?,?,?)`, date, id, i+1); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ----------------------------------------------------------- preferences

type Candidate struct {
	ID, Title, Artist, Album, MIME string
	DurationMS, Size               int64
	Preference                     string
}

func (s *Store) ActiveCandidates() ([]Candidate, error) {
	rows, err := s.db.Query(`SELECT t.id, t.title, t.artist, t.album, t.duration_ms, t.size, t.mime,
		COALESCE(p.preference, 'neutral')
		FROM tracks t LEFT JOIN track_prefs p ON p.track_id = t.id
		WHERE t.status = 'active'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Candidate
	for rows.Next() {
		var c Candidate
		if err := rows.Scan(&c.ID, &c.Title, &c.Artist, &c.Album, &c.DurationMS, &c.Size, &c.MIME, &c.Preference); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// LikedAffinity counts liked artists and albums. Placeholder tags are ignored
// so one liked "未知艺人" song does not boost the whole library.
func (s *Store) LikedAffinity() (artists, albums map[string]int, err error) {
	rows, err := s.db.Query(`SELECT t.artist, t.album FROM track_prefs p
		JOIN tracks t ON t.id = p.track_id
		WHERE p.preference = 'like' AND t.status = 'active'`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	artists, albums = map[string]int{}, map[string]int{}
	for rows.Next() {
		var artist, album string
		if err := rows.Scan(&artist, &album); err != nil {
			return nil, nil, err
		}
		if !IsPlaceholder(artist) {
			if k := normalize(artist); k != "" {
				artists[k]++
			}
		}
		if !IsPlaceholder(album) {
			if k := normalize(album); k != "" {
				albums[k]++
			}
		}
	}
	return artists, albums, rows.Err()
}

// ApplyState records a preference and/or a play. Preferences are
// last-write-wins by client timestamp; a play is deduplicated by
// (track_id, played_at) so retries never inflate the count.
func (s *Store) ApplyState(trackID, pref string, prefAt, playedAt int64) error {
	if pref != "" && pref != "like" && pref != "dislike" && pref != "neutral" {
		return fmt.Errorf("invalid preference %q", pref)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var exists int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM tracks WHERE id=?`, trackID).Scan(&exists); err != nil {
		return err
	}
	if exists == 0 {
		return ErrNotFound
	}
	now := time.Now().UnixMilli()
	if pref != "" {
		if prefAt <= 0 {
			prefAt = now
		}
		if _, err := tx.Exec(`INSERT INTO track_prefs(track_id, preference, preference_at) VALUES(?,?,?)
			ON CONFLICT(track_id) DO UPDATE SET preference=excluded.preference, preference_at=excluded.preference_at
			WHERE excluded.preference_at >= track_prefs.preference_at`, trackID, pref, prefAt); err != nil {
			return err
		}
	}
	if playedAt > 0 {
		res, err := tx.Exec(`INSERT OR IGNORE INTO plays(track_id, played_at) VALUES(?,?)`, trackID, playedAt)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			if _, err := tx.Exec(`INSERT INTO track_prefs(track_id, play_count, last_played_at) VALUES(?,1,?)
				ON CONFLICT(track_id) DO UPDATE SET
				play_count = track_prefs.play_count + 1,
				last_played_at = MAX(track_prefs.last_played_at, excluded.last_played_at)`, trackID, playedAt); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// ------------------------------------------------------------------ admin

func (s *Store) Counts() map[string]int64 {
	out := map[string]int64{}
	queries := map[string]string{
		"tracks":    `SELECT COUNT(*) FROM tracks WHERE status='active'`,
		"missing":   `SELECT COUNT(*) FROM tracks WHERE status='missing'`,
		"playlists": `SELECT COUNT(*) FROM daily_playlists`,
		"likes":     `SELECT COUNT(*) FROM track_prefs WHERE preference='like'`,
		"dislikes":  `SELECT COUNT(*) FROM track_prefs WHERE preference='dislike'`,
		"plays":     `SELECT COUNT(*) FROM plays`,
	}
	for key, q := range queries {
		var n int64
		if s.db.QueryRow(q).Scan(&n) == nil {
			out[key] = n
		}
	}
	return out
}

func (s *Store) BackupTo(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	_ = os.Remove(path)
	_, err := s.db.Exec("VACUUM INTO '" + strings.ReplaceAll(path, "'", "''") + "'")
	return err
}
