package main

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/kayushkin/llm-bridge/msg"
)

// What Claude Code itself puts into a conversation is not a message anyone
// sent, on the live stream or in a transcript.
func TestMessagesClaudeCodeWroteItselfAreMarked(t *testing.T) {
	userMessage := func(events []msg.Event) msg.Event {
		t.Helper()
		if len(events) != 1 || events[0].Type != msg.EventUserMessage {
			t.Fatalf("got %+v; want one user_message", events)
		}
		return events[0]
	}
	live := func(synthetic string) msg.Event {
		return userMessage(translateEvent(json.RawMessage(`{"type":"user","message":{"role":"user","content":[{"type":"text","text":"[Image: original 2880x960, displayed at 2576x859.]"}]},"parent_tool_use_id":"toolu_helper","session_id":"s1"`+synthetic+`}`), "s1", &UsageAggregator{}, nil))
	}
	if !live(`,"isSynthetic":true`).WrittenByHarness {
		t.Error("a synthetic frame on the live stream is not marked as the harness's own")
	}
	if live("").WrittenByHarness {
		t.Error("a message the parent sent a subagent is marked as the harness's own")
	}

	for name, want := range map[string]bool{`"isMeta":true`: true, `"isCompactSummary":true`: true, `"isMeta":false`: false} {
		var stored ccStoredEvent
		if err := json.Unmarshal([]byte(`{"type":"user","sessionId":"s1","message":{"role":"user","content":"some words"},`+name+`}`), &stored); err != nil {
			t.Fatal(err)
		}
		if got := userMessage(translateUserEvent(stored, "s1", time.Time{})).WrittenByHarness; got != want {
			t.Errorf("imported line with %s: written by the harness = %v; want %v", name, got, want)
		}
		if got := userMessage(translateRolloutEntry(stored)).WrittenByHarness; got != want {
			t.Errorf("tailed line with %s: written by the harness = %v; want %v", name, got, want)
		}
	}
}
