package config

import (
	"path/filepath"
	"testing"

	"github.com/yudopr11/pi-gamer-sidekick/internal/discovery"
)

func TestLoadMissingReturnsDefaults(t *testing.T) {
	cfg, existed, err := Load(filepath.Join(t.TempDir(), "sidekick-ui.json"))
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if existed {
		t.Fatal("expected existed=false for missing file")
	}
	if !cfg.AlwaysOnTop {
		t.Fatal("expected AlwaysOnTop=true by default")
	}
	if cfg.Transparent {
		t.Fatal("expected Transparent=false by default")
	}
	if cfg.GlassAlpha < 0.2 || cfg.GlassAlpha > 0.95 {
		t.Fatalf("unexpected default GlassAlpha: %v", cfg.GlassAlpha)
	}
	if cfg.Width < 360 || cfg.Height < 420 {
		t.Fatalf("unexpected default dimensions: %dx%d", cfg.Width, cfg.Height)
	}
}

func TestSaveAndLoadRoundTripAndClamp(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sidekick-ui.json")
	in := Config{
		AlwaysOnTop: false,
		Transparent: true,
		GlassAlpha:  0.05, // should clamp to MinGlassAlpha
		Width:       100,  // should clamp to MinWidth
		Height:      200,  // should clamp to MinHeight
		Selection: discovery.Selection{
			Tools:      map[string]bool{"read": true},
			Skills:     map[string]bool{"gaming-companion": true},
			MCPServers: map[string]bool{"wiki": true},
		},
	}
	if err := Save(path, in); err != nil {
		t.Fatalf("Save failed: %v", err)
	}

	got, existed, err := Load(path)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if !existed {
		t.Fatal("expected existed=true after Save")
	}
	if got.AlwaysOnTop != false || got.Transparent != true {
		t.Fatalf("unexpected toggles: %+v", got)
	}
	if got.GlassAlpha != MinGlassAlpha {
		t.Fatalf("got GlassAlpha=%v, want %v", got.GlassAlpha, MinGlassAlpha)
	}
	if got.Width != MinWidth || got.Height != MinHeight {
		t.Fatalf("got size %dx%d, want %dx%d", got.Width, got.Height, MinWidth, MinHeight)
	}
	if !got.Selection.Tools["read"] || !got.Selection.Skills["gaming-companion"] || !got.Selection.MCPServers["wiki"] {
		t.Fatalf("selection did not round-trip: %+v", got.Selection)
	}
}
