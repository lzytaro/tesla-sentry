package config

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// Config holds persistent F50 gateway configuration stored outside the binary
// (e.g. /etc/tesla-sentry/config.json on OpenWrt) so upgrades preserve state.
type Config struct {
	DeviceID         string `json:"device_id"`
	DisplayName      string `json:"display_name"`
	VehicleName      string `json:"vehicle_name"`
	AdminListenAddr  string `json:"admin_listen_addr"`  // Local Wi-Fi management UI & pairing
	RemoteListenAddr string `json:"remote_listen_addr"` // Tailscale remote video API (optional; if empty uses AdminListenAddr)
	RemotePort       int    `json:"remote_port"`
	StorageRoot      string `json:"storage_root"` // Directory containing TeslaCam/ or direct TeslaCam dir
	StorageMode      string `json:"storage_mode"` // usb_gadget | external_usb | local_dir
	DataDir          string `json:"data_dir"`     // SQLite DB & persistent state
	ScanIntervalSec  int    `json:"scan_interval_sec"`
	FileSettleSec    int    `json:"file_settle_sec"`
	PairTTLSec       int    `json:"pair_ttl_sec"`
	SpaceWarnPct     float64 `json:"space_warn_pct"`
	WebRTCStreamURL      string  `json:"webrtc_stream_url,omitempty"`
	GitHubRepo           string  `json:"github_repo,omitempty"`
	AdminDefaultUser     string  `json:"admin_default_user,omitempty"`
	AdminDefaultPassword string  `json:"admin_default_password,omitempty"`
	AllowUnauthLocal     bool    `json:"allow_unauth_local"`
}

// Default returns safe defaults suitable for both local dev and OpenWrt F50.
func Default() Config {
	return Config{
		DisplayName:          "哨影 · F50 网关",
		VehicleName:          "车库里的 Model Y",
		AdminListenAddr:      "0.0.0.0:8080",
		RemoteListenAddr:     "",
		RemotePort:           8080,
		StorageRoot:          "./testdata/TeslaCam",
		StorageMode:          "local_dir",
		DataDir:              "./data",
		ScanIntervalSec:      30,
		FileSettleSec:        5,
		PairTTLSec:           600,
		SpaceWarnPct:         85.0,
		GitHubRepo:           "lzytaro/tesla-sentry",
		AdminDefaultUser:     "admin",
		AdminDefaultPassword: "",
		AllowUnauthLocal:     false,
	}
}

// Load reads config from path, creating it with a generated device_id if missing.
func Load(path string) (Config, error) {
	cfg := Default()
	if path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return cfg, err
			}
		} else {
			if err := json.Unmarshal(raw, &cfg); err != nil {
				return cfg, err
			}
		}
	}

	dirty := false
	if cfg.DeviceID == "" {
		cfg.DeviceID = generateDeviceID()
		dirty = true
	}
	if cfg.ScanIntervalSec <= 0 {
		cfg.ScanIntervalSec = 30
	}
	if cfg.FileSettleSec < 0 {
		cfg.FileSettleSec = 5
	}
	if cfg.PairTTLSec <= 0 {
		cfg.PairTTLSec = 600
	}
	if cfg.SpaceWarnPct <= 0 {
		cfg.SpaceWarnPct = 85.0
	}
	if cfg.RemotePort <= 0 {
		cfg.RemotePort = 8080
	}

	if path != "" && dirty {
		_ = Save(path, cfg)
	}
	return cfg, nil
}

// Save writes config atomically to disk.
func Save(path string, cfg Config) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// DBPath returns the SQLite database file path inside DataDir.
func (c Config) DBPath() string {
	return filepath.Join(c.DataDir, "sentry-index.db")
}

// ScanInterval returns scan interval as time.Duration.
func (c Config) ScanInterval() time.Duration {
	return time.Duration(c.ScanIntervalSec) * time.Second
}

// FileSettleDuration returns the minimum quiet period before indexing a file.
func (c Config) FileSettleDuration() time.Duration {
	return time.Duration(c.FileSettleSec) * time.Second
}

func generateDeviceID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "f50-default-id"
	}
	return "f50-" + hex.EncodeToString(b)
}
