package recommend

import (
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"mping/internal/config"
	"mping/internal/logx"
	"mping/internal/store"
)

func setup(t *testing.T, n int) (*Generator, *store.Store, map[string]string) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "data", "mping.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	items := make([]store.ScannedTrack, 0, n)
	for i := 0; i < n; i++ {
		items = append(items, store.ScannedTrack{
			Path: fmt.Sprintf(`C:\lib\track-%03d.mp3`, i), Title: fmt.Sprintf("Track %03d", i),
			Artist: fmt.Sprintf("Artist %d", i%7), Album: fmt.Sprintf("Album %d", i%5),
			MIME: "audio/mpeg", DurationMS: 1000, Size: 1000,
		})
	}
	if err := st.ApplyScan(items); err != nil {
		t.Fatal(err)
	}
	cands, err := st.ActiveCandidates()
	if err != nil {
		t.Fatal(err)
	}
	byTitle := map[string]string{}
	for _, c := range cands {
		byTitle[c.Title] = c.ID
	}
	cfg := config.Default()
	cfg.MaxTracks = 20
	return New(st, &cfg, logx.New()), st, byTitle
}

func day(y int, m time.Month, d int) time.Time {
	return time.Date(y, m, d, 8, 0, 0, 0, time.Local)
}

func playlistIDs(t *testing.T, st *store.Store, date string) []string {
	t.Helper()
	items, err := st.PlaylistTracks(date)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, len(items))
	for i, it := range items {
		ids[i] = it.ID
	}
	return ids
}

func TestEnsureTodayFillsTwentyAndIsStable(t *testing.T) {
	g, st, _ := setup(t, 40)
	now := day(2026, 12, 20)
	created, err := g.EnsureToday(now)
	if err != nil || !created {
		t.Fatalf("created=%v err=%v", created, err)
	}
	first := playlistIDs(t, st, "2026-12-20")
	if len(first) != 20 {
		t.Fatalf("playlist len = %d, want 20", len(first))
	}
	seen := map[string]bool{}
	for _, id := range first {
		if seen[id] {
			t.Fatalf("duplicate track %s in playlist", id)
		}
		seen[id] = true
	}
	created, err = g.EnsureToday(now)
	if created || err != nil {
		t.Fatalf("second EnsureToday created=%v err=%v", created, err)
	}
	second := playlistIDs(t, st, "2026-12-20")
	if len(second) != len(first) {
		t.Fatalf("second call changed playlist length: %d -> %d", len(first), len(second))
	}
	for i := range first {
		if first[i] != second[i] {
			t.Fatal("second EnsureToday changed the playlist")
		}
	}
}

func TestExcludesDislikedAndRecentDays(t *testing.T) {
	g, st, byTitle := setup(t, 60)
	disliked := map[string]bool{}
	for i := 0; i < 10; i++ {
		id := byTitle[fmt.Sprintf("Track %03d", i)]
		if err := st.ApplyState(id, "dislike", 1000, 0); err != nil {
			t.Fatal(err)
		}
		disliked[id] = true
	}
	yesterday := map[string]bool{}
	var yestIDs []string
	for i := 10; i < 30; i++ {
		id := byTitle[fmt.Sprintf("Track %03d", i)]
		yestIDs = append(yestIDs, id)
		yesterday[id] = true
	}
	if err := st.SavePlaylist("2026-12-19", yestIDs, 1000, false); err != nil {
		t.Fatal(err)
	}
	if _, err := g.EnsureToday(day(2026, 12, 20)); err != nil {
		t.Fatal(err)
	}
	ids := playlistIDs(t, st, "2026-12-20")
	if len(ids) != 20 {
		t.Fatalf("playlist len = %d, want 20", len(ids))
	}
	for _, id := range ids {
		if disliked[id] {
			t.Fatalf("disliked track %s was recommended", id)
		}
		if yesterday[id] {
			t.Fatalf("yesterday's track %s was recommended again", id)
		}
	}
}

func TestRecentlyPlayedSkippedWhenEnoughTracks(t *testing.T) {
	g, st, byTitle := setup(t, 30)
	now := day(2026, 12, 20)
	played := map[string]bool{}
	for i := 0; i < 10; i++ {
		id := byTitle[fmt.Sprintf("Track %03d", i)]
		if err := st.ApplyState(id, "", 0, now.Add(-time.Hour).UnixMilli()); err != nil {
			t.Fatal(err)
		}
		played[id] = true
	}
	if _, err := g.EnsureToday(now); err != nil {
		t.Fatal(err)
	}
	ids := playlistIDs(t, st, "2026-12-20")
	if len(ids) != 20 {
		t.Fatalf("playlist len = %d, want 20", len(ids))
	}
	for _, id := range ids {
		if played[id] {
			t.Fatalf("recently played track %s was recommended", id)
		}
	}
}

func TestRegenerateExcludesTodaysTracks(t *testing.T) {
	g, st, _ := setup(t, 80)
	now := day(2026, 12, 20)
	if _, err := g.EnsureToday(now); err != nil {
		t.Fatal(err)
	}
	first := map[string]bool{}
	for _, id := range playlistIDs(t, st, "2026-12-20") {
		first[id] = true
	}
	n, err := g.Regenerate(now)
	if err != nil || n != 20 {
		t.Fatalf("regenerate n=%d err=%v", n, err)
	}
	ids := playlistIDs(t, st, "2026-12-20")
	if len(ids) != 20 {
		t.Fatalf("regenerated playlist len = %d", len(ids))
	}
	for _, id := range ids {
		if first[id] {
			t.Fatalf("regenerate returned today's earlier track %s", id)
		}
	}
}

func TestSmallLibraryReturnsWhatExistsWithoutDuplicates(t *testing.T) {
	g, st, _ := setup(t, 5)
	if _, err := g.EnsureToday(day(2026, 12, 20)); err != nil {
		t.Fatal(err)
	}
	ids := playlistIDs(t, st, "2026-12-20")
	if len(ids) != 5 {
		t.Fatalf("playlist len = %d, want 5", len(ids))
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] {
			t.Fatalf("duplicate track %s", id)
		}
		seen[id] = true
	}
}

func TestEmptyLibraryDoesNotCreatePlaylist(t *testing.T) {
	g, st, _ := setup(t, 0)
	created, err := g.EnsureToday(day(2026, 12, 20))
	if err != nil || created {
		t.Fatalf("created=%v err=%v", created, err)
	}
	if _, err := st.PlaylistTracks("2026-12-20"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("empty library created a playlist: %v", err)
	}
}

func TestDiversifyAvoidsThreeInARow(t *testing.T) {
	var sorted []store.Candidate
	for i := 0; i < 6; i++ {
		sorted = append(sorted, store.Candidate{ID: fmt.Sprintf("a%d", i), Artist: "A", Album: "X"})
	}
	for i := 0; i < 2; i++ {
		sorted = append(sorted, store.Candidate{ID: fmt.Sprintf("b%d", i), Artist: "B", Album: "Y"})
	}
	picked := diversify(sorted, 6)
	if len(picked) != 6 {
		t.Fatalf("picked %d, want 6", len(picked))
	}
	run := 1
	for i := 1; i < len(picked); i++ {
		if picked[i].Artist == picked[i-1].Artist {
			run++
		} else {
			run = 1
		}
		if run >= 3 {
			t.Fatalf("three consecutive tracks from %s", picked[i].Artist)
		}
	}
}
