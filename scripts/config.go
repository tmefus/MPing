// Package config holds the local PC-side settings.
// The file lives next to the executable (or wherever -config points) so the
// user only has to pick a music directory once.
package main

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// Config is persisted as JSON. Values are intentionally few: the PC side is
// meant to be a background service, not a control panel.
type Config struct {
	LibraryDir    string `json:"library_dir"`
	DataDir       string `json:"data_dir"`
	ListenAddr    string `json:"listen_addr"`
	ScanIntervalS int    `json:"scan_interval_s"` // periodic library re-scan
	AutoScan      bool   `json:"auto_scan"`
	AutoGenerate  bool   `json:"auto_generate"`
	Tray          bool   `json:"tray"`
	MaxTracks     int    `json:"max_tracks"` // songs per daily playlist

	cfgPath string // where this config was loaded from; never serialized
}

func Default() Config {
	exeDir, _ := os.Executable()
	if exeDir == "" {
		exeDir, _ = os.Getwd()
	}
	exeDir = filepath.Dir(exeDir)
	return Config{
		LibraryDir:    "",
		DataDir:       filepath.Join(exeDir, "data"),
		ListenAddr:    ":9876",
		ScanIntervalS: 300,
		AutoScan:      true,
		AutoGenerate:  true,
		Tray:          true,
		MaxTracks:     20,
	}
}

// Load reads cfgPath; missing file returns defaults.
func Load(cfgPath string) (Config, error) {
	c := Default()
	b, err := os.ReadFile(cfgPath)
	if err != nil {
		if os.IsNotExist(err) {
			return c, nil
		}
		return c, err
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return c, err
	}
	if c.ListenAddr == "" {
		c.ListenAddr = Default().ListenAddr
	}
	if c.ScanIntervalS <= 0 {
		c.ScanIntervalS = 300
	}
	if c.MaxTracks <= 0 {
		c.MaxTracks = 20
	}
	return c, nil
}

func (c Config) Save(cfgPath string) error {
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		return err
	}
	return os.WriteFile(cfgPath, b, 0o644)
}

// DBPath returns the SQLite file location.
func (c Config) DBPath() string { return filepath.Join(c.DataDir, "mping.db") }
