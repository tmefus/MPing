package store

import (
	"os"
	"path/filepath"
	"testing"
)

func TestOpenRemovesLegacyAudioVersionsDir(t *testing.T) {
	dir := t.TempDir()
	legacy := filepath.Join(dir, "audio_versions", "old-track")
	if err := os.MkdirAll(legacy, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacy, "audio"), []byte("stale copy"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := Open(filepath.Join(dir, "mping.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := os.Stat(filepath.Join(dir, "audio_versions")); !os.IsNotExist(err) {
		t.Fatalf("legacy audio_versions directory survived Open: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "covers")); err != nil {
		t.Fatalf("covers directory missing after Open: %v", err)
	}
}

func TestCloseCheckpointsWAL(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "mping.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyScan([]ScannedTrack{{
		Path: `C:\lib\a.mp3`, Title: "A", Artist: "B", Album: "C",
		MIME: "audio/mpeg", Size: 10,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	wal := dbPath + "-wal"
	if info, err := os.Stat(wal); err == nil && info.Size() > 0 {
		t.Fatalf("WAL left with %d bytes after clean close", info.Size())
	}
	// The folded database must still contain the scan result.
	st2, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	cands, err := st2.ActiveCandidates()
	if err != nil || len(cands) != 1 {
		t.Fatalf("candidates after reopen = %d, err = %v", len(cands), err)
	}
}
