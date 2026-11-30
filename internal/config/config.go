package config

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"gopkg.in/yaml.v3"
)

type Config struct {
	DeviceID            string `yaml:"device_id"`
	GroupID             string `yaml:"group_id"`
	NATSURL             string `yaml:"nats_url"`
	ChunkSize           int    `yaml:"chunk_size"`
	TokenTTL            int    `yaml:"token_ttl"`
	PollIntervalMS      int    `yaml:"poll_interval_ms"`
	CacheDir            string `yaml:"cache_dir"`
	DownloadDir         string `yaml:"download_dir"`
	MountDir            string `yaml:"mount_dir"`
	LogLevel            string `yaml:"log_level"`
	ClipboardFileFormat string `yaml:"clipboard_file_format"`
	// AutoApply controls whether remote clipboard content is written to the local
	// clipboard the moment it arrives. When false (default) only metadata is
	// kept and the content is applied on demand via the paste trigger (Windows
	// Ctrl+Alt+V hotkey or `agent paste`), so syncing never overwrites what the
	// user is working with.
	AutoApply bool `yaml:"auto_apply"`
	// ControlAddr is the loopback address the running agent listens on for
	// paste/status commands.
	ControlAddr string `yaml:"control_addr"`
}

func Load(path string) (Config, error) {
	payload, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read config: %w", err)
	}
	var cfg Config
	if err := yaml.Unmarshal(payload, &cfg); err != nil {
		return Config{}, fmt.Errorf("parse config yaml: %w", err)
	}
	applyDefaults(&cfg)
	if err := validate(cfg); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func applyDefaults(cfg *Config) {
	if cfg.NATSURL == "" {
		cfg.NATSURL = "nats://localhost:4222"
	}
	if cfg.GroupID == "" {
		cfg.GroupID = "default"
	}
	if cfg.ChunkSize <= 0 {
		cfg.ChunkSize = 8 * 1024 * 1024
	}
	if cfg.TokenTTL <= 0 {
		cfg.TokenTTL = 60
	}
	if cfg.PollIntervalMS <= 0 {
		cfg.PollIntervalMS = 500
	}
	if cfg.CacheDir == "" {
		cfg.CacheDir = filepath.Join(os.TempDir(), "clipboard-sync", "cache")
	}
	if cfg.DownloadDir == "" {
		cfg.DownloadDir = filepath.Join(os.TempDir(), "clipboard-sync", "downloads")
	}
	if cfg.MountDir == "" {
		cfg.MountDir = filepath.Join(os.TempDir(), "clipboard-sync", "mount")
	}
	if cfg.LogLevel == "" {
		cfg.LogLevel = "error"
	}
	if cfg.ClipboardFileFormat == "" {
		cfg.ClipboardFileFormat = "uri-list"
	}
	if cfg.ControlAddr == "" {
		cfg.ControlAddr = "127.0.0.1:17890"
	}
}

func validate(cfg Config) error {
	if cfg.GroupID == "" {
		return fmt.Errorf("group_id must not be empty")
	}
	if cfg.ChunkSize < 64*1024 {
		return fmt.Errorf("chunk_size must be >= 65536")
	}
	if cfg.TokenTTL <= 0 {
		return fmt.Errorf("token_ttl must be > 0")
	}
	if cfg.PollIntervalMS < 100 {
		return fmt.Errorf("poll_interval_ms must be >= 100")
	}
	switch cfg.ClipboardFileFormat {
	case "uri-list", "gnome":
	default:
		return fmt.Errorf("clipboard_file_format must be one of: uri-list, gnome")
	}
	return nil
}

func (c Config) TokenTTLDuration() time.Duration {
	return time.Duration(c.TokenTTL) * time.Second
}

func (c Config) PollInterval() time.Duration {
	return time.Duration(c.PollIntervalMS) * time.Millisecond
}
