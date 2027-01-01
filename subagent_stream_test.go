package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kayushkin/llm-bridge/msg"
)

// The lines below have the shape claude 2.1.358 writes, with made-up ids.
const (
	foregroundStarted = `{"type":"system","subtype":"task_started","task_id":"task-front","tool_use_id":"toolu_front","description":"Count files","subagent_type":"general-purpose","is_backgrounded":false,"spawn_depth":1,"task_type":"local_agent","prompt":"Count the files.\nReply with the number.","session_id":"s1"}`
	foregroundPrompt  = `{"type":"user","message":{"role":"user","content":[{"type":"text","text":"Count the files.\nReply with the number."}]},"parent_tool_use_id":"toolu_front","agent_id":"task-front","session_id":"s1"}`
	foregroundText    = `{"type":"assistant","message":{"id":"msg_front","role":"assistant","content":[{"type":"text","text":"Three files."}],"usage":{"input_tokens":2,"cache_read_input_tokens":900,"output_tokens":4}},"parent_tool_use_id":"toolu_front","agent_id":"task-front","request_id":"req_front","session_id":"s1"}`
	foregroundTool    = `{"type":"assistant","message":{"id":"msg_front","role":"assistant","content":[{"type":"tool_use","id":"toolu_ls","name":"Bash","input":{"command":"ls"}}],"usage":{"input_tokens":2,"cache_read_input_tokens":900,"output_tokens":4}},"parent_tool_use_id":"toolu_front","agent_id":"task-front","request_id":"req_front","session_id":"s1"}`
	backgroundStarted = `{"type":"system","subtype":"task_started","task_id":"task-back","tool_use_id":"toolu_back","description":"Watch","subagent_type":"general-purpose","is_backgrounded":true,"task_type":"local_agent","prompt":"Watch the log.","session_id":"s1"}`
	backgroundResumed = `{"type":"system","subtype":"task_started","task_id":"task-back","tool_use_id":"toolu_message","description":"Watch","subagent_type":"general-purpose","is_backgrounded":true,"task_type":"local_agent","prompt":"Look once more.","session_id":"s1"}`
	shellStarted      = `{"type":"system","subtype":"task_started","task_id":"task-shell","tool_use_id":"toolu_shell","description":"Sleep","task_type":"local_bash","owned_by_subagent":true,"parent_task_id":"task-back","session_id":"s1"}`
	nestedStarted     = `{"type":"system","subtype":"task_started","task_id":"task-inner","tool_use_id":"toolu_inner","description":"Inner","subagent_type":"general-purpose","spawn_depth":2,"parent_task_id":"task-front","task_type":"local_agent","prompt":"Go deeper.","session_id":"s1"}`
	parentText        = `{"type":"assistant","message":{"id":"msg_parent","role":"assistant","content":[{"type":"text","text":"Starting."}],"usage":{"input_tokens":2,"cache_read_input_tokens":40000,"output_tokens":4}},"parent_tool_use_id":null,"request_id":"req_parent","session_id":"s1"}`
)

// completeLines runs lines through the translator and the completion the way
// readStreamJSON does.
func completeLines(stream *subagentStream, agg *UsageAggregator, lines ...string) []msg.Event {
	var out []msg.Event
	for _, line := range lines {
		raw := json.RawMessage(line)
		out = append(out, stream.complete(raw, translateEvent(raw, "s1", agg, nil))...)
	}
	return out
}

type recordedPrompt struct{ call, text string }

func promptsIn(events []msg.Event) []recordedPrompt {
	var out []recordedPrompt
	for _, e := range events {
		if e.Type == msg.EventUserMessage {
			out = append(out, recordedPrompt{e.HarnessParentID, e.Result.Text})
		}
	}
	return out
}

func TestSubagentPromptIsRecordedOnceForEachTimeItIsAsked(t *testing.T) {
	var stream subagentStream
	events := completeLines(&stream, &UsageAggregator{},
		foregroundStarted, foregroundPrompt, foregroundText,
		backgroundStarted, shellStarted, backgroundResumed)

	want := []recordedPrompt{
		{"toolu_front", "Count the files.\nReply with the number."},
		{"toolu_back", "Watch the log."},
		{"toolu_message", "Look once more."},
	}
	if got := promptsIn(events); !slices.Equal(got, want) {
		t.Errorf("prompts = %q, want %q", got, want)
	}

	// The server mints the subagent's session at task_started, so the prompt
	// has to follow it, and come before anything the subagent does.
	if events[0].System == nil || events[0].System.Subtype != "task_started" || events[1].Type != msg.EventUserMessage {
		t.Errorf("first two events = %s, %s; want task_started then the prompt", events[0].Type, events[1].Type)
	}
}

// Text a subagent is sent that is not the prompt already recorded is news.
func TestSubagentKeepsUserTextThatIsNotItsPrompt(t *testing.T) {
	var stream subagentStream
	other := strings.Replace(foregroundPrompt, "Count the files.", "The parent says: hurry.", 1)
	events := completeLines(&stream, &UsageAggregator{}, foregroundStarted, foregroundPrompt, other, foregroundPrompt)
	got := promptsIn(events)
	if len(got) != 3 {
		t.Fatalf("recorded %d user messages, want 3 (the prompt, the other text, and the prompt sent again): %q", len(got), got)
	}
}

func TestMessageToAWorkingSubagentIsRecordedOnce(t *testing.T) {
	const (
		sent          = `{"type":"assistant","message":{"id":"msg_send","role":"assistant","content":[{"type":"tool_use","id":"toolu_send","name":"SendMessage","input":{"to":"task-back","message":"Look at the end too."}}]},"parent_tool_use_id":null,"session_id":"s1"}`
		queued        = `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_send","content":"queued"}]},"parent_tool_use_id":null,"tool_use_result":{"success":true,"queuedForAgent":true,"pin":{"id":"task-back"}},"session_id":"s1"}`
		resumedAtOnce = `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_send","content":"resuming"}]},"parent_tool_use_id":null,"tool_use_result":{"success":true,"resumedAgentId":"task-back","pin":{"id":"task-back"}},"session_id":"s1"}`
	)
	// startedAgain is what follows when the subagent finished before a tool
	// round could deliver the message.
	startedAgain := strings.Replace(backgroundStarted, "Watch the log.", "Look at the end too.", 1)
	startedByTheCall := strings.Replace(startedAgain, "toolu_back", "toolu_send", 1)
	first := recordedPrompt{"toolu_back", "Watch the log."}
	for name, test := range map[string]struct {
		lines []string
		want  []recordedPrompt
	}{
		"delivered while it works": {
			[]string{backgroundStarted, sent, queued},
			[]recordedPrompt{first, {"toolu_back", "Look at the end too."}},
		},
		"queued, then started again with it": {
			[]string{backgroundStarted, sent, queued, startedAgain},
			[]recordedPrompt{first, {"toolu_back", "Look at the end too."}},
		},
		"queued, then the same words sent again once it had finished": {
			[]string{backgroundStarted, sent, queued, startedByTheCall},
			[]recordedPrompt{first, {"toolu_back", "Look at the end too."}, {"toolu_send", "Look at the end too."}},
		},
		"sent to a finished one, which it starts": {
			[]string{backgroundStarted, sent, startedByTheCall, resumedAtOnce},
			[]recordedPrompt{first, {"toolu_send", "Look at the end too."}},
		},
		"queued for an agent that is no subagent of this session": {
			[]string{sent, queued},
			nil,
		},
	} {
		t.Run(name, func(t *testing.T) {
			var stream subagentStream
			if got := promptsIn(completeLines(&stream, &UsageAggregator{}, test.lines...)); !slices.Equal(got, test.want) {
				t.Errorf("prompts = %q, want %q", got, test.want)
			}
			if len(stream.messageOfCall) != 0 {
				t.Errorf("%d answered SendMessage calls still remembered, want 0", len(stream.messageOfCall))
			}
		})
	}
}

func TestSubagentCallIsNamedByItsRequest(t *testing.T) {
	var stream subagentStream
	completeLines(&stream, &UsageAggregator{}, parentText, foregroundStarted, foregroundText, foregroundTool)

	for _, test := range []struct{ request, want string }{
		{"req_front", "toolu_front"},
		{"req_parent", ""},
		{"req_never_seen", ""},
		{"", ""},
	} {
		call := msg.Event{Type: msg.EventAPICall, APICall: &msg.APICallEvent{RequestID: test.request, CostUSD: 0.01}}
		stream.nameSubagentOfCall(&call)
		if call.HarnessParentID != test.want {
			t.Errorf("call for request %q names %q, want %q", test.request, call.HarnessParentID, test.want)
		}
	}
	if len(stream.callOfRequest) != 0 {
		t.Errorf("%d priced requests still remembered, want 0", len(stream.callOfRequest))
	}
}

// Before 2026-12-26 a subagent that spoke last gave the parent's result its
// own context size.
func TestSubagentCallsStayOutOfTheParentsUsage(t *testing.T) {
	var stream subagentStream
	agg := &UsageAggregator{}
	events := completeLines(&stream, agg, parentText, foregroundStarted, foregroundText, foregroundTool,
		`{"type":"result","subtype":"success","result":"done","usage":{"input_tokens":2,"output_tokens":4},"session_id":"s1"}`)
	result := events[len(events)-1].Result
	if result == nil {
		t.Fatalf("last event is %s, want a result", events[len(events)-1].Type)
	}
	if result.Usage.ContextTokens != 40002 {
		t.Errorf("context tokens = %d, want 40002, the parent's own last call", result.Usage.ContextTokens)
	}
	if result.APICalls != 1 {
		t.Errorf("api calls = %d, want 1", result.APICalls)
	}
}

func TestTaskStartedNamesTheTaskThatStartedIt(t *testing.T) {
	var stream subagentStream
	events := completeLines(&stream, &UsageAggregator{}, foregroundStarted, nestedStarted)
	if got := events[0].System.ParentTaskID; got != "" {
		t.Errorf("a task the session started names parent task %q, want none", got)
	}
	if got := events[2].System.ParentTaskID; got != "task-front" {
		t.Errorf("nested task names parent task %q, want task-front", got)
	}
}

// A subagent that says the same words as the parent must not vouch for a
// parent's message that stream-json dropped.
func TestSubagentTextDoesNotVouchForTheParentsDroppedText(t *testing.T) {
	flush := captureEvents(t)
	h := &Harness{cfg: &Config{}}
	h.beginTurn()
	block := func(parent string) msg.Event {
		return msg.Event{Type: msg.EventBlock, HarnessParentID: parent,
			Block: &msg.BlockEvent{Block: &msg.ContentBlock{Type: msg.BlockText, Text: &msg.TextBlock{Text: "Done."}}}}
	}
	h.emit(block("toolu_front"))
	copyOfParents := block("")
	tagOTelSource(&copyOfParents)
	h.emit(copyOfParents)
	h.flushRecoveredAssistant()

	var recovered int
	for _, e := range flush() {
		if e.HarnessParentID == "" && isAssistantTextEvent(e) {
			recovered++
		}
	}
	if recovered != 1 {
		t.Errorf("recovered %d of the parent's segments, want 1", recovered)
	}
}

// TestLiveClaudeCodeStillReportsSubagentsWhole checks, against the real claude
// binary, everything subagent_stream.go rests on. When it fails, subagent
// sessions on the server have lost their text, their prompt or their cost.
func TestLiveClaudeCodeStillReportsSubagentsWhole(t *testing.T) {
	if os.Getenv(liveClaudeCanaryVariable) != "1" {
		t.Skipf("set %s=1 to run against the real claude binary", liveClaudeCanaryVariable)
	}
	claudePath, err := exec.LookPath("claude")
	if err != nil {
		t.Fatalf("claude binary not found: %v", err)
	}
	calls := make(chan msg.Event, 200)
	telemetry, err := NewOTelReceiver(func(e msg.Event) {
		if e.Type == msg.EventAPICall {
			calls <- e
		}
	})
	if err != nil {
		t.Fatalf("telemetry receiver: %v", err)
	}
	telemetry.Start()
	proc, err := spawnClaudeCode(&Config{ClaudePath: claudePath, WorkDir: t.TempDir()}, "", nil, telemetry, promptFiles{},
		"--model", "haiku", "--permission-mode", "bypassPermissions", "--setting-sources", "", "--strict-mcp-config")
	if err != nil {
		t.Fatalf("spawn claude: %v", err)
	}
	defer proc.Kill()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lines := proc.ReadEvents(ctx)
	if err := proc.WriteMessage("Harness test. Call the Agent tool once, subagent_type general-purpose, run_in_background true, " +
		"with exactly this prompt: 'Run the shell command `echo probe`, then reply with the words PROBE FINISHED.' " +
		"End your turn. When it reports back, reply with the word END."); err != nil {
		t.Fatalf("write prompt: %v", err)
	}

	var stream subagentStream
	var prompt, text, tool, finished, priced bool
	deadline := time.After(2 * time.Minute)
	for !prompt || !text || !tool || !finished || !priced {
		select {
		case raw, open := <-lines:
			if !open {
				t.Fatalf("claude exited: prompt=%v text=%v tool=%v finished=%v priced=%v", prompt, text, tool, finished, priced)
			}
			for _, e := range stream.complete(raw, translateEvent(raw, "", &UsageAggregator{}, nil)) {
				ofSubagent := e.HarnessParentID != ""
				prompt = prompt || ofSubagent && e.Type == msg.EventUserMessage && strings.Contains(e.Result.Text, "echo probe")
				text = text || ofSubagent && isAssistantTextEvent(e) && strings.Contains(e.Block.Block.Text.Text, "PROBE FINISHED")
				tool = tool || ofSubagent && e.Type == msg.EventToolCall
				finished = finished || e.System != nil && msg.TaskStatusIsTerminal(e.System.TaskStatus)
			}
		case call := <-calls:
			stream.nameSubagentOfCall(&call)
			priced = priced || call.HarnessParentID != "" && call.APICall.CostUSD > 0
		case <-deadline:
			t.Fatalf("after 2 minutes: prompt=%v text=%v tool=%v finished=%v priced=%v; what is false, Claude Code no longer reports the way subagent_stream.go reads it",
				prompt, text, tool, finished, priced)
		}
	}
}
