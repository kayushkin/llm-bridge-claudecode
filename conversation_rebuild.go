package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/google/uuid"
	"github.com/kayushkin/llm-bridge/msg"
	"github.com/kayushkin/llm-bridge/ndjson"
)

// -rebuild-conversation writes a Claude Code transcript from the bridge's
// event log, for a conversation whose transcript is gone and which no archive
// holds. It is the last resort: an archived transcript is exact, and this is
// only as complete as the log.
//
// What the log holds, measured on 2026-12-07:
//
//   - block, tool_call and tool_result events carry in raw the exact
//     stream-json line Claude Code printed: {"type":"assistant"|"user",
//     "message":{…},"uuid":…,"timestamp":…,"parent_tool_use_id":…}. Its
//     message is byte for byte the message of the transcript line with the
//     same uuid, thinking signatures included. Several events share one line,
//     and a line can be logged twice, so lines are kept once per uuid.
//   - A prompt has no raw line. The bridge logs it as a user_message when it
//     sends it, and Claude Code's telemetry logs it again (extensions.source
//     "otel"). The two copies share no id and not always a turn, so they are
//     paired the way the session log's reading page pairs them: the i-th
//     telemetry copy of a text pairs with the i-th bridge copy of it, and a
//     telemetry copy with no bridge twin, such as a background task's
//     notification that Claude Code put in front of the model, is kept.
//   - Compaction summaries are not kept, so a session that compacted is
//     written whole, and Claude Code compacts it again when it needs to.
//
// Lines from a subagent (parent_tool_use_id set) are left out: they belong in
// the subagent's own transcript, not the main one.
//
// The model must see a valid conversation: every tool_use answered by a
// tool_result before anything else is said. The log does not promise that. A
// prompt logged while tools were running is held until their results are
// written, and a tool_use whose result the log does not have gets a written
// error result. A turn the user cut off mid-reply gets the
// "[Request interrupted by user]" line Claude Code itself writes there.
//
// Content the log holds only as a summary refuses the rebuild rather than
// writing a conversation with holes in it: an event in the shape
// -import-history writes (a bare API message), content from the pty transcript
// tailer, and assistant text recovered from telemetry. None of them carries
// the line Claude Code wrote.

// conversationRebuiltAnswer is -rebuild-conversation's answer.
type conversationRebuiltAnswer struct {
	Outcome  string `json:"outcome"`
	Messages int    `json:"messages"`
}

const outcomeRebuilt = "rebuilt"

// interruptedByUserText is the line Claude Code writes after a reply the
// user cut off.
const interruptedByUserText = "[Request interrupted by user]"

// missingToolResultText answers a tool_use whose result the log does not have.
const missingToolResultText = "[No result for this tool call: the bridge's event log, which this conversation was rebuilt from, holds none.]"

// claudeStreamJSONLine is the part of one stream-json line, as an event's raw
// field stores it, that the rebuild reads. Which fields are set depends on the
// line's type.
type claudeStreamJSONLine struct {
	Type string `json:"type"`
	// Role is set only on a bare API message, the shape -import-history
	// stores in raw.
	Role string `json:"role"`

	// assistant and user lines.
	Message         json.RawMessage `json:"message"`
	UUID            string          `json:"uuid"`
	Timestamp       string          `json:"timestamp"`
	ParentToolUseID string          `json:"parent_tool_use_id"`
	RequestID       string          `json:"request_id"`
	ToolUseResult   json.RawMessage `json:"tool_use_result"`

	// result and system lines.
	Subtype           string `json:"subtype"`
	TerminalReason    string `json:"terminal_reason"`
	ClaudeCodeVersion string `json:"claude_code_version"`
}

// rebuiltTranscriptLine is one line of the transcript, with the fields
// Claude Code writes on a user or assistant line that resuming reads.
type rebuiltTranscriptLine struct {
	ParentUUID              *string         `json:"parentUuid"`
	IsSidechain             bool            `json:"isSidechain"`
	Type                    string          `json:"type"`
	Message                 json.RawMessage `json:"message"`
	UUID                    string          `json:"uuid"`
	Timestamp               string          `json:"timestamp"`
	RequestID               string          `json:"requestId,omitempty"`
	ToolUseResult           json.RawMessage `json:"toolUseResult,omitempty"`
	SourceToolAssistantUUID string          `json:"sourceToolAssistantUUID,omitempty"`
	UserType                string          `json:"userType"`
	Cwd                     string          `json:"cwd"`
	SessionID               string          `json:"sessionId"`
	Version                 string          `json:"version,omitempty"`
}

// rebuiltUserMessage is the message of a user line the rebuild writes itself.
type rebuiltUserMessage struct {
	Role    string                    `json:"role"`
	Content []rebuiltUserContentBlock `json:"content"`
}

type rebuiltUserContentBlock struct {
	Type      string `json:"type"`
	Text      string `json:"text,omitempty"`
	ToolUseID string `json:"tool_use_id,omitempty"`
	Content   string `json:"content,omitempty"`
	IsError   bool   `json:"is_error,omitempty"`
}

// streamMessageBlocks is what the rebuild reads from a line's message: the API
// message id, and its blocks for their tool_use and tool_result ids.
type streamMessageBlocks struct {
	ID      string          `json:"id"`
	Content ccStoredContent `json:"content"`
}

// claudeTranscriptTimeLayout is how Claude Code writes a line's timestamp.
const claudeTranscriptTimeLayout = "2006-01-02T15:04:05.000Z"

// runRebuildConversation is -rebuild-conversation <uuid> -working-dir <dir>,
// with the session's events as NDJSON on stdin.
func runRebuildConversation(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	answer, err := rebuildConversationFromArguments(args, stdin)
	return finishConversationCommand("-rebuild-conversation", answer, err, stdout, stderr)
}

func rebuildConversationFromArguments(args []string, stdin io.Reader) (conversationRebuiltAnswer, error) {
	harnessSessionID, workingDir, err := parseUUIDAndOneFlag("-rebuild-conversation", args, "working-dir")
	if err != nil {
		return conversationRebuiltAnswer{}, err
	}
	if !filepath.IsAbs(workingDir) {
		return conversationRebuiltAnswer{}, usageError{fmt.Sprintf("-working-dir %q is not an absolute path", workingDir)}
	}
	// Claude Code names the project folder after its cwd, which never ends in
	// a slash; "/src/" would otherwise name a folder it never reads.
	workingDir = filepath.Clean(workingDir)
	saved, err := conversationSavedUnderProjectsRoot(harnessSessionID)
	if err != nil {
		return conversationRebuiltAnswer{}, err
	}
	if saved {
		return conversationRebuiltAnswer{}, fmt.Errorf("conversation %s is already saved; rebuilding would overwrite it", harnessSessionID)
	}
	events, err := readBridgeEvents(stdin)
	if err != nil {
		return conversationRebuiltAnswer{}, err
	}
	lines, err := rebuildTranscriptLines(harnessSessionID, workingDir, events)
	if err != nil {
		return conversationRebuiltAnswer{}, err
	}
	if len(lines) == 0 {
		return conversationRebuiltAnswer{}, errors.New("the events hold no conversation to rebuild")
	}
	if err := writeRebuiltTranscript(harnessSessionID, workingDir, lines); err != nil {
		return conversationRebuiltAnswer{}, err
	}
	return conversationRebuiltAnswer{Outcome: outcomeRebuilt, Messages: len(lines)}, nil
}

// readBridgeEvents reads one msg.Event per line.
func readBridgeEvents(input io.Reader) ([]msg.Event, error) {
	reader := bufio.NewReader(input)
	var events []msg.Event
	for lineNumber := 1; ; lineNumber++ {
		line, readErr := ndjson.ReadLine(reader, ndjson.MaxLineBytes)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return nil, fmt.Errorf("read event line %d: %w", lineNumber, readErr)
		}
		if len(bytes.TrimSpace(line)) > 0 {
			var event msg.Event
			if err := json.Unmarshal(line, &event); err != nil {
				return nil, fmt.Errorf("event line %d: %w", lineNumber, err)
			}
			events = append(events, event)
		}
		if errors.Is(readErr, io.EOF) {
			return events, nil
		}
	}
}

// transcriptRebuilder writes transcript lines in order, keeping the
// conversation valid as it goes.
type transcriptRebuilder struct {
	harnessSessionID string
	workingDir       string
	// claudeCodeVersion is the version the session's latest system init
	// reported, written on every line; empty when no init is in the log.
	claudeCodeVersion string

	lines            []rebuiltTranscriptLine
	writtenLineUUIDs map[string]bool

	// toolUseAssistantLineUUIDs maps every tool_use id written so far to
	// the uuid of the assistant line that made the call.
	toolUseAssistantLineUUIDs map[string]string
	// unansweredToolUseIDs are the tool_use ids with no tool_result yet, in
	// the order they were called.
	unansweredToolUseIDs []string
	// lastAssistantMessageID is the API message id of the latest assistant
	// line. Claude Code writes one line per block, so consecutive lines of
	// one message share it.
	lastAssistantMessageID string
	// heldPrompts were logged while a tool call was unanswered; they are
	// written once every call has its result.
	heldPrompts []rebuiltTranscriptLine
}

// rebuildTranscriptLines turns a session's events, in event order, into
// transcript lines.
func rebuildTranscriptLines(harnessSessionID, workingDir string, events []msg.Event) ([]rebuiltTranscriptLine, error) {
	keptPrompts := pairDualEmittedPrompts(events)
	rebuilder := &transcriptRebuilder{
		harnessSessionID:          harnessSessionID,
		workingDir:                workingDir,
		claudeCodeVersion:         latestClaudeCodeVersion(events),
		writtenLineUUIDs:          map[string]bool{},
		toolUseAssistantLineUUIDs: map[string]string{},
	}
	for index, event := range events {
		if err := rebuilder.addEvent(event, keptPrompts[index]); err != nil {
			return nil, fmt.Errorf("event line %d (%s): %w", index+1, event.Type, err)
		}
	}
	rebuilder.answerUnansweredToolUses()
	rebuilder.writeHeldPrompts()
	return rebuilder.lines, nil
}

// latestClaudeCodeVersion is the claude_code_version of the last system init
// line in the events, or "" when there is none.
func latestClaudeCodeVersion(events []msg.Event) string {
	version := ""
	for _, event := range events {
		if len(event.Raw) == 0 {
			continue
		}
		var line claudeStreamJSONLine
		if err := json.Unmarshal(event.Raw, &line); err != nil {
			continue
		}
		if line.Type == "system" && line.Subtype == "init" && line.ClaudeCodeVersion != "" {
			version = line.ClaudeCodeVersion
		}
	}
	return version
}

// pairDualEmittedPrompts returns the indexes of the prompt events to write:
// every prompt the bridge logged, and every telemetry copy beyond the number
// of bridge copies of the same text. A prompt event here is a user_message
// with text and no raw line.
func pairDualEmittedPrompts(events []msg.Event) map[int]bool {
	bridgeCopiesByText := map[string]int{}
	for _, event := range events {
		if isPromptEvent(event) && !isTelemetryEvent(event) {
			bridgeCopiesByText[event.Result.Text]++
		}
	}
	telemetryCopiesSeenByText := map[string]int{}
	kept := map[int]bool{}
	for index, event := range events {
		if !isPromptEvent(event) {
			continue
		}
		if !isTelemetryEvent(event) {
			kept[index] = true
			continue
		}
		text := event.Result.Text
		telemetryCopiesSeenByText[text]++
		if telemetryCopiesSeenByText[text] > bridgeCopiesByText[text] {
			kept[index] = true
		}
	}
	return kept
}

func isPromptEvent(event msg.Event) bool {
	return event.Type == msg.EventUserMessage && len(event.Raw) == 0 && event.Result != nil && event.Result.Text != ""
}

// eventSourceExtension returns extensions.source: "otel", "rollout", or ""
// for an event the harness stream or the bridge wrote.
func eventSourceExtension(event msg.Event) string {
	var source string
	if raw, ok := event.Extensions["source"]; ok {
		if err := json.Unmarshal(raw, &source); err != nil {
			return ""
		}
	}
	return source
}

func isTelemetryEvent(event msg.Event) bool {
	return eventSourceExtension(event) == "otel"
}

func isRecoveredEvent(event msg.Event) bool {
	var recovered bool
	if raw, ok := event.Extensions["recovered"]; ok {
		if err := json.Unmarshal(raw, &recovered); err != nil {
			return false
		}
	}
	return recovered
}

// addEvent adds whatever one event contributes to the transcript.
func (r *transcriptRebuilder) addEvent(event msg.Event, isKeptPrompt bool) error {
	if len(event.Raw) > 0 {
		return r.addRawLine(event)
	}
	switch {
	case isKeptPrompt:
		r.addPrompt(event)
		return nil
	case eventSourceExtension(event) == "rollout" && carriesConversationContent(event):
		return errors.New("it holds content the pty transcript tailer read, which the log keeps without the line Claude Code wrote, so this conversation cannot be rebuilt whole")
	case isRecoveredEvent(event):
		return errors.New("it holds an assistant reply recovered from telemetry, which the log keeps without the line Claude Code wrote, so this conversation cannot be rebuilt whole")
	}
	return nil
}

func carriesConversationContent(event msg.Event) bool {
	switch event.Type {
	case msg.EventBlock, msg.EventToolCall, msg.EventToolResult, msg.EventResult:
		return true
	}
	return false
}

// addRawLine adds the stream-json line an event carries, when it is one the
// transcript holds.
func (r *transcriptRebuilder) addRawLine(event msg.Event) error {
	var line claudeStreamJSONLine
	if err := json.Unmarshal(event.Raw, &line); err != nil {
		// A raw that is not a JSON object is not a stream-json line, and
		// nothing in the transcript comes from it.
		return nil
	}
	if line.Role != "" {
		return errors.New("its raw is a bare API message, the shape -import-history stores, not the stream-json line Claude Code printed; rebuilding imported history is not supported")
	}
	switch line.Type {
	case "assistant":
		if line.ParentToolUseID != "" {
			return nil
		}
		return r.addAssistantLine(event, line)
	case "user":
		if line.ParentToolUseID != "" {
			return nil
		}
		return r.addUserLine(event, line)
	case "result":
		if line.TerminalReason == "aborted_streaming" {
			r.addInterruptedByUser(event)
		}
		return nil
	}
	return nil
}

func (r *transcriptRebuilder) addAssistantLine(event msg.Event, line claudeStreamJSONLine) error {
	if line.UUID == "" || len(line.Message) == 0 {
		return errors.New("its raw assistant line has no uuid or no message")
	}
	if r.writtenLineUUIDs[line.UUID] {
		return nil
	}
	var message streamMessageBlocks
	if err := json.Unmarshal(line.Message, &message); err != nil {
		return fmt.Errorf("read its raw assistant message: %w", err)
	}
	// Lines of one message may each call a tool before any result comes.
	// A line of a new message means the earlier calls will get no result.
	if len(r.unansweredToolUseIDs) > 0 && message.ID != r.lastAssistantMessageID {
		r.answerUnansweredToolUses()
	}
	if len(r.unansweredToolUseIDs) == 0 {
		r.writeHeldPrompts()
	}
	r.appendLine(rebuiltTranscriptLine{
		Type:      "assistant",
		Message:   line.Message,
		UUID:      line.UUID,
		Timestamp: lineTimestamp(line, event),
		RequestID: line.RequestID,
	})
	r.lastAssistantMessageID = message.ID
	for _, block := range message.Content {
		if block.Type == "tool_use" && block.ID != "" {
			r.toolUseAssistantLineUUIDs[block.ID] = line.UUID
			r.unansweredToolUseIDs = append(r.unansweredToolUseIDs, block.ID)
		}
	}
	return nil
}

func (r *transcriptRebuilder) addUserLine(event msg.Event, line claudeStreamJSONLine) error {
	if line.UUID == "" || len(line.Message) == 0 {
		return errors.New("its raw user line has no uuid or no message")
	}
	if r.writtenLineUUIDs[line.UUID] {
		return nil
	}
	var message streamMessageBlocks
	if err := json.Unmarshal(line.Message, &message); err != nil {
		return fmt.Errorf("read its raw user message: %w", err)
	}
	sourceToolAssistantUUID := ""
	for _, block := range message.Content {
		if block.Type != "tool_result" {
			continue
		}
		if !r.isUnanswered(block.ToolUseID) {
			return fmt.Errorf("its tool_result answers %q, which no earlier line called or which already has a result", block.ToolUseID)
		}
		if sourceToolAssistantUUID == "" {
			sourceToolAssistantUUID = r.toolUseAssistantLineUUIDs[block.ToolUseID]
		}
		r.markAnswered(block.ToolUseID)
	}
	r.appendLine(rebuiltTranscriptLine{
		Type:                    "user",
		Message:                 line.Message,
		UUID:                    line.UUID,
		Timestamp:               lineTimestamp(line, event),
		ToolUseResult:           line.ToolUseResult,
		SourceToolAssistantUUID: sourceToolAssistantUUID,
	})
	if len(r.unansweredToolUseIDs) == 0 {
		r.writeHeldPrompts()
	}
	return nil
}

// addPrompt writes a prompt, or holds it while a tool call is unanswered:
// nothing may come between a tool_use and its tool_result.
func (r *transcriptRebuilder) addPrompt(event msg.Event) {
	prompt := rebuiltTranscriptLine{
		Type:      "user",
		Message:   mustMarshalRebuiltUserMessage([]rebuiltUserContentBlock{{Type: "text", Text: event.Result.Text}}),
		UUID:      uuid.NewString(),
		Timestamp: event.Timestamp.UTC().Format(claudeTranscriptTimeLayout),
	}
	if len(r.unansweredToolUseIDs) > 0 {
		r.heldPrompts = append(r.heldPrompts, prompt)
		return
	}
	r.writeHeldPrompts()
	r.appendLine(prompt)
}

// addInterruptedByUser marks a reply the user cut off.
func (r *transcriptRebuilder) addInterruptedByUser(event msg.Event) {
	r.answerUnansweredToolUses()
	r.appendLine(rebuiltTranscriptLine{
		Type:      "user",
		Message:   mustMarshalRebuiltUserMessage([]rebuiltUserContentBlock{{Type: "text", Text: interruptedByUserText}}),
		UUID:      uuid.NewString(),
		Timestamp: event.Timestamp.UTC().Format(claudeTranscriptTimeLayout),
	})
	r.writeHeldPrompts()
}

// answerUnansweredToolUses writes one error result for every tool call the
// log has no result for.
func (r *transcriptRebuilder) answerUnansweredToolUses() {
	if len(r.unansweredToolUseIDs) == 0 {
		return
	}
	var blocks []rebuiltUserContentBlock
	for _, toolUseID := range r.unansweredToolUseIDs {
		blocks = append(blocks, rebuiltUserContentBlock{Type: "tool_result", ToolUseID: toolUseID, Content: missingToolResultText, IsError: true})
	}
	sourceToolAssistantUUID := r.toolUseAssistantLineUUIDs[r.unansweredToolUseIDs[0]]
	r.unansweredToolUseIDs = nil
	r.appendLine(rebuiltTranscriptLine{
		Type:                    "user",
		Message:                 mustMarshalRebuiltUserMessage(blocks),
		UUID:                    uuid.NewString(),
		Timestamp:               r.lines[len(r.lines)-1].Timestamp,
		SourceToolAssistantUUID: sourceToolAssistantUUID,
	})
}

func (r *transcriptRebuilder) writeHeldPrompts() {
	held := r.heldPrompts
	r.heldPrompts = nil
	for _, prompt := range held {
		r.appendLine(prompt)
	}
}

func (r *transcriptRebuilder) isUnanswered(toolUseID string) bool {
	for _, unanswered := range r.unansweredToolUseIDs {
		if unanswered == toolUseID {
			return true
		}
	}
	return false
}

func (r *transcriptRebuilder) markAnswered(toolUseID string) {
	remaining := r.unansweredToolUseIDs[:0]
	for _, unanswered := range r.unansweredToolUseIDs {
		if unanswered != toolUseID {
			remaining = append(remaining, unanswered)
		}
	}
	r.unansweredToolUseIDs = remaining
}

// appendLine fills in the fields every line shares and chains it to the line
// before it.
func (r *transcriptRebuilder) appendLine(line rebuiltTranscriptLine) {
	if len(r.lines) > 0 {
		parentUUID := r.lines[len(r.lines)-1].UUID
		line.ParentUUID = &parentUUID
	}
	line.UserType = "external"
	line.Cwd = r.workingDir
	line.SessionID = r.harnessSessionID
	line.Version = r.claudeCodeVersion
	r.lines = append(r.lines, line)
	r.writtenLineUUIDs[line.UUID] = true
}

// lineTimestamp is the time Claude Code gave the line, or the event's time
// when the line has none.
func lineTimestamp(line claudeStreamJSONLine, event msg.Event) string {
	if line.Timestamp != "" {
		return line.Timestamp
	}
	return event.Timestamp.UTC().Format(claudeTranscriptTimeLayout)
}

// mustMarshalRebuiltUserMessage encodes a user message the rebuild writes
// itself. Its fields are strings and bools, which always encode.
func mustMarshalRebuiltUserMessage(content []rebuiltUserContentBlock) json.RawMessage {
	encoded, err := json.Marshal(rebuiltUserMessage{Role: "user", Content: content})
	if err != nil {
		panic(fmt.Sprintf("encode a rebuilt user message: %v", err))
	}
	return encoded
}

// writeRebuiltTranscript writes the lines to the project folder Claude Code
// uses for workingDir. The file is written under a temporary name first and
// then linked into place, which fails rather than overwrite a transcript
// Claude Code wrote meanwhile; discovery reads only names ending in .jsonl,
// so it never sees the half-written file.
func writeRebuiltTranscript(harnessSessionID, workingDir string, lines []rebuiltTranscriptLine) error {
	var transcript bytes.Buffer
	encoder := json.NewEncoder(&transcript)
	encoder.SetEscapeHTML(false)
	for _, line := range lines {
		if err := encoder.Encode(line); err != nil {
			return fmt.Errorf("encode transcript line %s: %w", line.UUID, err)
		}
	}

	projectFolder := filepath.Join(projectsRoot(), pathToCCProject(workingDir))
	if err := os.MkdirAll(projectFolder, 0o700); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(projectFolder, "."+harnessSessionID+".rebuild-")
	if err != nil {
		return err
	}
	defer os.Remove(temporary.Name())
	if _, err := temporary.Write(transcript.Bytes()); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	if err := os.Link(temporary.Name(), filepath.Join(projectFolder, harnessSessionID+".jsonl")); err != nil {
		return fmt.Errorf("put the transcript in place: %w", err)
	}
	return nil
}
