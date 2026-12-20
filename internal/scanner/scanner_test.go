package scanner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mping/internal/demo"
	"mping/internal/logx"
	"mping/internal/store"
)

func TestSidecarSignatureDetectsCoverOnlyChanges(t *testing.T) {
	dir := t.TempDir()
	audio := filepath.Join(dir, "song.mp3")
	cover := filepath.Join(dir, "cover.jpg")
	if err := os.WriteFile(audio, []byte("audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cover, []byte("cover-v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	sig1 := sidecarSignature(audio)
	if sig1 == "" {
		t.Fatal("expected non-empty sidecar signature")
	}
	if err := os.WriteFile(cover, []byte("cover-version-2"), 0o644); err != nil {
		t.Fatal(err)
	}
	sig2 := sidecarSignature(audio)
	if sig2 == sig1 {
		t.Fatal("cover replacement did not change sidecar signature")
	}
	if err := os.Remove(cover); err != nil {
		t.Fatal(err)
	}
	if got := sidecarSignature(audio); got != "" {
		t.Fatalf("removed cover signature = %q, want empty", got)
	}
}

func TestScanStoresCoverAndNoticesCoverOnlyChanges(t *testing.T) {
	dir := t.TempDir()
	lib := filepath.Join(dir, "music")
	if _, err := demo.Generate(lib, 1); err != nil {
		t.Fatal(err)
	}
	mp3s, err := filepath.Glob(filepath.Join(lib, "*", "*", "*.mp3"))
	if err != nil || len(mp3s) != 1 {
		t.Fatalf("mp3 paths: %v %v", mp3s, err)
	}
	audio := mp3s[0]
	cover := strings.TrimSuffix(audio, ".mp3") + ".cover.png"

	st, err := store.Open(filepath.Join(dir, "data", "mping.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sc := New(lib, st, logx.New())
	if err := sc.Scan(); err != nil {
		t.Fatal(err)
	}
	cands, err := st.ActiveCandidates()
	if err != nil || len(cands) != 1 {
		t.Fatalf("candidates: %v %v", cands, err)
	}
	id := cands[0].ID
	tr, err := st.GetTrack(id)
	if err != nil {
		t.Fatal(err)
	}
	if tr.CoverHash == "" {
		t.Fatal("cover was not captured during scan")
	}
	title := tr.Title

	// Replace only the sidecar artwork; audio bytes and mtime stay untouched.
	if err := os.WriteFile(cover, []byte("a-different-cover-image-payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := sc.Scan(); err != nil {
		t.Fatal(err)
	}
	tr2, err := st.GetTrack(id)
	if err != nil {
		t.Fatal(err)
	}
	if tr2.CoverHash == tr.CoverHash {
		t.Fatal("cover-only change was not picked up")
	}
	if tr2.Title != title {
		t.Fatalf("title changed unexpectedly: %q -> %q", title, tr2.Title)
	}

	// Removing the sidecar drops the cover.
	if err := os.Remove(cover); err != nil {
		t.Fatal(err)
	}
	if err := sc.Scan(); err != nil {
		t.Fatal(err)
	}
	tr3, _ := st.GetTrack(id)
	if tr3.CoverHash != "" {
		t.Fatalf("cover hash = %q after removing artwork", tr3.CoverHash)
	}
}

func TestScanMarksDeletedFileMissing(t *testing.T) {
	dir := t.TempDir()
	lib := filepath.Join(dir, "music")
	if _, err := demo.Generate(lib, 1); err != nil {
		t.Fatal(err)
	}
	mp3s, err := filepath.Glob(filepath.Join(lib, "*", "*", "*.mp3"))
	if err != nil || len(mp3s) != 1 {
		t.Fatalf("mp3 paths: %v %v", mp3s, err)
	}
	st, err := store.Open(filepath.Join(dir, "data", "mping.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sc := New(lib, st, logx.New())
	if err := sc.Scan(); err != nil {
		t.Fatal(err)
	}
	cands, _ := st.ActiveCandidates()
	if len(cands) != 1 {
		t.Fatalf("candidates = %d", len(cands))
	}
	if err := os.Remove(mp3s[0]); err != nil {
		t.Fatal(err)
	}
	if err := sc.Scan(); err != nil {
		t.Fatal(err)
	}
	tr, err := st.GetTrack(cands[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if tr.Status != "missing" {
		t.Fatalf("status = %q, want missing", tr.Status)
	}
}
