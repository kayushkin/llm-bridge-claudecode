package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/kayushkin/llm-bridge/msg"
)

// TestReportedAutoCompactThresholdReadsOnlyOurGetContextUsageAnswers covers the
// answer Claude Code 2.1.337 gave on a live process (trimmed to the fields
// read), auto-compact switched off, a refusal, and frames that are not ours.
func TestReportedAutoCompactThresholdReadsOnlyOurGetContextUsageAnswers(t *testing.T) {
	cases := []struct {
		name          string
		frame         string
		wantThreshold int
		wantMatched   bool
		wantErr       bool
	}{
		{
			name:          "a threshold",
			frame:         `{"type":"control_response","response":{"subtype":"success","request_id":"context-usage-auto-compact-1","response":{"model":"claude-opus-5-5","totalTokens":23309,"maxTokens":400000,"autoCompactThreshold":367000,"isAutoCompactEnabled":true,"autocompactSource":"experiment"}}}`,
			wantThreshold: 367000,
			wantMatched:   true,
		},
		{
			name:        "auto-compact switched off",
			frame:       `{"type":"control_response","response":{"subtype":"success","request_id":"context-usage-auto-compact-2","response":{"autoCompactThreshold":367000,"isAutoCompactEnabled":false}}}`,
			wantMatched: true,
		},
		{
			name:        "no threshold named",
			frame:       `{"type":"control_response","response":{"subtype":"success","request_id":"context-usage-auto-compact-3","response":{"isAutoCompactEnabled":true}}}`,
			wantMatched: true,
		},
		{
			name:        "a refusal",
			frame:       `{"type":"control_response","response":{"subtype":"error","request_id":"context-usage-auto-compact-4","error":"Unsupported control request subtype: get_context_usage"}}`,
			wantMatched: true,
			wantErr:     true,
		},
		{
			name:  "the effort request's answer",
			frame: `{"type":"control_response","response":{"subtype":"success","request_id":"session-info-effort-5","response":{"applied":{"effort":"high"}}}}`,
		},
		{
			name:  "another request's answer",
			frame: `{"type":"control_response","response":{"subtype":"success","request_id":"ctl-6","response":{"autoCompactThreshold":1,"isAutoCompactEnabled":true}}}`,
		},
		{
			name:  "not a control_response",
			frame: `{"type":"result","subtype":"success"}`,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			threshold, matched, err := reportedAutoCompactThreshold(json.RawMessage(c.frame))
			if threshold != c.wantThreshold || matched != c.wantMatched || (err != nil) != c.wantErr {
				t.Fatalf("got (%d, %v, %v), want (%d, %v, err=%v)", threshold, matched, err, c.wantThreshold, c.wantMatched, c.wantErr)
			}
		})
	}
}

// TestFinalizeCarriesTheNewestAutoCompactThreshold pins that the threshold is
// state, not consumption: absent until reported, carried on every later result
// across turns, and replaced (not summed) by the next report.
func TestFinalizeCarriesTheNewestAutoCompactThreshold(t *testing.T) {
	var agg UsageAggregator

	usage, _ := agg.Finalize(resultFrame(0))
	if usage.AutoCompactThresholdTokens != 0 {
		t.Fatalf("before any report: threshold %d, want 0", usage.AutoCompactThresholdTokens)
	}
	wire, _ := json.Marshal(usage)
	if strings.Contains(string(wire), "auto_compact_threshold_tokens") {
		t.Fatalf("an unknown threshold went on the wire: %s", wire)
	}

	agg.SetAutoCompactThreshold(367000)
	for turn := 1; turn <= 2; turn++ {
		usage, _ = agg.Finalize(resultFrame(0))
		agg.Reset() // what the handler does between turns
		if usage.AutoCompactThresholdTokens != 367000 {
			t.Fatalf("turn %d: threshold %d, want 367000", turn, usage.AutoCompactThresholdTokens)
		}
	}

	agg.SetAutoCompactThreshold(0) // auto-compact switched off
	if usage, _ = agg.Finalize(resultFrame(0)); usage.AutoCompactThresholdTokens != 0 {
		t.Fatalf("after auto-compact went off: threshold %d, want 0", usage.AutoCompactThresholdTokens)
	}
}

// TestAModelChangeAsksForTheAutoCompactThreshold: Claude Code picks the
// threshold per model, so a set_model is followed by a get_context_usage.
func TestAModelChangeAsksForTheAutoCompactThreshold(t *testing.T) {
	h, stdin := liveHarness("claude-sonnet-4-5")
	if err := h.handleConfig(json.RawMessage(`{"model":"claude-opus-4-5"}`)); err != nil {
		t.Fatalf("session config rejected: %v", err)
	}
	var asked bool
	for _, req := range stdin.requests(t) {
		if req.Request["subtype"] == "get_context_usage" && strings.HasPrefix(req.RequestID, autoCompactThresholdRequestIDPrefix) {
			asked = true
		}
	}
	if !asked {
		t.Fatalf("no get_context_usage after set_model: %+v", stdin.requests(t))
	}
}

// TestCanaryAResultCarriesTheThresholdClaudeCodeReported runs a real subprocess
// through the real spawn path and reader. The fake answers stdin in order, and
// the first prompt is written before the harness sees init, so the first turn
// ends before any get_context_usage is answered and must carry no threshold.
// The second must carry the one the fake reported.
func TestCanaryAResultCarriesTheThresholdClaudeCodeReported(t *testing.T) {
	get, restore := swapEmit()
	t.Cleanup(restore)
	t.Setenv("FAKECC_AUTO_COMPACT_THRESHOLD", "367000")

	h, waiter := spawnCanary(t, "context-usage", 0)
	turnEndsWithin(t, h, waiter, 20*time.Second)
	messageWithin(t, h, "again", 20*time.Second)

	var thresholds []int
	for _, e := range get() {
		if e.Type == msg.EventResult && e.Result != nil {
			thresholds = append(thresholds, e.Result.Usage.AutoCompactThresholdTokens)
		}
	}
	if len(thresholds) != 2 || thresholds[0] != 0 || thresholds[1] != 367000 {
		t.Fatalf("result thresholds = %v, want [0 367000]", thresholds)
	}
}

// TestLiveClaudeCodeReportsItsAutoCompactThreshold checks, against the real
// claude binary, that get_context_usage still answers in stream-json mode with
// a threshold the harness puts on the result. The first turn may end before the
// init request is answered, so only the second is held to it. If this fails,
// Claude Code renamed or dropped autoCompactThreshold or isAutoCompactEnabled;
// fix reported_auto_compact.go.
func TestLiveClaudeCodeReportsItsAutoCompactThreshold(t *testing.T) {
	if os.Getenv(liveClaudeCanaryVariable) != "1" {
		t.Skipf("set %s=1 to run against the real claude binary", liveClaudeCanaryVariable)
	}
	claudePath, err := exec.LookPath("claude")
	if err != nil {
		t.Fatalf("claude binary not found: %v", err)
	}
	versionOutput, err := exec.Command(claudePath, "--version").Output()
	if err != nil {
		t.Fatalf("claude --version: %v", err)
	}
	claudeVersion := strings.TrimSpace(string(versionOutput))

	get, restore := swapEmit()
	t.Cleanup(restore)
	cfg := &Config{ClaudePath: claudePath, WorkDir: t.TempDir()}
	h := NewHarness(cfg)
	proc, err := spawnClaudeCode(cfg, "", nil, nil, promptFiles{}, "--model", "haiku")
	if err != nil {
		t.Fatalf("spawn claude: %v", err)
	}
	t.Cleanup(func() {
		_ = proc.Kill()
		h.cancel()
	})
	h.proc = proc
	h.events = proc.ReadEvents(h.ctx)
	go h.readStreamJSON(proc, h.events)
	waiter := h.registerTurnWaiter()
	if err := proc.WriteMessage("Reply with the single word: one"); err != nil {
		t.Fatalf("write prompt: %v", err)
	}
	turnEndsWithin(t, h, waiter, 2*time.Minute)
	messageWithin(t, h, "Reply with the single word: two", 2*time.Minute)

	var thresholds []int
	for _, e := range get() {
		if e.Type == msg.EventResult && e.Result != nil {
			thresholds = append(thresholds, e.Result.Usage.AutoCompactThresholdTokens)
		}
	}
	t.Logf("claude %s: result thresholds %v", claudeVersion, thresholds)
	if len(thresholds) != 2 || thresholds[1] <= 0 {
		t.Fatalf("CLAUDE CODE CHANGED (claude %s): the second result carries no auto-compact threshold (%v). "+
			"Check what get_context_usage answers now and fix reported_auto_compact.go.", claudeVersion, thresholds)
	}
}
