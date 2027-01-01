package main

import (
	"os"
	"os/signal"
	"syscall"
	"testing"
	"time"
)

// The bridge stops a turn with SIGINT, and one process serves many turns. The
// loop used to read a single signal and return, so the first interrupt worked
// and every later one was swallowed: the bridge showed the session paused while
// Claude Code carried on with the turn. SIGTERM after an interrupt was lost the
// same way. These cases send this process real signals.

func sendSignalToSelf(t *testing.T, sig syscall.Signal) {
	t.Helper()
	if err := syscall.Kill(os.Getpid(), sig); err != nil {
		t.Fatalf("send %v: %v", sig, err)
	}
}

func awaitCall(t *testing.T, calls <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-calls:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s never happened", what)
	}
}

func TestEveryInterruptReachesClaudeCodeAndSIGTERMStillEndsTheProcess(t *testing.T) {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(signals)

	interrupts := make(chan struct{}, 8)
	shutdowns := make(chan struct{}, 8)
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		obeyStopSignals(signals,
			func() { interrupts <- struct{}{} },
			func() { shutdowns <- struct{}{} })
	}()

	sendSignalToSelf(t, syscall.SIGINT)
	awaitCall(t, interrupts, "the first interrupt")
	sendSignalToSelf(t, syscall.SIGINT)
	awaitCall(t, interrupts, "the second interrupt")
	sendSignalToSelf(t, syscall.SIGINT)
	awaitCall(t, interrupts, "the third interrupt")
	if len(shutdowns) != 0 {
		t.Fatal("an interrupt shut the session down; it must only stop the turn")
	}

	sendSignalToSelf(t, syscall.SIGTERM)
	awaitCall(t, shutdowns, "the shutdown after three interrupts")
	awaitCall(t, returned, "the return after SIGTERM")
	if len(interrupts) != 0 {
		t.Errorf("SIGTERM was also read as an interrupt")
	}
}
