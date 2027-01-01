package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A prompt longer than Linux lets any one argument be reaches Claude Code
// whole, in a file only this user can read, and the file is gone once Claude
// Code has exited.
func TestALongPromptReachesClaudeCodeInAFileThatIsRemoved(t *testing.T) {
	_, restore := swapEmit()
	defer restore()
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	received := t.TempDir()
	t.Setenv("FAKECC_RECEIVED", received)
	claude := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(claude, []byte(`#!/bin/sh
printf '%s\n' "$*" > "$FAKECC_RECEIVED/argv"
while [ $# -gt 0 ]; do
  case "$1" in
    --system-prompt-file|--append-system-prompt-file)
      cp "$2" "$FAKECC_RECEIVED/$1"
      ls -l "$2" | cut -c1-10 > "$FAKECC_RECEIVED/mode$1"
      printf '%s' "$2" > "$FAKECC_RECEIVED/path$1"
      shift ;;
  esac
  shift
done
printf '{"type":"system","subtype":"init","session_id":"`+canaryUUID+`","model":"fake","tools":[]}\n'
printf '{"type":"result","subtype":"success","is_error":false,"num_turns":1,"session_id":"`+canaryUUID+`","result":"ok"}\n'
exec sleep 3600
`), 0o755); err != nil {
		t.Fatal(err)
	}

	h := NewHarness(&Config{ClaudePath: claude, TurnIdleTimeout: 5 * time.Second})
	t.Cleanup(func() {
		if h.proc != nil {
			_ = h.proc.Kill()
		}
		h.cancel()
	})
	prompts := map[string]string{"--system-prompt-file": "Be a clock.", "--append-system-prompt-file": strings.Repeat("What was said before. ", 10000)}
	if err := h.handleStart(StartParams{BridgeSessionID: "canary-bridge", SessionID: "canary-bridge", Prompt: "hello",
		SystemPrompt: prompts["--system-prompt-file"], AppendSystemPrompt: prompts["--append-system-prompt-file"]}); err != nil {
		t.Fatalf("handleStart: %v", err)
	}
	read := func(name string) string {
		t.Helper()
		contents, err := os.ReadFile(filepath.Join(received, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(contents)
	}
	for flag, prompt := range prompts {
		if got := read(flag); got != prompt {
			t.Errorf("%s held %d bytes, want the %d of the prompt", flag, len(got), len(prompt))
		}
		if mode := strings.TrimSpace(read("mode" + flag)); mode != "-rw-------" {
			t.Errorf("%s is %s, want a file only this user can read", flag, mode)
		}
	}
	if arguments := read("argv"); strings.Contains(arguments, "What was said before") || strings.Contains(arguments, "Be a clock") {
		t.Error("a prompt is among the arguments, which any user can read")
	}

	if err := h.proc.Kill(); err != nil {
		t.Fatal(err)
	}
	<-h.proc.Done()
	for flag := range prompts {
		if _, err := os.Stat(read("path" + flag)); !os.IsNotExist(err) {
			t.Errorf("%s is still there after Claude Code exited: %v", flag, err)
		}
	}
}

// A start that fails leaves no prompt behind, and no prompt makes no file.
func TestPromptFilesOfAFailedStartAndOfNoPrompt(t *testing.T) {
	folder := t.TempDir()
	t.Setenv("TMPDIR", folder)
	prompts, err := writePromptFiles("", "Something private.")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := spawnClaudeCode(&Config{ClaudePath: filepath.Join(folder, "no-such-program")}, "", nil, nil, prompts); err == nil {
		t.Fatal("a program that is not there started")
	}
	if none, err := writePromptFiles("", ""); err != nil || len(none.arguments) != 0 {
		t.Errorf("no prompt gave %v, %v; want no arguments", none.arguments, err)
	}
	if left, err := os.ReadDir(folder); err != nil || len(left) != 0 {
		t.Errorf("left behind: %v, %v", left, err)
	}
}
