package main

import (
	"bytes"
	"fmt"
	"log"
	"os"
	"regexp"
	"strings"

	"github.com/kayushkin/llm-bridge/msg"
)

// Claude Code gives a message from another conversation on the same machine to
// its receiver as a prompt, in a tag that names the sender's socket and the
// sender's title:
//
//	<cross-session-message from="uds:/tmp/cc-socks/4242.sock" from-name="Spring fair" …>
//
// The socket is named for the process that listens on it.
var sessionMessage = regexp.MustCompile(`^\s*<cross-session-message from="uds:[^"]*/(\d+)\.sock"(?: from-name="([^"]*)")?`)

// bridgeSessionVariable is the variable the bridge names a session's own
// processes by.
const bridgeSessionVariable = "LLM_BRIDGE_SESSION_ID"

// nameSenderOfSessionMessage records which bridge session wrote a prompt that
// is another conversation's message. Without it the receiver's chat has only
// the sender's title, which is nothing to link to and not its alone.
//
// It reads the sending process's environment, which Linux shows to the same
// user and macOS does not. A sender that has ended, or that the bridge did not
// start, stays unnamed.
func nameSenderOfSessionMessage(ev *msg.Event) {
	from := sessionMessage.FindStringSubmatch(ev.Result.Text)
	if from == nil {
		return
	}
	environment, err := os.ReadFile(fmt.Sprintf("/proc/%s/environ", from[1]))
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("[claudecode] could not read which session process %s is: %v", from[1], err)
		}
		return
	}
	for _, variable := range bytes.Split(environment, []byte{0}) {
		if id, is := strings.CutPrefix(string(variable), bridgeSessionVariable+"="); is && id != "" {
			ev.SenderSessionID, ev.SenderSessionDisplayName = id, from[2]
			return
		}
	}
}
