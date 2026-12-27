package main

import (
	"encoding/json"
	"strings"
	"sync"

	"github.com/kayushkin/llm-bridge/msg"
)

// missedMessages is what a chat said on another harness or machine while this
// conversation was away, for a chat that comes back to the conversation.
//
// Claude Code keeps the system prompt a conversation was first started with
// and ignores any passed when it resumes one (measured on 2.1.358 with
// --append-system-prompt and --system-prompt), so the text goes into the
// conversation: a user message with shouldQuery false, which Claude Code
// saves without calling the model. It answers with a result of no turns and
// no text, and its telemetry reports the message like one a person wrote.
// Both stay here, since neither is part of the chat, and the bridge gets one
// missed_messages_told event instead.
type missedMessages struct {
	mu      sync.Mutex
	text    string
	waiting bool
}

// set keeps text until a process has read it, through respawns.
func (m *missedMessages) set(text string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.text, m.waiting = text, true
}

// untold is the text while no process has read it, and empty otherwise.
func (m *missedMessages) untold() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.waiting {
		return ""
	}
	return m.text
}

// readBy reports whether a stream-json line says that Claude Code has read
// the text, and whether the line says nothing else. The text is the first
// thing written to a process, so the first result that is no error is the
// answer to it. A Claude Code too old for shouldQuery answers with a turn,
// which the chat then shows.
func (m *missedMessages) readBy(raw json.RawMessage) (told, nothingElse bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.waiting {
		return false, false
	}
	var line ccStreamEvent
	if json.Unmarshal(raw, &line) != nil || line.Type != "result" || line.IsError || line.ParentToolUseID != "" {
		return false, false
	}
	m.waiting = false
	return true, line.NumTurns == 0 && line.Result == ""
}

// telemetryCopyPrefixBytes is how much of a prompt is compared. Claude Code
// cuts a long prompt off in its telemetry, and the text opens with the time
// of the handoff it belongs to.
const telemetryCopyPrefixBytes = 1 << 10

// isTelemetryCopy reports whether ev is Claude Code's telemetry reporting the
// text as a prompt.
func (m *missedMessages) isTelemetryCopy(ev msg.Event) bool {
	if ev.Type != msg.EventUserMessage || !isOTelSourced(ev) || ev.Result == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	opening := m.text[:min(len(m.text), telemetryCopyPrefixBytes)]
	return opening != "" && strings.HasPrefix(ev.Result.Text, opening)
}
