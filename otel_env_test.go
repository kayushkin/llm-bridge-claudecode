package main

import (
	"slices"
	"testing"

	"github.com/kayushkin/llm-bridge/msg"
)

// A turn Claude Code starts by itself is reported only in its telemetry, so the
// logs must be sent well inside the shortest turn (670 ms measured).
func TestTelemetryLogsAreSentInsideTheShortestTurn(t *testing.T) {
	receiver, err := NewOTelReceiver(func(msg.Event) {})
	if err != nil {
		t.Fatalf("NewOTelReceiver: %v", err)
	}
	defer receiver.listener.Close()
	if !slices.Contains(receiver.Env(), "OTEL_LOGS_EXPORT_INTERVAL=250") {
		t.Fatalf("env = %v, want OTEL_LOGS_EXPORT_INTERVAL=250", receiver.Env())
	}
}
