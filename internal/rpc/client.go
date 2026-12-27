package rpc

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
)

// ModelInfo describes an available or active Pi model.
type ModelInfo struct {
	Provider  string `json:"provider"`
	ID        string `json:"id"`
	Name      string `json:"name"`
	Reasoning bool   `json:"reasoning"`
}

// DisplayLabel returns a compact label for UI buttons/lists.
func (m ModelInfo) DisplayLabel() string {
	if strings.TrimSpace(m.Name) != "" {
		return m.Name
	}
	return m.ID
}

// SessionState holds the active model, thinking level, and session path from `get_state`.
type SessionState struct {
	Model         ModelInfo `json:"model"`
	ThinkingLevel string    `json:"thinkingLevel"`
	SessionFile   string    `json:"sessionFile"`
	SessionName   string    `json:"sessionName"`
	IsStreaming   bool      `json:"isStreaming"`
}

// HistoryMessage is a simplified message extracted from `get_messages`.
type HistoryMessage struct {
	Role string
	Text string
}

// ExtensionUIRequest represents an extension UI dialog or notification from Pi.
type ExtensionUIRequest struct {
	ID         string   `json:"id"`
	Method     string   `json:"method"`
	Title      string   `json:"title"`
	Message    string   `json:"message"`
	Options    []string `json:"options"`
	StatusKey  string   `json:"statusKey"`
	StatusText string   `json:"statusText"`
	NotifyType string   `json:"notifyType"`
}

// Event is a normalized session or UI event emitted by Pi RPC stdout.
type Event struct {
	Type       string
	TextDelta  string
	ToolCallID string
	ToolName   string
	IsError    bool
	ErrorText  string
	UI         *ExtensionUIRequest
}

type rpcResponse struct {
	ID      string          `json:"id"`
	Type    string          `json:"type"`
	Command string          `json:"command"`
	Success bool            `json:"success"`
	Data    json.RawMessage `json:"data"`
	Error   string          `json:"error"`
}

type rawRecord struct {
	ID                    string          `json:"id"`
	Type                  string          `json:"type"`
	Command               string          `json:"command"`
	Success               bool            `json:"success"`
	Data                  json.RawMessage `json:"data"`
	Error                 string          `json:"error"`
	ToolCallID            string          `json:"toolCallId"`
	ToolName              string          `json:"toolName"`
	IsError               bool            `json:"isError"`
	AssistantMessageEvent *struct {
		Type  string `json:"type"`
		Delta string `json:"delta"`
	} `json:"assistantMessageEvent"`
	Method     string   `json:"method"`
	Title      string   `json:"title"`
	Message    string   `json:"message"`
	Options    []string `json:"options"`
	StatusKey  string   `json:"statusKey"`
	StatusText string   `json:"statusText"`
	NotifyType string   `json:"notifyType"`
}

// Client manages a bidirectional JSONL connection to `pi --mode rpc`.
type Client struct {
	stdin   io.WriteCloser
	stdout  io.ReadCloser
	cmd     *exec.Cmd
	onEvent func(Event)

	writeMu sync.Mutex
	pendMu  sync.Mutex
	pending map[string]chan rpcResponse
	nextID  atomic.Uint64

	done      chan struct{}
	closeOnce sync.Once
}

// NewStreamClient creates a Client over arbitrary streams (ideal for testing).
func NewStreamClient(stdin io.WriteCloser, stdout io.ReadCloser, onEvent func(Event)) *Client {
	c := &Client{
		stdin:   stdin,
		stdout:  stdout,
		onEvent: onEvent,
		pending: make(map[string]chan rpcResponse),
		done:    make(chan struct{}),
	}
	go c.readLoop()
	return c
}

// StartProcess spawns `pi` (or the given binary) in RPC mode and connects a Client to it.
func StartProcess(command string, args []string, cwd string, onEvent func(Event)) (*Client, error) {
	if strings.TrimSpace(command) == "" {
		command = "pi"
	}
	cmd := exec.Command(command, args...)
	if strings.TrimSpace(cwd) != "" {
		cmd.Dir = cwd
	}
	configureHiddenProcess(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("rpc stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("rpc stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("rpc stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", command, err)
	}

	c := &Client{
		stdin:   stdin,
		stdout:  stdout,
		cmd:     cmd,
		onEvent: onEvent,
		pending: make(map[string]chan rpcResponse),
		done:    make(chan struct{}),
	}
	go c.drainStderr(stderr)
	go c.readLoop()
	return c, nil
}

func (c *Client) drainStderr(r io.Reader) {
	rd := bufio.NewReader(r)
	for {
		line, err := rd.ReadString('\n')
		if trimmed := strings.TrimSpace(line); trimmed != "" && c.onEvent != nil {
			// Surface fatal startup/stderr diagnostics softly without breaking protocol.
			if strings.Contains(strings.ToLower(trimmed), "error") {
				c.onEvent(Event{Type: "stderr", ErrorText: trimmed})
			}
		}
		if err != nil {
			return
		}
	}
}

func (c *Client) readLoop() {
	defer func() {
		c.failPending(errors.New("rpc stream closed"))
		if c.cmd != nil {
			_ = c.cmd.Wait()
		}
		if c.onEvent != nil {
			c.onEvent(Event{Type: "rpc_closed"})
		}
		close(c.done)
	}()

	rd := bufio.NewReaderSize(c.stdout, 64*1024)
	for {
		// Strict LF framing: ReadBytes('\n') never splits on U+2028/U+2029.
		line, err := rd.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := strings.TrimRight(string(line), "\r\n")
			if trimmed != "" {
				c.handleLine([]byte(trimmed))
			}
		}
		if err != nil {
			return
		}
	}
}

func (c *Client) handleLine(data []byte) {
	var rec rawRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return
	}

	if rec.Type == "response" && rec.ID != "" {
		c.pendMu.Lock()
		ch, ok := c.pending[rec.ID]
		if ok {
			delete(c.pending, rec.ID)
		}
		c.pendMu.Unlock()
		if ok {
			ch <- rpcResponse{
				ID:      rec.ID,
				Type:    rec.Type,
				Command: rec.Command,
				Success: rec.Success,
				Data:    rec.Data,
				Error:   rec.Error,
			}
		}
		return
	}

	if c.onEvent == nil {
		return
	}

	switch rec.Type {
	case "message_update":
		if rec.AssistantMessageEvent != nil && rec.AssistantMessageEvent.Type == "text_delta" {
			c.onEvent(Event{
				Type:      "text_delta",
				TextDelta: rec.AssistantMessageEvent.Delta,
			})
		}
	case "tool_execution_start":
		c.onEvent(Event{
			Type:       "tool_execution_start",
			ToolCallID: rec.ToolCallID,
			ToolName:   rec.ToolName,
		})
	case "tool_execution_end":
		c.onEvent(Event{
			Type:       "tool_execution_end",
			ToolCallID: rec.ToolCallID,
			ToolName:   rec.ToolName,
			IsError:    rec.IsError,
		})
	case "agent_start", "agent_end", "agent_settled":
		c.onEvent(Event{Type: rec.Type})
	case "extension_ui_request":
		c.onEvent(Event{
			Type: "extension_ui_request",
			UI: &ExtensionUIRequest{
				ID:         rec.ID,
				Method:     rec.Method,
				Title:      rec.Title,
				Message:    rec.Message,
				Options:    rec.Options,
				StatusKey:  rec.StatusKey,
				StatusText: rec.StatusText,
				NotifyType: rec.NotifyType,
			},
		})
	}
}

func (c *Client) failPending(err error) {
	c.pendMu.Lock()
	defer c.pendMu.Unlock()
	for id, ch := range c.pending {
		ch <- rpcResponse{ID: id, Success: false, Error: err.Error()}
		delete(c.pending, id)
	}
}

func (c *Client) writeJSON(payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err = c.stdin.Write(raw)
	return err
}

func (c *Client) call(ctx context.Context, payload map[string]any) (rpcResponse, error) {
	id := fmt.Sprintf("req-%d", c.nextID.Add(1))
	payload["id"] = id
	ch := make(chan rpcResponse, 1)

	c.pendMu.Lock()
	c.pending[id] = ch
	c.pendMu.Unlock()

	if err := c.writeJSON(payload); err != nil {
		c.pendMu.Lock()
		delete(c.pending, id)
		c.pendMu.Unlock()
		return rpcResponse{}, err
	}

	stop := context.AfterFunc(ctx, func() {
		c.pendMu.Lock()
		waiter, ok := c.pending[id]
		if ok {
			delete(c.pending, id)
		}
		c.pendMu.Unlock()
		if ok {
			close(waiter)
		}
	})
	defer stop()

	resp, ok := <-ch
	if !ok {
		return rpcResponse{}, ctx.Err()
	}
	if !resp.Success {
		if resp.Error == "" {
			return resp, errors.New("rpc command failed")
		}
		return resp, errors.New(resp.Error)
	}
	return resp, nil
}

// Prompt sends a user prompt (or slash command) and returns Pi's disposition ("started", "queued", "handled").
func (c *Client) Prompt(ctx context.Context, message, streamingBehavior string) (string, error) {
	payload := map[string]any{
		"type":    "prompt",
		"message": message,
	}
	if streamingBehavior != "" {
		payload["streamingBehavior"] = streamingBehavior
	}
	resp, err := c.call(ctx, payload)
	if err != nil {
		return "", err
	}
	var data struct {
		Disposition string `json:"disposition"`
	}
	if len(resp.Data) > 0 {
		_ = json.Unmarshal(resp.Data, &data)
	}
	return data.Disposition, nil
}

// Abort aborts the active run.
func (c *Client) Abort(ctx context.Context) error {
	_, err := c.call(ctx, map[string]any{"type": "abort"})
	return err
}

// NewSession starts a fresh session inside the active Pi process.
func (c *Client) NewSession(ctx context.Context) error {
	_, err := c.call(ctx, map[string]any{"type": "new_session"})
	return err
}

// GetState returns the active session state (model, thinking level, session file).
func (c *Client) GetState(ctx context.Context) (SessionState, error) {
	resp, err := c.call(ctx, map[string]any{"type": "get_state"})
	if err != nil {
		return SessionState{}, err
	}
	var st SessionState
	if len(resp.Data) > 0 {
		if err := json.Unmarshal(resp.Data, &st); err != nil {
			return SessionState{}, err
		}
	}
	return st, nil
}

// GetAvailableModels lists models configured in Pi.
func (c *Client) GetAvailableModels(ctx context.Context) ([]ModelInfo, error) {
	resp, err := c.call(ctx, map[string]any{"type": "get_available_models"})
	if err != nil {
		return nil, err
	}
	var data struct {
		Models []ModelInfo `json:"models"`
	}
	if len(resp.Data) > 0 {
		if err := json.Unmarshal(resp.Data, &data); err != nil {
			return nil, err
		}
	}
	return data.Models, nil
}

// SetModel switches the active model in the running Pi session.
func (c *Client) SetModel(ctx context.Context, provider, modelID string) (ModelInfo, error) {
	resp, err := c.call(ctx, map[string]any{
		"type":     "set_model",
		"provider": provider,
		"modelId":  modelID,
	})
	if err != nil {
		return ModelInfo{}, err
	}
	var m ModelInfo
	if len(resp.Data) > 0 {
		if err := json.Unmarshal(resp.Data, &m); err != nil {
			return ModelInfo{}, err
		}
	}
	return m, nil
}

// GetAvailableThinkingLevels returns thinking levels supported by the current model.
func (c *Client) GetAvailableThinkingLevels(ctx context.Context) ([]string, error) {
	resp, err := c.call(ctx, map[string]any{"type": "get_available_thinking_levels"})
	if err != nil {
		return nil, err
	}
	var data struct {
		Levels []string `json:"levels"`
	}
	if len(resp.Data) > 0 {
		if err := json.Unmarshal(resp.Data, &data); err != nil {
			return nil, err
		}
	}
	return data.Levels, nil
}

// SetThinkingLevel updates the reasoning/thinking level for the active session.
func (c *Client) SetThinkingLevel(ctx context.Context, level string) error {
	_, err := c.call(ctx, map[string]any{
		"type":  "set_thinking_level",
		"level": level,
	})
	return err
}

// SetSessionName sets the display name of the active Pi session.
func (c *Client) SetSessionName(ctx context.Context, name string) error {
	_, err := c.call(ctx, map[string]any{
		"type": "set_session_name",
		"name": strings.TrimSpace(name),
	})
	return err
}

// SwitchSession loads a previous Pi session JSONL file into the active RPC process.
func (c *Client) SwitchSession(ctx context.Context, sessionPath string) (bool, error) {
	resp, err := c.call(ctx, map[string]any{
		"type":        "switch_session",
		"sessionPath": sessionPath,
	})
	if err != nil {
		return false, err
	}
	var data struct {
		Cancelled bool `json:"cancelled"`
	}
	if len(resp.Data) > 0 {
		_ = json.Unmarshal(resp.Data, &data)
	}
	return data.Cancelled, nil
}

// GetMessages fetches conversation messages from the active session.
func (c *Client) GetMessages(ctx context.Context) ([]HistoryMessage, error) {
	resp, err := c.call(ctx, map[string]any{"type": "get_messages"})
	if err != nil {
		return nil, err
	}
	var data struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if len(resp.Data) > 0 {
		if err := json.Unmarshal(resp.Data, &data); err != nil {
			return nil, err
		}
	}
	out := make([]HistoryMessage, 0, len(data.Messages))
	for _, m := range data.Messages {
		if m.Role != "user" && m.Role != "assistant" {
			continue
		}
		text := extractMessageText(m.Content)
		if text == "" {
			continue
		}
		out = append(out, HistoryMessage{Role: m.Role, Text: text})
	}
	return out, nil
}

func extractMessageText(raw json.RawMessage) string {
	var plain string
	if err := json.Unmarshal(raw, &plain); err == nil {
		return strings.TrimSpace(plain)
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &blocks); err == nil {
		var parts []string
		for _, b := range blocks {
			if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
				parts = append(parts, strings.TrimSpace(b.Text))
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

// RespondUIValue answers a select/input extension_ui_request.
func (c *Client) RespondUIValue(id, value string) error {
	return c.writeJSON(map[string]any{
		"type":  "extension_ui_response",
		"id":    id,
		"value": value,
	})
}

// RespondUIConfirm answers a confirm extension_ui_request.
func (c *Client) RespondUIConfirm(id string, confirmed bool) error {
	return c.writeJSON(map[string]any{
		"type":      "extension_ui_response",
		"id":        id,
		"confirmed": confirmed,
	})
}

// RespondUICancel cancels an extension_ui_request.
func (c *Client) RespondUICancel(id string) error {
	return c.writeJSON(map[string]any{
		"type":      "extension_ui_response",
		"id":        id,
		"cancelled": true,
	})
}

// Close closes stdin to request orderly Pi shutdown.
func (c *Client) Close() error {
	var err error
	c.closeOnce.Do(func() {
		if c.stdin != nil {
			err = c.stdin.Close()
		}
	})
	return err
}
