package chat

import (
	"testing"

	"github.com/yudopr11/pi-gamer-sidekick/internal/rpc"
)

func TestStoreStreamingAndToolLifecycle(t *testing.T) {
	s := NewStore()
	s.AddUserMessage("Where is the boss weak spot?")
	s.ApplyEvent(rpc.Event{Type: "agent_start"})
	s.ApplyEvent(rpc.Event{Type: "tool_execution_start", ToolCallID: "t1", ToolName: "game_frame"})
	s.ApplyEvent(rpc.Event{Type: "tool_execution_end", ToolCallID: "t1", ToolName: "game_frame", IsError: false})
	s.ApplyEvent(rpc.Event{Type: "text_delta", TextDelta: "Aim for the "})
	s.ApplyEvent(rpc.Event{Type: "text_delta", TextDelta: "glowing eye."})
	s.ApplyEvent(rpc.Event{Type: "agent_settled"})

	snap := s.Snapshot()
	if snap.Streaming {
		t.Fatal("expected Streaming=false after agent_settled")
	}
	if snap.ActiveTool != "" {
		t.Fatalf("expected empty ActiveTool, got %q", snap.ActiveTool)
	}
	if len(snap.Messages) != 3 {
		t.Fatalf("got %d messages, want 3: %+v", len(snap.Messages), snap.Messages)
	}
	if snap.Messages[0].Role != RoleUser || snap.Messages[0].Text != "Where is the boss weak spot?" {
		t.Fatalf("unexpected msg[0]: %+v", snap.Messages[0])
	}
	if snap.Messages[1].Role != RoleTool || snap.Messages[1].Text != "game_frame · ok" {
		t.Fatalf("unexpected msg[1]: %+v", snap.Messages[1])
	}
	if snap.Messages[2].Role != RoleAssistant || snap.Messages[2].Text != "Aim for the glowing eye." {
		t.Fatalf("unexpected msg[2]: %+v", snap.Messages[2])
	}
}

func TestStoreExtensionUIStatusAndPicker(t *testing.T) {
	s := NewStore()
	s.ApplyEvent(rpc.Event{
		Type: "extension_ui_request",
		UI: &rpc.ExtensionUIRequest{
			Method:     "setStatus",
			StatusKey:  "gamer-sidekick",
			StatusText: "\x1b[32m●\x1b[0m Sidekick eldenring.exe",
		},
	})
	s.ApplyEvent(rpc.Event{
		Type: "extension_ui_request",
		UI: &rpc.ExtensionUIRequest{
			ID:      "ui-1",
			Method:  "select",
			Title:   "Pick game window",
			Options: []string{"eldenring.exe — ELDEN RING", "balatro.exe — Balatro"},
		},
	})

	snap := s.Snapshot()
	if snap.SidekickStatus != "● Sidekick eldenring.exe" {
		t.Fatalf("expected ANSI-stripped status, got %q", snap.SidekickStatus)
	}
	if snap.PendingUI == nil || snap.PendingUI.ID != "ui-1" || len(snap.PendingUI.Options) != 2 {
		t.Fatalf("unexpected PendingUI: %+v", snap.PendingUI)
	}

	s.ClearPendingUI()
	if s.Snapshot().PendingUI != nil {
		t.Fatal("expected PendingUI to be cleared")
	}
}

func TestPaletteTransparentKeepsTextOpaque(t *testing.T) {
	opaque := PaletteFor(false, 0.55)
	if opaque.Bg.A != 255 || opaque.Card.A != 255 || opaque.Fg.A != 255 {
		t.Fatalf("expected fully opaque palette, got bg=%d card=%d fg=%d", opaque.Bg.A, opaque.Card.A, opaque.Fg.A)
	}

	glass := PaletteFor(true, 0.55)
	if glass.Bg.A == 255 || glass.Bg.A == 0 {
		t.Fatalf("expected translucent bg in glass mode, got alpha=%d", glass.Bg.A)
	}
	if glass.Fg.A != 255 {
		t.Fatalf("expected crisp opaque text in glass mode, got alpha=%d", glass.Fg.A)
	}
}

func TestStoreModelThinkingAndHistoryHydration(t *testing.T) {
	s := NewStore()
	s.SetModels([]rpc.ModelInfo{
		{Provider: "antigravity", ID: "gemini-4-neon", Name: "Gemini 4 Neon"},
	})
	s.SetThinkingLevels([]string{"off", "low", "medium", "high"})
	s.SetSessionMeta(rpc.ModelInfo{Provider: "antigravity", ID: "gemini-4-neon", Name: "Gemini 4 Neon"}, "high", `C:\s1.jsonl`)
	s.ReplaceMessages([]rpc.HistoryMessage{
		{Role: "user", Text: "first question"},
		{Role: "assistant", Text: "first answer"},
	})

	snap := s.Snapshot()
	if snap.Model.ID != "gemini-4-neon" || snap.ThinkingLevel != "high" || snap.SessionFile != `C:\s1.jsonl` {
		t.Fatalf("unexpected session meta: %+v", snap)
	}
	if len(snap.AvailableModels) != 1 || len(snap.ThinkingLevels) != 4 {
		t.Fatalf("unexpected models/levels: %d/%d", len(snap.AvailableModels), len(snap.ThinkingLevels))
	}
	if len(snap.Messages) != 2 || snap.Messages[0].Role != RoleUser || snap.Messages[1].Role != RoleAssistant {
		t.Fatalf("unexpected hydrated messages: %+v", snap.Messages)
	}
	revBefore := s.Revision()
	msgRevBefore := snap.MessageRev
	s.SetThinkingLevels([]string{"off", "high"})
	if s.Revision() <= revBefore {
		t.Fatal("expected Revision to increase on metadata change")
	}
	if s.Snapshot().MessageRev != msgRevBefore {
		t.Fatal("expected MessageRev to stay unchanged on metadata-only update")
	}
}

func TestTruncateLabel(t *testing.T) {
	if got := TruncateLabel("Gemini 4 Neon", 20); got != "Gemini 4 Neon" {
		t.Fatalf("unexpected short label: %q", got)
	}
	if got := TruncateLabel("Claude Sonnet 4.5 (Extended Thinking)", 16); got != "Claude Sonnet..." {
		t.Fatalf("unexpected truncated label: %q", got)
	}
}

func TestIsSlashCommand(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"/gs play", true},
		{"  /compact", true},
		{"/xx", true},
		{"/", true},
		{"what is 1/2?", false},
		{"hello", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := IsSlashCommand(tc.in); got != tc.want {
			t.Fatalf("IsSlashCommand(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}
