package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kayushkin/llm-bridge/identity"
	"github.com/kayushkin/llm-bridge/msg"
)

// translateCanonicalPermissionMode maps canonical bridge mode values to
// Claude Code's --permission-mode flag values. Any unrecognized value
// passes through unchanged so direct CC-vocab callers (using acceptEdits /
// dontAsk / etc.) keep working without modification. Empty input returns
// empty so the caller can decide whether to default.
//
// The bridge prehook is the universal gate — for every mode except `plan`,
// we want CC running with maximum native permission so the prehook's
// allow/deny is the sole decision point. `plan` is the exception: it has
// a native CC analog that filters the tool surface CC offers to the
// model, defense-in-depth on top of the prehook's planning-whitelist.
func translateCanonicalPermissionMode(m string) string {
	switch m {
	case msg.PermissionModeAsk:
		return "default"
	case msg.PermissionModeAuto:
		return "auto"
	case msg.PermissionModeBypass:
		return "bypassPermissions"
	case msg.PermissionModePlan:
		// CC native plan mode — filters CC's tool surface to planning
		// tools, prevents CC from spawning shell/edit calls in the first
		// place. The bridge prehook adds a second-line whitelist check.
		return "plan"
	case msg.PermissionModeBlockAll,
		msg.PermissionModeRead,
		msg.PermissionModeAskAll,
		msg.PermissionModeCustom:
		// All bridge-side gating modes. Run CC as `bypassPermissions` so
		// CC never short-circuits with its own prompts — the prehook's
		// allow/deny is the sole gate. Block All denies everything,
		// Read denies writes, Ask All parks every call, Custom runs
		// permission-store rules.
		return "bypassPermissions"
	}
	return m
}

// Request is the JSON-RPC request format from llm-bridge.
type Request struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

// StartParams are the parameters for the "start" method.
type StartParams struct {
	// BridgeSessionID is the routing/storage id from bridge-server. Stable
	// across resumes and forks. New code reads this; legacy SessionID is the
	// fallback for older bridge-server binaries that haven't been rebuilt.
	BridgeSessionID string `json:"bridge_session_id,omitempty"`

	// HarnessSessionID is the harness-internal id (Claude Code session UUID).
	// New code passes this on Resume/Fork; --resume reads from here.
	HarnessSessionID string `json:"harness_session_id,omitempty"`

	// SessionID historically meant either the bridge_id (fresh start) or the
	// harness_id (resume). Kept for backward compatibility — when Resume is
	// true it carries the Claude Code session UUID to --resume against.
	SessionID   string `json:"session_id,omitempty"`
	DisplayName string `json:"display_name"`
	AgentID     string `json:"agent_id"`
	Prompt      string `json:"prompt"`
	// Blocks is the multimodal alternative to Prompt: a canonical content-block
	// array (text, image, document, audio, video) for the initial user message.
	// Mutually exclusive with Prompt — setting both returns an error.
	Blocks       []msg.ContentBlock `json:"blocks,omitempty"`
	Resume       bool               `json:"resume"`
	Fork         string             `json:"fork"`
	AutoApprove  *bool              `json:"auto_approve,omitempty"`  // nil = true (default), false = restricted mode
	AllowedTools []string           `json:"allowed_tools,omitempty"` // tools to allow when auto_approve is false
	WorkDir      string             `json:"work_dir,omitempty"`      // working directory for resumed sessions
	// MissedMessages is what the chat said elsewhere while the conversation
	// being resumed was away. It goes into the conversation before anything
	// else, without a turn. See missed_messages.go.
	MissedMessages string `json:"missed_messages,omitempty"`

	// Claude Code CLI flags (start-time)
	Model              string   `json:"model,omitempty"`                // --model: the model this session runs on; overrides the CLAUDE_MODEL default
	SystemPrompt       string   `json:"system_prompt,omitempty"`        // --system-prompt: replace default system prompt
	AppendSystemPrompt string   `json:"append_system_prompt,omitempty"` // --append-system-prompt: append to default system prompt
	AddDirs            []string `json:"add_dirs,omitempty"`             // --add-dir: additional directories for tool access
	MCPConfig          string   `json:"mcp_config,omitempty"`           // --mcp-config: MCP server config JSON file path
	JSONSchema         string   `json:"json_schema,omitempty"`          // --json-schema: structured output validation schema
	FallbackModel      string   `json:"fallback_model,omitempty"`       // --fallback-model: auto-fallback model on overload
	PermissionMode     string   `json:"permission_mode,omitempty"`      // --permission-mode: acceptEdits/auto/bypassPermissions/default/dontAsk/plan
	Worktree           string   `json:"worktree,omitempty"`             // --worktree: git worktree isolation (name or "true" for auto)
	Betas              []string `json:"betas,omitempty"`                // --betas: beta API feature opt-in flags

	// Additional Claude Code CLI flags
	Effort                 string          `json:"effort,omitempty"`                   // --effort: reasoning effort (low/medium/high/xhigh/max)
	ServiceTier            string          `json:"service_tier,omitempty"`             // --settings fastMode: "fast", or empty for standard speed
	MaxBudgetUSD           float64         `json:"max_budget_usd,omitempty"`           // --max-budget-usd: per-session cost cap
	DisabledTools          []string        `json:"disabled_tools,omitempty"`           // --disallowed-tools=<name>, one per name: built-in tools Claude Code must not offer
	Tools                  []string        `json:"tools,omitempty"`                    // --tools=<a,b>: the only built-in tools Claude Code may offer; [] offers none, absent offers its default set
	DisableSlashCommands   bool            `json:"disable_slash_commands,omitempty"`   // --disable-slash-commands
	NoSessionPersistence   bool            `json:"no_session_persistence,omitempty"`   // --no-session-persistence: ephemeral session
	IncludePartialMessages bool            `json:"include_partial_messages,omitempty"` // --include-partial-messages: finer streaming
	IncludeHookEvents      bool            `json:"include_hook_events,omitempty"`      // --include-hook-events: emit hook lifecycle events
	ReplayUserMessages     bool            `json:"replay_user_messages,omitempty"`     // --replay-user-messages: echo user msgs on stdout
	Settings               string          `json:"settings,omitempty"`                 // --settings: path or inline JSON
	SettingSources         []string        `json:"setting_sources,omitempty"`          // --setting-sources: comma-joined (user,project,local)
	StrictMCPConfig        bool            `json:"strict_mcp_config,omitempty"`        // --strict-mcp-config: only use --mcp-config
	PluginDirs             []string        `json:"plugin_dirs,omitempty"`              // --plugin-dir: repeatable plugin directories
	Bare                   bool            `json:"bare,omitempty"`                     // --bare: minimal mode (skip hooks/LSP/memory/etc)
	Agent                  string          `json:"agent,omitempty"`                    // --agent: select a configured CC agent
	Agents                 json.RawMessage `json:"agents,omitempty"`                   // --agents: inline JSON agent definitions
	Brief                  bool            `json:"brief,omitempty"`                    // --brief: enable SendUserMessage tool
	Files                  []string        `json:"files,omitempty"`                    // --file: file_id:relative_path entries
	Continue               bool            `json:"continue,omitempty"`                 // --continue: resume most recent conversation in cwd
	FromPR                 string          `json:"from_pr,omitempty"`                  // --from-pr: resume session linked to PR
	SessionIDOverride      string          `json:"session_id_override,omitempty"`      // --session-id: caller-supplied UUID (must be valid UUID)
	Debug                  string          `json:"debug,omitempty"`                    // --debug: optional filter (e.g. "api,hooks")
	DebugFile              string          `json:"debug_file,omitempty"`               // --debug-file: write debug logs to path
}

// MessageParams are the parameters for the "message" method.
type MessageParams struct {
	Content string `json:"content"`
	// Blocks is the multimodal alternative to Content: a canonical content-block
	// array (text, image, document, audio, video). Mutually exclusive with
	// Content — setting both returns an error.
	Blocks []msg.ContentBlock `json:"blocks,omitempty"`
}

// CompactParams are the parameters for the "compact" method.
type CompactParams struct {
	Summary string `json:"summary"`
}

// SetModelParams are the parameters for the "set_model" method.
type SetModelParams struct {
	Model string `json:"model"`
}

// ControlParams is a generic control_request pass-through.
// Subtype identifies the command; Payload carries any additional fields.
type ControlParams struct {
	Subtype string         `json:"subtype"`
	Payload map[string]any `json:"payload,omitempty"`
}

// Harness holds the runtime state for a single harness session.
type Harness struct {
	cfg             *Config
	proc            *CCProcess
	events          <-chan json.RawMessage // single reader for the process lifetime
	bridgeSessionID string                 // bridge-server's stable session id; stamped on every emitted event
	sessionID       string                 // harness session id (Claude Code session UUID after init)
	workDir         string                 // persisted across respawns (for resumed sessions)
	autoApprove     *bool                  // persisted across respawns
	allowedTools    []string               // persisted across respawns
	disabledTools   []string               // start's disabled_tools, persisted across respawns
	// builtInToolAllowList is start's tools, persisted across respawns. nil
	// means the start sent none and Claude Code offers its default set; an
	// empty, non-nil list means no built-in tool at all. A respawn that
	// dropped it would hand a restricted session every default tool.
	builtInToolAllowList []string

	// Start-time prompt flags persisted across respawns so they can be
	// surfaced in SessionInfo after every init (CC never echoes them back).
	systemPrompt       string
	appendSystemPrompt string

	// model is the session's own model choice — from the start params, or
	// from a later set_model. Persisted across respawns because --model is a
	// spawn-time flag: without it a resumed session would silently fall back
	// to the process-wide CLAUDE_MODEL default and change model mid-chat.
	model string

	// effort is the session's reasoning effort — from the start params, or from
	// a later live change (apply_flag_settings). Persisted across respawns for
	// the same reason as model: --effort is how a new process learns it, and
	// handleResume passes no effort of its own.
	effort string

	// serviceTier is the session's speed, "" for standard, persisted across
	// respawns for the same reason. See fast_mode.go.
	serviceTier string

	// sessionInfo is the last SessionInfo emitted, kept so the effort Claude
	// Code reports after init or after a change goes out on a copy of it
	// (reported_effort.go) — the server replaces the stored info wholesale.
	// Read and written only by the event loop.
	sessionInfo *msg.SessionInfo

	// settings and permissionMode are the session's permission gate, and they
	// are persisted for the same reason as model: both are spawn-time flags,
	// so a respawn that does not carry them starts an UNGATED process.
	//
	// settings is bridge-server's --settings payload, which is what installs
	// the PreToolUse hook. permissionMode is the caller's --permission-mode.
	// Losing settings removes the hook; losing permissionMode drops the spawn
	// onto the bypassPermissions default below. A session started block_all,
	// read, ask_all or plan therefore came back unrestricted and with no gate
	// at all — and respawn is a routine path, reached by this file's own idle
	// watchdog. Read these, never params, when building the spawn args.
	settings       string
	permissionMode string

	// missed is the start's missed_messages. See missed_messages.go.
	missed missedMessages

	// state is the per-bridge persistent chain (sessions/rollouts/wal).
	// Opened once at boot via openStateAndRecover.
	state *State

	// tracker maps Claude Code's per-message ids (am.ID from the
	// stream-json assistant_message events) to canonical bridge
	// message_ids. The adapter pre-stamps Event.MessageID so bridge-server
	// can stop owning the assignAssistantID logic (Phase III.B). Lazy:
	// constructed on first event needing it because bridgeSessionID isn't
	// known at NewHarness() time — it arrives via the JSON-RPC start
	// request. See identity_store.go.
	tracker *identity.Tracker

	// pendingWALID/Intent/Parent track an in-flight chain rotation. handleStart
	// (cold-start) opens a WAL row before spawning CC; drainUntilResult commits
	// it once CC's system:init event delivers the new session UUID. Cleared on
	// commit or on orphan (process died before init).
	pendingWALID  int64
	pendingIntent string // 'start' | 'fork' (children 2 + 4)
	pendingParent string // parent harness id when intent='fork'

	agg UsageAggregator
	// subagents completes the events of the subagents Claude Code runs inside
	// this process. See subagent_stream.go.
	subagents subagentStream
	ctx       context.Context
	cancel    context.CancelFunc

	// Assistant-text recovery. In -p mode each model text segment arrives on
	// both stream-json (authoritative) and OTel (source=otel copy). emit
	// forwards the stream-json copy and buffers the OTel copy; at turn end
	// flushRecoveredAssistant surfaces every buffered segment whose text
	// stream-json did NOT deliver — recovering a final message stream-json
	// dropped, without duplicating on the healthy path. Guarded by turnMu.
	//
	// Per SEGMENT, not per turn. This used to be one bool, "stream-json said
	// something this turn", and the buffer was thrown away whenever it was
	// true — so a turn that narrated once and then lost its final answer, the
	// exact case recovery exists for, recovered nothing. Measured in
	// log-store 2026-09-03: 19 of the 20 idle-timeout turns all-time had
	// earlier stream text and a model call after it.
	turnMu sync.Mutex
	// deliveredText is the assistant text stream-json delivered in the
	// current turn, whitespace-normalized, with a count per distinct text.
	// deliveredBefore is the previous turn's. Both are consulted at flush
	// because Claude Code's exporter batches for about a second, so the OTel
	// copy of a turn's last segment routinely lands AFTER that turn's result
	// — in the next turn's buffer, where it must still be recognized as
	// already delivered rather than recovered.
	deliveredText   map[string]int
	deliveredBefore map[string]int
	// pendingOTel is every OTel assistant_response not yet reconciled
	// against the delivered text. Cleared only by flushRecoveredAssistant,
	// never by beginTurn, for the same batching reason.
	pendingOTel []msg.Event

	// lastActivityNano is the Unix-nano time of the most recent emitted event
	// (either channel). The awaitTurnEnd watchdog compares against it to
	// detect a turn that has gone fully silent while the process is still alive.
	lastActivityNano atomic.Int64

	// turnWaiter is how a request-driven turn learns that its turn ended. The
	// reader goroutine closes it at the next turn boundary and clears it.
	//
	// It is nil whenever no request is waiting, and that is the point:
	// Claude Code starts turns nobody asked for — when a background Task
	// finishes it injects a <task-notification> into its own conversation and
	// runs a turn with nothing written to its stdin. Those turns must still be
	// read and emitted, so reading cannot be something only a waiting request
	// does. See handler_unprompted_turn_canary_test.go.
	waiterMu   sync.Mutex
	turnWaiter chan struct{}

	// killedByWatchdog records that the idle watchdog killed the process on
	// purpose, so the reader's channel-closed path does not also report it as
	// an unexpected death. Cleared on the next spawn.
	killedByWatchdog atomic.Bool

	// stateMu guards the session-identity and chain-rotation fields —
	// sessionID, pendingWALID, pendingIntent, pendingParent — against the
	// reader goroutine.
	//
	// Every one of these used to be touched only by the dispatcher goroutine,
	// because reading Claude Code's stdout happened inline in the request
	// handler. Now readStreamJSON runs for the life of the process and writes
	// sessionID when CC announces one, while handleStart writes the same
	// fields on a respawn. Never hold this across a blocking wait.
	stateMu sync.Mutex
}

// turnWatchdogInterval is how often drainUntilResult wakes to check whether an
// alive turn has gone idle past Config.TurnIdleTimeout. Cheap relative to the
// timeout, so the stall is caught within one interval of crossing it.
const turnWatchdogInterval = 15 * time.Second

// NewHarness creates a new harness instance.
func NewHarness(cfg *Config) *Harness {
	ctx, cancel := context.WithCancel(context.Background())
	return &Harness{cfg: cfg, ctx: ctx, cancel: cancel}
}

// openStateAndRecover opens state.db at the canonical path and orphans any
// WAL rows left pending by a prior crash. Called once at boot before the
// JSON-RPC read loop. Failure here is fatal — without state.db the chain
// contract silently regresses to in-memory-only IDs.
func (h *Harness) openStateAndRecover() error {
	st, err := OpenState(DefaultStatePath())
	if err != nil {
		return fmt.Errorf("open state.db: %w", err)
	}
	h.state = st
	if err := recoverOrphansOnBoot(h.state); err != nil {
		log.Printf("[harness] WAL recovery: %v", err)
	}
	return nil
}

// nextSequence returns the sequence number to use for the next rollout in
// the chain for this bridge_session_id. Returns 0 when state.db is unset
// or the chain is empty (i.e. the cold-start case).
func (h *Harness) nextSequence() int {
	if h.state == nil || h.bridgeSessionID == "" {
		return 0
	}
	rs, err := h.state.ListRollouts(h.bridgeSessionID)
	if err != nil || len(rs) == 0 {
		return 0
	}
	return rs[len(rs)-1].Sequence + 1
}

// recordChainOnInit applies persistent chain state once CC's system:init
// event has delivered the new session UUID. Behavior depends on the staged
// pendingIntent:
//
//   - "start" / "fork": commit the pending WAL row, insert a rollout row,
//     upsert the session's current_harness_id.
//   - "resume": CC's --resume normally keeps the same UUID — touch
//     sessions.updated_at so the resume timestamp is fresh. If newHarnessID
//     differs from pendingParent (defensive: CC unexpectedly rotated the
//     UUID), insert a kind='resume' rollout row + UpsertSession with the
//     new id.
//
// Any pending state is cleared before returning. Claude Code sends an init at
// the start of every turn, and only the first after a start, fork or resume
// has anything to record, so rolloutPathOf is called only when a rollout row
// is written: the output loop waits here, and the reply's words behind it.
func (h *Harness) recordChainOnInit(newHarnessID string, rolloutPathOf func(uuid string) string) {
	if h.state == nil || h.bridgeSessionID == "" {
		return
	}
	h.stateMu.Lock()
	intent := h.pendingIntent
	parent := h.pendingParent
	walID := h.pendingWALID
	h.pendingWALID = 0
	h.pendingIntent = ""
	h.pendingParent = ""
	h.stateMu.Unlock()

	switch intent {
	case "start", "fork":
		if walID == 0 {
			return
		}
		rolloutPath := rolloutPathOf(newHarnessID)
		seq := h.nextSequence()
		if cErr := h.state.CommitWAL(walID, newHarnessID, rolloutPath); cErr != nil {
			log.Printf("[harness] commit WAL: %v", cErr)
			return
		}
		if iErr := h.state.InsertRollout(RolloutRow{
			HarnessSessionID: newHarnessID,
			BridgeSessionID:  h.bridgeSessionID,
			RolloutPath:      rolloutPath,
			Sequence:         seq,
			ParentHarnessID:  parent,
			Kind:             intent,
		}); iErr != nil {
			log.Printf("[harness] insert rollout: %v", iErr)
		}
		if uErr := h.state.UpsertSession(h.bridgeSessionID, newHarnessID); uErr != nil {
			log.Printf("[harness] upsert session: %v", uErr)
		}

	case "resume":
		// Same UUID is the expected case under current CC semantics. Bump
		// sessions.updated_at without inserting a rollout row.
		if newHarnessID == "" || parent == "" || newHarnessID == parent {
			id := newHarnessID
			if id == "" {
				id = parent
			}
			if uErr := h.state.UpsertSession(h.bridgeSessionID, id); uErr != nil {
				log.Printf("[harness] touch session on resume: %v", uErr)
			}
			return
		}
		// CC rotated the UUID on resume — treat as fork-in-disguise.
		seq := h.nextSequence()
		if iErr := h.state.InsertRollout(RolloutRow{
			HarnessSessionID: newHarnessID,
			BridgeSessionID:  h.bridgeSessionID,
			RolloutPath:      rolloutPathOf(newHarnessID),
			Sequence:         seq,
			ParentHarnessID:  parent,
			Kind:             "resume",
		}); iErr != nil {
			log.Printf("[harness] insert rollout on resume rotation: %v", iErr)
		}
		if uErr := h.state.UpsertSession(h.bridgeSessionID, newHarnessID); uErr != nil {
			log.Printf("[harness] upsert session on resume rotation: %v", uErr)
		}
	}
}

// recoverOrphansOnBoot marks any pending WAL rows from a prior crash as
// orphaned so they don't shadow future operations. Idempotent: a second
// call after recovery is a no-op.
func recoverOrphansOnBoot(s *State) error {
	pending, err := s.ListPendingWAL()
	if err != nil {
		return fmt.Errorf("list pending: %w", err)
	}
	for _, w := range pending {
		if err := s.OrphanWAL(w.ID); err != nil {
			log.Printf("[harness] WAL recovery: orphan id=%d: %v", w.ID, err)
			continue
		}
		log.Printf("[harness] WAL recovery: orphaned id=%d intent=%s parent=%s", w.ID, w.Intent, w.ParentHarnessID)
	}
	return nil
}

// emit is the sink for every event from this harness — both the stream-json
// translators (via drainUntilResult) and the in-process OTel receiver (via
// NewOTelReceiver(h.emit)). It records turn activity for the watchdog and
// intercepts the OTel copy of assistant text so the healthy path doesn't
// double-render; everything else is forwarded unchanged.
func (h *Harness) emit(e msg.Event) {
	h.markActivity()
	if h.missed.isTelemetryCopy(e) {
		return
	}
	h.subagents.nameSubagentOfCall(&e)

	// A subagent's text is not part of the turn being recovered: counted, a
	// subagent's "Done." would vouch for a "Done." of the parent's that
	// stream-json dropped.
	if isAssistantTextEvent(e) && e.HarnessParentID == "" {
		if isOTelSourced(e) {
			// -p mode: the authoritative copy of this segment also arrives on
			// stream-json. Buffer this one; flushRecoveredAssistant decides at
			// turn end whether it's needed. (In PTY mode the sidecar — not this
			// emit — handles OTel, so PTY assistant text is never intercepted.)
			h.turnMu.Lock()
			h.pendingOTel = append(h.pendingOTel, e)
			h.turnMu.Unlock()
			return
		}
		h.turnMu.Lock()
		if h.deliveredText == nil {
			h.deliveredText = map[string]int{}
		}
		h.deliveredText[normalizeAssistantText(e.Block.Block.Text.Text)]++
		h.turnMu.Unlock()
	}

	h.forward(e)
}

// forward stamps the canonical bridge_session_id and harness_session_id onto the
// event before sending it to bridge-server. Bridge-server's manager re-stamps
// the legacy BridgeID mirror for downstream NATS subscribers — bridges
// themselves only emit the new fields. It's the raw sink, bypassing emit's
// assistant-text interception, so recovery flushes here without re-buffering.
func (h *Harness) forward(e msg.Event) {
	if e.BridgeSessionID == "" {
		e.BridgeSessionID = h.bridgeSessionID
	}
	if e.HarnessSessionID == "" {
		e.HarnessSessionID = h.currentSessionID()
	}
	// The stream-json translators stamp Harness at each construction site, but
	// the in-process OTel receiver's translators (otel.go) do not — those events
	// were reaching consumers with an empty Harness, which lies about where they
	// came from. Backfill here, the one path every event from this harness takes.
	// Mirrors the same backfill the PTY sidecar already does (sidecar.go).
	if e.Harness == "" {
		e.Harness = harness
	}
	emitEvent(e)
}

// currentSessionID reads the Claude Code session UUID under stateMu. The
// reader goroutine writes it when CC announces one, so no other goroutine may
// read the field directly.
func (h *Harness) currentSessionID() string {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	return h.sessionID
}

// setSessionID records the Claude Code session UUID under stateMu.
func (h *Harness) setSessionID(id string) {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	h.sessionID = id
}

// clearPendingChain drops any staged chain rotation and reports whether a WAL
// row was left pending, so the caller can orphan it. Callers must not hold
// stateMu, and must not emit while holding it — forward reads sessionID.
func (h *Harness) clearPendingChain() int64 {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	walID := h.pendingWALID
	h.pendingWALID = 0
	h.pendingIntent = ""
	h.pendingParent = ""
	return walID
}

// markActivity records "the harness just produced something" for the
// drainUntilResult watchdog. Called on every emit from either channel, and on
// every raw stream-json line — including the ones the translator consumes
// without emitting, which are still proof the process is running.
func (h *Harness) markActivity() {
	h.lastActivityNano.Store(time.Now().UnixNano())
}

// sinceActivity is how long since the harness last produced anything.
func (h *Harness) sinceActivity() time.Duration {
	return time.Duration(time.Now().UnixNano() - h.lastActivityNano.Load())
}

// beginTurn rolls the per-turn recovery state forward and resets the activity
// clock. Called at the top of readStreamJSON and after every turn end so each
// turn's stream-json bookkeeping and idle timer start clean.
//
// It rolls the delivered-text record forward rather than dropping it, and it
// leaves the OTel buffer alone: the OTel copy of a turn's last segment lands
// about a second late, which is usually after that turn's result and therefore
// here, in the next turn. Dropping the record would make that late copy look
// undelivered and recover it into the wrong turn; dropping the buffer would
// throw away an answer that a wedged next turn could still surface.
func (h *Harness) beginTurn() {
	h.markActivity()
	h.turnMu.Lock()
	h.deliveredBefore = h.deliveredText
	h.deliveredText = map[string]int{}
	h.turnMu.Unlock()
}

// flushRecoveredAssistant surfaces every buffered OTel assistant segment that
// stream-json did not deliver, in this turn or the previous one. On the
// healthy path every segment was delivered, so the buffer is dropped and
// nothing double-renders. When stream-json dropped a segment — usually the
// final answer after a turn that had already narrated (process wedged, stdout
// silent) — this is what makes it visible instead of the session looking
// frozen. Idempotent: clears the buffer, so calling it more than once is safe.
//
// A segment is delivered when its whitespace-normalized text equals one
// stream-json delivered. Measured 2026-09-03 on a live turn: with
// OTEL_LOG_ASSISTANT_RESPONSES set the OTel `response` is byte-identical to
// the stream-json text block, one per block. Each match consumes one delivery,
// so a turn that says the same thing twice and loses the second still recovers
// it.
//
// Segments from Claude Code's own side calls — the session title, compaction,
// memory extraction — are skipped: they are assistant_response events too, and
// text matching cannot tell them from the conversation because nothing on
// stream-json ever matches them. A segment with no query_source at all is
// treated as conversation, so an older CLI that did not stamp one still
// recovers.
func (h *Harness) flushRecoveredAssistant() {
	h.turnMu.Lock()
	pending := h.pendingOTel
	h.pendingOTel = nil
	if len(pending) == 0 {
		h.turnMu.Unlock()
		return
	}
	var texts []string
	var matched, sideCalls int
	for _, e := range pending {
		if source := otelQuerySource(e); source != "" && source != conversationQuerySource {
			sideCalls++
			continue
		}
		text := e.Block.Block.Text.Text
		key := normalizeAssistantText(text)
		switch {
		case h.deliveredText[key] > 0:
			h.deliveredText[key]--
			matched++
		case h.deliveredBefore[key] > 0:
			h.deliveredBefore[key]--
			matched++
		default:
			texts = append(texts, text)
		}
	}
	h.turnMu.Unlock()

	if len(texts) == 0 {
		return
	}
	log.Printf("[claudecode] recovering %d assistant text segment(s) from OTel that stream-json never delivered (%d matched a delivered segment, %d side-call responses skipped; session=%s)",
		len(texts), matched, sideCalls, h.currentSessionID())
	for i, t := range texts {
		h.forward(msg.Event{
			Type:      msg.EventBlock,
			Timestamp: time.Now(),
			Block: &msg.BlockEvent{
				Index: i,
				Block: &msg.ContentBlock{
					Type: msg.BlockText,
					Text: &msg.TextBlock{Text: t},
				},
			},
			Extensions: map[string]json.RawMessage{
				"source":    json.RawMessage(`"otel"`),
				"recovered": json.RawMessage(`true`),
			},
		})
	}
}

// conversationQuerySource is the OTel query_source Claude Code stamps on the
// model calls of the conversation itself when driven over the SDK surface —
// `--input-format stream-json`, which is how this harness runs it. Measured
// 2026-09-03 on claude-code 2.x: the reply to the prompt carried "sdk", the
// session-title call "generate_session_title", and the CLI bundle names some
// thirty more side-call sources. Not a list of those: the conversation is one
// value, and everything else is a side call.
const conversationQuerySource = "sdk"

// normalizeAssistantText is the key two copies of one segment are matched on:
// the text with runs of whitespace collapsed and the ends trimmed, so a
// trailing newline on one copy does not make it a different answer.
func normalizeAssistantText(text string) string {
	return strings.Join(strings.Fields(text), " ")
}

// isAssistantTextEvent reports whether e is a model text block (the only block
// kind that arrives redundantly on both stream-json and OTel).
func isAssistantTextEvent(e msg.Event) bool {
	return e.Type == msg.EventBlock && e.Block != nil && e.Block.Block != nil &&
		e.Block.Block.Type == msg.BlockText && e.Block.Block.Text != nil
}

// isOTelSourced reports whether e carries the source=otel provenance tag that
// otel.go stamps on every event it translates.
func isOTelSourced(e msg.Event) bool {
	return string(e.Extensions["source"]) == `"otel"`
}

// HandleRequest dispatches a JSON-RPC request to the appropriate handler.
func (h *Harness) HandleRequest(req Request) error {
	// The bridge-server routes mid-session config updates as a single method
	// string of the form "config:<json>" (see llm-bridge-server
	// internal/server/sessions.go handleConfigSession). Split that here before
	// the normal switch so the JSON payload can drive the actual dispatch.
	if strings.HasPrefix(req.Method, "config:") {
		raw := strings.TrimPrefix(req.Method, "config:")
		if raw == "" {
			return fmt.Errorf("empty config payload")
		}
		return h.handleConfig(json.RawMessage(raw))
	}

	switch req.Method {
	case "start":
		var params StartParams
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return fmt.Errorf("parse start params: %w", err)
		}
		return h.handleStart(params)

	case "message":
		var params MessageParams
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return fmt.Errorf("parse message params: %w", err)
		}
		return h.handleMessage(params)

	case "compact":
		var params CompactParams
		if len(req.Params) > 0 {
			_ = json.Unmarshal(req.Params, &params)
		}
		return h.handleCompact(params)

	case "resume":
		return h.handleResume()

	case "set_model":
		var params SetModelParams
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return fmt.Errorf("parse set_model params: %w", err)
		}
		return h.handleSetModel(params)

	case "control":
		var params ControlParams
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return fmt.Errorf("parse control params: %w", err)
		}
		return h.handleControl(params)

	default:
		return fmt.Errorf("unknown method: %s", req.Method)
	}
}

// handleStart spawns a Claude Code process and begins streaming events.
func (h *Harness) handleStart(params StartParams) error {
	// Validate up-front, before any state mutation or subprocess spawn.
	if params.Prompt != "" && len(params.Blocks) > 0 {
		return fmt.Errorf("start: Prompt and Blocks are mutually exclusive")
	}

	// Prefer the explicit HarnessSessionID; fall back to legacy SessionID
	// when older callers (or our own internal respawns) only set that field.
	if params.HarnessSessionID != "" {
		h.setSessionID(params.HarnessSessionID)
	} else {
		h.setSessionID(params.SessionID)
	}

	// Adopt bridge-server's stable id from the new field if present. For older
	// bridge-server binaries that don't send BridgeSessionID, fall back: on a
	// fresh start params.SessionID is the bridge_id; on resume we have no way
	// to recover bridge_id locally — leave it empty and let bridge-server's
	// readEvents() backfill it onto outgoing events.
	if params.BridgeSessionID != "" {
		h.bridgeSessionID = params.BridgeSessionID
	} else if !params.Resume && h.bridgeSessionID == "" {
		h.bridgeSessionID = params.SessionID
	}

	// Tracker becomes available once bridgeSessionID is known. State must
	// already be open (openStateAndRecover runs at boot before the JSON-RPC
	// loop). One Tracker per session — survives across CC respawns since
	// state.db persists.
	if h.tracker == nil && h.state != nil && h.bridgeSessionID != "" {
		h.tracker = newSessionTracker(h.state, h.bridgeSessionID)
	}

	// Persist permission config for respawns. Only update if explicitly set.
	if params.AutoApprove != nil {
		h.autoApprove = params.AutoApprove
	}
	if params.AllowedTools != nil {
		h.allowedTools = params.AllowedTools
	}
	if params.DisabledTools != nil {
		h.disabledTools = params.DisabledTools
	}
	if params.Tools != nil {
		h.builtInToolAllowList = params.Tools
	}
	if params.WorkDir != "" {
		h.workDir = params.WorkDir
	}
	if params.SystemPrompt != "" {
		h.systemPrompt = params.SystemPrompt
	}
	if params.AppendSystemPrompt != "" {
		h.appendSystemPrompt = params.AppendSystemPrompt
	}
	if params.Model != "" {
		h.model = params.Model
	}
	if params.Effort != "" {
		h.effort = params.Effort
	}
	if params.ServiceTier != "" {
		h.serviceTier = params.ServiceTier
	}
	if params.Settings != "" {
		h.settings = params.Settings
	}
	if params.PermissionMode != "" {
		h.permissionMode = params.PermissionMode
	}
	if params.MissedMessages != "" {
		h.missed.set(params.MissedMessages)
	}

	var extraArgs []string

	resumeID := params.HarnessSessionID
	if resumeID == "" {
		resumeID = params.SessionID
	}
	// Claude Code's --resume / --fork-session accept ONLY a session UUID.
	// Sub-agent sessions carry their rollout-file id ("agent-<hex>") and bridge
	// sessions carry a timestamp id — neither is a UUID, so passing them makes
	// `claude -p --resume …` exit with "not a UUID and does not match any
	// session title" and the session never starts. When the id isn't a real
	// UUID there is nothing resumable, so drop the flag and let CC mint a fresh
	// session; its init event then persists that real UUID, so the bad id
	// self-heals on the next turn.
	// continueUUID is the conversation Claude Code is being asked to read: the
	// one being resumed, or the one being forked from. Empty for a cold start.
	var continueUUID string

	switch {
	case params.Resume && isClaudeSessionUUID(resumeID) && !conversationSaved(h.state, resumeID) && params.SessionIDOverride == "":
		// A session stopped before its first turn: Claude Code reported its
		// UUID at start but saves a conversation only once a message comes, so
		// `--resume` fails with "No conversation found with session ID" and the
		// message is lost. Start the conversation under the same UUID instead,
		// so the id the bridge holds stays the one Claude Code uses.
		log.Printf("[harness] %s: no saved conversation for %s, so starting it with --session-id instead of --resume",
			h.bridgeSessionID, resumeID)
		extraArgs = append(extraArgs, "--session-id", resumeID)
	case params.Resume && isClaudeSessionUUID(resumeID):
		extraArgs = append(extraArgs, "--resume", resumeID)
		continueUUID = resumeID
	case params.Resume:
		log.Printf("[harness] %s: skipping --resume %q (not a Claude Code session UUID); starting a fresh session",
			h.bridgeSessionID, resumeID)
	case params.Fork != "" && isClaudeSessionUUID(params.Fork):
		extraArgs = append(extraArgs, "--resume", params.Fork, "--fork-session")
		continueUUID = params.Fork
	case params.Fork != "":
		log.Printf("[harness] %s: skipping --fork-session of %q (not a Claude Code session UUID); starting a fresh session",
			h.bridgeSessionID, params.Fork)
	}

	// Run where the conversation IS, not where we were asked to run.
	//
	// Claude Code finds a conversation only from the directory it was created
	// in (see transcript.go). A resume pointed anywhere else does not start in
	// the wrong place — it does not start at all, and the session aborts with
	// "No conversation found with session ID". The directory a caller
	// configures governs where NEW sessions run; it cannot move a conversation
	// that already exists, because Claude Code has no way to move one.
	//
	// This overrides h.workDir deliberately and says so in the log, because the
	// alternative is honoring a directory that makes the session fail.
	if continueUUID != "" {
		if dir, ok := transcriptWorkingDir(h.state, continueUUID); ok && dir != h.workDir {
			log.Printf("[harness] %s: resuming %s from %q, not %q — that is where Claude Code keeps this conversation",
				h.bridgeSessionID, continueUUID, dir, h.workDir)
			h.workDir = dir
		}
	}

	// Don't pass bridge session IDs to Claude Code — CC requires UUIDs
	// and bridge IDs are timestamp-based. Let CC generate its own session ID.

	if model := h.modelForSpawn(); model != "" {
		extraArgs = append(extraArgs, "--model", model)
	}

	if params.SystemPrompt != "" {
		extraArgs = append(extraArgs, "--system-prompt", params.SystemPrompt)
	}
	if params.AppendSystemPrompt != "" {
		extraArgs = append(extraArgs, "--append-system-prompt", params.AppendSystemPrompt)
	}
	for _, dir := range params.AddDirs {
		extraArgs = append(extraArgs, "--add-dir", dir)
	}
	if params.MCPConfig != "" {
		extraArgs = append(extraArgs, "--mcp-config", params.MCPConfig)
	}
	if params.JSONSchema != "" {
		extraArgs = append(extraArgs, "--json-schema", params.JSONSchema)
	}
	if params.FallbackModel != "" {
		extraArgs = append(extraArgs, "--fallback-model", params.FallbackModel)
	}
	// PermissionMode accepts either the canonical bridge values
	// (ask/auto/bypass) or CC-native values (default/acceptEdits/auto/plan/
	// bypassPermissions/dontAsk). Canonical values get translated; anything
	// else passes through unchanged so direct CC-vocab callers keep working.
	//
	// h.permissionMode, not params.PermissionMode — see the struct field.
	if ccMode := translateCanonicalPermissionMode(h.permissionMode); ccMode != "" {
		extraArgs = append(extraArgs, "--permission-mode", ccMode)
	}
	if params.Worktree != "" {
		if params.Worktree == "true" {
			extraArgs = append(extraArgs, "--worktree")
		} else {
			extraArgs = append(extraArgs, "--worktree", params.Worktree)
		}
	}
	if len(params.Betas) > 0 {
		extraArgs = append(extraArgs, "--betas")
		extraArgs = append(extraArgs, params.Betas...)
	}

	// DisplayName is forwarded as --name. Skip path-like values: the
	// bridge-server treats a DisplayName starting with "/" as a WorkDir
	// sentinel (see llm-bridge-server internal/harness/process.go buildStartParams).
	if params.DisplayName != "" && !strings.HasPrefix(params.DisplayName, "/") {
		extraArgs = append(extraArgs, "--name", params.DisplayName)
	}
	if h.effort != "" {
		extraArgs = append(extraArgs, "--effort", h.effort)
	}
	if params.MaxBudgetUSD > 0 {
		extraArgs = append(extraArgs, "--max-budget-usd", strconv.FormatFloat(params.MaxBudgetUSD, 'f', -1, 64))
	}
	// One --disallowed-tools=<name> per name, never the space-separated form:
	// the flag is variadic, so "--disallowed-tools a b" goes on eating every
	// following bare argument as another tool name. h.disabledTools, not
	// params, so a respawn keeps the list the session started with.
	extraArgs = append(extraArgs, disallowedToolsArgs(h.disabledTools)...)
	extraArgs = append(extraArgs, builtInToolAllowListArgs(h.builtInToolAllowList)...)
	if params.DisableSlashCommands {
		extraArgs = append(extraArgs, "--disable-slash-commands")
	}
	if params.NoSessionPersistence {
		extraArgs = append(extraArgs, "--no-session-persistence")
	}
	if params.IncludePartialMessages {
		extraArgs = append(extraArgs, "--include-partial-messages")
	}
	if params.IncludeHookEvents {
		extraArgs = append(extraArgs, "--include-hook-events")
	}
	if params.ReplayUserMessages {
		extraArgs = append(extraArgs, "--replay-user-messages")
	}
	// h.settings, not params.Settings — see the struct field.
	settings, err := settingsForSpawn(h.settings, h.serviceTier)
	if err != nil {
		return err
	}
	if settings != "" {
		extraArgs = append(extraArgs, "--settings", settings)
	}
	if len(params.SettingSources) > 0 {
		extraArgs = append(extraArgs, "--setting-sources", strings.Join(params.SettingSources, ","))
	}
	if params.StrictMCPConfig {
		extraArgs = append(extraArgs, "--strict-mcp-config")
	}
	for _, dir := range params.PluginDirs {
		extraArgs = append(extraArgs, "--plugin-dir", dir)
	}
	if params.Bare {
		extraArgs = append(extraArgs, "--bare")
	}
	if params.Agent != "" {
		extraArgs = append(extraArgs, "--agent", params.Agent)
	}
	if len(params.Agents) > 0 {
		extraArgs = append(extraArgs, "--agents", string(params.Agents))
	}
	if params.Brief {
		extraArgs = append(extraArgs, "--brief")
	}
	for _, f := range params.Files {
		extraArgs = append(extraArgs, "--file", f)
	}
	if params.Continue {
		extraArgs = append(extraArgs, "--continue")
	}
	if params.FromPR != "" {
		extraArgs = append(extraArgs, "--from-pr", params.FromPR)
	}
	if params.SessionIDOverride != "" {
		extraArgs = append(extraArgs, "--session-id", params.SessionIDOverride)
	}
	if params.Debug != "" {
		extraArgs = append(extraArgs, "--debug", params.Debug)
	}
	if params.DebugFile != "" {
		extraArgs = append(extraArgs, "--debug-file", params.DebugFile)
	}

	// Permission gating runs as a PreToolUse HTTP hook injected by
	// bridge-server via --settings (see internal/server/hook_settings.go,
	// /permission/cc-prehook/<bridge_id>). Hooks fire regardless of CC's
	// --permission-mode, so the gate still runs on every tool call. When
	// the caller didn't set a mode, default to bypassPermissions so CC's
	// own UI never tries to prompt — the hook is the sole gate.
	//
	// That reasoning only holds while the hook is actually installed, so this
	// default reads h.permissionMode: keyed off params it fired on every
	// respawn, which is exactly when --settings had been dropped too and
	// there was no hook left to be the sole gate.
	if h.permissionMode == "" {
		extraArgs = append(extraArgs, "--permission-mode", "bypassPermissions")
	}

	// h.workDir, not params.WorkDir. It starts as params.WorkDir above and is
	// the value that SURVIVES a respawn, so reading params here made a respawn
	// that carried no WorkDir silently fall back to the process-wide config and
	// drop the directory the session had been running in. It is also the value
	// the resume resolution above corrects to the conversation's own directory,
	// which is the whole point of doing that work.
	cfg := h.cfg
	if h.workDir != "" {
		cfgCopy := *h.cfg
		cfgCopy.WorkDir = h.workDir
		cfg = &cfgCopy
	}

	// Cold-start chain rotation: open a WAL row before spawning CC. The init
	// event delivered later in drainUntilResult commits this WAL with the new
	// session UUID and writes the kind='start' rollout.
	isColdStart := !params.Resume && params.Fork == ""
	if isColdStart && h.state != nil && h.bridgeSessionID != "" {
		if err := h.state.UpsertSession(h.bridgeSessionID, ""); err != nil {
			return fmt.Errorf("upsert session: %w", err)
		}
		walID, err := h.state.InsertWAL(WALRow{
			BridgeSessionID: h.bridgeSessionID,
			Intent:          "start",
		})
		if err != nil {
			return fmt.Errorf("insert WAL: %w", err)
		}
		h.stateMu.Lock()
		h.pendingWALID = walID
		h.pendingIntent = "start"
		h.pendingParent = ""
		h.stateMu.Unlock()
	}

	// Fork chain rotation: same WAL machinery as cold-start, but intent='fork'
	// and parent_harness_id stamped with the parent UUID. CC's --fork-session
	// always mints a new UUID (verified via the init.SessionID overwrite at
	// drainUntilResult below + CC's per-UUID `~/.claude/projects/<dir>/<uuid>.jsonl`
	// file layout), so this is a real chain rotation: the post-init commit
	// writes a kind='fork' rollout pointing at the parent UUID.
	//
	// params.Fork must be the parent's harness UUID, not the parent's
	// bridge_session_id. Bridge-server's ForkSession handler is responsible
	// for resolving that — see llm-bridge-server sessions.go handleForkSession
	// where ParentID is now set to parent.HarnessSessionID.
	if params.Fork != "" && h.state != nil && h.bridgeSessionID != "" {
		walID, err := h.state.InsertWAL(WALRow{
			BridgeSessionID: h.bridgeSessionID,
			Intent:          "fork",
			ParentHarnessID: params.Fork,
		})
		if err != nil {
			return fmt.Errorf("insert WAL: %w", err)
		}
		h.stateMu.Lock()
		h.pendingWALID = walID
		h.pendingIntent = "fork"
		h.pendingParent = params.Fork
		h.stateMu.Unlock()
	}

	// Resume chain rotation: CC's --resume keeps the same session UUID, so
	// there is no chain rotation in the normal case — just bump
	// sessions.updated_at when init arrives. We still stage pendingIntent +
	// pendingParent so drainUntilResult can detect an unexpected UUID change
	// (treated as fork-in-disguise: insert a kind='resume' rollout row). No
	// WAL row is opened; resume is a no-op for the WAL.
	if params.Resume && h.state != nil && h.bridgeSessionID != "" {
		h.stateMu.Lock()
		h.pendingWALID = 0
		h.pendingIntent = "resume"
		h.pendingParent = h.sessionID
		h.stateMu.Unlock()
	}

	// Start the per-process OTLP receiver before spawning so the listening
	// port exists by the time CC's exporter dials it. Telemetry is always
	// on for claudecode harnesses — it surfaces auxiliary API calls
	// (session-title, prompt-suggestion) that stream-json hides, which
	// the cost/usage views depend on.
	otelRecv, err := NewOTelReceiver(h.emit)
	if err != nil {
		return fmt.Errorf("otel receiver: %w", err)
	}
	otelRecv.Start()

	proc, err := spawnClaudeCode(cfg, params.SessionID, h.allowedTools, otelRecv, extraArgs...)
	if err != nil {
		// Spawn failed before CC could mint a session UUID — the chain
		// rotation never happened. Orphan any pending WAL row and clear
		// staged intent so the next call doesn't read stale state.
		if walID := h.clearPendingChain(); walID != 0 && h.state != nil {
			if oErr := h.state.OrphanWAL(walID); oErr != nil {
				log.Printf("[harness] orphan WAL after spawn failure: %v", oErr)
			}
		}
		h.emit(msg.Event{
			Type:      msg.EventError,
			Harness:   harness,
			Timestamp: time.Now(),
			Error: &msg.ErrorEvent{
				Code:    "SPAWN_ERROR",
				Message: err.Error(),
			},
		})
		return err
	}
	h.proc = proc
	h.killedByWatchdog.Store(false)

	// One reader for the lifetime of this process, started before anything is
	// written to it. It reads every turn, including the ones Claude Code
	// starts on its own with nothing on stdin.
	h.events = proc.ReadEvents(h.ctx)
	go h.readStreamJSON(proc, h.events)

	if missed := h.missed.untold(); missed != "" {
		if err := proc.WriteMessageWithoutTurn(missed); err != nil {
			return fmt.Errorf("write the messages the conversation missed: %w", err)
		}
	}

	// Send the initial user message — either as plain text (Prompt) or as a
	// canonical content-block array (Blocks). Mutual-exclusion was checked
	// at function entry. The waiter is armed before the write because a fast
	// turn can end before the write call returns.
	switch {
	case len(params.Blocks) > 0:
		waiter := h.registerTurnWaiter()
		if err := proc.WriteMessageBlocks(params.Blocks); err != nil {
			log.Printf("failed to write initial blocks: %v", err)
			h.signalTurnEnd()
			return err
		}
		h.awaitTurnEnd(waiter)
	case params.Prompt != "":
		waiter := h.registerTurnWaiter()
		if err := proc.WriteMessage(params.Prompt); err != nil {
			log.Printf("failed to write initial prompt: %v", err)
			h.signalTurnEnd()
			return err
		}
		h.awaitTurnEnd(waiter)
	}
	// If neither, just return — CC is ready and waiting for a message.
	return nil
}

// disallowedToolsArgs renders the session's disabled tools as Claude Code
// flags, one --disallowed-tools=<name> per name. The joined "=" form binds
// exactly one value, so the flag cannot swallow a following argument.
func disallowedToolsArgs(disabledTools []string) []string {
	args := make([]string, 0, len(disabledTools))
	for _, name := range disabledTools {
		args = append(args, "--disallowed-tools="+name)
	}
	return args
}

// builtInToolAllowListArgs renders the session's allow list as one
// --tools=<a,b,…> argument: one argv entry, so the variadic flag cannot
// swallow a following argument. An empty, non-nil list renders "--tools=",
// which Claude Code reads as no built-in tools (measured on 2.1.318, as was
// that a name it does not know is dropped without an error). nil adds no flag.
func builtInToolAllowListArgs(allowList []string) []string {
	if allowList == nil {
		return nil
	}
	return []string{"--tools=" + strings.Join(allowList, ",")}
}

// handleMessage sends a follow-up message to the running Claude Code process.
func (h *Harness) handleMessage(params MessageParams) error {
	if params.Content != "" && len(params.Blocks) > 0 {
		return fmt.Errorf("message: Content and Blocks are mutually exclusive")
	}

	if h.proc == nil || !h.proc.Alive() {
		// Process died or was never started. Respawn with --resume, forwarding
		// whichever of Content/Blocks the caller provided.
		return h.handleStart(StartParams{
			HarnessSessionID: h.currentSessionID(),
			Prompt:           params.Content,
			Blocks:           params.Blocks,
			Resume:           true,
			WorkDir:          h.workDir,
		})
	}

	// Arm the waiter before the write: a fast turn can end before the write
	// call returns, and a waiter armed afterwards would miss its own turn's
	// end and block until the next one.
	waiter := h.registerTurnWaiter()

	// Write user message to the existing CC process's stdin.
	var err error
	if len(params.Blocks) > 0 {
		err = h.proc.WriteMessageBlocks(params.Blocks)
	} else {
		err = h.proc.WriteMessage(params.Content)
	}
	if err != nil {
		h.signalTurnEnd()
		return fmt.Errorf("write message: %w", err)
	}

	// The reader is already emitting this turn's events; wait for its end.
	h.awaitTurnEnd(waiter)
	return nil
}

// handleCompact triggers Claude Code's context compaction by injecting the
// /compact slash command into the running process. CC compacts the transcript
// and emits a system event with subtype "compact_boundary" once it finishes.
//
// The compact_ack emitted up front is a "request received" signal so the UI
// can show a compacting indicator immediately; the actual completion is the
// later compact_boundary. (Previously this handler only emitted the ack and
// relied on CC's automatic compaction — so the manual Compact button never
// actually compacted anything.)
//
// Note: this assumes slash commands are enabled. A session started with
// --disable-slash-commands cannot be compacted this way; /compact would be
// sent as literal user text. That flag is not persisted on the harness, so we
// can't guard it here — it is not set by the default flow.
func (h *Harness) handleCompact(params CompactParams) error {
	h.emit(msg.Event{
		Type:      msg.EventSystem,
		Harness:   harness,
		Timestamp: time.Now(),
		System:    &msg.SystemEvent{Subtype: "compact_ack", Message: "compaction requested"},
	})

	if h.proc == nil || !h.proc.Alive() {
		return fmt.Errorf("compact: no running Claude Code process")
	}

	cmd := "/compact"
	if params.Summary != "" {
		cmd = "/compact " + params.Summary
	}
	waiter := h.registerTurnWaiter()
	if err := h.proc.WriteMessage(cmd); err != nil {
		h.signalTurnEnd()
		return fmt.Errorf("compact: write /compact: %w", err)
	}
	h.awaitTurnEnd(waiter)
	return nil
}

// handleResume respawns the Claude Code process with --resume.
func (h *Harness) handleResume() error {
	if h.proc != nil && h.proc.Alive() {
		// Already running, nothing to do.
		return nil
	}
	// Defensive: if h.sessionID was lost (e.g. bridge restart between
	// start and resume), recover it from state.db. The persisted
	// current_harness_id is the latest known UUID for this bridge_session_id.
	resumeID := h.currentSessionID()
	if resumeID == "" && h.state != nil && h.bridgeSessionID != "" {
		if row, err := h.state.GetSession(h.bridgeSessionID); err == nil && row.CurrentHarnessID != "" {
			resumeID = row.CurrentHarnessID
			h.setSessionID(resumeID)
		}
	}
	return h.handleStart(StartParams{
		HarnessSessionID: resumeID,
		Resume:           true,
		WorkDir:          h.workDir,
	})
}

// modelForSpawn returns the --model value for the next Claude Code spawn: the
// model this session was given (start params or a later set_model), falling
// back to the process-wide CLAUDE_MODEL default for callers that name none.
func (h *Harness) modelForSpawn() string {
	if h.model != "" {
		return h.model
	}
	if h.cfg == nil {
		return ""
	}
	return h.cfg.Model
}

// handleSetModel forwards a set_model control_request to Claude Code and
// records the choice, so the next respawn spawns on the same model instead of
// reverting to the CLAUDE_MODEL default.
func (h *Harness) handleSetModel(params SetModelParams) error {
	if params.Model == "" {
		return fmt.Errorf("set_model: model is required")
	}
	if err := h.handleControl(ControlParams{
		Subtype: "set_model",
		Payload: map[string]any{"model": params.Model},
	}); err != nil {
		return err
	}
	h.model = params.Model
	// Claude Code resolves effort and the auto-compact threshold per model, so
	// a new model can mean a new level and a new threshold.
	if err := requestReportedEffort(h.proc); err != nil {
		return err
	}
	return requestAutoCompactThreshold(h.proc)
}

// handleSetEffort changes a running session's reasoning effort through the
// apply_flag_settings control request and records the choice, so the next
// respawn passes the same --effort.
func (h *Harness) handleSetEffort(effort string) error {
	if err := h.handleControl(ControlParams{
		Subtype: "apply_flag_settings",
		Payload: map[string]any{"settings": map[string]any{"effortLevel": effort}},
	}); err != nil {
		return err
	}
	h.effort = effort
	return requestReportedEffort(h.proc)
}

// handleControl sends a generic control_request to Claude Code's stdin. The
// subtype identifies the command; the payload is merged into the request body.
func (h *Harness) handleControl(params ControlParams) error {
	if h.proc == nil || !h.proc.Alive() {
		return fmt.Errorf("no live Claude Code process to control")
	}
	if params.Subtype == "" {
		return fmt.Errorf("control: subtype is required")
	}
	requestID := fmt.Sprintf("ctl-%d", time.Now().UnixMilli())
	return h.proc.WriteControl(requestID, params.Subtype, params.Payload)
}

// SessionConfigParams is the payload POST /sessions/{id}/config sends: the
// bridge-server marshals msg.ConfigSessionRequest and hands it over as
// "config:<json>" (llm-bridge-server internal/server/sessions.go
// handleConfigSession). It carries no subtype — the fields present say what to
// change — which is also the shape the conformance suite sends
// (conformance/runner.go) and the reference mock harness accepts.
type SessionConfigParams struct {
	Model         string   `json:"model,omitempty"`
	Effort        string   `json:"effort,omitempty"`
	MaxBudget     *float64 `json:"max_budget,omitempty"`
	DisabledTools []string `json:"disabled_tools,omitempty"`
	// ServiceTier is nil when the change says nothing about speed, and empty
	// for standard speed.
	ServiceTier *string `json:"service_tier,omitempty"`
}

// handleConfig is the entry point for "config:<json>" method routing from the
// bridge-server. A payload naming a "subtype" is a Claude Code control request
// (set_model, interrupt, or anything newer, passed through untouched). A
// payload without one is the bridge-server's own session-config shape, which
// handleSessionConfig applies field by field.
func (h *Harness) handleConfig(raw json.RawMessage) error {
	var probe struct {
		Subtype string `json:"subtype"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return fmt.Errorf("parse config payload: %w", err)
	}
	switch probe.Subtype {
	case "":
		return h.handleSessionConfig(raw)
	case "set_model":
		var p SetModelParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return fmt.Errorf("parse set_model: %w", err)
		}
		return h.handleSetModel(p)
	case "interrupt":
		h.Interrupt()
		return nil
	default:
		// Unknown subtype: forward as generic control_request so new CC
		// subtypes work without a code change here.
		var payload map[string]any
		if err := json.Unmarshal(raw, &payload); err != nil {
			return fmt.Errorf("parse control payload: %w", err)
		}
		delete(payload, "subtype")
		return h.handleControl(ControlParams{Subtype: probe.Subtype, Payload: payload})
	}
}

// handleSessionConfig applies the bridge-server's session-config payload to a
// running session. Model and effort change under a live Claude Code process
// (set_model, and apply_flag_settings with effortLevel — measured against
// Claude Code 2.1.282, whose get_settings then reports the new effort), and so
// does the service tier (fast_mode.go).
// --max-budget-usd and --disallowed-tools are spawn-time CLI flags, so a
// request to change them mid-session is reported as not applied rather than
// dropped. Every request answers with a system event naming exactly what
// changed, so the caller never has to assume it worked.
func (h *Harness) handleSessionConfig(raw json.RawMessage) error {
	var params SessionConfigParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return fmt.Errorf("parse session config: %w", err)
	}

	var applied, startTimeOnly []string
	if params.Model != "" {
		if err := h.handleSetModel(SetModelParams{Model: params.Model}); err != nil {
			return fmt.Errorf("config: set model to %q: %w", params.Model, err)
		}
		applied = append(applied, "model="+params.Model)
	}
	if params.Effort != "" {
		if err := h.handleSetEffort(params.Effort); err != nil {
			return fmt.Errorf("config: set effort to %q: %w", params.Effort, err)
		}
		applied = append(applied, "effort="+params.Effort)
	}
	if params.ServiceTier != nil {
		if err := h.handleSetServiceTier(*params.ServiceTier); err != nil {
			return fmt.Errorf("config: set service tier to %q: %w", *params.ServiceTier, err)
		}
		applied = append(applied, fmt.Sprintf("service_tier=%q", *params.ServiceTier))
	}
	if params.MaxBudget != nil {
		startTimeOnly = append(startTimeOnly, "max_budget")
	}
	if len(params.DisabledTools) > 0 {
		startTimeOnly = append(startTimeOnly, "disabled_tools")
	}

	if len(applied) == 0 && len(startTimeOnly) == 0 {
		return fmt.Errorf("config: payload sets nothing (want a subtype, or one of model/effort/service_tier/max_budget/disabled_tools)")
	}

	subtype, message := "config_updated", "applied "+strings.Join(applied, " ")
	if len(applied) == 0 {
		subtype, message = "config_ignored", "applied nothing"
	}
	if len(startTimeOnly) > 0 {
		message += "; spawn-time only, unchanged: " + strings.Join(startTimeOnly, ", ")
	}
	h.emit(msg.Event{
		Type:      msg.EventSystem,
		Harness:   harness,
		Timestamp: time.Now(),
		System:    &msg.SystemEvent{Subtype: subtype, Message: message},
	})

	if len(startTimeOnly) > 0 {
		return fmt.Errorf("config: a running Claude Code process cannot change its spawn-time flags: %s", strings.Join(startTimeOnly, ", "))
	}
	return nil
}

// Interrupt sends an interrupt to the running CC process.
func (h *Harness) Interrupt() {
	if h.proc == nil || !h.proc.Alive() {
		return
	}
	requestID := fmt.Sprintf("int-%d", time.Now().UnixMilli())
	if err := h.proc.WriteInterrupt(requestID); err != nil {
		log.Printf("interrupt write failed: %v, falling back to kill", err)
		h.proc.Kill()
	}
}

// Shutdown ends the Claude Code process because the bridge is done with this
// session (it closed stdin, or sent SIGTERM as the service stops). It sends
// SIGTERM rather than an interrupt: an interrupt is the user's stop, and
// Claude Code would mark every background agent stopped by the user and
// refuse to resume it after the restart. A user's own stop still arrives as
// SIGINT and goes through Interrupt.
func (h *Harness) Shutdown() {
	h.cancel()
	if h.proc != nil && h.proc.Alive() {
		if err := h.proc.Terminate(); err != nil {
			log.Printf("SIGTERM to Claude Code failed: %v, killing it", err)
			h.proc.Kill()
		}
		// Give CC a moment to exit gracefully.
		select {
		case <-h.proc.Done():
		case <-time.After(3 * time.Second):
			h.proc.Kill()
		}
	}
	if h.state != nil {
		_ = h.state.Close()
	}
}

// readStreamJSON reads Claude Code's stdout for the whole life of the process,
// translating and emitting every event, and marking each turn boundary.
//
// It runs on its own goroutine, started once per spawn. That is the whole point
// of it. Reading used to happen only inside the handler for a request the
// harness had itself initiated, so between turns nobody was reading — and
// Claude Code does not only speak when spoken to. A finished background Task
// makes CC inject a <task-notification> into its own conversation and run a
// turn with nothing written to its stdin. That turn's frames sat unread; the
// next real turn drained them, returned on the stale result, and left its own
// frames behind. Every answer from then on was one turn late, which is what a
// user saw as "the reply only shows up when I send the next message".
//
// A request that wants to know when its turn ended waits via awaitTurnEnd.
// Nothing here depends on anyone waiting.
func (h *Harness) readStreamJSON(proc *CCProcess, events <-chan json.RawMessage) {
	h.beginTurn()
	finishedTaskWaiters := newFinishedTaskWaiterStopper()
	for {
		select {
		case raw, ok := <-events:
			if !ok {
				// Channel closed — process exited. Release any waiter first so
				// a request cannot outlive the process it was waiting on.
				h.flushRecoveredAssistant()
				h.handleProcessExit(proc)
				h.signalTurnEnd()
				return
			}
			// A line on stdout is the process working, whatever it turns into.
			// Only emitted events used to count, so the frames translateEvent
			// consumes internally were invisible here — and one of them is
			// keep_alive, Claude Code's own liveness ping. A turn that went
			// quiet on everything except the frame that exists to say "still
			// here" was read as wedged and killed.
			h.markActivity()

			for _, waiterTaskID := range finishedTaskWaiters.observe(raw) {
				stopFinishedTaskWaiter(proc, waiterTaskID)
			}
			if requestID, refusal, refused := stopTaskRefusal(raw); refused {
				log.Printf("[finished-task-waiter] ERROR: Claude Code refused stop_task %s: %s", requestID, refusal)
			}
			if effort, matched, err := reportedEffort(raw); matched {
				switch {
				case err != nil:
					log.Printf("[session-info] ERROR: %v", err)
				case h.sessionInfo == nil:
					log.Printf("[session-info] ERROR: Claude Code reported effort %q before any init; nothing to attach it to", effort)
				case effort == h.sessionInfo.Effort:
					// Unchanged, including a model with no effort setting at all.
				default:
					info := *h.sessionInfo
					info.Effort = effort
					h.sessionInfo = &info
					h.emit(msg.Event{
						Type:      msg.EventSessionInfo,
						Harness:   harness,
						Timestamp: time.Now(),
						Info:      &info,
					})
				}
			}

			if thresholdTokens, matched, err := reportedAutoCompactThreshold(raw); matched {
				if err != nil {
					log.Printf("[context-usage] ERROR: %v", err)
				} else {
					h.agg.SetAutoCompactThreshold(thresholdTokens)
				}
			}

			if told, nothingElse := h.missed.readBy(raw); told {
				h.emit(msg.Event{
					Type:      msg.EventSystem,
					Harness:   harness,
					Timestamp: time.Now(),
					System: &msg.SystemEvent{Subtype: msg.SystemSubtypeMissedMessagesTold,
						Message: "The resumed conversation has the messages it missed."},
				})
				if nothingElse {
					continue
				}
			}

			translated := h.subagents.complete(raw, translateEvent(raw, h.currentSessionID(), &h.agg, h.tracker))
			for _, ev := range translated {
				h.emit(ev)

				// Update session ID if CC assigned a new one (fork case), and emit
				// a SessionInfo event carrying the start-time flags + CC init payload.
				if ev.Type == msg.EventSystem && ev.System != nil && ev.System.Subtype == "init" {
					var init struct {
						SessionID string `json:"session_id"`
					}
					if json.Unmarshal(raw, &init) == nil && init.SessionID != "" {
						h.setSessionID(init.SessionID)
						// Apply staged chain rotation. Cold-start / fork commit
						// the pending WAL and write a rollout row; resume bumps
						// sessions.updated_at (and writes a kind='resume'
						// rollout if CC unexpectedly rotated the UUID).
						h.recordChainOnInit(init.SessionID, findRolloutForUUID)
					}
					if info := parseInitInfo(raw); info != nil {
						info.SystemPrompt = h.systemPrompt
						info.AppendSystemPrompt = h.appendSystemPrompt
						if info.WorkingDir == "" {
							info.WorkingDir = h.workDir
						}
						h.sessionInfo = info
						h.emit(msg.Event{
							Type:      msg.EventSessionInfo,
							Harness:   harness,
							Timestamp: time.Now(),
							Info:      info,
						})
						if err := requestReportedEffort(proc); err != nil {
							log.Printf("[session-info] ERROR: ask Claude Code for its effort: %v", err)
						}
						if err := requestAutoCompactThreshold(proc); err != nil {
							log.Printf("[context-usage] ERROR: ask Claude Code for its auto-compact threshold: %v", err)
						}
					}
				}

				// A result or error event ends the turn — whether or not
				// anyone asked for it. Flush recovery, release any waiter,
				// and reset the per-turn bookkeeping for the next one.
				if ev.Type == msg.EventResult || ev.Type == msg.EventError {
					h.flushRecoveredAssistant()
					h.signalTurnEnd()
					h.beginTurn()
					// The threshold can move between turns (Claude Code sets its
					// window from an experiment after the first call), so ask
					// again; the answer rides on the next result.
					if ev.Type == msg.EventResult && proc.Alive() {
						if err := requestAutoCompactThreshold(proc); err != nil {
							log.Printf("[context-usage] ERROR: ask Claude Code for its auto-compact threshold: %v", err)
						}
					}
				}
			}

		case <-h.ctx.Done():
			h.signalTurnEnd()
			return
		}
	}
}

// stopFinishedTaskWaiter asks Claude Code to stop a foreground command that is
// watching the output file of a task that has already finished, so the task's
// notice can reach the agent. See finished_task_waiters.go.
func stopFinishedTaskWaiter(proc *CCProcess, waiterTaskID string) {
	requestID := fmt.Sprintf("%s%d-%s", stopTaskRequestIDPrefix, time.Now().UnixMilli(), waiterTaskID)
	log.Printf("[finished-task-waiter] stopping task %s: it watches the output of a task that has finished", waiterTaskID)
	if err := proc.WriteControl(requestID, "stop_task", map[string]any{"task_id": waiterTaskID}); err != nil {
		log.Printf("[finished-task-waiter] ERROR: stop_task %s write failed: %v", waiterTaskID, err)
	}
}

// registerTurnWaiter arms a waiter for the turn a caller is about to start, and
// returns the channel to wait on. It must be called BEFORE writing to Claude
// Code's stdin: a fast turn can end before the write call returns, and a waiter
// armed afterwards would miss its own turn's end and block until the next one.
func (h *Harness) registerTurnWaiter() chan struct{} {
	h.waiterMu.Lock()
	defer h.waiterMu.Unlock()
	// Release anything already waiting rather than stranding it. Two turns in
	// flight at once is not a shape this harness has, but dropping a waiter on
	// the floor would hang a request forever if it ever happened.
	if h.turnWaiter != nil {
		close(h.turnWaiter)
	}
	h.turnWaiter = make(chan struct{})
	return h.turnWaiter
}

// signalTurnEnd releases the waiting request, if there is one. A turn Claude
// Code started by itself has no waiter and this is a no-op — the turn's events
// have already been emitted by the reader, which is all an unprompted turn
// needs.
func (h *Harness) signalTurnEnd() {
	h.waiterMu.Lock()
	defer h.waiterMu.Unlock()
	if h.turnWaiter != nil {
		close(h.turnWaiter)
		h.turnWaiter = nil
	}
}

// awaitTurnEnd blocks until the turn armed by registerTurnWaiter ends, or until
// the idle watchdog decides the process is wedged.
//
// A turn ends three ways: a stream-json result/error event (the normal path);
// the event channel closing (process exited); or this watchdog firing when the
// process is alive but has produced no event at all for Config.TurnIdleTimeout.
// The reader flushes any OTel-only assistant text at the first two, so a
// message stream-json dropped still reaches the user; this path flushes it for
// the third.
func (h *Harness) awaitTurnEnd(waiter <-chan struct{}) {
	// tick fires the idle watchdog. Left nil (never fires) when the watchdog is
	// disabled, so the select degrades to a plain block-until-the-turn-ends.
	// The interval checks at least twice per timeout so a stall is caught
	// promptly, capped at turnWatchdogInterval so a long timeout doesn't poll
	// needlessly often.
	var tick <-chan time.Time
	if h.cfg != nil && h.cfg.TurnIdleTimeout > 0 {
		interval := turnWatchdogInterval
		if half := h.cfg.TurnIdleTimeout / 2; half > 0 && half < interval {
			interval = half
		}
		t := time.NewTicker(interval)
		defer t.Stop()
		tick = t.C
	}

	for {
		select {
		case <-waiter:
			return

		case <-tick:
			if h.sinceActivity() < h.cfg.TurnIdleTimeout {
				continue
			}
			if h.proc == nil || !h.proc.Alive() {
				// Process is gone; the reader's channel-closed path runs the
				// real exit handling and will release this waiter.
				continue
			}
			// Process alive but the turn produced nothing at all for the whole
			// idle window — not even a keep_alive. It's wedged (stream-json
			// stopped while CC kept running,
			// the failure that stranded the "todo linker" session). Surface any
			// OTel-only assistant text, report the stall, and kill so leftover
			// output can't bleed into the next turn. The next message respawns
			// via --resume, which reloads CC's rollout, so the work isn't lost.
			h.flushRecoveredAssistant()
			log.Printf("[claudecode] turn idle timeout (%s) session=%s; killing wedged process", h.cfg.TurnIdleTimeout, h.currentSessionID())
			h.emit(msg.Event{
				Type:      msg.EventError,
				Harness:   harness,
				Timestamp: time.Now(),
				Error: &msg.ErrorEvent{
					Code:    "TURN_IDLE_TIMEOUT",
					Message: fmt.Sprintf("no harness activity for %s; turn abandoned and process killed", h.cfg.TurnIdleTimeout),
				},
			})
			if h.proc != nil {
				// Tell the reader this death was deliberate, so it does not
				// also report PROCESS_DIED for a process we just killed.
				h.killedByWatchdog.Store(true)
				_ = h.proc.Kill()
			}
			return

		case <-h.ctx.Done():
			return
		}
	}
}

// handleProcessExit runs the bookkeeping for a process that has exited while a
// turn was draining: orphan any pending chain-rotation WAL row and surface a
// PROCESS_DIED error. Split out of drainUntilResult so the channel-closed exit
// path stays readable alongside the watchdog path.
func (h *Harness) handleProcessExit(proc *CCProcess) {
	if proc == nil || proc.Alive() {
		return
	}
	// Process died before delivering an init event for a still-pending
	// chain rotation — orphan the WAL row eagerly so it doesn't shadow
	// the next start (boot recovery would also catch it, but this
	// avoids leaking pending rows for the lifetime of this bridge).
	// Resume has no WAL row but still needs pending state cleared.
	if walID := h.clearPendingChain(); walID != 0 && h.state != nil {
		if oErr := h.state.OrphanWAL(walID); oErr != nil {
			log.Printf("[harness] orphan WAL after process died: %v", oErr)
		}
	}
	// The watchdog kills a wedged process on purpose and has already reported
	// the stall as TURN_IDLE_TIMEOUT. Reporting the same death again as
	// PROCESS_DIED would tell the user the process failed when in fact we
	// ended it. Only reachable now that a reader outlives the turn and sees
	// the channel close at all.
	if h.killedByWatchdog.Load() {
		return
	}
	h.emit(msg.Event{
		Type:      msg.EventError,
		Harness:   harness,
		Timestamp: time.Now(),
		Error: &msg.ErrorEvent{
			Code:    "PROCESS_DIED",
			Message: fmt.Sprintf("Claude Code process exited unexpectedly: %v", proc.Err()),
		},
	})
}

// isClaudeSessionUUID reports whether s has the canonical 8-4-4-4-12 hex shape
// of a Claude Code session UUID. Claude Code's `--resume`/`--fork-session`
// accept only such a UUID (or, interactively, a session title); sub-agent
// rollout ids ("agent-<hex>") and bridge session ids are neither, so handing
// them to `claude -p --resume` fails with "not a UUID and does not match any
// session title". Kept dependency-free (no regexp) on purpose.
func isClaudeSessionUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
			continue
		}
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return false
		}
	}
	return true
}
