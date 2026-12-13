package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kayushkin/llm-bridge/msg"
)

// The envelope claude -p printed on 2026-12-12 for a --json-schema call whose
// reply ran past CLAUDE_CODE_MAX_OUTPUT_TOKENS=300 (claude-haiku-5-5), cut to
// the fields the harness reads.
const envelopeOutputCapExceeded = `{"type":"result","subtype":"success","is_error":true,"num_turns":4,
 "result":"API Error: Claude's response exceeded the 300 output token maximum. To configure this behavior, set the CLAUDE_CODE_MAX_OUTPUT_TOKENS environment variable.",
 "stop_reason":"stop_sequence","terminal_reason":"api_error",
 "usage":{"input_tokens":40,"output_tokens":1200}}`

func TestAReplyPastTheOutputCapIsAnsweredAsMaxTokens(t *testing.T) {
	resp, failure := answerFromClaudeEnvelope([]byte(envelopeOutputCapExceeded), true, "claude-haiku-5-5")
	if failure != "" {
		t.Fatalf("a reply cut off at the cap failed the call (%s); the server then tries every model and the caller retries forever", failure)
	}
	if resp.StopReason != "max_tokens" || len(resp.Parsed) != 0 || resp.Text != "" {
		t.Fatalf("want stop_reason max_tokens with no parsed and no text, got %+v", resp)
	}
	if resp.Usage.OutputTokens != 1200 || resp.Model != "claude-haiku-5-5" {
		t.Fatalf("the cut-off answer dropped its usage or model: %+v", resp)
	}
}

func TestAStopReasonMaxTokensOnBrokenJSONIsACutOffReply(t *testing.T) {
	envelope := `{"is_error":false,"result":"{\"states\":[{\"name\":\"Alab","stop_reason":"max_tokens","usage":{"output_tokens":300}}`
	resp, failure := answerFromClaudeEnvelope([]byte(envelope), true, "m")
	if failure != "" || resp.StopReason != "max_tokens" || len(resp.Parsed) != 0 {
		t.Fatalf("want a cut-off answer, got %+v / %q", resp, failure)
	}
}

func TestOtherFailuresStillFail(t *testing.T) {
	for name, envelope := range map[string]string{
		"an API error that is not the cap": `{"is_error":true,"result":"API Error: 529 overloaded","stop_reason":"stop_sequence"}`,
		"broken JSON with no cap":          `{"is_error":false,"result":"{\"states\":[","stop_reason":"tool_use"}`,
		"prose instead of JSON":            `{"is_error":false,"result":"Here you go: {}","stop_reason":"end_turn"}`,
		"not an envelope":                  `not json`,
	} {
		if resp, failure := answerFromClaudeEnvelope([]byte(envelope), true, "m"); failure == "" {
			t.Errorf("%s: answered %+v; it must fail", name, resp)
		}
	}
}

func TestAWholeReplyIsParsedOrPassedAsText(t *testing.T) {
	resp, failure := answerFromClaudeEnvelope([]byte("{\"is_error\":false,\"result\":\"```json\\n{\\\"ok\\\":true}\\n```\",\"stop_reason\":\"tool_use\"}"), true, "m")
	if failure != "" || strings.TrimSpace(string(resp.Parsed)) != `{"ok":true}` || resp.StopReason != "tool_use" {
		t.Fatalf("schema reply: %+v / %q", resp, failure)
	}
	resp, failure = answerFromClaudeEnvelope([]byte(`{"is_error":false,"result":"plain words","stop_reason":"end_turn"}`), false, "m")
	if failure != "" || resp.Text != "plain words" || len(resp.Parsed) != 0 {
		t.Fatalf("text reply: %+v / %q", resp, failure)
	}
}

// runOneShotWithStandInClaude runs the real -oneshot path against a stand-in
// claude that prints stdout and exits with exitCode, and returns what the
// harness wrote and its exit status.
func runOneShotWithStandInClaude(t *testing.T, stdout string, exitCode int) (string, int) {
	t.Helper()
	dir := t.TempDir()
	envelopeFile := filepath.Join(dir, "envelope.json")
	if err := os.WriteFile(envelopeFile, []byte(stdout), 0o600); err != nil {
		t.Fatal(err)
	}
	claude := filepath.Join(dir, "claude")
	script := fmt.Sprintf("#!/bin/sh\ncat >/dev/null\ncat %q\nexit %d\n", envelopeFile, exitCode)
	if err := os.WriteFile(claude, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_PATH", claude)
	t.Setenv("HOME", dir)
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("LLMBRIDGE_CREDENTIAL_ID", "")

	request := filepath.Join(dir, "request.json")
	if err := os.WriteFile(request, []byte(`{"prompt":"list the states","model":"claude-haiku-4-5-20251001","max_tokens":300,"schema":{"type":"object"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	stdin, err := os.Open(request)
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	answer, err := os.Create(filepath.Join(dir, "answer.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer answer.Close()
	realStdin, realStdout := os.Stdin, os.Stdout
	os.Stdin, os.Stdout = stdin, answer
	status := runOneShot()
	os.Stdin, os.Stdout = realStdin, realStdout
	written, err := os.ReadFile(answer.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(written), status
}

// The live check of 2026-12-12 found this: claude -p exits 1 when it gives up
// at the cap, so the envelope is on stdout of a failed run.
func TestACutOffReplyFromAFailedRunIsAnswered(t *testing.T) {
	written, status := runOneShotWithStandInClaude(t, envelopeOutputCapExceeded, 1)
	if status != 0 {
		t.Fatalf("exit %d, want 0: %s", status, written)
	}
	var resp msg.OneShotResponse
	if err := json.Unmarshal([]byte(written), &resp); err != nil {
		t.Fatalf("decode %s: %v", written, err)
	}
	if resp.StopReason != "max_tokens" || len(resp.Parsed) != 0 || resp.Usage.OutputTokens != 1200 || resp.Model != "claude-haiku-4-5-20251001" {
		t.Fatalf("want a cut-off answer, got %s", written)
	}
}

func TestAnyOtherFailedRunStillFails(t *testing.T) {
	for name, stdout := range map[string]string{
		"an API error that is not the cap": `{"is_error":true,"result":"API Error: 529 overloaded","stop_reason":"stop_sequence"}`,
		"no envelope at all":               ``,
		"a whole reply from a failed run":  `{"is_error":false,"result":"{\"ok\":true}","stop_reason":"tool_use"}`,
	} {
		written, status := runOneShotWithStandInClaude(t, stdout, 1)
		if status != 1 || !strings.Contains(written, `"error"`) {
			t.Errorf("%s: exit %d, %s; want a failure", name, status, written)
		}
	}
}
