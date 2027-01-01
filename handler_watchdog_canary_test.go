package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kayushkin/llm-bridge/msg"
)

// The watchdog tests in handler_recovery_test.go drive awaitTurnEnd with a
// hand-built Harness: an event channel nobody feeds and a CCProcess with no
// cmd behind it. That proves the select arithmetic and nothing else. It cannot
// see whether a real subprocess wedges the way the bug report describes, whether
// Kill actually kills anything, or whether a turn that is slow-but-alive
// survives — which is the risk this watchdog carries, since it guards the live
// core turn loop.
//
// These canaries spawn a real subprocess through the real spawnClaudeCode,
// read it through the real ReadEvents and readStreamJSON, and wait the turn
// out through the real awaitTurnEnd. The only fake part is the binary on the
// far end of the pipe, which is the one thing a test cannot supply honestly.

// fakeClaude writes a stand-in `claude` binary that speaks enough stream-json
// for the drain loop, and returns its path. Behavior is chosen by the
// FAKECC_MODE environment variable the harness inherits at spawn:
//
//	wedge     — announce the session, then fall silent while staying alive.
//	            The reported hang: stream-json stops, the process does not.
//	keepalive — announce, then send CC's own `keep_alive` ping every tick for
//	            FAKECC_TICKS ticks, then finish the turn with a result.
//	            A slow but demonstrably live turn.
//	prompt    — announce, answer, and idle waiting for the next message, the
//	            way a healthy `claude -p --input-format stream-json` sits.
//	context-usage — read stdin a line at a time: answer each get_context_usage
//	            control request with FAKECC_AUTO_COMPACT_THRESHOLD, skip any
//	            other control request, and answer each user message with a
//	            turn named r-answered.
//
// Every invocation appends its argv to FAKECC_ARGV_LOG, so a test can assert
// what the harness asked for without reaching into the harness.
func fakeClaude(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "claude")
	// The fake saves its conversation where Claude Code would, under a
	// config directory of its own, so a respawn finds it and resumes it as
	// the harness would a real one. Without this every respawn would look
	// like a session stopped before its first turn.
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	script := `#!/bin/sh
printf '%s\n' "$*" >> "$FAKECC_ARGV_LOG"
uuid="$FAKECC_UUID"
project="$CLAUDE_CONFIG_DIR/projects/$(printf '%s' "$PWD" | tr / -)"
mkdir -p "$project"
printf '{"type":"user","cwd":"%s","sessionId":"%s"}\n' "$PWD" "$uuid" >> "$project/$uuid.jsonl"
emit() { printf '%s\n' "$1"; }
# idle is how a real claude -p in stream-json mode waits for the next message:
# still running, holding stdout open, saying nothing. FAKECC_EXIT
# turns that off so the rig's own smoke test can just read the output and stop.
idle() { if [ -n "$FAKECC_EXIT" ]; then exit 0; fi; exec sleep 3600; }
emit "{\"type\":\"system\",\"subtype\":\"init\",\"session_id\":\"$uuid\",\"model\":\"fake\",\"tools\":[]}"
result="{\"type\":\"result\",\"subtype\":\"success\",\"is_error\":false,\"num_turns\":1,\"session_id\":\"$uuid\",\"result\":\"ok\"}"

# say and endturn build a turn whose text names it, so a test can tell WHICH
# turn's answer it received. That is the whole question once turns can be
# delivered out of step with the messages that caused them.
say() { printf '{"type":"assistant","session_id":"%s","message":{"id":"msg_%s","role":"assistant","model":"fake","content":[{"type":"text","text":"%s"}]}}\n' "$uuid" "$1" "$1"; }
endturn() { printf '{"type":"result","subtype":"success","is_error":false,"num_turns":1,"session_id":"%s","result":"%s"}\n' "$uuid" "$1"; }

case "$FAKECC_MODE" in
  wedge)
    # The turn never ends and the process never exits. exec so the thing
    # holding stdout open is the process the harness knows the pid of.
    exec sleep 3600
    ;;
  keepalive)
    i=0
    while [ "$i" -lt "$FAKECC_TICKS" ]; do
      sleep "$FAKECC_TICK_SEC"
      emit '{"type":"keep_alive"}'
      i=$((i+1))
    done
    emit "$result"
    idle
    ;;
  prompt)
    emit "{\"type\":\"assistant\",\"session_id\":\"$uuid\",\"message\":{\"id\":\"msg_fake\",\"role\":\"assistant\",\"model\":\"fake\",\"content\":[{\"type\":\"text\",\"text\":\"answered\"}]}}"
    emit "$result"
    idle
    ;;
  unprompted)
    # A real claude reads the prompt, then answers it.
    IFS= read -r _prompt
    say answered-first
    endturn r-first
    # The turn Claude Code starts on its OWN. When a background Task finishes
    # it injects a <task-notification> into its own conversation and runs a
    # turn on it — no stdin is read first, which is the entire point. The
    # harness reads stdout only while servicing a request it initiated, so
    # nothing is listening when this lands.
    sleep "$FAKECC_UNPROMPTED_DELAY_SEC"
    say answered-unprompted
    endturn r-unprompted
    # Healthy from here on: one turn per line of stdin.
    while IFS= read -r _line; do
      say answered-next
      endturn r-next
    done
    ;;
  context-usage)
    while IFS= read -r line; do
      case "$line" in
        *'"get_context_usage"'*)
          request_id=$(printf '%s' "$line" | sed -n 's/.*"request_id":"\([^"]*\)".*/\1/p')
          printf '{"type":"control_response","response":{"subtype":"success","request_id":"%s","response":{"autoCompactThreshold":%s,"isAutoCompactEnabled":true}}}\n' "$request_id" "$FAKECC_AUTO_COMPACT_THRESHOLD"
          ;;
        *'"control_request"'*) ;;
        *)
          say answered
          endturn r-answered
          ;;
      esac
    done
    ;;
esac
`
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake claude: %v", err)
	}
	return path
}

// canaryUUID is a real Claude Code session UUID shape. isClaudeSessionUUID
// gates --resume on it, so a stand-in id would silently drop the flag and the
// resume canary would pass for the wrong reason.
const canaryUUID = "6a1c9f2e-8b41-4d0a-9f77-2c5e13ab7f40"

// spawnCanary starts the fake through the real spawn path and wires a Harness
// exactly as handleStart does — lifetime reader goroutine included — so the
// turn loop under test sees a genuine subprocess, pipe and reader.
//
// Returns the harness and the waiter for the turn the initial prompt starts.
// The waiter is armed before the write, as handleStart arms it, because a fast
// turn can end before the write call returns.
func spawnCanary(t *testing.T, mode string, idle time.Duration, extraArgs ...string) (*Harness, <-chan struct{}) {
	t.Helper()
	path := fakeClaude(t)
	argvLog := filepath.Join(t.TempDir(), "argv")

	t.Setenv("FAKECC_MODE", mode)
	t.Setenv("FAKECC_UUID", canaryUUID)
	t.Setenv("FAKECC_ARGV_LOG", argvLog)

	cfg := &Config{ClaudePath: path, TurnIdleTimeout: idle}
	h := NewHarness(cfg)
	h.bridgeSessionID = "canary-bridge"
	h.sessionID = canaryUUID

	proc, err := spawnClaudeCode(cfg, canaryUUID, nil, nil, promptFiles{}, extraArgs...)
	if err != nil {
		t.Fatalf("spawn fake claude: %v", err)
	}
	t.Cleanup(func() {
		_ = proc.Kill()
		h.cancel()
	})
	h.proc = proc
	h.events = proc.ReadEvents(h.ctx)
	go h.readStreamJSON(proc, h.events)
	waiter := h.registerTurnWaiter()
	if err := proc.WriteMessage("hello"); err != nil {
		t.Fatalf("write prompt: %v", err)
	}
	return h, waiter
}

// turnEndsWithin waits out one turn and fails if it does not end in the given
// window — the hang this watchdog exists to break. It no longer does the
// reading; the lifetime reader does that, and this only waits.
func turnEndsWithin(t *testing.T, h *Harness, waiter <-chan struct{}, limit time.Duration) {
	t.Helper()
	done := make(chan struct{})
	go func() { h.awaitTurnEnd(waiter); close(done) }()
	select {
	case <-done:
	case <-time.After(limit):
		t.Fatalf("awaitTurnEnd did not return within %s", limit)
	}
}

func idleTimeouts(events []msg.Event) int {
	n := 0
	for _, e := range events {
		if e.Type == msg.EventError && e.Error != nil && e.Error.Code == "TURN_IDLE_TIMEOUT" {
			n++
		}
	}
	return n
}

func hasResult(events []msg.Event) bool {
	for _, e := range events {
		if e.Type == msg.EventResult {
			return true
		}
	}
	return false
}

// pidAlive asks the OS, not the harness: Alive is the wrong instrument for
// "did Kill kill it", because Alive is the harness's own bookkeeping and this
// question is whether that bookkeeping matched reality.
//
// This comment used to give a timing reason — that Alive lags because the spawn
// goroutine delays closing done until the OTel flush window ends. That reason
// is dead twice over on main and must not be restored:
//
//   - 84af6b4 ("Let Alive answer for the process, not for the telemetry
//     receiver") moved close(p.done) to the line after cmd.Wait, ahead of the
//     flush sleep. See the comment on that goroutine in process.go.
//   - spawnCanary passes nil for the receiver, so no process in this file ever
//     had one attached. The cited condition never applied here even before the
//     fix.
//
// Measured on main: after Kill, pidAlive and Alive flip within 0-1µs of each
// other over 10 runs, with a receiver and without. So the old claim that a
// three-second margin separates them is false, and no timing assertion can
// pin the distinction — an ordering case would be scheduling noise. The
// enforcement is structural instead: waitPidGone takes a pid and therefore
// cannot reach .Alive(). Prefer it over calling pidAlive in a wait loop.
func pidAlive(pid int) bool {
	return syscall.Kill(pid, syscall.Signal(0)) == nil
}

// TestCanaryWatchdogKillsARealWedgedProcess is the reported bug, reproduced
// against a live subprocess rather than a stubbed channel: stream-json goes
// silent while `claude` keeps running. Asserts all three things the watchdog
// promises — the turn ends, the stall is reported, and the wedged process is
// actually gone.
func TestCanaryWatchdogKillsARealWedgedProcess(t *testing.T) {
	get, restore := swapEmit()
	defer restore()

	h, waiter := spawnCanary(t, "wedge", 2*time.Second)
	pid := h.proc.cmd.Process.Pid
	if !pidAlive(pid) {
		t.Fatal("fake claude was not running at the start of the turn")
	}

	turnEndsWithin(t, h, waiter, 20*time.Second)

	if n := idleTimeouts(get()); n != 1 {
		t.Fatalf("expected exactly one TURN_IDLE_TIMEOUT, got %d", n)
	}
	// Kill is asynchronous at the OS level; give the signal a moment to land.
	// Through waitPidGone rather than a local loop, so the OS stays the
	// authority on "did the watchdog's Kill land" by signature, not by comment.
	waitPidGone(t, "the wedged process the watchdog killed", pid, 5*time.Second)
}

// TestCanaryWatchdogSparesATurnSendingKeepAlives is the other half of the
// contract, and the one no unit test could see: Claude Code's keep_alive is a
// liveness ping, so a turn sending them is the opposite of wedged. The turn
// must run to its result untouched.
func TestCanaryWatchdogSparesATurnSendingKeepAlives(t *testing.T) {
	get, restore := swapEmit()
	defer restore()

	t.Setenv("FAKECC_TICKS", "6")
	t.Setenv("FAKECC_TICK_SEC", "1")
	h, waiter := spawnCanary(t, "keepalive", 2*time.Second)
	pid := h.proc.cmd.Process.Pid

	turnEndsWithin(t, h, waiter, 30*time.Second)

	events := get()
	if n := idleTimeouts(events); n != 0 {
		t.Fatalf("a turn pinging keep_alive every second was killed by the %s watchdog (%d TURN_IDLE_TIMEOUT)", 2*time.Second, n)
	}
	if !hasResult(events) {
		t.Fatal("expected the turn to end on its result event")
	}
	if !pidAlive(pid) {
		t.Fatalf("process %d was killed during a live turn", pid)
	}
}

// TestCanaryWedgedTurnRespawnsWithResume pins the claim the watchdog's comment
// makes about the work not being lost: after the kill, the next message
// respawns via --resume against the UUID CC minted, and that turn completes.
func TestCanaryWedgedTurnRespawnsWithResume(t *testing.T) {
	_, restore := swapEmit()
	defer restore()

	path := fakeClaude(t)
	argvLog := filepath.Join(t.TempDir(), "argv")
	t.Setenv("FAKECC_MODE", "wedge")
	t.Setenv("FAKECC_UUID", canaryUUID)
	t.Setenv("FAKECC_ARGV_LOG", argvLog)

	cfg := &Config{ClaudePath: path, TurnIdleTimeout: 2 * time.Second}
	h := NewHarness(cfg)
	t.Cleanup(func() {
		if h.proc != nil {
			_ = h.proc.Kill()
		}
		h.cancel()
	})

	if err := h.handleStart(StartParams{
		BridgeSessionID: "canary-bridge",
		SessionID:       "canary-bridge",
		Prompt:          "hello",
	}); err != nil {
		t.Fatalf("handleStart: %v", err)
	}
	// handleStart drains the wedged turn inline; the watchdog is what let it
	// return at all.
	firstPID := h.proc.cmd.Process.Pid
	waitPidGone(t, "the first process the watchdog killed", firstPID, 5*time.Second)
	if h.sessionID != canaryUUID {
		t.Fatalf("harness did not adopt the UUID from init: %q", h.sessionID)
	}
	// handleMessage branches on CCProcess.Alive, not on the pid, so waiting for
	// the pid above is not enough: Alive goes false when the spawn goroutine's
	// cmd.Wait returns and closes done, which is a different goroutine from the
	// one that just watched the pid disappear. The gap is a scheduling hop —
	// measured at 0-1µs, not the flush window an earlier comment here claimed —
	// but it is the condition handleMessage actually reads, so wait on it.
	// This is the one .Alive() call in this file that is asking the right
	// question: has the harness noticed yet, so a respawn will happen.
	aliveDeadline := time.Now().Add(5 * time.Second)
	for h.proc.Alive() && time.Now().Before(aliveDeadline) {
		time.Sleep(50 * time.Millisecond)
	}

	// The next message must respawn. Point the fake at a healthy turn so the
	// only thing under test is the respawn itself.
	t.Setenv("FAKECC_MODE", "prompt")
	if err := h.handleMessage(MessageParams{Content: "still there?"}); err != nil {
		t.Fatalf("handleMessage after a wedged turn: %v", err)
	}

	argv, err := os.ReadFile(argvLog)
	if err != nil {
		t.Fatalf("read argv log: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(argv)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected two spawns, got %d: %q", len(lines), lines)
	}
	if strings.Contains(lines[0], "--resume") {
		t.Fatalf("the cold start should not have resumed: %q", lines[0])
	}
	if !strings.Contains(lines[1], "--resume "+canaryUUID) {
		t.Fatalf("respawn did not --resume the minted UUID: %q", lines[1])
	}
}

// TestFakeClaudeIsRunnable guards the rig itself. Every canary below reads a
// failure to launch as a behavioral result, so a fake that cannot execute on
// this host would turn the whole file green for the wrong reason.
func TestFakeClaudeIsRunnable(t *testing.T) {
	path := fakeClaude(t)
	cmd := exec.Command(path)
	cmd.Env = append(os.Environ(),
		"FAKECC_MODE=prompt",
		"FAKECC_UUID="+canaryUUID,
		"FAKECC_ARGV_LOG="+filepath.Join(t.TempDir(), "argv"),
		"FAKECC_EXIT=1",
	)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("fake claude is not runnable on this host: %v", err)
	}
	if !strings.Contains(string(out), `"subtype":"init"`) {
		t.Fatalf("fake claude did not announce a session: %q", out)
	}
}
