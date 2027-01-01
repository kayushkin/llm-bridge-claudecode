package main

import (
	"log"
	"os"
	"syscall"
)

// obeyStopSignals carries out the bridge's two stop signals until the session
// ends. SIGINT stops the running turn and leaves Claude Code alive for the next
// message, so it can arrive any number of times in one process. SIGTERM ends
// the session, and returns.
func obeyStopSignals(signals <-chan os.Signal, interruptTurn, shutDownSession func()) {
	for sig := range signals {
		if sig == syscall.SIGINT {
			log.Printf("received %v, interrupting the running turn", sig)
			interruptTurn()
			continue
		}
		log.Printf("received %v, shutting down", sig)
		shutDownSession()
		return
	}
}
