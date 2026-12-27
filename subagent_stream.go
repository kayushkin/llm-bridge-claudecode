package main

import (
	"encoding/json"
	"slices"
	"sync"

	"github.com/kayushkin/llm-bridge/msg"
)

// forwardSubagentTextEnvironment makes Claude Code write a subagent's text and
// thinking on the parent's stream-json, each frame naming the subagent by
// parent_tool_use_id. Without it a subagent's frames are its tool calls and
// their results only, and its session reads as a list of commands with no word
// of what the subagent made of them (0 of 41 foreground subagents sampled on
// 2026-12-14 held any text).
//
// It is the environment variable and not the --forward-subagent-text flag that
// does the same thing, because an older claude on a runner machine ignores a
// variable it does not know and refuses to start on a flag it does not know.
// Measured on claude 2.1.358, 2026-12-26.
const forwardSubagentTextEnvironment = "CLAUDE_CODE_FORWARD_SUBAGENT_TEXT=1"

// subagentStream supplies the two things Claude Code reports about a subagent
// somewhere other than on the subagent's own frames: what it was asked, and
// what its model calls cost.
//
// Prompt. Claude Code writes the prompt of a foreground subagent as the first
// of its frames. For a background one, and for a finished one the parent sends
// another message, it writes no such frame, and the session opened on a tool
// call. task_started carries the prompt in all three cases, so the prompt is
// taken from there, and Claude Code's own copy is dropped when one comes. A
// message sent to a subagent still at work reaches it at its next tool round,
// and nothing on the stream says so; the result of the parent's SendMessage
// call says it was queued, and it is recorded then. When the subagent finishes
// first it is started again, under the call id it already had, with the
// message as its prompt, which is then the one already recorded.
//
// Cost. The telemetry that prices a model call says it was made for some
// subagent of a kind ("agent:builtin:Explore") and not for which. It does name
// the request, and so does every assistant frame, so the request id joins a
// price to the subagent that spent it.
//
// One per harness process; the zero value is ready to use. The reader goroutine
// and the telemetry receiver both call it.
type subagentStream struct {
	mu        sync.Mutex
	byTaskID  map[string]*subagentPrompt
	byToolUse map[string]*subagentPrompt
	// messageOfCall is the text of each SendMessage call with no result yet.
	messageOfCall map[string]string
	// callOfRequest is the tool use id that spawned the subagent a model
	// request was made for. An entry is removed when its price arrives.
	callOfRequest map[string]string
}

// subagentPrompt is one subagent's latest prompt, normalized, until Claude
// Code's own copy of it arrives. A subagent sent another message is announced
// under that call's id, and its frames go on naming the call that spawned it,
// so both ids lead here.
type subagentPrompt struct {
	awaitingOwnCopy string
	// toolUseID is the call the subagent was last started under.
	toolUseID string
	// queued holds the messages recorded when they were queued for it.
	queued []string
}

// complete returns the events one stream-json line translated to, with the
// prompt a task_started carries, or the message a SendMessage queued, added
// after it, and without a prompt already recorded from there. It also
// remembers which subagent the line's model request belongs to.
func (s *subagentStream) complete(raw json.RawMessage, translated []msg.Event) []msg.Event {
	out := translated[:0:0]
	for _, event := range translated {
		if s.isPromptAlreadyRecorded(event) {
			continue
		}
		out = append(out, event)
		if prompt, ok := s.promptOfTaskStarted(raw, event); ok {
			out = append(out, prompt)
		}
	}
	if message, ok := s.messageQueuedForSubagent(raw); ok {
		out = append(out, message)
	}
	s.rememberRequest(raw)
	return out
}

func (s *subagentStream) promptOfTaskStarted(raw json.RawMessage, event msg.Event) (msg.Event, bool) {
	started := event.System
	if event.Type != msg.EventSystem || started == nil || started.Subtype != "task_started" ||
		started.TaskID == "" || started.ToolUseID == "" || !msg.TaskTypeIsAgent(started.TaskType) {
		return msg.Event{}, false
	}
	var line struct {
		Prompt string `json:"prompt"`
	}
	if json.Unmarshal(raw, &line) != nil || line.Prompt == "" {
		return msg.Event{}, false
	}
	s.mu.Lock()
	if s.byTaskID == nil {
		s.byTaskID = make(map[string]*subagentPrompt)
		s.byToolUse = make(map[string]*subagentPrompt)
	}
	subagent := s.byTaskID[started.TaskID]
	if subagent == nil {
		subagent = &subagentPrompt{}
		s.byTaskID[started.TaskID] = subagent
	}
	s.byToolUse[started.ToolUseID] = subagent
	recordedWhenQueued := started.ToolUseID == subagent.toolUseID && slices.Contains(subagent.queued, line.Prompt)
	subagent.toolUseID, subagent.queued = started.ToolUseID, nil
	if !recordedWhenQueued {
		subagent.awaitingOwnCopy = normalizeAssistantText(line.Prompt)
	}
	s.mu.Unlock()
	if recordedWhenQueued {
		return msg.Event{}, false
	}

	return makeEvent(event.HarnessSessionID, msg.EventUserMessage, raw, func(e *msg.Event) {
		e.HarnessParentID = started.ToolUseID
		e.Result = &msg.ResultEvent{Text: line.Prompt}
	}), true
}

// messageQueuedForSubagent returns the message a SendMessage call sent to a
// subagent that is still at work, once the call's result says it was queued.
// A message to a finished subagent is not queued: it starts the subagent
// again, and task_started carries it.
func (s *subagentStream) messageQueuedForSubagent(raw json.RawMessage) (msg.Event, bool) {
	var line struct {
		SessionID string `json:"session_id"`
		Message   struct {
			// Content is a plain string on some user lines.
			Content json.RawMessage `json:"content"`
		} `json:"message"`
		ToolUseResult json.RawMessage `json:"tool_use_result"`
	}
	var blocks []struct {
		Type  string `json:"type"`
		ID    string `json:"id"`
		Name  string `json:"name"`
		Input struct {
			// Message is an object when it is one of the harness's own
			// protocol messages, which are not text for the subagent.
			Message any `json:"message"`
		} `json:"input"`
		ToolUseID string `json:"tool_use_id"`
	}
	if json.Unmarshal(raw, &line) != nil || json.Unmarshal(line.Message.Content, &blocks) != nil {
		return msg.Event{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, block := range blocks {
		if block.Type == "tool_use" && block.Name == "SendMessage" {
			if text, isText := block.Input.Message.(string); isText && text != "" {
				if s.messageOfCall == nil {
					s.messageOfCall = make(map[string]string)
				}
				s.messageOfCall[block.ID] = text
			}
		}
		if block.Type != "tool_result" {
			continue
		}
		text, sent := s.messageOfCall[block.ToolUseID]
		if !sent {
			continue
		}
		delete(s.messageOfCall, block.ToolUseID)
		var result struct {
			QueuedForAgent bool `json:"queuedForAgent"`
			Pin            struct {
				ID string `json:"id"`
			} `json:"pin"`
		}
		if json.Unmarshal(line.ToolUseResult, &result) != nil || !result.QueuedForAgent {
			continue
		}
		subagent := s.byTaskID[result.Pin.ID]
		if subagent == nil {
			continue
		}
		subagent.queued = append(subagent.queued, text)
		return makeEvent(line.SessionID, msg.EventUserMessage, raw, func(e *msg.Event) {
			e.HarnessParentID = subagent.toolUseID
			e.Result = &msg.ResultEvent{Text: text}
		}), true
	}
	return msg.Event{}, false
}

func (s *subagentStream) isPromptAlreadyRecorded(event msg.Event) bool {
	if event.Type != msg.EventUserMessage || event.HarnessParentID == "" || event.Result == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	subagent := s.byToolUse[event.HarnessParentID]
	if subagent == nil || subagent.awaitingOwnCopy == "" ||
		subagent.awaitingOwnCopy != normalizeAssistantText(event.Result.Text) {
		return false
	}
	subagent.awaitingOwnCopy = ""
	return true
}

func (s *subagentStream) rememberRequest(raw json.RawMessage) {
	var line struct {
		Type            string `json:"type"`
		ParentToolUseID string `json:"parent_tool_use_id"`
		RequestID       string `json:"request_id"`
	}
	if json.Unmarshal(raw, &line) != nil || line.Type != "assistant" || line.ParentToolUseID == "" || line.RequestID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.callOfRequest == nil {
		s.callOfRequest = make(map[string]string)
	}
	s.callOfRequest[line.RequestID] = line.ParentToolUseID
}

// nameSubagentOfCall sets the parent id of a priced model call that was made
// for a subagent. Claude Code writes the frames of a response as it arrives
// and prices the call once it is over, so the frame comes first. A call no
// frame named, such as a subagent's own compaction, is left as the session's.
func (s *subagentStream) nameSubagentOfCall(event *msg.Event) {
	if event.Type != msg.EventAPICall || event.APICall == nil || event.APICall.RequestID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if toolUseID, ok := s.callOfRequest[event.APICall.RequestID]; ok {
		event.HarnessParentID = toolUseID
		delete(s.callOfRequest, event.APICall.RequestID)
	}
}
