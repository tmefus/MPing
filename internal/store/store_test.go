package store

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func testStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "data", "mping.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func scanItem(path, title, artist, album string, size int64) ScannedTrack {
	return ScannedTrack{Path: path, Title: title, Artist: artist, Album: album,
		MIME: "audio/mpeg", DurationMS: 1000, Size: size, ModifiedAt: 1000}
}

func idAt(t *testing.T, s *Store, path string) string {
	t.Helper()
	var id string
	if err := s.db.QueryRow(`SELECT id FROM tracks WHERE path=?`, path).Scan(&id); err != nil {
		t.Fatalf("no track at %s: %v", path, err)
	}
	return id
}

func TestApplyScanMarksMissingAndReusesMovedIdentity(t *testing.T) {
	s := testStore(t)
	old := scanItem(`C:\lib\a.mp3`, "Song A", "Artist", "Album", 1000)
	if err := s.ApplyScan([]ScannedTrack{old}); err != nil {
		t.Fatal(err)
	}
	id := idAt(t, s, old.Path)

	moved := old
	moved.Path = `C:\lib\sub\renamed.mp3`
	if err := s.ApplyScan([]ScannedTrack{moved}); err != nil {
		t.Fatal(err)
	}
	tr, err := s.GetTrack(id)
	if err != nil {
		t.Fatal(err)
	}
	if tr.Path != moved.Path || tr.Status != "active" {
		t.Fatalf("moved track path=%s status=%s", tr.Path, tr.Status)
	}
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM tracks`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("moved file created a new track: %d rows", count)
	}

	if err := s.ApplyScan(nil); err != nil {
		t.Fatal(err)
	}
	tr, _ = s.GetTrack(id)
	if tr.Status != "missing" {
		t.Fatalf("removed file status=%s, want missing", tr.Status)
	}
}

func TestApplyScanUpdatesChangedFileInPlace(t *testing.T) {
	s := testStore(t)
	old := scanItem(`C:\lib\a.mp3`, "Old Title", "Artist", "Album", 1000)
	if err := s.ApplyScan([]ScannedTrack{old}); err != nil {
		t.Fatal(err)
	}
	id := idAt(t, s, old.Path)

	upd := scanItem(old.Path, "New Title", "Artist", "Album", 1200)
	upd.ModifiedAt = 2000
	if err := s.ApplyScan([]ScannedTrack{upd}); err != nil {
		t.Fatal(err)
	}
	tr, err := s.GetTrack(id)
	if err != nil {
		t.Fatal(err)
	}
	if tr.Title != "New Title" || tr.Size != 1200 {
		t.Fatalf("track not updated in place: %+v", tr)
	}
	var count int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM tracks`).Scan(&count)
	if count != 1 {
		t.Fatalf("same path created a new track: %d rows", count)
	}
}

func TestCoverIsReplacedAndRemoved(t *testing.T) {
	s := testStore(t)
	it := scanItem(`C:\lib\a.mp3`, "Cover Song", "Artist", "Album", 1000)
	it.Cover = []byte("cover-v1")
	it.CoverMIME = "image/png"
	it.CoverSig = "sidecar|8|1|cover.png"
	if err := s.ApplyScan([]ScannedTrack{it}); err != nil {
		t.Fatal(err)
	}
	id := idAt(t, s, it.Path)
	tr, _ := s.GetTrack(id)
	if tr.CoverHash == "" {
		t.Fatal("cover hash missing after scan")
	}
	if b, err := os.ReadFile(s.CoverFile(id)); err != nil || string(b) != "cover-v1" {
		t.Fatalf("cover file = %q, %v", b, err)
	}

	it2 := it
	it2.Cover = []byte("cover-version-2")
	it2.CoverSig = "sidecar|15|2|cover.png"
	if err := s.ApplyScan([]ScannedTrack{it2}); err != nil {
		t.Fatal(err)
	}
	tr2, _ := s.GetTrack(id)
	if tr2.CoverHash == tr.CoverHash || tr2.CoverHash == "" {
		t.Fatalf("cover hash did not change: %s -> %s", tr.CoverHash, tr2.CoverHash)
	}
	if b, _ := os.ReadFile(s.CoverFile(id)); string(b) != "cover-version-2" {
		t.Fatalf("cover file not replaced: %q", b)
	}

	it3 := it2
	it3.Cover = nil
	it3.CoverMIME = ""
	it3.CoverSig = ""
	if err := s.ApplyScan([]ScannedTrack{it3}); err != nil {
		t.Fatal(err)
	}
	tr3, _ := s.GetTrack(id)
	if tr3.CoverHash != "" {
		t.Fatalf("cover hash not cleared: %s", tr3.CoverHash)
	}
	if _, err := os.Stat(s.CoverFile(id)); !os.IsNotExist(err) {
		t.Fatalf("cover file should be removed, stat err=%v", err)
	}
}

func TestStatePreferenceAndPlayDedupe(t *testing.T) {
	s := testStore(t)
	it := scanItem(`C:\lib\a.mp3`, "State Song", "Artist", "Album", 1000)
	if err := s.ApplyScan([]ScannedTrack{it}); err != nil {
		t.Fatal(err)
	}
	id := idAt(t, s, it.Path)

	if err := s.ApplyState(id, "like", 2000, 0); err != nil {
		t.Fatal(err)
	}
	// An older offline event arriving late must not override the newer one.
	if err := s.ApplyState(id, "dislike", 1000, 0); err != nil {
		t.Fatal(err)
	}
	if got := prefOf(t, s, id); got != "like" {
		t.Fatalf("preference = %q, want like", got)
	}
	if err := s.ApplyState(id, "dislike", 3000, 0); err != nil {
		t.Fatal(err)
	}
	if got := prefOf(t, s, id); got != "dislike" {
		t.Fatalf("preference = %q, want dislike", got)
	}
	if err := s.ApplyState(id, "neutral", 4000, 0); err != nil {
		t.Fatal(err)
	}
	if got := prefOf(t, s, id); got != "neutral" {
		t.Fatalf("preference = %q, want neutral after undo", got)
	}

	if err := s.ApplyState(id, "", 0, 5000); err != nil {
		t.Fatal(err)
	}
	if err := s.ApplyState(id, "", 0, 5000); err != nil { // retry of the same play
		t.Fatal(err)
	}
	if err := s.ApplyState(id, "", 0, 6000); err != nil {
		t.Fatal(err)
	}
	var plays, last int64
	if err := s.db.QueryRow(`SELECT play_count, last_played_at FROM track_prefs WHERE track_id=?`, id).Scan(&plays, &last); err != nil {
		t.Fatal(err)
	}
	if plays != 2 || last != 6000 {
		t.Fatalf("play_count=%d last_played_at=%d, want 2/6000", plays, last)
	}
	var rows int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM plays`).Scan(&rows)
	if rows != 2 {
		t.Fatalf("play rows = %d, want 2", rows)
	}

	if err := s.ApplyState("missing", "like", 1, 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown track error = %v, want ErrNotFound", err)
	}
	if err := s.ApplyState(id, "love", 1, 0); err == nil {
		t.Fatal("invalid preference should fail")
	}
}

func prefOf(t *testing.T, s *Store, id string) string {
	t.Helper()
	cands, err := s.ActiveCandidates()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cands {
		if c.ID == id {
			return c.Preference
		}
	}
	t.Fatalf("track %s not in candidates", id)
	return ""
}

func TestPlaylistSaveReadAndReplace(t *testing.T) {
	s := testStore(t)
	var batch []ScannedTrack
	var paths []string
	for _, title := range []string{"A", "B", "C"} {
		path := fmt.Sprintf(`C:\lib\%s.mp3`, title)
		batch = append(batch, scanItem(path, title, "Artist", "Album", 1000))
		paths = append(paths, path)
	}
	if err := s.ApplyScan(batch); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, path := range paths {
		ids = append(ids, idAt(t, s, path))
	}
	if err := s.SavePlaylist("2026-12-20", ids, 1000, false); err != nil {
		t.Fatal(err)
	}
	if err := s.SavePlaylist("2026-12-20", ids[:1], 2000, false); !errors.Is(err, ErrExists) {
		t.Fatalf("second create error = %v, want ErrExists", err)
	}
	items, err := s.PlaylistTracks("2026-12-20")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 || items[0].Title != "A" || items[2].Title != "C" {
		t.Fatalf("playlist order wrong: %+v", items)
	}
	if err := s.SavePlaylist("2026-12-20", ids[1:], 3000, true); err != nil {
		t.Fatal(err)
	}
	items, _ = s.PlaylistTracks("2026-12-20")
	if len(items) != 2 || items[0].Title != "B" {
		t.Fatalf("replaced playlist wrong: %+v", items)
	}
	if _, err := s.PlaylistTracks("2026-12-21"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing date error = %v, want ErrNotFound", err)
	}
}

func TestLikedAffinitySkipsPlaceholders(t *testing.T) {
	s := testStore(t)
	items := []ScannedTrack{
		scanItem(`C:\lib\a.mp3`, "A", "未知艺人", "未归类", 1000),
		scanItem(`C:\lib\b.mp3`, "B", "Real Artist", "Real Album", 1000),
		scanItem(`C:\lib\c.mp3`, "C", "real artist", "real album", 1000),
	}
	if err := s.ApplyScan(items); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{`C:\lib\a.mp3`, `C:\lib\b.mp3`, `C:\lib\c.mp3`} {
		if err := s.ApplyState(idAt(t, s, path), "like", 1000, 0); err != nil {
			t.Fatal(err)
		}
	}
	artists, albums, err := s.LikedAffinity()
	if err != nil {
		t.Fatal(err)
	}
	if len(artists) != 1 || artists[Normalize("Real Artist")] != 2 {
		t.Fatalf("artist affinity = %v", artists)
	}
	if len(albums) != 1 || albums[Normalize("Real Album")] != 2 {
		t.Fatalf("album affinity = %v", albums)
	}
}

func TestLegacyDatabaseIsReset(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mping.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE accounts (id TEXT PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE batches (id TEXT PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if err := os.MkdirAll(filepath.Join(dir, "audio_versions"), 0o755); err != nil {
		t.Fatal(err)
	}

	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='accounts'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("legacy accounts table survived reset")
	}
	if _, err := s.KnownTracks(); err != nil {
		t.Fatalf("new schema unusable: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "audio_versions")); !os.IsNotExist(err) {
		t.Fatal("legacy audio_versions directory should be removed")
	}
}
