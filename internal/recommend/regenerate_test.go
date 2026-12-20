package recommend

import (
	"testing"
	"time"
)

func TestRegenerateSmallLibraryKeepsAFullPlaylist(t *testing.T) {
	g, st, _ := setup(t, 10)
	now := day(2026, 12, 20)
	if _, err := g.EnsureToday(now); err != nil {
		t.Fatal(err)
	}
	first := playlistIDs(t, st, "2026-12-20")
	if len(first) != 10 {
		t.Fatalf("initial playlist len = %d, want 10", len(first))
	}
	n, err := g.Regenerate(now)
	if err != nil || n != 10 {
		t.Fatalf("regenerate n=%d err=%v", n, err)
	}
	ids := playlistIDs(t, st, "2026-12-20")
	if len(ids) != 10 {
		t.Fatalf("regenerated playlist len = %d, want 10 (must never shrink to empty)", len(ids))
	}
}

func TestRegenerateWhenEveryTrackIsAlreadyOnTodaysList(t *testing.T) {
	g, st, _ := setup(t, 20)
	now := day(2026, 12, 20)
	if _, err := g.EnsureToday(now); err != nil {
		t.Fatal(err)
	}
	n, err := g.Regenerate(now)
	if err != nil || n != 20 {
		t.Fatalf("regenerate n=%d err=%v", n, err)
	}
	if ids := playlistIDs(t, st, "2026-12-20"); len(ids) != 20 {
		t.Fatalf("playlist len = %d, want 20 after regenerate", len(ids))
	}
}

func TestRegenerateWithNothingEligibleKeepsTodaysPlaylist(t *testing.T) {
	g, st, byTitle := setup(t, 12)
	now := day(2026, 12, 20)
	if _, err := g.EnsureToday(now); err != nil {
		t.Fatal(err)
	}
	before := playlistIDs(t, st, "2026-12-20")
	nowMs := time.Now().UnixMilli()
	for _, id := range byTitle {
		if err := st.ApplyState(id, "dislike", nowMs, 0); err != nil {
			t.Fatal(err)
		}
	}
	n, err := g.Regenerate(now)
	if err != nil || n != 0 {
		t.Fatalf("regenerate n=%d err=%v, want 0", n, err)
	}
	after := playlistIDs(t, st, "2026-12-20")
	if len(after) != len(before) {
		t.Fatalf("playlist was wiped: %d -> %d", len(before), len(after))
	}
}

func TestEnsureTodayHealsEmptyPlaylistRow(t *testing.T) {
	g, st, _ := setup(t, 30)
	now := day(2026, 12, 20)
	if err := st.SavePlaylist("2026-12-20", nil, now.UnixMilli(), true); err != nil {
		t.Fatal(err)
	}
	created, err := g.EnsureToday(now)
	if err != nil || !created {
		t.Fatalf("created=%v err=%v, want healed playlist", created, err)
	}
	if ids := playlistIDs(t, st, "2026-12-20"); len(ids) != 20 {
		t.Fatalf("healed playlist len = %d, want 20", len(ids))
	}
	if created, err = g.EnsureToday(now); err != nil || created {
		t.Fatalf("second EnsureToday created=%v err=%v", created, err)
	}
}

func TestEnsureTodayDoesNotRebuildEmptyLibrary(t *testing.T) {
	g, st, _ := setup(t, 0)
	now := day(2026, 12, 20)
	if created, err := g.EnsureToday(now); err != nil || created {
		t.Fatalf("created=%v err=%v with an empty library", created, err)
	}
	if _, err := st.PlaylistTracks("2026-12-20"); err == nil {
		t.Fatal("empty library still produced a playlist")
	}
}
