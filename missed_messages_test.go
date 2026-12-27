package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kayushkin/llm-bridge/msg"
)

// readingClaude writes a stand-in for a claude that keeps every line it reads
// in $FAKECC_STDIN_LOG, answers a message with shouldQuery false as Claude
// Code does, with an init and a result of no turns, and any other with a turn.
func readingClaude(t *testing.T) (path, stdinLog string) {
	t.Helper()
	dir := t.TempDir()
	path, stdinLog = filepath.Join(dir, "claude"), filepath.Join(dir, "stdin")
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("FAKECC_STDIN_LOG", stdinLog)
	t.Setenv("FAKECC_UUID", canaryUUID)
	script := `#!/bin/sh
init() { printf '{"type":"system","subtype":"init","session_id":"%s","model":"fake","tools":[]}\n' "$FAKECC_UUID"; }
while IFS= read -r line; do
  case "$line" in *'"control_request"'*) continue ;; esac
  printf '%s\n' "$line" >> "$FAKECC_STDIN_LOG"
  init
  case "$line" in
    *'"shouldQuery":false'*)
      if [ -n "$FAKECC_TOO_OLD_FOR_SHOULD_QUERY" ]; then
        printf '{"type":"result","subtype":"success","is_error":false,"num_turns":1,"session_id":"%s","result":"noted"}\n' "$FAKECC_UUID"
      else
        printf '{"type":"result","subtype":"success","is_error":false,"num_turns":0,"session_id":"%s","result":""}\n' "$FAKECC_UUID"
      fi ;;
    *) printf '{"type":"result","subtype":"success","is_error":false,"num_turns":1,"session_id":"%s","result":"answered"}\n' "$FAKECC_UUID" ;;
  esac
done
`
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path, stdinLog
}

func startWithMissedMessages(t *testing.T, missed string) (h *Harness, events func() []msg.Event, stdinLog string) {
	t.Helper()
	path, stdinLog := readingClaude(t)
	get, restore := swapEmit()
	t.Cleanup(restore)
	h = NewHarness(&Config{ClaudePath: path})
	t.Cleanup(func() {
		if h.proc != nil {
			_ = h.proc.Kill()
		}
		h.cancel()
	})
	if err := h.handleStart(StartParams{BridgeSessionID: "br_1", HarnessSessionID: canaryUUID, Resume: true, MissedMessages: missed}); err != nil {
		t.Fatal(err)
	}
	return h, get, stdinLog
}

func timesTold(events []msg.Event) int {
	count := 0
	for _, event := range events {
		if event.Type == msg.EventSystem && event.System != nil && event.System.Subtype == msg.SystemSubtypeMissedMessagesTold {
			count++
		}
	}
	return count
}

func TestAResumedConversationIsToldWhatItMissedBeforeTheNextMessage(t *testing.T) {
	missed := "<bridge-report kind=\"handoff\">\nThe second word is ptarmigan.\n</bridge-report>"
	h, events, stdinLog := startWithMissedMessages(t, missed)
	messageWithin(t, h, "What is the second word?", 10*time.Second)

	written, err := os.ReadFile(stdinLog)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(written)), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], "ptarmigan") || !strings.Contains(lines[0], `"shouldQuery":false`) ||
		!strings.Contains(lines[1], "What is the second word?") || strings.Contains(lines[1], "shouldQuery") {
		t.Fatalf("Claude Code read:\n%s", written)
	}
	if told := timesTold(events()); told != 1 {
		t.Errorf("the bridge was told %d times that the conversation has the messages, want once", told)
	}
	if results := resultTexts(events()); len(results) != 1 || results[0] != "answered" {
		t.Errorf("results = %q, want the answer to the person's message alone", results)
	}

	h.emit(otelPrompt(missed))
	h.emit(otelPrompt("What is the second word?"))
	var prompts []string
	for _, event := range events() {
		if event.Type == msg.EventUserMessage {
			prompts = append(prompts, event.Result.Text)
		}
	}
	if len(prompts) != 1 || prompts[0] != "What is the second word?" {
		t.Errorf("telemetry prompts sent on = %q, want the person's alone", prompts)
	}
}

func otelPrompt(text string) msg.Event {
	event, _ := translateUserPrompt(map[string]string{"prompt": text}, time.Now())
	return event
}

// A process that ended before it read the text leaves it to the next one,
// and one that read it does not.
func TestMissedMessagesAreToldUntilAProcessReadsThem(t *testing.T) {
	var missed missedMessages
	if missed.untold() != "" {
		t.Fatal("a start without the text has some to tell")
	}
	missed.set("The second word is ptarmigan.")
	for _, line := range []string{
		`{"type":"system","subtype":"init"}`,
		`{"type":"result","subtype":"error_during_execution","is_error":true,"num_turns":0}`,
	} {
		if told, _ := missed.readBy(json.RawMessage(line)); told || missed.untold() == "" {
			t.Fatalf("%s counts as read", line)
		}
	}
	if told, nothingElse := missed.readBy(json.RawMessage(`{"type":"result","subtype":"success","num_turns":0,"result":""}`)); !told || !nothingElse {
		t.Fatalf("told %v, nothing else %v", told, nothingElse)
	}
	if missed.untold() != "" {
		t.Fatal("the text is told again after it was read")
	}
	if told, _ := missed.readBy(json.RawMessage(`{"type":"result","subtype":"success","num_turns":0,"result":""}`)); told {
		t.Fatal("a later result counts as the answer to the text")
	}
}

// A Claude Code that does not know shouldQuery answers the text with a turn.
// The chat shows that turn, since it was paid for, and the text counts as read.
func TestAClaudeCodeTooOldForShouldQueryStillReadsTheMissedMessages(t *testing.T) {
	t.Setenv("FAKECC_TOO_OLD_FOR_SHOULD_QUERY", "1")
	_, events, _ := startWithMissedMessages(t, "The second word is ptarmigan.")
	deadline := time.Now().Add(10 * time.Second)
	for timesTold(events()) == 0 || len(resultTexts(events())) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("told %d times, results %q", timesTold(events()), resultTexts(events()))
		}
		time.Sleep(10 * time.Millisecond)
	}
	if results := resultTexts(events()); results[0] != "noted" {
		t.Errorf("results = %q", results)
	}
}
