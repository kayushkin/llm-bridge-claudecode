package main

import (
	"fmt"
	"os/exec"
	"runtime"
	"testing"
	"time"
)

func TestAMessageFromAnotherConversationNamesItsSession(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("only Linux shows another process's environment")
	}
	running := func(environment ...string) int {
		sender := exec.Command("sleep", "60")
		sender.Env = environment
		if err := sender.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = sender.Process.Kill(); _ = sender.Wait() })
		return sender.Process.Pid
	}
	bridged := running("HOME=/nowhere", "LLM_BRIDGE_SESSION_ID=br_sender")
	message := func(pid int) string {
		return fmt.Sprintf("<cross-session-message from=\"uds:/tmp/cc-socks/%d.sock\" from-name=\"Spring fair\" from-mode=\"default\">\nThe tables are booked.\n</cross-session-message>", pid)
	}
	for name, check := range map[string]struct{ prompt, id, title string }{
		"a session the bridge started":     {message(bridged), "br_sender", "Spring fair"},
		"a conversation it did not start":  {message(running("HOME=/nowhere")), "", ""},
		"a process that has ended":         {message(1 << 30), "", ""},
		"a prompt that quotes the message": {"What is this? " + message(bridged), "", ""},
		"an ordinary prompt":               {"Book the tables.", "", ""},
	} {
		ev, ok := translateUserPrompt(map[string]string{"prompt": check.prompt}, time.Now())
		if !ok || ev.Result.Text != check.prompt {
			t.Fatalf("%s: the prompt was not passed on as it is", name)
		}
		if ev.SenderSessionID != check.id || ev.SenderSessionDisplayName != check.title {
			t.Errorf("%s: sender = %q %q, want %q %q", name, ev.SenderSessionID, ev.SenderSessionDisplayName, check.id, check.title)
		}
	}
}
