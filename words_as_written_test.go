package main

import (
	"encoding/json"
	"testing"

	"github.com/kayushkin/llm-bridge/msg"
)

// Frames as Claude Code 2.1.358 writes them with --include-partial-messages,
// ids and text made up.
const (
	streamMessageStartFrame = `{"type":"stream_event","event":{"type":"message_start","message":{"id":"msg_1","role":"assistant","content":[]}},"session_id":"s1","parent_tool_use_id":null,"uuid":"u1","api_message_id":"msg_1"}`
	streamBlockStartFrame   = `{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}},"session_id":"s1","parent_tool_use_id":null,"uuid":"u2","api_message_id":"msg_1"}`
	streamTextFrame         = `{"type":"stream_event","event":{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Hello "}},"session_id":"s1","parent_tool_use_id":null,"uuid":"u3","api_message_id":"msg_1"}`
	streamToolInputFrame    = `{"type":"stream_event","event":{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"comm"}},"session_id":"s1","parent_tool_use_id":null,"uuid":"u4","api_message_id":"msg_1"}`
	streamThinkingFrame     = `{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":""}},"session_id":"s1","parent_tool_use_id":null,"uuid":"u5","api_message_id":"msg_1"}`
	streamBlockStopFrame    = `{"type":"stream_event","event":{"type":"content_block_stop","index":0},"session_id":"s1","parent_tool_use_id":null,"uuid":"u6","api_message_id":"msg_1"}`
	streamSubagentTextFrame = `{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Found it"}},"session_id":"s1","parent_tool_use_id":"toolu_1","uuid":"u7","api_message_id":"msg_2"}`
	finishedMessageFrame    = `{"type":"assistant","message":{"id":"msg_1","role":"assistant","content":[{"type":"text","text":"Hello there."}]},"session_id":"s1","parent_tool_use_id":null}`
)

func TestWordsAsWrittenComeOutAsStreamEventsOfTheirMessage(t *testing.T) {
	events := translateEvent(json.RawMessage(streamTextFrame), "fallback", &UsageAggregator{}, nil)
	if len(events) != 1 || events[0].Type != msg.EventStream || events[0].Stream == nil || events[0].Stream.Delta == nil {
		t.Fatalf("events = %+v, want one stream event", events)
	}
	stream := events[0].Stream
	if stream.Delta.Type != msg.DeltaText || stream.Delta.Text != "Hello " || stream.Delta.Index != 1 {
		t.Fatalf("delta = %+v, want the frame's text and index", stream.Delta)
	}
	whole := translateEvent(json.RawMessage(finishedMessageFrame), "fallback", &UsageAggregator{}, nil)
	if len(whole) != 1 || whole[0].Block == nil || whole[0].Block.MessageID != stream.MessageID || whole[0].HarnessMessageID != events[0].HarnessMessageID {
		t.Fatalf("the finished block %+v is not under the streamed words' message %q", whole, stream.MessageID)
	}
}

func TestTheRestOfAStreamedMessageMakesNoEvents(t *testing.T) {
	for _, frame := range []string{streamMessageStartFrame, streamBlockStartFrame, streamToolInputFrame, streamThinkingFrame, streamBlockStopFrame, `{"type":"stream_event"}`} {
		if events := translateEvent(json.RawMessage(frame), "s1", &UsageAggregator{}, nil); len(events) != 0 {
			t.Errorf("%s made %+v, want nothing", frame, events)
		}
	}
}

func TestASubagentsWordsKeepTheirParent(t *testing.T) {
	events := translateEvent(json.RawMessage(streamSubagentTextFrame), "s1", &UsageAggregator{}, nil)
	if len(events) != 1 || events[0].HarnessParentID != "toolu_1" {
		t.Fatalf("events = %+v, want the subagent's words marked with toolu_1", events)
	}
}
