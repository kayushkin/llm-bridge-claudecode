package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kayushkin/llm-bridge/msg"
)

const rebuildTestWorkingDir = "/home/alice/src"

var rebuildTestTime = time.Date(2026, 5, 6, 7, 8, 9, 0, time.UTC)

// rebuildTestStreamLine builds the raw of an event: a stream-json line as
// Claude Code prints it.
func rebuildTestStreamLine(t *testing.T, lineType, lineUUID, parentToolUseID string, message any) json.RawMessage {
	t.Helper()
	encodedMessage, err := json.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	line := map[string]any{
		"type":               lineType,
		"message":            json.RawMessage(encodedMessage),
		"uuid":               lineUUID,
		"timestamp":          "2026-05-06T07:08:09.123Z",
		"session_id":         archiveTestUUID,
		"parent_tool_use_id": nil,
	}
	if parentToolUseID != "" {
		line["parent_tool_use_id"] = parentToolUseID
	}
	if lineType == "user" {
		line["tool_use_result"] = map[string]any{"stdout": "made-up output"}
	}
	encoded, err := json.Marshal(line)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func rebuildTestAssistantMessage(messageID string, blocks ...map[string]any) map[string]any {
	return map[string]any{"id": messageID, "type": "message", "role": "assistant", "model": "claude-test", "content": blocks}
}

func rebuildTestThinking() map[string]any {
	return map[string]any{"type": "thinking", "thinking": "", "signature": "c2lnbmF0dXJl"}
}

func rebuildTestText(text string) map[string]any {
	return map[string]any{"type": "text", "text": text}
}

func rebuildTestToolUse(toolUseID string) map[string]any {
	return map[string]any{"type": "tool_use", "id": toolUseID, "name": "Bash", "input": map[string]any{"command": "ls"}}
}

func rebuildTestToolResultMessage(toolUseIDs ...string) map[string]any {
	var blocks []map[string]any
	for _, toolUseID := range toolUseIDs {
		blocks = append(blocks, map[string]any{"type": "tool_result", "tool_use_id": toolUseID, "content": "output of " + toolUseID, "is_error": false})
	}
	return map[string]any{"role": "user", "content": blocks}
}

func rebuildTestRawEvent(eventType msg.EventType, raw json.RawMessage) msg.Event {
	return msg.Event{Type: eventType, Harness: msg.HarnessClaudeCode, Timestamp: rebuildTestTime, Raw: raw}
}

// rebuildTestPrompt is a user_message as the bridge logs it (source "") or
// as Claude Code's telemetry does (source "otel").
func rebuildTestPrompt(text, source string) msg.Event {
	event := msg.Event{Type: msg.EventUserMessage, Harness: msg.HarnessClaudeCode, Timestamp: rebuildTestTime, Result: &msg.ResultEvent{Text: text}}
	if source != "" {
		event.Extensions = map[string]json.RawMessage{"source": json.RawMessage(`"` + source + `"`)}
	}
	return event
}

func rebuildTestResult(t *testing.T, subtype, terminalReason string) msg.Event {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"type": "result", "subtype": subtype, "terminal_reason": terminalReason, "uuid": "99999999-0000-4000-8000-000000000000"})
	if err != nil {
		t.Fatal(err)
	}
	return rebuildTestRawEvent(msg.EventResult, raw)
}

func rebuildTestSystemInit(version string) msg.Event {
	return rebuildTestRawEvent(msg.EventSystem, json.RawMessage(`{"type":"system","subtype":"init","cwd":"/elsewhere","claude_code_version":"`+version+`"}`))
}

func rebuildTestNDJSON(t *testing.T, events []msg.Event) []byte {
	t.Helper()
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	for _, event := range events {
		if err := encoder.Encode(event); err != nil {
			t.Fatal(err)
		}
	}
	return buffer.Bytes()
}

func runRebuildTest(t *testing.T, events []msg.Event, workingDir string) archiveTestCommandResult {
	t.Helper()
	input := rebuildTestNDJSON(t, events)
	return runArchiveTestCommand(func(stdout, stderr io.Writer) int {
		return runRebuildConversation([]string{archiveTestUUID, "-working-dir", workingDir}, bytes.NewReader(input), stdout, stderr)
	})
}

// readRebuiltTranscript returns the rebuilt file's lines.
func readRebuiltTranscript(t *testing.T) []rebuiltTranscriptLine {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(projectsRoot(), pathToCCProject(rebuildTestWorkingDir), archiveTestUUID+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var lines []rebuiltTranscriptLine
	for _, text := range strings.Split(strings.TrimSuffix(string(content), "\n"), "\n") {
		var line rebuiltTranscriptLine
		if err := json.Unmarshal([]byte(text), &line); err != nil {
			t.Fatalf("transcript line %q: %v", text, err)
		}
		lines = append(lines, line)
	}
	return lines
}

// describeRebuiltLines names each line by type and its first block, so a
// test can state the order it wants.
func describeRebuiltLines(t *testing.T, lines []rebuiltTranscriptLine) []string {
	t.Helper()
	var descriptions []string
	for _, line := range lines {
		var message streamMessageBlocks
		if err := json.Unmarshal(line.Message, &message); err != nil {
			t.Fatal(err)
		}
		description := line.Type
		for _, block := range message.Content {
			switch block.Type {
			case "text":
				description += " text:" + block.Text
			case "tool_use":
				description += " tool_use:" + block.ID
			case "tool_result":
				description += " tool_result:" + block.ToolUseID
				if block.IsError {
					description += "(error)"
				}
			default:
				description += " " + block.Type
			}
		}
		descriptions = append(descriptions, description)
	}
	return descriptions
}

func assertRebuiltOrder(t *testing.T, lines []rebuiltTranscriptLine, want []string) {
	t.Helper()
	got := describeRebuiltLines(t, lines)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("transcript lines:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

const (
	rebuildTestThinkingLineUUID   = "a1a1a1a1-0000-4000-8000-000000000001"
	rebuildTestToolUseLineUUID    = "a2a2a2a2-0000-4000-8000-000000000002"
	rebuildTestToolResultLineUUID = "b1b1b1b1-0000-4000-8000-000000000003"
	rebuildTestAnswerLineUUID     = "a3a3a3a3-0000-4000-8000-000000000004"
)

func TestRebuildConversationWritesTheConversationTheLogHolds(t *testing.T) {
	setUpConversationArchiveTest(t)
	toolUseLine := rebuildTestStreamLine(t, "assistant", rebuildTestToolUseLineUUID, "", rebuildTestAssistantMessage("msg_one", rebuildTestToolUse("toolu_one")))
	toolResultLine := rebuildTestStreamLine(t, "user", rebuildTestToolResultLineUUID, "", rebuildTestToolResultMessage("toolu_one"))
	answerLine := rebuildTestStreamLine(t, "assistant", rebuildTestAnswerLineUUID, "", rebuildTestAssistantMessage("msg_two", rebuildTestText("All done.")))
	events := []msg.Event{
		rebuildTestPrompt("list the files", ""),
		rebuildTestSystemInit("9.9.9"),
		rebuildTestPrompt("list the files", "otel"),
		rebuildTestRawEvent(msg.EventBlock, rebuildTestStreamLine(t, "assistant", rebuildTestThinkingLineUUID, "", rebuildTestAssistantMessage("msg_one", rebuildTestThinking()))),
		// A block event and a tool_call event share one line, and the log
		// can hold an event twice.
		rebuildTestRawEvent(msg.EventBlock, toolUseLine),
		rebuildTestRawEvent(msg.EventToolCall, toolUseLine),
		rebuildTestRawEvent(msg.EventToolCall, toolUseLine),
		rebuildTestRawEvent(msg.EventToolResult, toolResultLine),
		// Telemetry's copy of the result carries no line.
		{Type: msg.EventToolResult, Timestamp: rebuildTestTime, ToolResult: &msg.ToolResultEvent{Name: "Bash"}, Extensions: map[string]json.RawMessage{"source": json.RawMessage(`"otel"`)}},
		rebuildTestRawEvent(msg.EventBlock, answerLine),
		rebuildTestResult(t, "success", "completed"),
		{Type: msg.EventTurnComplete, Timestamp: rebuildTestTime},
	}

	result := runRebuildTest(t, events, rebuildTestWorkingDir)
	if result.exitCode != 0 || result.stdout != `{"outcome":"rebuilt","messages":5}`+"\n" {
		t.Fatalf("exit %d, stdout %q, stderr %q", result.exitCode, result.stdout, result.stderr)
	}
	lines := readRebuiltTranscript(t)
	assertRebuiltOrder(t, lines, []string{
		"user text:list the files",
		"assistant thinking",
		"assistant tool_use:toolu_one",
		"user tool_result:toolu_one",
		"assistant text:All done.",
	})

	wantUUIDs := []string{"", rebuildTestThinkingLineUUID, rebuildTestToolUseLineUUID, rebuildTestToolResultLineUUID, rebuildTestAnswerLineUUID}
	for i, line := range lines {
		if wantUUIDs[i] != "" && line.UUID != wantUUIDs[i] {
			t.Errorf("line %d uuid %s, want %s: a line from the log keeps its uuid", i, line.UUID, wantUUIDs[i])
		}
		if i == 0 && line.ParentUUID != nil {
			t.Errorf("first line has parent %q, want null", *line.ParentUUID)
		}
		if i > 0 && (line.ParentUUID == nil || *line.ParentUUID != lines[i-1].UUID) {
			t.Errorf("line %d does not chain to line %d", i, i-1)
		}
		if line.SessionID != archiveTestUUID || line.Cwd != rebuildTestWorkingDir || line.Version != "9.9.9" || line.UserType != "external" || line.IsSidechain {
			t.Errorf("line %d: sessionId %q cwd %q version %q userType %q sidechain %v", i, line.SessionID, line.Cwd, line.Version, line.UserType, line.IsSidechain)
		}
	}
	var toolUseStreamLine claudeStreamJSONLine
	if err := json.Unmarshal(toolUseLine, &toolUseStreamLine); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(lines[2].Message, toolUseStreamLine.Message) {
		t.Errorf("assistant message changed on the way through:\n got %s\nwant %s", lines[2].Message, toolUseStreamLine.Message)
	}
	if lines[3].SourceToolAssistantUUID != rebuildTestToolUseLineUUID {
		t.Errorf("tool result's sourceToolAssistantUUID %q, want the calling line", lines[3].SourceToolAssistantUUID)
	}
	if string(lines[3].ToolUseResult) != `{"stdout":"made-up output"}` {
		t.Errorf("toolUseResult %s", lines[3].ToolUseResult)
	}

	info, err := os.Stat(filepath.Join(projectsRoot(), "-home-alice-src", archiveTestUUID+".jsonl"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("transcript mode %v (err %v), want 0600", info.Mode().Perm(), err)
	}
	if dir, found := transcriptWorkingDir(nil, archiveTestUUID); !found || dir != rebuildTestWorkingDir {
		t.Fatalf("resume would run in %q (found %v), want %q", dir, found, rebuildTestWorkingDir)
	}
	leftovers, _ := filepath.Glob(filepath.Join(projectsRoot(), "-home-alice-src", ".*"))
	if len(leftovers) != 0 {
		t.Fatalf("temporary files left: %v", leftovers)
	}
}

func TestRebuildConversationLeavesOutSubagentLines(t *testing.T) {
	setUpConversationArchiveTest(t)
	subagentLine := rebuildTestStreamLine(t, "assistant", "c1c1c1c1-0000-4000-8000-000000000005", "toolu_agent", rebuildTestAssistantMessage("msg_sub", rebuildTestText("subagent work")))
	subagentPrompt := rebuildTestStreamLine(t, "user", "c2c2c2c2-0000-4000-8000-000000000006", "toolu_agent", map[string]any{"role": "user", "content": "subagent brief"})
	events := []msg.Event{
		rebuildTestPrompt("start", ""),
		rebuildTestRawEvent(msg.EventBlock, rebuildTestStreamLine(t, "assistant", rebuildTestToolUseLineUUID, "", rebuildTestAssistantMessage("msg_one", map[string]any{"type": "tool_use", "id": "toolu_agent", "name": "Agent", "input": map[string]any{}}))),
		{Type: msg.EventUserMessage, Timestamp: rebuildTestTime, Result: &msg.ResultEvent{Text: "subagent brief"}, Raw: subagentPrompt},
		rebuildTestRawEvent(msg.EventBlock, subagentLine),
		rebuildTestRawEvent(msg.EventToolResult, rebuildTestStreamLine(t, "user", rebuildTestToolResultLineUUID, "", rebuildTestToolResultMessage("toolu_agent"))),
	}
	result := runRebuildTest(t, events, rebuildTestWorkingDir)
	if result.exitCode != 0 {
		t.Fatalf("exit %d, stderr %q", result.exitCode, result.stderr)
	}
	assertRebuiltOrder(t, readRebuiltTranscript(t), []string{
		"user text:start",
		"assistant tool_use:toolu_agent",
		"user tool_result:toolu_agent",
	})
}

// A prompt logged while tools ran must not come between the calls and their
// results: the API refuses a tool_use not followed by its tool_result.
func TestRebuildConversationHoldsAPromptUntilTheToolsAnswer(t *testing.T) {
	setUpConversationArchiveTest(t)
	events := []msg.Event{
		rebuildTestPrompt("check two things", ""),
		rebuildTestRawEvent(msg.EventToolCall, rebuildTestStreamLine(t, "assistant", "d1d1d1d1-0000-4000-8000-000000000001", "", rebuildTestAssistantMessage("msg_one", rebuildTestToolUse("toolu_a")))),
		rebuildTestPrompt("also check a third", ""),
		rebuildTestRawEvent(msg.EventToolCall, rebuildTestStreamLine(t, "assistant", "d2d2d2d2-0000-4000-8000-000000000002", "", rebuildTestAssistantMessage("msg_one", rebuildTestToolUse("toolu_b")))),
		rebuildTestRawEvent(msg.EventToolResult, rebuildTestStreamLine(t, "user", "e1e1e1e1-0000-4000-8000-000000000003", "", rebuildTestToolResultMessage("toolu_a"))),
		rebuildTestRawEvent(msg.EventToolResult, rebuildTestStreamLine(t, "user", "e2e2e2e2-0000-4000-8000-000000000004", "", rebuildTestToolResultMessage("toolu_b"))),
		rebuildTestRawEvent(msg.EventBlock, rebuildTestStreamLine(t, "assistant", "d3d3d3d3-0000-4000-8000-000000000005", "", rebuildTestAssistantMessage("msg_two", rebuildTestText("Checked all three.")))),
	}
	result := runRebuildTest(t, events, rebuildTestWorkingDir)
	if result.exitCode != 0 {
		t.Fatalf("exit %d, stderr %q", result.exitCode, result.stderr)
	}
	assertRebuiltOrder(t, readRebuiltTranscript(t), []string{
		"user text:check two things",
		"assistant tool_use:toolu_a",
		"assistant tool_use:toolu_b",
		"user tool_result:toolu_a",
		"user tool_result:toolu_b",
		"user text:also check a third",
		"assistant text:Checked all three.",
	})
}

func TestRebuildConversationAnswersAToolCallTheLogHasNoResultFor(t *testing.T) {
	setUpConversationArchiveTest(t)
	events := []msg.Event{
		rebuildTestPrompt("run it", ""),
		rebuildTestRawEvent(msg.EventToolCall, rebuildTestStreamLine(t, "assistant", "d1d1d1d1-0000-4000-8000-000000000001", "", rebuildTestAssistantMessage("msg_one", rebuildTestToolUse("toolu_lost")))),
		rebuildTestPrompt("what happened?", ""),
		rebuildTestRawEvent(msg.EventBlock, rebuildTestStreamLine(t, "assistant", "d2d2d2d2-0000-4000-8000-000000000002", "", rebuildTestAssistantMessage("msg_two", rebuildTestToolUse("toolu_last")))),
	}
	result := runRebuildTest(t, events, rebuildTestWorkingDir)
	if result.exitCode != 0 || result.stdout != `{"outcome":"rebuilt","messages":6}`+"\n" {
		t.Fatalf("exit %d, stdout %q, stderr %q", result.exitCode, result.stdout, result.stderr)
	}
	lines := readRebuiltTranscript(t)
	assertRebuiltOrder(t, lines, []string{
		"user text:run it",
		"assistant tool_use:toolu_lost",
		"user tool_result:toolu_lost(error)",
		"user text:what happened?",
		"assistant tool_use:toolu_last",
		"user tool_result:toolu_last(error)",
	})
	if lines[2].SourceToolAssistantUUID != "d1d1d1d1-0000-4000-8000-000000000001" {
		t.Errorf("written result's sourceToolAssistantUUID %q", lines[2].SourceToolAssistantUUID)
	}
}

func TestRebuildConversationMarksAReplyTheUserCutOff(t *testing.T) {
	setUpConversationArchiveTest(t)
	events := []msg.Event{
		rebuildTestPrompt("first request", ""),
		rebuildTestRawEvent(msg.EventBlock, rebuildTestStreamLine(t, "assistant", "d1d1d1d1-0000-4000-8000-000000000001", "", rebuildTestAssistantMessage("msg_one", rebuildTestThinking()))),
		rebuildTestResult(t, "error_during_execution", "aborted_streaming"),
		rebuildTestPrompt("second request", ""),
	}
	result := runRebuildTest(t, events, rebuildTestWorkingDir)
	if result.exitCode != 0 {
		t.Fatalf("exit %d, stderr %q", result.exitCode, result.stderr)
	}
	assertRebuiltOrder(t, readRebuiltTranscript(t), []string{
		"user text:first request",
		"assistant thinking",
		"user text:[Request interrupted by user]",
		"user text:second request",
	})
}

// The bridge and telemetry each log a prompt, sharing no id and not always a
// turn. Pairing is by text and count; a telemetry copy with no bridge twin is
// a prompt Claude Code got from elsewhere, and stays.
func TestRebuildConversationPairsPromptCopiesByTextAndCount(t *testing.T) {
	setUpConversationArchiveTest(t)
	answer := func(lineUUID, messageID string) msg.Event {
		return rebuildTestRawEvent(msg.EventBlock, rebuildTestStreamLine(t, "assistant", lineUUID, "", rebuildTestAssistantMessage(messageID, rebuildTestText("ok"))))
	}
	events := []msg.Event{
		rebuildTestPrompt("go", ""),
		answer("d1d1d1d1-0000-4000-8000-000000000001", "msg_one"),
		rebuildTestPrompt("go", "otel"),
		rebuildTestPrompt("<task-notification>done</task-notification>", "otel"),
		answer("d2d2d2d2-0000-4000-8000-000000000002", "msg_two"),
		rebuildTestPrompt("go", ""),
		rebuildTestPrompt("go", "otel"),
		answer("d3d3d3d3-0000-4000-8000-000000000003", "msg_three"),
	}
	result := runRebuildTest(t, events, rebuildTestWorkingDir)
	if result.exitCode != 0 {
		t.Fatalf("exit %d, stderr %q", result.exitCode, result.stderr)
	}
	assertRebuiltOrder(t, readRebuiltTranscript(t), []string{
		"user text:go",
		"assistant text:ok",
		"user text:<task-notification>done</task-notification>",
		"assistant text:ok",
		"user text:go",
		"assistant text:ok",
	})
}

func TestRebuildConversationCleansTheWorkingDir(t *testing.T) {
	setUpConversationArchiveTest(t)
	result := runRebuildTest(t, []msg.Event{rebuildTestPrompt("hello", "")}, rebuildTestWorkingDir+"/")
	if result.exitCode != 0 {
		t.Fatalf("exit %d, stderr %q", result.exitCode, result.stderr)
	}
	if lines := readRebuiltTranscript(t); lines[0].Cwd != rebuildTestWorkingDir {
		t.Fatalf("cwd %q, want %q", lines[0].Cwd, rebuildTestWorkingDir)
	}
}

func TestRebuildConversationRefuses(t *testing.T) {
	assistantLine := func(lineUUID, messageID string, block map[string]any) msg.Event {
		return rebuildTestRawEvent(msg.EventBlock, rebuildTestStreamLine(t, "assistant", lineUUID, "", rebuildTestAssistantMessage(messageID, block)))
	}
	cases := []struct {
		name         string
		events       []msg.Event
		workingDir   string
		alreadySaved bool
		wantExitCode int
		wantStderr   string
	}{
		{
			name:         "already saved",
			events:       []msg.Event{rebuildTestPrompt("hello", "")},
			workingDir:   rebuildTestWorkingDir,
			alreadySaved: true,
			wantExitCode: 1,
			wantStderr:   "already saved",
		},
		{
			name:         "relative working dir",
			events:       []msg.Event{rebuildTestPrompt("hello", "")},
			workingDir:   "src",
			wantExitCode: 2,
			wantStderr:   "not an absolute path",
		},
		{
			name:         "no conversation in the events",
			events:       []msg.Event{rebuildTestSystemInit("9.9.9"), {Type: msg.EventTurnComplete, Timestamp: rebuildTestTime}},
			workingDir:   rebuildTestWorkingDir,
			wantExitCode: 1,
			wantStderr:   "no conversation",
		},
		{
			name: "imported history",
			events: []msg.Event{
				{Type: msg.EventResult, Timestamp: rebuildTestTime, Result: &msg.ResultEvent{Text: "hi"}, Raw: json.RawMessage(`{"role":"assistant","type":"message","content":[{"type":"text","text":"hi"}]}`)},
			},
			workingDir:   rebuildTestWorkingDir,
			wantExitCode: 1,
			wantStderr:   "bare API message",
		},
		{
			name: "pty transcript tailer content",
			events: []msg.Event{
				rebuildTestPrompt("hello", "otel"),
				{Type: msg.EventResult, Timestamp: rebuildTestTime, Result: &msg.ResultEvent{Text: "hi"}, Extensions: map[string]json.RawMessage{"source": json.RawMessage(`"rollout"`)}},
			},
			workingDir:   rebuildTestWorkingDir,
			wantExitCode: 1,
			wantStderr:   "pty transcript tailer",
		},
		{
			name: "reply recovered from telemetry",
			events: []msg.Event{
				rebuildTestPrompt("hello", ""),
				{Type: msg.EventResult, Timestamp: rebuildTestTime, Result: &msg.ResultEvent{Text: "hi"}, Extensions: map[string]json.RawMessage{"recovered": json.RawMessage(`true`)}},
			},
			workingDir:   rebuildTestWorkingDir,
			wantExitCode: 1,
			wantStderr:   "recovered from telemetry",
		},
		{
			name: "a result for a call never made",
			events: []msg.Event{
				rebuildTestPrompt("hello", ""),
				assistantLine("d1d1d1d1-0000-4000-8000-000000000001", "msg_one", rebuildTestText("hi")),
				rebuildTestRawEvent(msg.EventToolResult, rebuildTestStreamLine(t, "user", "e1e1e1e1-0000-4000-8000-000000000002", "", rebuildTestToolResultMessage("toolu_unknown"))),
			},
			workingDir:   rebuildTestWorkingDir,
			wantExitCode: 1,
			wantStderr:   "toolu_unknown",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			setUpConversationArchiveTest(t)
			if testCase.alreadySaved {
				writeArchiveTestConversation(t, "-tmp-elsewhere", archiveTestUUID, "/tmp/elsewhere", rebuildTestTime)
			}
			before := snapshotProjectsRoot(t)
			result := runRebuildTest(t, testCase.events, testCase.workingDir)
			if result.exitCode != testCase.wantExitCode || result.stdout != "" || !strings.Contains(result.stderr, testCase.wantStderr) {
				t.Fatalf("exit %d, stdout %q, stderr %q; want exit %d and %q", result.exitCode, result.stdout, result.stderr, testCase.wantExitCode, testCase.wantStderr)
			}
			for relativePath, entry := range snapshotProjectsRoot(t) {
				if _, existed := before[relativePath]; !existed && entry.content != "<folder>" {
					t.Errorf("wrote %s although it refused", relativePath)
				}
			}
		})
	}
}

func TestRebuildConversationRefusesALineThatIsNotAnEvent(t *testing.T) {
	setUpConversationArchiveTest(t)
	result := runArchiveTestCommand(func(stdout, stderr io.Writer) int {
		return runRebuildConversation([]string{archiveTestUUID, "-working-dir", rebuildTestWorkingDir}, strings.NewReader("{\"type\":\"user_message\"}\n[1,2]\n"), stdout, stderr)
	})
	if result.exitCode != 1 || !strings.Contains(result.stderr, "event line 2") {
		t.Fatalf("exit %d, stderr %q; want exit 1 naming line 2", result.exitCode, result.stderr)
	}
}
