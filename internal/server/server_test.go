package server

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mping/internal/config"
	"mping/internal/events"
	"mping/internal/logx"
	"mping/internal/model"
	"mping/internal/recommend"
	"mping/internal/scanner"
	"mping/internal/service"
	"mping/internal/store"
)

func testServer(t *testing.T) *Server {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.LibraryDir = filepath.Join(dir, "music")
	cfg.DataDir = dir
	cfg.Tray = false
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	log := logx.New()
	sc := scanner.New(cfg.LibraryDir, st, log)
	gen := recommend.New(st, &cfg, log)
	hub := events.New()
	svc := service.New(&cfg, st, sc, gen, log, hub)
	return New(&cfg, st, sc, gen, svc, log, hub)
}

func adminReq(s *Server, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Host = "127.0.0.1:9876"
	req.Header.Set("X-MPing-Admin", "1")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func seedTracks(t *testing.T, s *Server, n int) ([]store.ScannedTrack, map[string]string) {
	t.Helper()
	dir := t.TempDir()
	items := make([]store.ScannedTrack, 0, n)
	for i := 0; i < n; i++ {
		p := filepath.Join(dir, fmt.Sprintf("song-%02d.mp3", i))
		content := fmt.Sprintf("audio-bytes-%02d-0123456789", i)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		items = append(items, store.ScannedTrack{
			Path: p, Title: fmt.Sprintf("Song %02d", i), Artist: "Artist", Album: "Album",
			MIME: "audio/mpeg", DurationMS: 1000, Size: int64(len(content)), ModifiedAt: 1000,
		})
	}
	if err := s.store.ApplyScan(items); err != nil {
		t.Fatal(err)
	}
	cands, err := s.store.ActiveCandidates()
	if err != nil {
		t.Fatal(err)
	}
	byTitle := map[string]string{}
	for _, c := range cands {
		byTitle[c.Title] = c.ID
	}
	return items, byTitle
}

func do(s *Server, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.RemoteAddr = "192.168.1.30:5555"
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func TestTodayLazyGenerationAndState(t *testing.T) {
	s := testServer(t)
	_, byTitle := seedTracks(t, s, 3)

	rec := do(s, http.MethodGet, "/api/today", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("today status = %d: %s", rec.Code, rec.Body.String())
	}
	var today model.Today
	if err := json.Unmarshal(rec.Body.Bytes(), &today); err != nil {
		t.Fatal(err)
	}
	if today.Date != time.Now().Format("2006-01-02") {
		t.Fatalf("date = %q", today.Date)
	}
	if len(today.Tracks) != 3 {
		t.Fatalf("tracks = %d, want 3", len(today.Tracks))
	}
	t0 := today.Tracks[0]
	if t0.AudioURL != "/api/audio/"+t0.ID || t0.CoverURL != "/api/cover/"+t0.ID {
		t.Fatalf("urls wrong: %+v", t0)
	}
	if t0.ID != byTitle["Song 00"] && t0.ID != byTitle["Song 01"] && t0.ID != byTitle["Song 02"] {
		t.Fatalf("unexpected track id %s", t0.ID)
	}

	post := func(body map[string]any) *httptest.ResponseRecorder {
		b, _ := json.Marshal(body)
		return do(s, http.MethodPost, "/api/state", string(b))
	}
	if rec := post(map[string]any{"track_id": t0.ID, "preference": "like", "preference_at": 2000}); rec.Code != http.StatusOK {
		t.Fatalf("like status = %d: %s", rec.Code, rec.Body.String())
	}
	// Older offline dislike must not override the newer like.
	if rec := post(map[string]any{"track_id": t0.ID, "preference": "dislike", "preference_at": 1000}); rec.Code != http.StatusOK {
		t.Fatalf("older dislike status = %d", rec.Code)
	}
	if got := preferenceOf(t, s, t0.ID); got != "like" {
		t.Fatalf("preference = %q, want like", got)
	}
	// The same play timestamp sent twice counts once.
	post(map[string]any{"track_id": t0.ID, "played_at": 5000})
	post(map[string]any{"track_id": t0.ID, "played_at": 5000})
	counts := s.store.Counts()
	if counts["plays"] != 1 || counts["likes"] != 1 {
		t.Fatalf("counts = %v, want plays=1 likes=1", counts)
	}

	// The management page sees the same playlist and counters.
	rec = adminReq(s, http.MethodGet, "/admin/state", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("admin state status = %d", rec.Code)
	}
	var st model.AdminState
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if len(st.Today) != 3 || st.Counts["plays"] != 1 {
		t.Fatalf("admin state = %+v", st)
	}
}

func preferenceOf(t *testing.T, s *Server, id string) string {
	t.Helper()
	cands, err := s.store.ActiveCandidates()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cands {
		if c.ID == id {
			return c.Preference
		}
	}
	t.Fatalf("track %s not found", id)
	return ""
}

func TestAudioRangeETagAndCover(t *testing.T) {
	s := testServer(t)
	items, byTitle := seedTracks(t, s, 1)
	id := byTitle["Song 00"]
	want, err := os.ReadFile(items[0].Path)
	if err != nil {
		t.Fatal(err)
	}

	rec := do(s, http.MethodGet, "/api/audio/"+id, "")
	if rec.Code != http.StatusOK || rec.Body.String() != string(want) {
		t.Fatalf("audio status=%d body=%q", rec.Code, rec.Body.String())
	}
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatal("audio response has no ETag")
	}

	req := httptest.NewRequest(http.MethodGet, "/api/audio/"+id, nil)
	req.Header.Set("If-None-Match", etag)
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotModified {
		t.Fatalf("conditional audio status = %d, want 304", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/audio/"+id, nil)
	req.Header.Set("Range", "bytes=0-4")
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent || rec.Body.String() != string(want[:5]) {
		t.Fatalf("range status=%d body=%q", rec.Code, rec.Body.String())
	}

	rec = do(s, http.MethodGet, "/api/cover/"+id, "")
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("cover status=%d type=%q", rec.Code, rec.Header().Get("Content-Type"))
	}
	coverETag := rec.Header().Get("ETag")
	req = httptest.NewRequest(http.MethodGet, "/api/cover/"+id, nil)
	req.Header.Set("If-None-Match", coverETag)
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotModified {
		t.Fatalf("conditional cover status = %d, want 304", rec.Code)
	}

	if rec := do(s, http.MethodGet, "/api/audio/does-not-exist", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown audio status = %d, want 404", rec.Code)
	}
}

func TestStateValidation(t *testing.T) {
	s := testServer(t)
	_, byTitle := seedTracks(t, s, 1)
	id := byTitle["Song 00"]
	cases := []struct {
		body string
		want int
	}{
		{`{"track_id":"nope","preference":"like"}`, http.StatusNotFound},
		{`{"track_id":"` + id + `","preference":"love"}`, http.StatusBadRequest},
		{`{"track_id":"` + id + `"}`, http.StatusBadRequest},
		{`{"preference":"like"}`, http.StatusBadRequest},
		{`not-json`, http.StatusBadRequest},
	}
	for _, c := range cases {
		if rec := do(s, http.MethodPost, "/api/state", c.body); rec.Code != c.want {
			t.Fatalf("POST /api/state %s status = %d, want %d", c.body, rec.Code, c.want)
		}
	}
}

func TestAdminRegenerateReplacesToday(t *testing.T) {
	s := testServer(t)
	seedTracks(t, s, 60)
	rec := do(s, http.MethodGet, "/api/today", "")
	var first model.Today
	if err := json.Unmarshal(rec.Body.Bytes(), &first); err != nil {
		t.Fatal(err)
	}
	if len(first.Tracks) != 20 {
		t.Fatalf("first playlist = %d tracks", len(first.Tracks))
	}
	rec = adminReq(s, http.MethodPost, "/admin/regenerate", "{}")
	if rec.Code != http.StatusOK {
		t.Fatalf("regenerate status = %d: %s", rec.Code, rec.Body.String())
	}
	var res struct {
		Tracks int `json:"tracks"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &res)
	if res.Tracks != 20 {
		t.Fatalf("regenerate tracks = %d", res.Tracks)
	}
	rec = do(s, http.MethodGet, "/api/today", "")
	var second model.Today
	_ = json.Unmarshal(rec.Body.Bytes(), &second)
	firstSet := map[string]bool{}
	for _, tr := range first.Tracks {
		firstSet[tr.ID] = true
	}
	for _, tr := range second.Tracks {
		if firstSet[tr.ID] {
			t.Fatalf("regenerated playlist repeated %s", tr.ID)
		}
	}
}

func TestAdminRequiresLocalHeaderAndSameOrigin(t *testing.T) {
	s := testServer(t)

	req := httptest.NewRequest(http.MethodGet, "/admin/state", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("missing header status = %d, want 403", rec.Code)
	}

	if rec := adminReq(s, http.MethodGet, "/admin/state", ""); rec.Code != http.StatusOK {
		t.Fatalf("authorized state status = %d: %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "/admin/regenerate", strings.NewReader("{}"))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Host = "127.0.0.1:9876"
	req.Header.Set("X-MPing-Admin", "1")
	req.Header.Set("Origin", "https://evil.example")
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin status = %d, want 403", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "192.168.1.20:12345"
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("LAN admin page status = %d, want 403", rec.Code)
	}
}

func TestAdminPageEscapesDynamicHTML(t *testing.T) {
	s := testServer(t)
	rec := adminReq(s, http.MethodGet, "/", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("page status = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"function esc(", "esc(t.title)", "esc(t.artist)", "X-MPing-Admin"} {
		if !strings.Contains(body, want) {
			t.Fatalf("admin page missing %q", want)
		}
	}
	if strings.Contains(body, "innerHTML = s.accounts") {
		t.Fatal("admin page still renders accounts with innerHTML")
	}
}

func TestListenReturnsPortConflict(t *testing.T) {
	s := testServer(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	s.cfg.ListenAddr = ln.Addr().String()
	if err := s.Listen(); err == nil {
		t.Fatal("Listen should fail when the port is already occupied")
	}
}

// A background completion must reach an open management page without polling.
func TestAdminEventsPushesRefresh(t *testing.T) {
	s := testServer(t)
	httpSrv := httptest.NewServer(s.Handler())
	defer httpSrv.Close()

	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(httpSrv.URL + "/admin/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("content type = %q", ct)
	}
	reader := bufio.NewReader(resp.Body)
	readEvent := func() {
		t.Helper()
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				t.Fatal(err)
			}
			if strings.TrimSpace(line) == "event: refresh" {
				return
			}
		}
	}
	readEvent() // initial state
	go func() {
		time.Sleep(50 * time.Millisecond)
		s.changed()
	}()
	readEvent() // pushed after background work
}

func TestAdminEventsRequiresLoopback(t *testing.T) {
	s := testServer(t)
	req := httptest.NewRequest("GET", "/admin/events", nil)
	req.RemoteAddr = "192.168.1.20:1234"
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d", rec.Code)
	}
}
