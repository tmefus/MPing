// Package scanner walks the music directory and hands a reconciled snapshot
// to the store. Unchanged files are skipped using size + mtime; a sidecar
// cover signature is checked separately so replacing only artwork is noticed.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type ScanProgress struct {
	Found     int    `json:"found"`
	Processed int    `json:"processed"`
	Current   string `json:"current,omitempty"`
	LastScan  int64  `json:"last_scan"`
	LastErr   string `json:"last_err,omitempty"`
	Running   bool   `json:"running"`
}

var extMIME = map[string]string{
	".mp3": "audio/mpeg", ".flac": "audio/flac",
}

type Scanner struct {
	library string
	store   *Store
	log     *Logger

	running atomic.Bool
	mu      sync.Mutex
	prog    ScanProgress
	ready   atomic.Bool
}

func newScanner(library string, st *Store, log *Logger) *Scanner {
	return &Scanner{library: library, store: st, log: log}
}

func (s *Scanner) SetLibrary(path string) {
	s.mu.Lock()
	s.library = path
	s.ready.Store(false)
	s.mu.Unlock()
}

func (s *Scanner) Library() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.library
}

func (s *Scanner) Running() bool { return s.running.Load() }
func (s *Scanner) Ready() bool   { return s.ready.Load() }

func (s *Scanner) Progress() ScanProgress {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.prog
	p.Running = s.running.Load()
	return p
}

func (s *Scanner) Scan() error {
	library := s.Library()
	if library == "" {
		err := errors.New("尚未选择曲库目录")
		s.setErr(err)
		return err
	}
	if st, err := os.Stat(library); err != nil || !st.IsDir() {
		err := fmt.Errorf("曲库目录不可访问: %s", library)
		s.setErr(err)
		return err
	}
	if !s.running.CompareAndSwap(false, true) {
		return errors.New("scan already running")
	}
	defer s.running.Store(false)

	started := time.Now()
	s.mu.Lock()
	s.prog.Found, s.prog.Processed, s.prog.Current, s.prog.LastErr = 0, 0, "", ""
	s.mu.Unlock()
	known, err := s.store.KnownTracks()
	if err != nil {
		s.setErr(err)
		return err
	}

	items := make([]ScannedTrack, 0, 256)
	covers := newSidecarIndex()
	err = filepath.WalkDir(library, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil // keep scanning the rest of the library
		}
		if d.IsDir() {
			base := filepath.Base(path)
			if strings.HasPrefix(base, ".") || base == "data" || base == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		mime, ok := extMIME[strings.ToLower(filepath.Ext(path))]
		if !ok {
			return nil
		}
		s.mu.Lock()
		s.prog.Found++
		s.prog.Current = path
		s.mu.Unlock()

		if st, statErr := os.Stat(path); statErr == nil {
			if k, ok := known[path]; ok && k.Size == st.Size() && k.ModifiedAt == st.ModTime().UnixMilli() &&
				k.CoverSig == covers.signature(path) {
				items = append(items, ScannedTrack{
					Path: path, MIME: mime, Size: st.Size(), ModifiedAt: st.ModTime().UnixMilli(), Unchanged: true,
				})
				s.bumpProcessed()
				return nil
			}
		}
		it, err := inspect(path, mime, covers.signature(path))
		if err != nil {
			s.log.Warn("跳过文件 %s: %v", path, err)
			return nil
		}
		items = append(items, it)
		s.bumpProcessed()
		return nil
	})
	if err != nil {
		s.setErr(err)
		return err
	}
	if err := s.store.ApplyScan(items); err != nil {
		s.setErr(err)
		s.log.Error("曲库写入失败: %v", err)
		return err
	}
	s.mu.Lock()
	s.prog.Current = ""
	s.prog.LastScan = time.Now().UnixMilli()
	s.mu.Unlock()
	s.ready.Store(true)
	s.log.Info("曲库扫描完成: %d 首, 耗时 %s", len(items), time.Since(started).Round(time.Millisecond))
	return nil
}

func (s *Scanner) bumpProcessed() {
	s.mu.Lock()
	s.prog.Processed++
	s.mu.Unlock()
}

func (s *Scanner) setErr(err error) {
	s.mu.Lock()
	s.prog.LastErr = err.Error()
	s.mu.Unlock()
}

func inspect(path, mime, coverSig string) (ScannedTrack, error) {
	st, err := os.Stat(path)
	if err != nil {
		return ScannedTrack{}, err
	}
	tags, apic := readMeta(path)
	coverBytes, coverMIME := resolveCover(path, apic)
	title, artist, album := tags.title, tags.artist, tags.album
	if title == "" || artist == "" {
		ft, fa := fromFilename(filepath.Base(path))
		if title == "" {
			title = ft
		}
		if artist == "" {
			artist = fa
		}
	}
	if title == "" {
		title = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	}
	if artist == "" {
		artist = "未知艺人"
	}
	if album == "" {
		album = "未归类"
	}
	duration := tags.durationMS
	if duration <= 0 {
		duration = estimateDuration(path, st.Size())
	}
	return ScannedTrack{
		Path: path, Title: title, Artist: artist, Album: album, MIME: mime,
		DurationMS: duration, Size: st.Size(), ModifiedAt: st.ModTime().UnixMilli(),
		Cover: coverBytes, CoverMIME: coverMIME, CoverSig: coverSig,
	}, nil
}

func fromFilename(base string) (title, artist string) {
	name := strings.TrimSuffix(base, filepath.Ext(base))
	if i := strings.Index(name, " - "); i > 0 {
		return strings.TrimSpace(name[i+3:]), strings.TrimSpace(name[:i])
	}
	return name, ""
}

// estimateDuration derives a rough length from an MPEG frame header. Tag
// duration always wins; this only keeps odd files sane.
func estimateDuration(path string, size int64) int64 {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	buf := make([]byte, 64*1024)
	n, _ := io.ReadFull(f, buf)
	buf = buf[:n]
	if len(buf) == 0 {
		return 0
	}
	start := 0
	if len(buf) > 10 && string(buf[:3]) == "ID3" {
		sz := int(buf[6])<<21 | int(buf[7])<<14 | int(buf[8])<<7 | int(buf[9])
		start = 10 + sz
	}
	var bitrate, rate int
	for i := start; i+4 <= len(buf); i++ {
		if buf[i] == 0xFF && buf[i+1]&0xE0 == 0xE0 {
			ver := (buf[i+1] >> 3) & 0x03
			layer := (buf[i+1] >> 1) & 0x03
			bi := (buf[i+2] >> 4) & 0x0F
			ri := (buf[i+2] >> 2) & 0x03
			if ver == 3 && layer == 1 && bi > 0 && bi < 15 && ri < 3 {
				bitrate = []int{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320}[bi] * 1000
				rate = []int{44100, 48000, 32000}[ri]
				break
			}
		}
	}
	if bitrate == 0 || rate == 0 {
		return 0
	}
	return (size - int64(start)) * 8 * 1000 / int64(bitrate)
}

func coverCandidates(audioPath string) []string {
	dir := filepath.Dir(audioPath)
	base := strings.TrimSuffix(filepath.Base(audioPath), filepath.Ext(audioPath))
	return []string{
		filepath.Join(dir, base+".cover.png"),
		filepath.Join(dir, base+".cover.jpg"),
		filepath.Join(dir, "cover.jpg"), filepath.Join(dir, "cover.png"),
		filepath.Join(dir, "folder.jpg"), filepath.Join(dir, "folder.png"),
	}
}

// sidecarSignature lets an unchanged audio file still notice a replaced,
// added or removed cover image.
func sidecarSignature(audioPath string) string {
	for _, p := range coverCandidates(audioPath) {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return fmt.Sprintf("%s|%d|%d", p, st.Size(), st.ModTime().UnixNano())
		}
	}
	return ""
}

var sharedCoverNames = []string{"cover.jpg", "cover.png", "folder.jpg", "folder.png"}

func isSidecarName(name string) bool {
	if strings.HasSuffix(name, ".cover.png") || strings.HasSuffix(name, ".cover.jpg") {
		return true
	}
	for _, n := range sharedCoverNames {
		if name == n {
			return true
		}
	}
	return false
}

// sidecarIndex caches cover listings per directory for one scan. Checking six
// candidate names with os.Stat for every track every five minutes adds up on
// a large library; reading each album directory once does not.
type sidecarIndex struct {
	dirs map[string]map[string]string
}

func newSidecarIndex() *sidecarIndex {
	return &sidecarIndex{dirs: map[string]map[string]string{}}
}

func (x *sidecarIndex) signature(audioPath string) string {
	dir := filepath.Dir(audioPath)
	entries, ok := x.dirs[dir]
	if !ok {
		entries = map[string]string{}
		if des, err := os.ReadDir(dir); err == nil {
			for _, de := range des {
				if de.IsDir() {
					continue
				}
				name := strings.ToLower(de.Name())
				if !isSidecarName(name) {
					continue
				}
				info, err := de.Info()
				if err != nil {
					continue
				}
				entries[name] = fmt.Sprintf("%s|%d|%d", filepath.Join(dir, de.Name()), info.Size(), info.ModTime().UnixNano())
			}
		}
		x.dirs[dir] = entries
	}
	base := strings.ToLower(strings.TrimSuffix(filepath.Base(audioPath), filepath.Ext(audioPath)))
	for _, cand := range []string{base + ".cover.png", base + ".cover.jpg"} {
		if sig, ok := entries[cand]; ok {
			return sig
		}
	}
	for _, cand := range sharedCoverNames {
		if sig, ok := entries[cand]; ok {
			return sig
		}
	}
	return ""
}

// resolveCover prefers a sidecar image next to the library file and falls
// back to an embedded ID3 picture already parsed during inspection.
func resolveCover(audioPath string, apic *picture) ([]byte, string) {
	for _, p := range coverCandidates(audioPath) {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			b, err := os.ReadFile(p)
			if err != nil || len(b) == 0 {
				continue
			}
			mime := "image/jpeg"
			switch strings.ToLower(filepath.Ext(p)) {
			case ".png":
				mime = "image/png"
			case ".gif":
				mime = "image/gif"
			case ".webp":
				mime = "image/webp"
			}
			return b, mime
		}
	}
	if apic != nil && len(apic.data) > 0 {
		return apic.data, apic.mime
	}
	return nil, ""
}
