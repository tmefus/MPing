// Package server exposes the small LAN API used by the phone player and the
// loopback-only management page on the PC.
package server

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	qrcode "github.com/skip2/go-qrcode"

	"mping/internal/config"
	"mping/internal/events"
	"mping/internal/logx"
	"mping/internal/model"
	"mping/internal/recommend"
	"mping/internal/scanner"
	"mping/internal/service"
	"mping/internal/store"
)

//go:embed admin.html
var adminFS embed.FS

const maxBody = 1 << 20

type Server struct {
	cfg     *config.Config
	store   *store.Store
	scanner *scanner.Scanner
	gen     *recommend.Generator
	svc     *service.Service
	log     *logx.Logger
	events  *events.Hub
	mux     *http.ServeMux
	httpSrv *http.Server
	ln      net.Listener
}

func New(cfg *config.Config, st *store.Store, sc *scanner.Scanner, gen *recommend.Generator,
	svc *service.Service, log *logx.Logger, hub *events.Hub) *Server {
	s := &Server{cfg: cfg, store: st, scanner: sc, gen: gen, svc: svc, log: log, events: hub,
		mux: http.NewServeMux()}
	s.routes()
	return s
}

func (s *Server) Handler() http.Handler { return s.mux }

func (s *Server) changed() {
	if s.events != nil {
		s.events.Notify()
	}
}

func (s *Server) Addresses() []string { return s.addresses() }

// Listen binds synchronously so startup failures are handled before the tray
// appears or the program prints a misleading "started" message.
func (s *Server) Listen() error {
	ln, err := net.Listen("tcp", s.cfg.ListenAddr)
	if err != nil {
		return err
	}
	s.ln = ln
	return nil
}

func (s *Server) Serve() error {
	if s.ln == nil {
		return errors.New("服务尚未监听")
	}
	s.httpSrv = &http.Server{Handler: s.mux, ReadHeaderTimeout: 10 * time.Second}
	return s.httpSrv.Serve(s.ln)
}

func (s *Server) Shutdown() error {
	if s.httpSrv == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return s.httpSrv.Shutdown(ctx)
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /health", s.health)
	s.mux.HandleFunc("GET /api/today", s.today)
	s.mux.HandleFunc("GET /api/audio/{track_id}", s.audio)
	s.mux.HandleFunc("GET /api/cover/{track_id}", s.cover)
	s.mux.HandleFunc("POST /api/state", s.state)

	s.mux.HandleFunc("GET /", localOnly(s.adminPage))
	s.mux.HandleFunc("GET /admin/qr", localOnly(s.adminQR))
	s.mux.HandleFunc("GET /admin/state", adminAPI(s.adminState))
	s.mux.HandleFunc("POST /admin/scan", adminAPI(s.adminScan))
	s.mux.HandleFunc("POST /admin/regenerate", adminAPI(s.adminRegenerate))
	s.mux.HandleFunc("POST /admin/pick-library", adminAPI(s.adminPickLibrary))
	s.mux.HandleFunc("GET /admin/config", adminAPI(s.adminGetConfig))
	s.mux.HandleFunc("POST /admin/config", adminAPI(s.adminSetConfig))
	s.mux.HandleFunc("GET /admin/log", adminAPI(s.adminLog))
	s.mux.HandleFunc("GET /admin/events", localOnly(s.adminEvents))
	s.mux.HandleFunc("GET /admin/backup", adminAPI(s.adminBackup))
}

func localOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			host = r.RemoteAddr
		}
		ip := net.ParseIP(host)
		if ip == nil || !ip.IsLoopback() {
			writeErr(w, http.StatusForbidden, "管理操作仅允许本机访问")
			return
		}
		next(w, r)
	}
}

// adminAPI blocks cross-site browser requests in addition to loopback binding.
// A custom header cannot be sent cross-origin without a CORS preflight, which
// this server never grants.
func adminAPI(next http.HandlerFunc) http.HandlerFunc {
	return localOnly(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-MPing-Admin") != "1" {
			writeErr(w, http.StatusForbidden, "缺少本机管理请求标识")
			return
		}
		if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
			writeErr(w, http.StatusForbidden, "拒绝跨站管理请求")
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" {
			u, err := url.Parse(origin)
			if err != nil || !strings.EqualFold(u.Host, r.Host) {
				writeErr(w, http.StatusForbidden, "拒绝跨站管理请求")
				return
			}
		}
		next(w, r)
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, model.APIError{Error: msg})
}

func decode(r *http.Request, out any) error {
	defer r.Body.Close()
	d := json.NewDecoder(io.LimitReader(r.Body, maxBody))
	if err := d.Decode(out); err != nil {
		return fmt.Errorf("请求格式错误: %w", err)
	}
	return nil
}

// ------------------------------------------------------------------ client API

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "server_time": time.Now().UnixMilli(), "library_ready": s.scanner.Ready(),
	})
}

// today returns today's playlist. If it has not been generated yet (PC was
// off, or the first phone request arrives before the scheduler) it is created
// on the spot; an empty library yields preparing=true instead of an error.
func (s *Server) today(w http.ResponseWriter, r *http.Request) {
	now := time.Now()
	date := now.Format("2006-01-02")
	items, err := s.store.PlaylistTracks(date)
	if errors.Is(err, store.ErrNotFound) || (err == nil && len(items) == 0) {
		if created, gerr := s.gen.EnsureToday(now); gerr == nil && created {
			s.changed()
		}
		items, err = s.store.PlaylistTracks(date)
	}
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusOK, model.Today{Date: date, ServerTime: now.UnixMilli(), Preparing: true, Tracks: []model.TrackItem{}})
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	tracks := make([]model.TrackItem, 0, len(items))
	for _, it := range items {
		tracks = append(tracks, model.TrackItem{
			ID: it.ID, Title: it.Title, Artist: it.Artist, Album: it.Album,
			DurationMS: it.DurationMS, Size: it.Size, MIME: it.MIME,
			AudioURL: "/api/audio/" + it.ID, CoverURL: "/api/cover/" + it.ID,
		})
	}
	// A stored playlist whose songs all vanished is indistinguishable from
	// "nothing ready yet" on the phone, so report it as still preparing.
	writeJSON(w, http.StatusOK, model.Today{Date: date, ServerTime: now.UnixMilli(),
		Preparing: len(tracks) == 0, Tracks: tracks})
}

// audio streams the library file directly. The phone caches by ETag (size +
// mtime), so replacing a file simply invalidates the cached copy. no-cache
// keeps the ETag honest: clients must revalidate instead of trusting a fresh
// copy for a whole day.
func (s *Server) audio(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("track_id")
	tr, err := s.store.GetTrack(id)
	if err != nil || tr.Status != "active" {
		writeErr(w, http.StatusNotFound, "歌曲暂不可用")
		return
	}
	f, err := os.Open(tr.Path)
	if err != nil {
		s.log.Warn("音频文件不可读: %s", tr.Path)
		writeErr(w, http.StatusNotFound, "歌曲暂不可用")
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	mime := tr.MIME
	if mime == "" {
		mime = "application/octet-stream"
	}
	w.Header().Set("Content-Type", mime)
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Cache-Control", "private, no-cache")
	w.Header().Set("ETag", fmt.Sprintf(`"%x-%x"`, st.Size(), st.ModTime().UnixNano()))
	http.ServeContent(w, r, filepath.Base(tr.Path), st.ModTime(), f)
}

func (s *Server) cover(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("track_id")
	tr, err := s.store.GetTrack(id)
	if err != nil {
		writeErr(w, http.StatusNotFound, "歌曲不存在")
		return
	}
	var data []byte
	mime := tr.CoverMIME
	etag := `"` + tr.CoverHash + `"`
	if tr.CoverHash != "" {
		if b, err := os.ReadFile(s.store.CoverFile(id)); err == nil && len(b) > 0 {
			data = b
		}
	}
	if len(data) == 0 {
		data, mime = placeholderCover(id)
		etag = `"placeholder-` + id + `"`
	}
	if mime == "" {
		mime = "image/jpeg"
	}
	w.Header().Set("Content-Type", mime)
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "private, no-cache")
	if matchETag(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// state records a like/dislike/undo and/or a play. Setting a state is
// naturally idempotent; retries of the same play timestamp count once.
func (s *Server) state(w http.ResponseWriter, r *http.Request) {
	var in model.StateRequest
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(in.TrackID) == "" {
		writeErr(w, http.StatusBadRequest, "缺少 track_id")
		return
	}
	switch in.Preference {
	case "", "like", "dislike", "neutral":
	default:
		writeErr(w, http.StatusBadRequest, "无效的 preference")
		return
	}
	if in.Preference == "" && in.PlayedAt <= 0 {
		writeErr(w, http.StatusBadRequest, "缺少状态变更")
		return
	}
	if err := s.store.ApplyState(in.TrackID, in.Preference, in.PreferenceAt, in.PlayedAt); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "未知曲目")
			return
		}
		s.log.Warn("写入播放状态失败: %v", err)
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "server_time": time.Now().UnixMilli()})
	s.changed()
}

func matchETag(header, etag string) bool {
	if header == "" {
		return false
	}
	if strings.TrimSpace(header) == "*" {
		return true
	}
	for _, part := range strings.Split(header, ",") {
		if strings.TrimSpace(part) == etag {
			return true
		}
	}
	return false
}

func placeholderCover(trackID string) ([]byte, string) {
	sum := sha256.Sum256([]byte(trackID))
	img := image.NewRGBA(image.Rect(0, 0, 64, 64))
	base := color.RGBA{40 + sum[0]%120, 40 + sum[1]%120, 40 + sum[2]%120, 255}
	for y := 0; y < 64; y++ {
		for x := 0; x < 64; x++ {
			if (x/8+y/8)%2 == 0 {
				img.Set(x, y, base)
			} else {
				img.Set(x, y, color.RGBA{base.R / 2, base.G / 2, base.B / 2, 255})
			}
		}
	}
	var buf strings.Builder
	_ = png.Encode(&stringWriter{buf: &buf}, img)
	return []byte(buf.String()), "image/png"
}

// stringWriter avoids importing bytes just for one encode call.
type stringWriter struct{ buf *strings.Builder }

func (w *stringWriter) Write(p []byte) (int, error) { return w.buf.Write(p) }

// ------------------------------------------------------------------- admin

func (s *Server) adminPage(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	b, err := adminFS.ReadFile("admin.html")
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(b)
}

func (s *Server) adminQR(w http.ResponseWriter, r *http.Request) {
	text := r.URL.Query().Get("text")
	if text == "" {
		text = s.primaryAddress()
	}
	pngBytes, err := qrcode.Encode(text, qrcode.Medium, 256)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	w.Header().Set("Content-Type", "image/png")
	_, _ = w.Write(pngBytes)
}

func (s *Server) adminState(w http.ResponseWriter, r *http.Request) {
	now := time.Now()
	date := now.Format("2006-01-02")
	items, _ := s.store.PlaylistTracks(date)
	today := make([]model.AdminTrack, 0, len(items))
	for i, it := range items {
		today = append(today, model.AdminTrack{Rank: i + 1, Title: it.Title, Artist: it.Artist})
	}
	writeJSON(w, http.StatusOK, model.AdminState{
		ServerTime: now.UnixMilli(), Version: "2.0.0",
		LibraryDir: s.scanner.Library(), LibraryReady: s.scanner.Ready(),
		ScanProgress: s.scanner.Progress(), Counts: s.store.Counts(),
		TodayDate: date, Today: today,
		RecentLogs: s.log.Recent(60), Addresses: s.addresses(),
	})
}

func (s *Server) adminScan(w http.ResponseWriter, r *http.Request) {
	go func() {
		if err := s.svc.ScanNow(); err == nil {
			s.svc.EnsureToday()
		}
	}()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) adminRegenerate(w http.ResponseWriter, r *http.Request) {
	n, err := s.svc.GenerateNow()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "tracks": n})
}

func (s *Server) adminPickLibrary(w http.ResponseWriter, r *http.Request) {
	if runtime.GOOS != "windows" {
		writeErr(w, http.StatusNotImplemented, "当前系统不支持本机目录选择，请手动输入路径")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	const script = `[Console]::OutputEncoding=[Text.Encoding]::UTF8; Add-Type -AssemblyName System.Windows.Forms; $d=New-Object System.Windows.Forms.FolderBrowserDialog; $d.Description='选择音乐曲库目录'; if($d.ShowDialog() -eq 'OK'){[Console]::Out.Write($d.SelectedPath)}`
	out, err := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-STA", "-Command", script).Output()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "无法打开目录选择窗口")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"path": strings.TrimSpace(string(out))})
}

func (s *Server) adminGetConfig(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.configSnapshot())
}

// configSnapshot copies the shared config and fills in the library directory
// the scanner actually uses. s.cfg is read concurrently by the scheduler and
// the recommender, so runtime changes go through the copy, never s.cfg itself.
func (s *Server) configSnapshot() config.Config {
	c := *s.cfg
	c.LibraryDir = s.scanner.Library()
	return c
}

func (s *Server) adminSetConfig(w http.ResponseWriter, r *http.Request) {
	var in struct {
		LibraryDir string `json:"library_dir"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	dir := strings.TrimSpace(in.LibraryDir)
	if dir == "" {
		writeErr(w, http.StatusBadRequest, "曲库目录不能为空")
		return
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		writeErr(w, http.StatusBadRequest, "曲库目录不存在")
		return
	}
	next := s.configSnapshot()
	next.LibraryDir = filepath.Clean(dir)
	if err := next.Save(configPath(s.cfg)); err != nil {
		s.log.Warn("保存配置失败: %v", err)
	}
	s.scanner.SetLibrary(next.LibraryDir)
	writeJSON(w, http.StatusOK, next)
	s.changed()
}

// configPath is injected by main through a package-level hook.
var configPath = func(c *config.Config) string {
	exe, _ := os.Executable()
	return filepath.Join(filepath.Dir(exe), "mping.json")
}

func SetConfigPathFn(fn func(*config.Config) string) { configPath = fn }

func (s *Server) adminBackup(w http.ResponseWriter, r *http.Request) {
	dir := filepath.Join(s.cfg.DataDir, "backups")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	name := "mping-" + time.Now().Format("20060102-150405") + ".db"
	target := filepath.Join(dir, name)
	if err := s.store.BackupTo(target); err != nil {
		s.log.Error("备份失败: %v", err)
		writeErr(w, http.StatusInternalServerError, "备份失败")
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", "attachment; filename="+name)
	http.ServeFile(w, r, target)
}

// adminEvents pushes a refresh signal when background work finishes. EventSource
// cannot set custom headers, so loopback plus a cross-site fetch check protect
// this read-only stream.
func (s *Server) adminEvents(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		writeErr(w, http.StatusForbidden, "拒绝跨站管理请求")
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, "不支持事件流")
		return
	}
	ch, unsubscribe := s.events.Subscribe()
	defer unsubscribe()

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Connection", "keep-alive")
	writeSSE := func(event string) {
		_, _ = fmt.Fprintf(w, "event: %s\ndata: {}\n\n", event)
		flusher.Flush()
	}
	writeSSE("refresh")
	heartbeat := time.NewTicker(25 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ch:
			writeSSE("refresh")
		case <-heartbeat.C:
			_, _ = fmt.Fprint(w, ": keepalive\n\n")
			flusher.Flush()
		}
	}
}

func (s *Server) adminLog(w http.ResponseWriter, r *http.Request) {
	n, _ := strconv.Atoi(r.URL.Query().Get("n"))
	writeJSON(w, http.StatusOK, s.log.Recent(n))
}

func (s *Server) addresses() []string {
	port := listenPort(s.cfg.ListenAddr)
	out := []string{"http://127.0.0.1:" + port}
	ifaces, _ := net.Interfaces()
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := iface.Addrs()
		for _, a := range addrs {
			var ip net.IP
			switch v := a.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip != nil && ip.To4() != nil {
				u := "http://" + ip.To4().String() + ":" + port
				if !contains(out, u) {
					out = append(out, u)
				}
			}
		}
	}
	return out
}

func (s *Server) primaryAddress() string {
	addrs := s.addresses()
	if len(addrs) > 1 {
		return addrs[1]
	}
	return addrs[0]
}

func contains(a []string, s string) bool {
	for _, v := range a {
		if v == s {
			return true
		}
	}
	return false
}

func listenPort(addr string) string {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return strings.TrimPrefix(addr, ":")
	}
	return port
}
