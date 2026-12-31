package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/yudopr11/pi-gamer-sidekick/internal/discovery"
)

const (
	MinGlassAlpha     = float32(0.20)
	MaxGlassAlpha     = float32(0.95)
	DefaultGlassAlpha = float32(0.45)
	MinWidth          = 420
	MinHeight         = 420
	DefaultWidth      = 440
	DefaultHeight     = 640
)

// Config holds persisted overlay settings and Pi resource selections.
type Config struct {
	AlwaysOnTop bool                `json:"always_on_top"`
	Transparent bool                `json:"transparent"`
	GlassAlpha  float32             `json:"glass_alpha"`
	Width       int                 `json:"width"`
	Height      int                 `json:"height"`
	Selection   discovery.Selection `json:"selection"`
}

// Default returns a Config initialized with sane overlay defaults.
func Default() Config {
	return Config{
		AlwaysOnTop: true,
		Transparent: false,
		GlassAlpha:  DefaultGlassAlpha,
		Width:       DefaultWidth,
		Height:      DefaultHeight,
		Selection: discovery.Selection{
			Tools:      map[string]bool{},
			Extensions: map[string]bool{},
			Skills:     map[string]bool{},
			MCPServers: map[string]bool{},
		},
	}
}

func normalize(cfg Config) Config {
	if cfg.GlassAlpha < MinGlassAlpha {
		cfg.GlassAlpha = MinGlassAlpha
	} else if cfg.GlassAlpha > MaxGlassAlpha {
		cfg.GlassAlpha = MaxGlassAlpha
	}
	if cfg.Width < MinWidth {
		cfg.Width = MinWidth
	}
	if cfg.Height < MinHeight {
		cfg.Height = MinHeight
	}
	if cfg.Selection.Tools == nil {
		cfg.Selection.Tools = map[string]bool{}
	}
	if cfg.Selection.Extensions == nil {
		cfg.Selection.Extensions = map[string]bool{}
	}
	if cfg.Selection.Skills == nil {
		cfg.Selection.Skills = map[string]bool{}
	}
	if cfg.Selection.MCPServers == nil {
		cfg.Selection.MCPServers = map[string]bool{}
	}
	return cfg
}

// Load reads Config from path. If the file does not exist, Default() and existed=false are returned.
func Load(path string) (Config, bool, error) {
	cleanPath := filepath.Clean(path)
	root, err := os.OpenRoot(filepath.Dir(cleanPath))
	if err != nil {
		if os.IsNotExist(err) {
			return Default(), false, nil
		}
		return Default(), false, err
	}
	defer func() {
		if closeErr := root.Close(); closeErr != nil {
			_ = closeErr
		}
	}()

	raw, err := root.ReadFile(filepath.Base(cleanPath))
	if err != nil {
		if os.IsNotExist(err) {
			return Default(), false, nil
		}
		return Default(), false, err
	}
	cfg := Default()
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return Default(), true, err
	}
	cfg = normalize(cfg)
	return cfg, true, nil
}

// Save writes Config atomically to path.
func Save(path string, cfg Config) error {
	cfg = normalize(cfg)
	cleanPath := filepath.Clean(path)
	dir := filepath.Dir(cleanPath)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')

	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := root.Close(); closeErr != nil {
			_ = closeErr
		}
	}()

	base := filepath.Base(cleanPath)
	tmpName := base + ".tmp"
	if err := root.WriteFile(tmpName, raw, 0o644); err != nil {
		return err
	}
	if err := os.Rename(filepath.Join(dir, tmpName), cleanPath); err != nil {
		return fmt.Errorf("rename config: %w", err)
	}
	return nil
}
