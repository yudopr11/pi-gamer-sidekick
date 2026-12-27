package chat

import (
	"regexp"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/yudopr11/pi-gamer-sidekick/internal/rpc"
)

// Role identifies the sender of a chat feed entry.
type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
	RoleSystem    Role = "system"
)

// Message is one item rendered in the chat feed.
type Message struct {
	Role       Role
	Text       string
	ToolCallID string
	Streaming  bool
}

// Snapshot is an immutable point-in-time copy of chat state for rendering.
type Snapshot struct {
	Messages        []Message
	Streaming       bool
	ActiveTool      string
	Connected       bool
	SidekickStatus  string
	PendingUI       *rpc.ExtensionUIRequest
	Model           rpc.ModelInfo
	ThinkingLevel   string
	SessionFile     string
	AvailableModels []rpc.ModelInfo
	ThinkingLevels  []string
	Revision        uint64
	MessageRev      uint64
}

// Store holds thread-safe chat state updated by the Pi RPC event goroutine and UI thread.
type Store struct {
	mu              sync.RWMutex
	messages        []Message
	streaming       bool
	activeTool      string
	connected       bool
	sidekickStatus  string
	pendingUI       *rpc.ExtensionUIRequest
	model           rpc.ModelInfo
	thinkingLevel   string
	sessionFile     string
	availableModels []rpc.ModelInfo
	thinkingLevels  []string
	revision        atomic.Uint64
	messageRev      uint64
	onChange        func()
}

// Revision returns the monotonic state revision without locking (for zero-alloc UI caching).
func (s *Store) Revision() uint64 {
	return s.revision.Load()
}

// NewStore creates an empty chat Store.
func NewStore() *Store {
	return &Store{}
}

// SetOnChange registers a callback invoked whenever state mutates (e.g. mygo window invalidate).
func (s *Store) SetOnChange(fn func()) {
	s.mu.Lock()
	s.onChange = fn
	s.mu.Unlock()
}

func (s *Store) notify() {
	s.mu.RLock()
	fn := s.onChange
	s.mu.RUnlock()
	if fn != nil {
		fn()
	}
}

// SetConnected updates the Pi RPC connection indicator.
func (s *Store) SetConnected(v bool) {
	s.mu.Lock()
	s.connected = v
	s.revision.Add(1)
	s.mu.Unlock()
	s.notify()
}

// AddUserMessage appends a user message to the chat feed.
func (s *Store) AddUserMessage(text string) {
	s.mu.Lock()
	s.messages = append(s.messages, Message{Role: RoleUser, Text: text})
	s.messageRev++
	s.revision.Add(1)
	s.mu.Unlock()
	s.notify()
}

// AddSystemMessage appends a compact system notice to the chat feed.
func (s *Store) AddSystemMessage(text string) {
	text = strings.TrimSpace(stripANSI(text))
	if text == "" {
		return
	}
	s.mu.Lock()
	s.messages = append(s.messages, Message{Role: RoleSystem, Text: text})
	s.messageRev++
	s.revision.Add(1)
	s.mu.Unlock()
	s.notify()
}

// ClearMessages resets the chat history.
func (s *Store) ClearMessages() {
	s.mu.Lock()
	s.messages = nil
	s.streaming = false
	s.activeTool = ""
	s.pendingUI = nil
	s.messageRev++
	s.revision.Add(1)
	s.mu.Unlock()
	s.notify()
}

// ClearPendingUI dismisses the active extension UI prompt.
func (s *Store) ClearPendingUI() {
	s.mu.Lock()
	s.pendingUI = nil
	s.revision.Add(1)
	s.mu.Unlock()
	s.notify()
}

// SetSessionMeta updates active model, thinking level, and session path.
func (s *Store) SetSessionMeta(model rpc.ModelInfo, thinking, sessionFile string) {
	s.mu.Lock()
	s.model = model
	s.thinkingLevel = thinking
	s.sessionFile = sessionFile
	s.revision.Add(1)
	s.mu.Unlock()
	s.notify()
}

// SetModels replaces the list of available Pi models.
func (s *Store) SetModels(models []rpc.ModelInfo) {
	s.mu.Lock()
	s.availableModels = append([]rpc.ModelInfo(nil), models...)
	s.revision.Add(1)
	s.mu.Unlock()
	s.notify()
}

// SetThinkingLevels replaces the thinking levels supported by the active model.
func (s *Store) SetThinkingLevels(levels []string) {
	s.mu.Lock()
	s.thinkingLevels = append([]string(nil), levels...)
	s.revision.Add(1)
	s.mu.Unlock()
	s.notify()
}

// ReplaceMessages hydrates the chat feed from a loaded/switched Pi session.
func (s *Store) ReplaceMessages(history []rpc.HistoryMessage) {
	s.mu.Lock()
	msgs := make([]Message, 0, len(history))
	for _, h := range history {
		role := RoleAssistant
		if h.Role == "user" {
			role = RoleUser
		}
		msgs = append(msgs, Message{Role: role, Text: h.Text})
	}
	s.messages = msgs
	s.streaming = false
	s.activeTool = ""
	s.pendingUI = nil
	s.messageRev++
	s.revision.Add(1)
	s.mu.Unlock()
	s.notify()
}

// ApplyEvent updates the Store from one normalized Pi RPC event.
func (s *Store) ApplyEvent(ev rpc.Event) {
	s.mu.Lock()
	switch ev.Type {
	case "agent_start":
		s.streaming = true
	case "text_delta":
		if ev.TextDelta != "" {
			if n := len(s.messages); n > 0 && s.messages[n-1].Role == RoleAssistant && s.messages[n-1].Streaming {
				s.messages[n-1].Text += ev.TextDelta
			} else {
				s.messages = append(s.messages, Message{
					Role:      RoleAssistant,
					Text:      ev.TextDelta,
					Streaming: true,
				})
			}
			s.messageRev++
		}
	case "tool_execution_start":
		s.finishStreamingAssistantLocked()
		s.activeTool = ev.ToolName
		s.messages = append(s.messages, Message{
			Role:       RoleTool,
			ToolCallID: ev.ToolCallID,
			Text:       ev.ToolName + " · running…",
		})
		s.messageRev++
	case "tool_execution_end":
		s.activeTool = ""
		status := "ok"
		if ev.IsError {
			status = "err"
		}
		updated := false
		for i := len(s.messages) - 1; i >= 0; i-- {
			if s.messages[i].Role == RoleTool && s.messages[i].ToolCallID == ev.ToolCallID {
				s.messages[i].Text = ev.ToolName + " · " + status
				updated = true
				break
			}
		}
		if !updated {
			s.messages = append(s.messages, Message{
				Role:       RoleTool,
				ToolCallID: ev.ToolCallID,
				Text:       ev.ToolName + " · " + status,
			})
		}
	case "agent_settled":
		s.finishStreamingAssistantLocked()
		s.streaming = false
		s.activeTool = ""
	case "rpc_closed":
		s.finishStreamingAssistantLocked()
		s.connected = false
		s.streaming = false
		s.activeTool = ""
	case "stderr":
		if msg := strings.TrimSpace(stripANSI(ev.ErrorText)); msg != "" {
			s.messages = append(s.messages, Message{Role: RoleSystem, Text: msg})
			s.messageRev++
		}
	case "extension_ui_request":
		if ev.UI != nil {
			switch ev.UI.Method {
			case "setStatus":
				s.sidekickStatus = strings.TrimSpace(stripANSI(ev.UI.StatusText))
			case "notify":
				if msg := strings.TrimSpace(stripANSI(ev.UI.Message)); msg != "" {
					s.messages = append(s.messages, Message{Role: RoleSystem, Text: msg})
					s.messageRev++
				}
			case "select", "confirm":
				cp := *ev.UI
				if len(ev.UI.Options) > 0 {
					cp.Options = append([]string(nil), ev.UI.Options...)
				}
				s.pendingUI = &cp
			}
		}
	}
	s.revision.Add(1)
	s.mu.Unlock()
	s.notify()
}

func (s *Store) finishStreamingAssistantLocked() {
	if n := len(s.messages); n > 0 && s.messages[n-1].Role == RoleAssistant && s.messages[n-1].Streaming {
		s.messages[n-1].Streaming = false
	}
}

// Snapshot returns a copy of the current chat state safe for UI rendering.
func (s *Store) Snapshot() Snapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	msgs := make([]Message, len(s.messages))
	copy(msgs, s.messages)
	var pending *rpc.ExtensionUIRequest
	if s.pendingUI != nil {
		cp := *s.pendingUI
		if len(s.pendingUI.Options) > 0 {
			cp.Options = append([]string(nil), s.pendingUI.Options...)
		}
		pending = &cp
	}
	return Snapshot{
		Messages:        msgs,
		Streaming:       s.streaming,
		ActiveTool:      s.activeTool,
		Connected:       s.connected,
		SidekickStatus:  s.sidekickStatus,
		PendingUI:       pending,
		Model:           s.model,
		ThinkingLevel:   s.thinkingLevel,
		SessionFile:     s.sessionFile,
		AvailableModels: append([]rpc.ModelInfo(nil), s.availableModels...),
		ThinkingLevels:  append([]string(nil), s.thinkingLevels...),
		Revision:        s.revision.Load(),
		MessageRev:      s.messageRev,
	}
}

var ansiRe = regexp.MustCompile(`\x1b\[[0-9;]*[a-zA-Z]`)

func stripANSI(s string) string {
	return ansiRe.ReplaceAllString(s, "")
}
