package chat

import (
	"strings"

	"github.com/egoist/mygo/ui"
)

// Palette matches arrow-assist's Krono-inspired monochrome design system.
type Palette struct {
	Bg      ui.Color
	Card    ui.Color
	Surface ui.Color
	Hover   ui.Color
	Fg      ui.Color
	Soft    ui.Color
	Muted   ui.Color
	Border  ui.Color
	Green   ui.Color
	Blue    ui.Color
	Amber   ui.Color
	Red     ui.Color
}

var baseDarkPalette = Palette{
	Bg:      ui.Hex("#000000"),
	Card:    ui.Hex("#09090b"),
	Surface: ui.Hex("#111113"),
	Hover:   ui.Hex("#18181b"),
	Fg:      ui.Hex("#ffffff"),
	Soft:    ui.Hex("#d4d4d8"),
	Muted:   ui.Hex("#a1a1aa"),
	Border:  ui.Hex("#27272a"),
	Green:   ui.Hex("#22c55e"),
	Blue:    ui.Hex("#3b82f6"),
	Amber:   ui.Hex("#eab308"),
	Red:     ui.Hex("#ef4444"),
}

// PaletteFor returns either the opaque monochrome palette or a translucent glass
// variant where surfaces let the game show through while text stays crisp.
func PaletteFor(transparent bool, glassAlpha float32) Palette {
	p := baseDarkPalette
	if !transparent {
		return p
	}
	if glassAlpha < 0.20 {
		glassAlpha = 0.20
	} else if glassAlpha > 0.95 {
		glassAlpha = 0.95
	}
	cardAlpha := glassAlpha + 0.10
	if cardAlpha > 0.95 {
		cardAlpha = 0.95
	}
	surfAlpha := glassAlpha + 0.18
	if surfAlpha > 0.95 {
		surfAlpha = 0.95
	}
	p.Bg = p.Bg.Alpha(glassAlpha)
	p.Card = p.Card.Alpha(cardAlpha)
	p.Surface = p.Surface.Alpha(surfAlpha)
	p.Hover = p.Hover.Alpha(surfAlpha)
	p.Border = p.Border.Alpha(0.85)
	return p
}

// TruncateLabel trims s to maxRunes (appending "..." when truncated) so narrow overlay
// headers and selector pills never overflow.
func TruncateLabel(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if maxRunes <= 3 {
		return s
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return strings.TrimSpace(string(runes[:maxRunes-3])) + "..."
}

// IsSlashCommand reports whether text starts with a slash command ("/...") after trimming whitespace.
func IsSlashCommand(text string) bool {
	return strings.HasPrefix(strings.TrimSpace(text), "/")
}
