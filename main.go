package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/kayushkin/llm-bridge/msg"
	"github.com/kayushkin/llm-bridge/ndjson"
)

const version = "0.1.0"

// emitMu guards stdout writes so concurrent goroutines don't interleave JSON lines.
var emitMu sync.Mutex

// execClaudePTY replaces this process with the upstream `claude` CLI so
// the inherited pseudoterminal is wired straight to its native TUI. The
// caller (llm-bridge-server.StartProcessPTY) already set ANTHROPIC_API_KEY
// (or whichever credential the harness's auth path provides), and the cwd
// is honored from the parent. We deliberately pass no flags: no
// --input-format, no --output-format — the user wants the unmodified
// claude experience.
func execClaudePTY() {
	cfg := loadConfig()
	bin, err := exec.LookPath(cfg.ClaudePath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "llm-bridge-claudecode pty: claude binary not found at %q: %v\n", cfg.ClaudePath, err)
		os.Exit(127)
	}

	args := append([]string{bin}, ptyArguments(os.Getenv("LLMBRIDGE_PTY_MODEL"), os.Getenv("LLMBRIDGE_PTY_RESUME_ID"))...)
	if id := os.Getenv("LLMBRIDGE_PTY_RESUME_ID"); id != "" {
		st, err := OpenState(DefaultStatePath())
		if err != nil {
			// Not fatal: transcriptWorkingDir falls back to walking the
			// projects tree when it has no state.db. It is still worth saying,
			// because the walk only covers conversations this harness has not
			// recorded, so a lost state.db makes a not-found answer likelier.
			fmt.Fprintf(os.Stderr, "llm-bridge-claudecode pty: open state %q for resume %s: %v; falling back to a transcript scan\n", DefaultStatePath(), id, err)
			st = nil
		} else {
			defer st.Close()
		}
		changeToResumeDirectory(os.Stderr, id, func(uuid string) (string, bool) {
			return transcriptWorkingDir(st, uuid)
		}, os.Chdir)
	}
	if err := syscall.Exec(bin, args, os.Environ()); err != nil {
		fmt.Fprintf(os.Stderr, "llm-bridge-claudecode pty: exec %s: %v\n", bin, err)
		os.Exit(127)
	}
}

// ptyArguments are claude's arguments in pty mode: --model with the session's
// model, and --resume with its conversation. The directory change in
// execClaudePTY only makes that conversation findable; without --resume,
// claude opens a blank one there, writes it to a new file, and the pty
// sidecar, which tails the resumed conversation's file, reports nothing.
// Without --model it ran on its own default instead of the session's. An id
// that is not a session uuid gets no --resume, matching the diagnostic
// changeToResumeDirectory writes for it.
func ptyArguments(model, resumeID string) []string {
	var args []string
	if model != "" {
		args = append(args, "--model", model)
	}
	if isClaudeSessionUUID(resumeID) {
		args = append(args, "--resume", resumeID)
	}
	return args
}

// changeToResumeDirectory moves the process into the directory a resumed
// conversation was created in, and writes a diagnostic to diagnostics on every
// path where it cannot.
//
// Claude Code finds a conversation only from the directory it was created in
// (transcript.go), and in pty mode there is no start-params handshake to carry
// a working directory — the resume id arrives as an env var and the cwd is
// whatever bridge-server gave this process. Without this move, a pty resume of
// any conversation created under a different directory opens a blank session
// instead of the one the user asked for.
//
// Every failure here produces that same blank session, so every failure says
// so. It used to say nothing: the not-found branch had no diagnostic at all,
// and the user got a working, empty Claude Code somewhere else with nothing
// anywhere explaining why. The other pty-resume caller (handler.go) can afford
// silence because it keeps its configured directory and Claude Code then aborts
// loudly with "No conversation found with session ID"; this caller has no
// configured directory to keep, only whatever it inherited.
//
// It is a separate function because execClaudePTY ends in syscall.Exec and can
// never be called from a test. lookUpWorkingDir and changeDirectory are
// parameters for the same reason: a test can then reach every branch without a
// state database, a transcript on disk, or moving the test process itself.
func changeToResumeDirectory(
	diagnostics io.Writer,
	resumeID string,
	lookUpWorkingDir func(uuid string) (string, bool),
	changeDirectory func(dir string) error,
) {
	// An unset resume id is the ordinary launch path, not a failure, and must
	// stay quiet. The caller filters it out; this is the guard for anyone else.
	if resumeID == "" {
		return
	}
	if !isClaudeSessionUUID(resumeID) {
		fmt.Fprintf(diagnostics, "llm-bridge-claudecode pty: resume id %q is not a Claude Code session uuid; execing claude in the inherited directory, which opens a blank session\n", resumeID)
		return
	}
	dir, found := lookUpWorkingDir(resumeID)
	if !found {
		fmt.Fprintf(diagnostics, "llm-bridge-claudecode pty: no working directory recorded for resume %s; execing claude in the inherited directory, which opens a blank session unless the conversation was created there\n", resumeID)
		return
	}
	if err := changeDirectory(dir); err != nil {
		fmt.Fprintf(diagnostics, "llm-bridge-claudecode pty: chdir %q for resume %s: %v\n", dir, resumeID, err)
	}
}

// emitEvent writes a canonical msg.Event as a single NDJSON line to stdout.
// It is a package var (not a plain func) so tests can swap the sink and
// capture what the harness emits without touching real stdout.
var emitEvent = func(ev any) {
	emitMu.Lock()
	defer emitMu.Unlock()

	data, err := json.Marshal(ev)
	if err != nil {
		log.Printf("failed to marshal event: %v", err)
		return
	}
	data = append(data, '\n')
	os.Stdout.Write(data)
}

// runChangedSince parses -changed-since's one argument, runs discover and
// prints the sessions as one JSON array, as -discover does.
func runChangedSince(args []string, discover func(time.Time) ([]msg.StoredSession, error)) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "-changed-since: one RFC 3339 time is required")
		return 2
	}
	since, err := time.Parse(time.RFC3339Nano, args[0])
	if err != nil {
		fmt.Fprintf(os.Stderr, "-changed-since: %v\n", err)
		return 2
	}
	sessions, err := discover(since)
	if err != nil {
		fmt.Fprintf(os.Stderr, "-changed-since: %v\n", err)
		return 1
	}
	if err := json.NewEncoder(os.Stdout).Encode(sessions); err != nil {
		fmt.Fprintf(os.Stderr, "-changed-since: %v\n", err)
		return 1
	}
	return 0
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "-version" {
		fmt.Println(version)
		os.Exit(0)
	}

	// PTY mode hand-off. llm-bridge-server's StartProcessPTY launches us
	// inside a pseudoterminal with LLMBRIDGE_PTY_MODE=1; the contract is
	// that we exec into the upstream `claude` CLI so the pty fd connects
	// directly to its TUI. The harness wrapper has nothing to do in pty
	// mode — there's no msg.Event translation, no JSON-RPC channel.
	if os.Getenv("LLMBRIDGE_PTY_MODE") == "1" {
		execClaudePTY()
		return
	}

	// OTel-sidecar mode. PTY sessions exec straight into claude with no Go
	// process left to host an in-process OTLP receiver. bridge-server
	// spawns this sidecar before launching the PTY child so claude's
	// telemetry has somewhere to land. See sidecar.go.
	if len(os.Args) > 1 && os.Args[1] == "-otel-sidecar" {
		runOTelSidecar()
		return
	}

	// -oneshot runs a stateless single-turn call on the Claude Code
	// subscription login. Reads a msg.OneShotRequest JSON from stdin, writes
	// a msg.OneShotResponse JSON to stdout, and exits. No session, no events.
	// See oneshot.go for the contract and its credential-ambiguity refusals.
	if len(os.Args) > 1 && os.Args[1] == "-oneshot" {
		os.Exit(runOneShot())
	}

	// -models: the models Claude Code offers here and their efforts. See
	// models.go.
	if len(os.Args) > 1 && os.Args[1] == "-models" {
		os.Exit(runModels(os.Stdout, os.Stderr))
	}

	if len(os.Args) > 1 && os.Args[1] == "-discover" {
		project := ""
		if len(os.Args) > 2 {
			project = os.Args[2]
		}
		sessions, err := discoverSessions(project)
		if err != nil {
			fmt.Fprintf(os.Stderr, "discover: %v\n", err)
			os.Exit(1)
		}
		json.NewEncoder(os.Stdout).Encode(sessions)
		os.Exit(0)
	}

	// -changed-since <RFC3339 time>: the sessions whose transcript changed
	// after that time, in -discover's shape. See discover.go.
	if len(os.Args) > 1 && os.Args[1] == "-changed-since" {
		os.Exit(runChangedSince(os.Args[2:], discoverSessionsChangedSince))
	}

	if len(os.Args) > 2 && os.Args[1] == "-import-history" {
		sessionID := os.Args[2]
		path := ""
		if len(os.Args) > 3 {
			path = os.Args[3]
		} else {
			// Resolve sessionID against state.db first: it may be a
			// bridge_session_id (look up its latest rollout) or a harness
			// UUID that was cold-imported as a synthetic single-rollout
			// session (bridge_session_id == harness UUID).
			if st, err := OpenState(DefaultStatePath()); err == nil {
				if rs, err := st.ListRollouts(sessionID); err == nil && len(rs) > 0 {
					path = rs[len(rs)-1].RolloutPath
					if path == "" {
						path = findRolloutForUUID(rs[len(rs)-1].HarnessSessionID)
					}
				}
				st.Close()
			}
			// Fall through to a direct filesystem walk for harness UUIDs
			// that aren't in state.db at all (legacy CC sessions, or
			// brand-new files not yet cold-imported).
			if path == "" {
				path = findRolloutForUUID(sessionID)
			}
		}
		if path == "" {
			// Idempotent no-op: a session id that resolves to no rollout on
			// disk emits no events and exits 0. Mirrors -discover returning
			// an empty array, and matches the conformance import contract
			// (exit 0 = handled, exit 2 = unimplemented).
			fmt.Fprintf(os.Stderr, "import-history: session not found: %s (no-op)\n", sessionID)
			os.Exit(0)
		}
		if err := importHistory(sessionID, path); err != nil {
			fmt.Fprintf(os.Stderr, "import-history: %v\n", err)
			os.Exit(1)
		}
		os.Exit(0)
	}

	// Commands llm-bridge-server uses to archive old conversations and put
	// them back before a resume. See conversation_archive.go and, for
	// -rebuild-conversation, conversation_rebuild.go.
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "-conversation-status":
			os.Exit(runConversationStatus(os.Args[2:], os.Stdout, os.Stderr))
		case "-archive-candidates":
			os.Exit(runArchiveCandidates(os.Args[2:], os.Stdout, os.Stderr))
		case "-export-conversation":
			os.Exit(runExportConversation(os.Args[2:], os.Stdout, os.Stderr))
		case "-remove-conversation":
			os.Exit(runRemoveConversation(os.Args[2:], os.Stdout, os.Stderr))
		case "-restore-conversation":
			os.Exit(runRestoreConversation(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
		case "-rebuild-conversation":
			os.Exit(runRebuildConversation(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
		}
	}

	log.SetOutput(os.Stderr)
	log.SetPrefix("[llm-bridge-claudecode] ")

	cfg := loadConfig()
	h := NewHarness(cfg)

	// Open state.db once and orphan any pending WAL rows from a prior crash
	// before the JSON-RPC read loop begins. Failure here is fatal — without
	// state.db the chain contract silently regresses to in-memory IDs.
	if err := h.openStateAndRecover(); err != nil {
		log.Fatalf("open state.db: %v", err)
	}

	// Handle signals for graceful shutdown.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		sig := <-sigs
		log.Printf("received %v, shutting down", sig)
		if sig == syscall.SIGINT {
			h.Interrupt()
		} else {
			h.Shutdown()
			os.Exit(0)
		}
	}()

	// Read JSON-RPC requests from llm-bridge on stdin. ndjson.ReadLine carries
	// no practical line cap and reports an oversized line as its own error, so a
	// single large request (a pasted image, a large tool result) no longer looks
	// like a closed stdin and kills the session — the failure mode of the old
	// bufio.Scanner, whose over-cap line ended the scan indistinguishably from EOF.
	reader := bufio.NewReader(os.Stdin)

	// Methods that must NOT block the read loop. Without this, a long-running
	// turn (handleMessage → drainUntilResult) holds the dispatcher and any
	// mid-session control (set_model, interrupt) goes to the OS pipe buffer
	// unread. Handler-internal locking (proc mutex) keeps these safe to run
	// concurrently with whatever the read loop is doing on its own goroutine.
	asyncMethods := map[string]bool{
		"set_model": true,
		"control":   true,
	}

	for {
		line, readErr := ndjson.ReadLine(reader, ndjson.MaxLineBytes)
		if errors.Is(readErr, ndjson.ErrLineTooLong) {
			log.Printf("dropping request line above %d bytes; session continues", ndjson.MaxLineBytes)
			continue
		}
		if len(line) == 0 {
			if readErr != nil {
				if !errors.Is(readErr, io.EOF) {
					log.Printf("stdin read error: %v", readErr)
				}
				break // io.EOF or a read error with no trailing data
			}
			continue // blank line between requests
		}

		var req Request
		if err := json.Unmarshal(line, &req); err != nil {
			log.Printf("invalid request: %v (line: %s)", err, string(line))
			continue
		}

		log.Printf("request: method=%s", req.Method)
		// config:<json> wraps mid-session control subtypes (set_model,
		// interrupt) — route the whole prefix to the async path.
		isAsync := asyncMethods[req.Method] || strings.HasPrefix(req.Method, "config:")
		if isAsync {
			go func(r Request) {
				if err := h.HandleRequest(r); err != nil {
					log.Printf("handler error: method=%s err=%v", r.Method, err)
				}
			}(req)
			continue
		}
		if err := h.HandleRequest(req); err != nil {
			log.Printf("handler error: method=%s err=%v", req.Method, err)
		}
	}

	// stdin closed — llm-bridge is done with us.
	log.Printf("stdin closed, shutting down")
	h.Shutdown()
}
