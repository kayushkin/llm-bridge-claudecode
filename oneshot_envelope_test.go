package main

import (
	"strings"
	"testing"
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
