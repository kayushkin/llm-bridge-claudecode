package main

// -oneshot mode: a stateless, single-turn structured LLM call that runs on
// the operator's Claude Code subscription login.
//
// Contract (see llm-bridge-server/internal/server/oneshot.go): read a
// msg.OneShotRequest JSON from stdin, write a msg.OneShotResponse JSON to
// stdout, exit 0. On failure, write {"error":"..."} to stdout and exit 1 so
// the server can surface the message verbatim.
//
// The call is made by spawning `claude -p --output-format json` and letting
// the CLI authenticate from its own login (~/.claude/.credentials.json).
// That is the whole point of this mode: batch classifiers that used to POST
// to api.anthropic.com with an API key route here instead and bill the
// subscription. Because credential choice is the point, ambiguity about
// which credential would be used is a hard error, never a silent pick:
//
//   - LLMBRIDGE_CREDENTIAL_ID set (the instance has a bound credential):
//     refused. This mode does not resolve auth-store credentials; run such
//     instances through a session instead.
//   - ANTHROPIC_API_KEY present in the environment: refused. The spawned CLI
//     would bill the API key while the caller believes it is on the
//     subscription.
//
// Schema conformance uses the CLI's own --json-schema flag, which is a
// forced tool call underneath (stop_reason reports "tool_use"), satisfying
// msg.OneShotRequest's hard-force requirement natively. The reply is still
// validated as exactly one JSON object here, so a reply cut off at the
// output-token cap never parses as a shorter valid answer.
//
// A reply cut off at the cap is answered, not failed: exit 0 with
// stop_reason "max_tokens" and neither parsed nor text, so the server can
// tell "too long for the cap" from "the model call broke" and its callers'
// truncation guards fire. The CLI reports the cap two ways, both handled in
// answerFromClaudeEnvelope: is_error with "API Error: Claude's response
// exceeded the N output token maximum" (measured 2026-12-12 with
// --json-schema and CLAUDE_CODE_MAX_OUTPUT_TOKENS=300 on claude-haiku-5-5:
// terminal_reason "api_error", stop_reason "stop_sequence"), or
// stop_reason "max_tokens" on a reply that is not whole JSON.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/kayushkin/llm-bridge/msg"
)

// oneShotTimeout bounds the spawned CLI. The server wraps the whole exec in
// its own 6-minute context; this sits just under it so the timeout error the
// caller sees names the real culprit (the model call) rather than a generic
// killed process.
const oneShotTimeout = 5 * time.Minute

// oneshotWorkingDirectory is the directory every oneshot call runs claude -p
// in. It is defined here once because two things depend on it agreeing: the
// oneshot mode that runs there, and discovery, which recognizes a transcript
// as a oneshot call by the Claude Code project directory this path encodes to.
func oneshotWorkingDirectory() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".llm-bridge-claudecode", "oneshot"), nil
}

func runOneShot() int {
	raw, err := io.ReadAll(os.Stdin)
	if err != nil {
		writeOneShotError("read stdin: " + err.Error())
		return 1
	}
	var req msg.OneShotRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		writeOneShotError("decode request: " + err.Error())
		return 1
	}
	if req.Prompt == "" {
		writeOneShotError("prompt required")
		return 1
	}
	if id := os.Getenv("LLMBRIDGE_CREDENTIAL_ID"); id != "" {
		writeOneShotError("instance has a bound credential (" + id + "); oneshot mode runs on the Claude Code login and does not resolve auth-store credentials — use a session instead")
		return 1
	}
	if os.Getenv("ANTHROPIC_API_KEY") != "" {
		writeOneShotError("ANTHROPIC_API_KEY is set in the harness environment; oneshot mode exists to bill the Claude Code subscription login and refuses to guess which credential wins — unset it")
		return 1
	}

	cfg := loadConfig()
	bin, err := exec.LookPath(cfg.ClaudePath)
	if err != nil {
		writeOneShotError(fmt.Sprintf("claude binary not found at %q: %v", cfg.ClaudePath, err))
		return 1
	}

	// A classifier answers and does nothing else. That is enforced by giving it
	// no tools and no inherited configuration, not by the turn limit.
	//
	// ⚠️ --max-turns 1 does NOT work with --json-schema. The schema is a forced
	// tool call underneath, so producing the answer COSTS a turn: with a limit
	// of 1 the run ends before the call completes and the CLI returns
	// is_error:true, num_turns:2 and no result at all.
	//
	// The limit is deliberately not the safety mechanism, because raising it
	// does not help: measured 2026-09-02 on a demo-mail-generator prompt,
	// num_turns came back as the cap plus one at every cap (2→3, 3→4, 4→5),
	// always with terminal_reason "max_turns". The model was not one turn
	// short, it was looping — reading the failed run's own transcript showed
	// it calling the Skill tool to load "internal-comms" (a prompt about
	// writing email matches that skill's description) and then ToolSearch to
	// hunt for a replacement for the Read it had been denied. It burned every
	// turn it was given on the user's skills instead of answering.
	args := []string{"-p", "--output-format", "json", "--max-turns", "2"}
	stdin := []byte(req.Prompt)
	if len(req.Images) > 0 {
		// Plain-text stdin cannot carry a picture, so a request with images
		// is one stream-json user message, and the answer comes back as a
		// stream whose result event is what --output-format json prints.
		input, err := oneShotImageInput(req)
		if err != nil {
			writeOneShotError(err.Error())
			return 1
		}
		args = []string{"-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose", "--max-turns", "2"}
		stdin = input
	}

	// An allowlist of nothing, not a denylist. The denylist that used to sit
	// here named eleven tools and missed Skill and ToolSearch, so a classifier
	// could still reach the user's skills — the whole failure above. Any tool
	// added to the CLI would reopen it the same way, so name what is allowed:
	// nothing. --json-schema's forced call is injected by the CLI and still
	// works under it (verified).
	args = append(args, "--tools", "")

	// A stateless classifier call must not inherit this machine's identity.
	// Without these it loads the user's settings, CLAUDE.md, AGENTS.md, skills
	// and MCP servers into every call: that is where the Skill tool came from,
	// and it more than doubled the bill — the same prompt cost $0.066 with the
	// inherited context and $0.0295 without.
	args = append(args, "--setting-sources", "", "--strict-mcp-config")
	if len(req.Schema) > 0 {
		if !json.Valid(req.Schema) {
			writeOneShotError("request schema is not valid JSON")
			return 1
		}
		// --json-schema is a forced tool call underneath (the CLI reports
		// stop_reason "tool_use"), so this satisfies msg.OneShotRequest's
		// hard-force requirement natively. Measured by the 2026-08-17
		// transport-comparison session (scheduler branch
		// feat/codex-subscription-client, internal/claudecodeheadless).
		args = append(args, "--json-schema", string(req.Schema))
	}
	model := req.Model
	if model == "" {
		model = cfg.Model
	}
	if model != "" {
		args = append(args, "--model", model)
	}
	if req.Effort != "" {
		args = append(args, "--effort", req.Effort)
	}
	if req.SystemPrompt != "" {
		// Full replacement, not --append-system-prompt-file: a classifier wants
		// its own instructions, not Claude Code's agentic preamble.
		prompts, err := writePromptFiles(req.SystemPrompt, "")
		if err != nil {
			writeOneShotError(err.Error())
			return 1
		}
		defer prompts.remove()
		args = append(args, prompts.arguments...)
	}

	// Transcripts group under the cwd's project dir. A dedicated directory
	// keeps ~480 machine calls/day from polluting the discover scan of any
	// real repo's session history, and is how discovery recognizes these
	// transcripts as oneshot calls. Running anywhere else would file the
	// transcript under some other project as an ordinary discovered session,
	// so a directory that cannot be made is an error, not a shrug.
	workDir, err := oneshotWorkingDirectory()
	if err != nil {
		writeOneShotError("oneshot working directory: " + err.Error())
		return 1
	}
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		writeOneShotError("create oneshot working directory: " + err.Error())
		return 1
	}

	env := os.Environ()
	if req.MaxTokens > 0 {
		env = append(env, "CLAUDE_CODE_MAX_OUTPUT_TOKENS="+strconv.Itoa(req.MaxTokens))
	}

	ctx, cancel := context.WithTimeout(context.Background(), oneShotTimeout)
	defer cancel()

	start := time.Now()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stdin = bytes.NewReader(stdin)
	cmd.Env = env
	cmd.Dir = workDir
	out, err := cmd.Output()
	if err != nil {
		detail := ""
		if ee, ok := err.(*exec.ExitError); ok && len(ee.Stderr) > 0 {
			detail = ": " + strings.TrimSpace(string(ee.Stderr))
		}
		if ctx.Err() == context.DeadlineExceeded {
			writeOneShotError(fmt.Sprintf("claude -p exceeded %s", oneShotTimeout))
			return 1
		}
		// The CLI exits 1 when it gives up on a reply past the output cap,
		// with its envelope on stdout (measured 2026-12-12). That one case is
		// an answer; every other non-zero exit stays a failure.
		if resp, cutOff := cutOffAnswerOfFailedRun(out, len(req.Images) > 0, len(req.Schema) > 0, model); cutOff {
			resp.DurationMs = time.Since(start).Milliseconds()
			json.NewEncoder(os.Stdout).Encode(resp)
			return 0
		}
		writeOneShotError(fmt.Sprintf("claude -p: %v%s (stdout: %s)", err, detail, truncateForError(string(out))))
		return 1
	}

	if len(req.Images) > 0 {
		if out, err = oneShotStreamResult(out); err != nil {
			writeOneShotError(fmt.Sprintf("claude -p stream: %v", err))
			return 1
		}
	}

	resp, failure := answerFromClaudeEnvelope(out, len(req.Schema) > 0, model)
	if failure != "" {
		writeOneShotError(failure)
		return 1
	}
	resp.DurationMs = time.Since(start).Milliseconds()
	json.NewEncoder(os.Stdout).Encode(resp)
	return 0
}

// cutOffAnswerOfFailedRun reads the stdout of a claude -p that exited
// non-zero, and answers only when it is the envelope of a reply cut off at the
// output cap.
func cutOffAnswerOfFailedRun(out []byte, streamed, hasSchema bool, model string) (msg.OneShotResponse, bool) {
	if streamed {
		result, err := oneShotStreamResult(out)
		if err != nil {
			return msg.OneShotResponse{}, false
		}
		out = result
	}
	resp, failure := answerFromClaudeEnvelope(out, hasSchema, model)
	if failure != "" || resp.StopReason != stopReasonMaxTokens || len(resp.Parsed) != 0 || resp.Text != "" {
		return msg.OneShotResponse{}, false
	}
	return resp, true
}

// outputCapExceeded is how the CLI words a reply that ran past
// CLAUDE_CODE_MAX_OUTPUT_TOKENS when it gives up on it: "API Error: Claude's
// response exceeded the 300 output token maximum. To configure this
// behavior, …".
var outputCapExceeded = regexp.MustCompile(`response exceeded the \d+ output token maximum`)

// stopReasonMaxTokens is the stop reason of a reply cut off at the
// output-token cap, as msg.OneShotResponse carries it to the server.
const stopReasonMaxTokens = "max_tokens"

// answerFromClaudeEnvelope turns the CLI's --output-format json envelope into
// the one-shot answer, or the failure to report. A reply cut off at the
// output-token cap is an answer: stop_reason "max_tokens", no parsed, no
// text.
func answerFromClaudeEnvelope(out []byte, hasSchema bool, model string) (msg.OneShotResponse, string) {
	var envelope struct {
		IsError    bool   `json:"is_error"`
		Result     string `json:"result"`
		StopReason string `json:"stop_reason"`
		NumTurns   int    `json:"num_turns"`
		Usage      struct {
			InputTokens              int `json:"input_tokens"`
			OutputTokens             int `json:"output_tokens"`
			CacheReadInputTokens     int `json:"cache_read_input_tokens"`
			CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(out, &envelope); err != nil {
		return msg.OneShotResponse{}, fmt.Sprintf("decode claude envelope: %v (stdout: %s)", err, truncateForError(string(out)))
	}
	resp := msg.OneShotResponse{
		StopReason: envelope.StopReason,
		Model:      model,
		Usage: msg.TokenUsage{
			InputTokens:      envelope.Usage.InputTokens,
			OutputTokens:     envelope.Usage.OutputTokens,
			TotalTokens:      envelope.Usage.InputTokens + envelope.Usage.OutputTokens,
			CacheReadTokens:  envelope.Usage.CacheReadInputTokens,
			CacheWriteTokens: envelope.Usage.CacheCreationInputTokens,
		},
	}
	cutOff := resp
	cutOff.StopReason = stopReasonMaxTokens
	if envelope.IsError {
		if outputCapExceeded.MatchString(envelope.Result) {
			return cutOff, ""
		}
		return msg.OneShotResponse{}, "claude reported an error: " + truncateForError(envelope.Result)
	}
	if !hasSchema {
		resp.Text = envelope.Result
		return resp, ""
	}
	parsed, err := extractJSONObject(envelope.Result)
	switch {
	case err != nil && envelope.StopReason == stopReasonMaxTokens:
		return cutOff, ""
	case err != nil:
		return msg.OneShotResponse{}, fmt.Sprintf("reply is not the requested JSON (stop_reason=%q): %v (reply: %s)",
			envelope.StopReason, err, truncateForError(envelope.Result))
	}
	resp.Parsed = parsed
	return resp, ""
}

// extractJSONObject returns the reply as raw JSON, tolerating exactly one
// decoration models add despite instructions: a markdown code fence around
// the object. Anything else — prose before the JSON, multiple objects,
// truncation — is an error.
func extractJSONObject(s string) (json.RawMessage, error) {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "```") {
		s = strings.TrimPrefix(s, "```json")
		s = strings.TrimPrefix(s, "```")
		s = strings.TrimSuffix(strings.TrimSpace(s), "```")
		s = strings.TrimSpace(s)
	}
	var probe json.RawMessage
	dec := json.NewDecoder(strings.NewReader(s))
	if err := dec.Decode(&probe); err != nil {
		return nil, err
	}
	// Reject trailing content after the object so "{}\nSome prose" cannot
	// pass as a clean answer.
	if dec.More() {
		return nil, fmt.Errorf("trailing content after JSON object")
	}
	return probe, nil
}

func writeOneShotError(errMsg string) {
	json.NewEncoder(os.Stdout).Encode(map[string]string{"error": errMsg})
}

// truncateForError caps a blob quoted inside an error message. Errors travel
// through HTTP responses and job logs; a full transcript in one would bury
// the message that matters.
func truncateForError(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 600 {
		return s[:600] + "…"
	}
	return s
}
