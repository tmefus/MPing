package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"mping/internal/config"
	"mping/internal/model"
)

func TestAudioAndCoverRequireRevalidation(t *testing.T) {
	s := testServer(t)
	_, byTitle := seedTracks(t, s, 3)
	id := byTitle["Song 00"]

	rec := do(s, http.MethodGet, "/api/audio/"+id, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("audio status = %d", rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "no-cache") {
		t.Fatalf("audio Cache-Control = %q, want no-cache so ETag changes are noticed", cc)
	}

	rec = do(s, http.MethodGet, "/api/cover/"+id, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("cover status = %d", rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "no-cache") {
		t.Fatalf("cover Cache-Control = %q, want no-cache", cc)
	}
}

func TestTodayHealsEmptyPlaylistAndReportsPreparing(t *testing.T) {
	s := testServer(t)
	seedTracks(t, s, 25)
	date := time.Now().Format("2006-01-02")
	if err := s.store.SavePlaylist(date, nil, time.Now().UnixMilli(), true); err != nil {
		t.Fatal(err)
	}

	rec := do(s, http.MethodGet, "/api/today", "")
	var got model.Today
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Preparing {
		t.Fatal("today reported preparing even though the library has tracks")
	}
	if len(got.Tracks) != 20 {
		t.Fatalf("today tracks = %d, want the empty playlist healed into 20", len(got.Tracks))
	}
}

func TestTodayReportsPreparingWhenLibraryIsEmpty(t *testing.T) {
	s := testServer(t)
	rec := do(s, http.MethodGet, "/api/today", "")
	var got model.Today
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !got.Preparing {
		t.Fatal("empty library should report preparing=true")
	}
	if len(got.Tracks) != 0 {
		t.Fatalf("empty library returned %d tracks", len(got.Tracks))
	}
}

func TestAdminConfigUpdatesScannerWithoutMutatingSharedConfig(t *testing.T) {
	oldPath := configPath
	t.Cleanup(func() { configPath = oldPath })
	cfgFile := filepath.Join(t.TempDir(), "mping.json")
	SetConfigPathFn(func(*config.Config) string { return cfgFile })

	s := testServer(t)
	original := s.cfg.LibraryDir
	newDir := t.TempDir()

	rec := adminReq(s, http.MethodPost, "/admin/config", fmt.Sprintf(`{"library_dir":%q}`, newDir))
	if rec.Code != http.StatusOK {
		t.Fatalf("set config status = %d: %s", rec.Code, rec.Body.String())
	}
	var got config.Config
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.LibraryDir != newDir {
		t.Fatalf("response library_dir = %q, want %q", got.LibraryDir, newDir)
	}
	if s.scanner.Library() != newDir {
		t.Fatalf("scanner library = %q, want %q", s.scanner.Library(), newDir)
	}
	if s.cfg.LibraryDir != original {
		t.Fatalf("shared config was mutated: %q -> %q", original, s.cfg.LibraryDir)
	}

	rec = adminReq(s, http.MethodGet, "/admin/config", "")
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.LibraryDir != newDir {
		t.Fatalf("GET config library_dir = %q, want %q", got.LibraryDir, newDir)
	}

	saved, err := os.ReadFile(cfgFile)
	if err != nil {
		t.Fatal(err)
	}
	var onDisk config.Config
	if err := json.Unmarshal(saved, &onDisk); err != nil {
		t.Fatal(err)
	}
	if onDisk.LibraryDir != newDir {
		t.Fatalf("saved library_dir = %q, want %q", onDisk.LibraryDir, newDir)
	}
}

func TestAdminConfigConcurrentReadWrite(t *testing.T) {
	oldPath := configPath
	t.Cleanup(func() { configPath = oldPath })
	SetConfigPathFn(func(*config.Config) string { return filepath.Join(t.TempDir(), "mping.json") })

	s := testServer(t)
	d1, d2 := t.TempDir(), t.TempDir()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			dir := d1
			if i%2 == 1 {
				dir = d2
			}
			adminReq(s, http.MethodPost, "/admin/config", fmt.Sprintf(`{"library_dir":%q}`, dir))
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			adminReq(s, http.MethodGet, "/admin/config", "")
		}
	}()
	wg.Wait()
}
