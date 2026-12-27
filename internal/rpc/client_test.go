package rpc

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestClientPromptEventsAndCorrelation(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	defer inR.Close()
	defer outW.Close()

	var mu sync.Mutex
	var events []Event
	settled := make(chan struct{}, 1)

	client := NewStreamClient(inW, outR, func(ev Event) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
		if ev.Type == "agent_settled" {
			settled <- struct{}{}
		}
	})
	defer client.Close()

	// Fake Pi RPC server goroutine.
	serverErr := make(chan error, 1)
	go func() {
		rd := bufio.NewReader(inR)
		line, err := rd.ReadString('\n')
		if err != nil {
			serverErr <- err
			return
		}
		var cmd map[string]any
		if err := json.Unmarshal([]byte(line), &cmd); err != nil {
			serverErr <- err
			return
		}
		id, _ := cmd["id"].(string)

		// Emit an event BEFORE the response to verify correlation isn't order-bound,
		// and include U+2028 inside JSON text to verify strict LF framing.
		_, _ = io.WriteString(outW, `{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"hello`+"\u2028"+`world"}}`+"\r\n")
		_, _ = io.WriteString(outW, `{"id":"`+id+`","type":"response","command":"prompt","success":true,"data":{"disposition":"started"}}`+"\n")
		_, _ = io.WriteString(outW, `{"type":"tool_execution_start","toolCallId":"tc-1","toolName":"game_frame"}`+"\n")
		_, _ = io.WriteString(outW, `{"type":"tool_execution_end","toolCallId":"tc-1","toolName":"game_frame","isError":false}`+"\n")
		_, _ = io.WriteString(outW, `{"type":"agent_settled"}`+"\n")
		serverErr <- nil
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	disp, err := client.Prompt(ctx, "what is on screen?", "")
	if err != nil {
		t.Fatalf("Prompt failed: %v", err)
	}
	if disp != "started" {
		t.Fatalf("got disposition %q, want started", disp)
	}

	select {
	case <-settled:
	case <-ctx.Done():
		t.Fatal("timed out waiting for agent_settled")
	}
	if err := <-serverErr; err != nil {
		t.Fatalf("fake server error: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(events) != 4 {
		t.Fatalf("got %d events, want 4: %+v", len(events), events)
	}
	if events[0].TextDelta != "hello\u2028world" {
		t.Fatalf("unexpected delta: %q", events[0].TextDelta)
	}
	if events[1].Type != "tool_execution_start" || events[1].ToolName != "game_frame" {
		t.Fatalf("unexpected tool start: %+v", events[1])
	}
	if events[2].Type != "tool_execution_end" || events[2].IsError {
		t.Fatalf("unexpected tool end: %+v", events[2])
	}
	if events[3].Type != "agent_settled" {
		t.Fatalf("unexpected final event: %+v", events[3])
	}
}

func TestClientExtensionUIRequestAndResponse(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	defer inR.Close()
	defer outW.Close()

	gotUI := make(chan Event, 1)
	client := NewStreamClient(inW, outR, func(ev Event) {
		if ev.Type == "extension_ui_request" {
			gotUI <- ev
		}
	})
	defer client.Close()

	_, _ = io.WriteString(outW, `{"type":"extension_ui_request","id":"ui-9","method":"select","title":"Pick game window","options":["Elden Ring","Balatro"]}`+"\n")

	select {
	case ev := <-gotUI:
		if ev.UI == nil || ev.UI.ID != "ui-9" || ev.UI.Method != "select" || len(ev.UI.Options) != 2 {
			t.Fatalf("unexpected UI request: %+v", ev.UI)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for extension_ui_request")
	}

	readCh := make(chan string, 1)
	go func() {
		rd := bufio.NewReader(inR)
		line, _ := rd.ReadString('\n')
		readCh <- line
	}()

	if err := client.RespondUIValue("ui-9", "Balatro"); err != nil {
		t.Fatalf("RespondUIValue failed: %v", err)
	}

	line := <-readCh
	if !strings.Contains(line, `"type":"extension_ui_response"`) || !strings.Contains(line, `"id":"ui-9"`) || !strings.Contains(line, `"value":"Balatro"`) {
		t.Fatalf("unexpected UI response JSON: %s", line)
	}
}

func TestClientModelThinkingAndSessionCommands(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	defer inR.Close()
	defer outW.Close()

	client := NewStreamClient(inW, outR, nil)
	defer client.Close()

	go func() {
		rd := bufio.NewReader(inR)
		for {
			line, err := rd.ReadString('\n')
			if err != nil {
				return
			}
			var cmd map[string]any
			if err := json.Unmarshal([]byte(line), &cmd); err != nil {
				return
			}
			id, _ := cmd["id"].(string)
			typ, _ := cmd["type"].(string)
			switch typ {
			case "get_state":
				_, _ = io.WriteString(outW, `{"id":"`+id+`","type":"response","command":"get_state","success":true,"data":{"model":{"provider":"antigravity","id":"gemini-4-neon","name":"Gemini 4 Neon"},"thinkingLevel":"medium","sessionFile":"C:\\sessions\\s1.jsonl"}}`+"\n")
			case "get_available_models":
				_, _ = io.WriteString(outW, `{"id":"`+id+`","type":"response","command":"get_available_models","success":true,"data":{"models":[{"provider":"antigravity","id":"gemini-4-neon","name":"Gemini 4 Neon"},{"provider":"anthropic","id":"claude-sonnet-4","name":"Claude Sonnet 4"}]}}`+"\n")
			case "set_model":
				_, _ = io.WriteString(outW, `{"id":"`+id+`","type":"response","command":"set_model","success":true,"data":{"provider":"anthropic","id":"claude-sonnet-4","name":"Claude Sonnet 4"}}`+"\n")
			case "get_available_thinking_levels":
				_, _ = io.WriteString(outW, `{"id":"`+id+`","type":"response","command":"get_available_thinking_levels","success":true,"data":{"levels":["off","low","medium","high"]}}`+"\n")
			case "set_thinking_level":
				_, _ = io.WriteString(outW, `{"id":"`+id+`","type":"response","command":"set_thinking_level","success":true}`+"\n")
			case "switch_session":
				_, _ = io.WriteString(outW, `{"id":"`+id+`","type":"response","command":"switch_session","success":true,"data":{"cancelled":false}}`+"\n")
			case "set_session_name":
				_, _ = io.WriteString(outW, `{"id":"`+id+`","type":"response","command":"set_session_name","success":true}`+"\n")
			case "get_messages":
				_, _ = io.WriteString(outW, `{"id":"`+id+`","type":"response","command":"get_messages","success":true,"data":{"messages":[{"role":"user","content":"how do I beat Malenia?"},{"role":"assistant","content":[{"type":"text","text":"Dodge into Waterfowl Dance."}]}]}}`+"\n")
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	st, err := client.GetState(ctx)
	if err != nil || st.Model.ID != "gemini-4-neon" || st.ThinkingLevel != "medium" {
		t.Fatalf("GetState unexpected: st=%+v err=%v", st, err)
	}

	models, err := client.GetAvailableModels(ctx)
	if err != nil || len(models) != 2 || models[1].Provider != "anthropic" {
		t.Fatalf("GetAvailableModels unexpected: models=%+v err=%v", models, err)
	}

	m, err := client.SetModel(ctx, "anthropic", "claude-sonnet-4")
	if err != nil || m.ID != "claude-sonnet-4" {
		t.Fatalf("SetModel unexpected: m=%+v err=%v", m, err)
	}

	levels, err := client.GetAvailableThinkingLevels(ctx)
	if err != nil || len(levels) != 4 || levels[3] != "high" {
		t.Fatalf("GetAvailableThinkingLevels unexpected: levels=%+v err=%v", levels, err)
	}

	if err := client.SetThinkingLevel(ctx, "high"); err != nil {
		t.Fatalf("SetThinkingLevel failed: %v", err)
	}

	cancelled, err := client.SwitchSession(ctx, `C:\sessions\s2.jsonl`)
	if err != nil || cancelled {
		t.Fatalf("SwitchSession unexpected: cancelled=%v err=%v", cancelled, err)
	}

	if err := client.SetSessionName(ctx, "Malenia Boss Fight"); err != nil {
		t.Fatalf("SetSessionName failed: %v", err)
	}

	msgs, err := client.GetMessages(ctx)
	if err != nil || len(msgs) != 2 || msgs[0].Role != "user" || msgs[0].Text != "how do I beat Malenia?" || msgs[1].Text != "Dodge into Waterfowl Dance." {
		t.Fatalf("GetMessages unexpected: msgs=%+v err=%v", msgs, err)
	}
}
