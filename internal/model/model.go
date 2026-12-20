// Package model contains the small JSON contract between the PC service and
// the phone player.
package model

// TrackItem is one song in today's playlist.
type TrackItem struct {
	ID         string `json:"id"`
	Title      string `json:"title"`
	Artist     string `json:"artist"`
	Album      string `json:"album,omitempty"`
	DurationMS int64  `json:"duration_ms"`
	Size       int64  `json:"size"`
	MIME       string `json:"mime"`
	AudioURL   string `json:"audio_url"`
	CoverURL   string `json:"cover_url"`
}

// Today is the response of GET /api/today.
type Today struct {
	Date       string      `json:"date"`
	ServerTime int64       `json:"server_time"`
	Preparing  bool        `json:"preparing,omitempty"`
	Tracks     []TrackItem `json:"tracks"`
}

// StateRequest reports what the phone did with a track. At least one of
// preference / played_at must be present. Repeating a request is harmless.
type StateRequest struct {
	TrackID      string `json:"track_id"`
	Preference   string `json:"preference,omitempty"`    // like | dislike | neutral
	PreferenceAt int64  `json:"preference_at,omitempty"` // client ms; older values never override newer ones
	PlayedAt     int64  `json:"played_at,omitempty"`     // client ms; the same value counts once
}

type ScanProgress struct {
	Found     int    `json:"found"`
	Processed int    `json:"processed"`
	Current   string `json:"current,omitempty"`
	LastScan  int64  `json:"last_scan"`
	LastErr   string `json:"last_err,omitempty"`
	Running   bool   `json:"running"`
}

type AdminTrack struct {
	Rank   int    `json:"rank"`
	Title  string `json:"title"`
	Artist string `json:"artist"`
}

// AdminState is the loopback-only management snapshot.
type AdminState struct {
	ServerTime   int64            `json:"server_time"`
	Version      string           `json:"version"`
	LibraryDir   string           `json:"library_dir"`
	LibraryReady bool             `json:"library_ready"`
	ScanProgress ScanProgress     `json:"scan_progress"`
	Counts       map[string]int64 `json:"counts"`
	TodayDate    string           `json:"today_date"`
	Today        []AdminTrack     `json:"today"`
	RecentLogs   []string         `json:"recent_logs"`
	Addresses    []string         `json:"addresses"`
}

type APIError struct {
	Error string `json:"error"`
}
