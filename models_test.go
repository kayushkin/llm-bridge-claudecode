package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kayushkin/llm-bridge/msg"
)

const initializeAnswerForTest = `{"type":"control_response","response":{"subtype":"success","request_id":"models","response":{"claude_code_version":"9.8.7","models":[` +
	`{"value":"default","resolvedModel":"claude-first","displayName":"Default (recommended)","supportedEffortLevels":["low","high"]},` +
	`{"value":"first","resolvedModel":"claude-first","displayName":"First","description":"The best one","supportsEffort":true,"supportedEffortLevels":["low","high"]},` +
	`{"value":"first[1m]","resolvedModel":"claude-first[1m]","displayName":"First (1M context)","supportedEffortLevels":["low","high"]},` +
	`{"value":"claude-second","resolvedModel":"claude-second","displayName":"Second","overflow":true}]}}}`

// claudeThatAnswers installs a claude that writes output once it is asked.
func claudeThatAnswers(t *testing.T, output string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	claude := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(claude, []byte("#!/bin/sh\nread -r request\ncat <<'ANSWER'\n"+output+"\nANSWER\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_PATH", claude)
}

func TestModelsModeListsThePickersModelsOnce(t *testing.T) {
	claudeThatAnswers(t, `{"type":"system","subtype":"hook_started"}`+"\n"+initializeAnswerForTest)
	var stdout, stderr strings.Builder
	if code := runModels(&stdout, &stderr); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	var list msg.HarnessModelList
	if err := json.Unmarshal([]byte(stdout.String()), &list); err != nil {
		t.Fatal(err)
	}
	if list.Harness != msg.HarnessClaudeCode || list.ProgramVersion != "9.8.7" || len(list.Models) != 2 {
		t.Fatalf("list = %+v; want claude_code 9.8.7 with two models", list)
	}
	first, second := list.Models[0], list.Models[1]
	if first.ID != "claude-first" || first.Name != "First" || !first.TakesEffort("high") || first.SupportsPersistent {
		t.Errorf("first = %+v", first)
	}
	if second.ID != "claude-second" || second.Efforts == nil || len(second.Efforts) != 0 {
		t.Errorf("second = %+v; want no effort setting, as an empty list", second)
	}
}

func TestModelsModeSaysWhyItHasNoList(t *testing.T) {
	for name, test := range map[string]struct{ output, want string }{
		"refused":   {`{"type":"control_response","response":{"subtype":"error","request_id":"models","error":"signed out"}}`, "signed out"},
		"no answer": {`{"type":"system"}`, "before it answered initialize"},
		"no models": {`{"type":"control_response","response":{"subtype":"success","request_id":"models","response":{"models":[]}}}`, "without a model"},
	} {
		t.Run(name, func(t *testing.T) {
			claudeThatAnswers(t, test.output)
			var stdout, stderr strings.Builder
			if code := runModels(&stdout, &stderr); code != 1 || stdout.String() != "" || !strings.Contains(stderr.String(), test.want) {
				t.Fatalf("exit %d, stdout %q, stderr %q; want %q on stderr", code, stdout.String(), stderr.String(), test.want)
			}
		})
	}
}
