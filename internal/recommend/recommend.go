// Package recommend picks one small daily playlist from the library.
//
// Rules, in order: skip disliked songs; skip songs shown in the last week;
// skip songs played in the last three days; weight liked artists/albums and
// liked songs; avoid three songs in a row from the same artist or album.
// When the library is too small to fill 20 songs, the windows relax instead
// of repeating a song inside the same playlist.
package recommend

import (
	"errors"
	"math"
	"math/rand"
	"sort"
	"sync"
	"time"

	"mping/internal/config"
	"mping/internal/logx"
	"mping/internal/store"
)

const (
	repeatWindowDays = 7
	relaxWindowDays  = 30
	playedWindowDays = 3
)

type Generator struct {
	store *store.Store
	cfg   *config.Config
	log   *logx.Logger
	mu    sync.Mutex
}

func New(st *store.Store, cfg *config.Config, log *logx.Logger) *Generator {
	return &Generator{store: st, cfg: cfg, log: log}
}

// EnsureToday creates today's playlist once. Repeated calls are no-ops as long
// as today's playlist still has at least one playable song. A missing list, an
// empty leftover row from an older build, or a list whose files all vanished
// is regenerated.
func (g *Generator) EnsureToday(now time.Time) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	date := now.Format("2006-01-02")
	items, err := g.store.PlaylistTracks(date)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return false, err
	}
	if len(items) > 0 {
		return false, nil
	}
	n, err := g.pickAndSave(date, now, true)
	if err != nil {
		return false, err
	}
	if n > 0 {
		g.log.Info("已生成今日推荐: %s, %d 首", date, n)
	}
	return n > 0, nil
}

// Regenerate replaces today's playlist, excluding the songs already shown
// today so the user actually gets a different list.
func (g *Generator) Regenerate(now time.Time) (int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	date := now.Format("2006-01-02")
	n, err := g.pickAndSave(date, now, true)
	if err != nil {
		return 0, err
	}
	g.log.Info("已重新生成今日推荐: %s, %d 首", date, n)
	return n, nil
}

func (g *Generator) pickAndSave(date string, now time.Time, replace bool) (int, error) {
	cands, err := g.store.ActiveCandidates()
	if err != nil {
		return 0, err
	}
	max := g.cfg.MaxTracks
	if max <= 0 {
		max = 20
	}
	eligible := 0
	for _, c := range cands {
		if c.Preference != "dislike" {
			eligible++
		}
	}
	if eligible == 0 {
		// Never write an empty playlist: there is nothing to recommend yet.
		return 0, nil
	}
	target := max
	if eligible < target {
		target = eligible
	}

	excludeToday := map[string]bool{}
	if replace {
		if excludeToday, err = g.store.PlaylistTrackIDs(date); err != nil {
			return 0, err
		}
	}
	recent, err := g.store.PlaylistTrackIDsBetween(
		now.AddDate(0, 0, -repeatWindowDays).Format("2006-01-02"),
		now.AddDate(0, 0, -1).Format("2006-01-02"))
	if err != nil {
		return 0, err
	}
	older, err := g.store.PlaylistTrackIDsBetween(
		now.AddDate(0, 0, -relaxWindowDays).Format("2006-01-02"),
		now.AddDate(0, 0, -repeatWindowDays-1).Format("2006-01-02"))
	if err != nil {
		return 0, err
	}
	played, err := g.store.RecentPlayedSince(now.Add(-playedWindowDays * 24 * time.Hour).UnixMilli())
	if err != nil {
		return 0, err
	}
	artists, albums, err := g.store.LikedAffinity()
	if err != nil {
		return 0, err
	}

	// Fresh songs first. Each tier is only consulted when the previous one
	// could not fill the playlist.
	collect := func(exclude map[string]bool) []store.Candidate {
		var pool []store.Candidate
		inPool := map[string]bool{}
		addTier := func(ok func(store.Candidate) bool) {
			if len(pool) >= max {
				return
			}
			for _, c := range cands {
				if c.Preference == "dislike" || exclude[c.ID] || inPool[c.ID] {
					continue
				}
				if ok(c) {
					pool = append(pool, c)
					inPool[c.ID] = true
				}
			}
		}
		addTier(func(c store.Candidate) bool { return !recent[c.ID] && !older[c.ID] && !played[c.ID] })
		addTier(func(c store.Candidate) bool { return !recent[c.ID] && !played[c.ID] })
		addTier(func(c store.Candidate) bool { return !recent[c.ID] })
		addTier(func(c store.Candidate) bool { return true })
		return pool
	}

	pool := collect(excludeToday)
	if replace && len(pool) < target {
		// "Regenerate" is the fallback button. When excluding today's songs
		// cannot fill a normal playlist, reshuffle from the whole eligible
		// library instead of handing back a shorter list (or wiping it).
		pool = collect(nil)
	}
	if len(pool) == 0 {
		// Keep whatever playlist today already has rather than replacing it
		// with nothing.
		return 0, nil
	}

	type scored struct {
		c     store.Candidate
		score float64
	}
	ranked := make([]scored, 0, len(pool))
	for _, c := range pool {
		w := 1.0
		if n := artists[store.Normalize(c.Artist)]; n > 0 {
			w += 1.5 * math.Min(1, float64(n)/3)
		}
		if n := albums[store.Normalize(c.Album)]; n > 0 {
			w += 1.0 * math.Min(1, float64(n)/2)
		}
		if c.Preference == "like" {
			w += 1.0
		}
		ranked = append(ranked, scored{c: c, score: rand.Float64() * w})
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].score == ranked[j].score {
			return ranked[i].c.ID < ranked[j].c.ID
		}
		return ranked[i].score > ranked[j].score
	})
	sorted := make([]store.Candidate, len(ranked))
	for i := range ranked {
		sorted[i] = ranked[i].c
	}
	picked := diversify(sorted, max)
	ids := make([]string, len(picked))
	for i, c := range picked {
		ids[i] = c.ID
	}
	if err := g.store.SavePlaylist(date, ids, now.UnixMilli(), replace); err != nil {
		if errors.Is(err, store.ErrExists) {
			return 0, nil
		}
		return 0, err
	}
	return len(ids), nil
}

// diversify blocks more than two consecutive songs from the same artist or
// album, but never drops a song if there is nothing left to swap in.
func diversify(sorted []store.Candidate, limit int) []store.Candidate {
	if len(sorted) < limit {
		limit = len(sorted)
	}
	picked := make([]store.Candidate, 0, limit)
	used := make([]bool, len(sorted))
	for len(picked) < limit {
		added := false
		for i, c := range sorted {
			if used[i] {
				continue
			}
			if len(picked) >= 2 {
				last, prev := picked[len(picked)-1], picked[len(picked)-2]
				na, np, nc := store.Normalize(last.Artist), store.Normalize(prev.Artist), store.Normalize(c.Artist)
				if na != "" && na == np && nc == na {
					continue
				}
				la, lp, lc := store.Normalize(last.Album), store.Normalize(prev.Album), store.Normalize(c.Album)
				if la != "" && la == lp && lc == la {
					continue
				}
			}
			picked = append(picked, c)
			used[i] = true
			added = true
			break
		}
		if !added {
			for i, c := range sorted {
				if !used[i] {
					picked = append(picked, c)
					used[i] = true
					break
				}
			}
		}
	}
	return picked
}
