package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Claude Code compacts a conversation by itself once its context reaches a
// threshold, and the one place it states that threshold is the
// get_context_usage control request: response.autoCompactThreshold, with
// response.isAutoCompactEnabled saying whether it will act on it. Measured
// against Claude Code 2.1.337 on 2026-12-07: 367000 on Haiku 5.5 and Opus 5.5,
// the same before the first turn and after it, answered in 10 to 140 ms once
// the process is up (about a second on the first request).
//
// The stream-json result frame carries no threshold, so the harness asks after
// every init, every model change and every result, and the newest answer goes
// out on the next result's usage (msg.TokenUsage.AutoCompactThresholdTokens).

// autoCompactThresholdRequestIDPrefix marks the get_context_usage requests this
// file sends, so their answers can be told apart from any other
// control_response.
const autoCompactThresholdRequestIDPrefix = "context-usage-auto-compact-"

// requestAutoCompactThreshold asks the live Claude Code process for its context
// usage. The answer arrives on the event stream and is read by
// reportedAutoCompactThreshold.
func requestAutoCompactThreshold(proc *CCProcess) error {
	requestID := fmt.Sprintf("%s%d", autoCompactThresholdRequestIDPrefix, time.Now().UnixNano())
	return proc.WriteControl(requestID, "get_context_usage", nil)
}

// reportedAutoCompactThreshold returns the auto-compact threshold, in tokens,
// that a get_context_usage answer to one of our requests reports. matched is
// false for every other frame. A refused request returns matched with an
// error, so the caller logs it. Zero with no error is a real answer: auto-compact
// is off, or Claude Code named no threshold.
func reportedAutoCompactThreshold(raw json.RawMessage) (thresholdTokens int, matched bool, err error) {
	var frame struct {
		Type     string `json:"type"`
		Response struct {
			Subtype   string `json:"subtype"`
			RequestID string `json:"request_id"`
			Error     string `json:"error"`
			Response  struct {
				AutoCompactThreshold int  `json:"autoCompactThreshold"`
				IsAutoCompactEnabled bool `json:"isAutoCompactEnabled"`
			} `json:"response"`
		} `json:"response"`
	}
	if json.Unmarshal(raw, &frame) != nil || frame.Type != "control_response" {
		return 0, false, nil
	}
	if !strings.HasPrefix(frame.Response.RequestID, autoCompactThresholdRequestIDPrefix) {
		return 0, false, nil
	}
	if frame.Response.Subtype == "error" {
		return 0, true, fmt.Errorf("get_context_usage %s refused: %s", frame.Response.RequestID, frame.Response.Error)
	}
	if !frame.Response.Response.IsAutoCompactEnabled {
		return 0, true, nil
	}
	return frame.Response.Response.AutoCompactThreshold, true, nil
}
