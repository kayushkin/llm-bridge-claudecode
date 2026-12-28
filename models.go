package main

// -models mode: the models Claude Code offers on this machine's login, with
// the efforts each one takes, as one msg.HarnessModelList on stdout. On
// failure it says why on stderr and exits 1.
//
// `claude -p` answers an initialize control request with the list its own
// /model picker is drawn from, before any prompt, so no model is called
// (measured against Claude Code 2.1.358 on 2026-12-28). It names no default
// effort and no context window, and the list leaves both out.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/kayushkin/llm-bridge/msg"
	"github.com/kayushkin/llm-bridge/ndjson"
)

// modelListTimeout bounds starting Claude Code and hearing its list.
const modelListTimeout = 45 * time.Second

// modelListRequestID marks the one control request this mode sends.
const modelListRequestID = "models"

// defaultModelAlias is the picker's first row, "Default (recommended)", which
// names again a model that has a row of its own.
const defaultModelAlias = "default"

// extendedContextSuffix marks, in Claude Code's own model names, the same
// model with a longer context window. The registry has one row for both.
const extendedContextSuffix = "[1m]"

// initializeAnswer is the control_response to initialize, as far as it is
// read here.
type initializeAnswer struct {
	Type     string `json:"type"`
	Response struct {
		Subtype   string `json:"subtype"`
		RequestID string `json:"request_id"`
		Error     string `json:"error"`
		Response  struct {
			ClaudeCodeVersion string            `json:"claude_code_version"`
			Models            []initializeModel `json:"models"`
			Account           struct {
				// SubscriptionType names the login's plan; empty for a login
				// that pays by the token.
				SubscriptionType string `json:"subscriptionType"`
			} `json:"account"`
		} `json:"response"`
	} `json:"response"`
}

type initializeModel struct {
	Value                 string   `json:"value"`
	ResolvedModel         string   `json:"resolvedModel"`
	DisplayName           string   `json:"displayName"`
	Description           string   `json:"description"`
	SupportedEffortLevels []string `json:"supportedEffortLevels"`
	SupportsFastMode      bool     `json:"supportsFastMode"`
}

func runModels(stdout, stderr io.Writer) int {
	ctx, cancel := context.WithTimeout(context.Background(), modelListTimeout)
	defer cancel()
	list, err := readModelList(ctx, loadConfig().ClaudePath)
	if err == nil {
		err = json.NewEncoder(stdout).Encode(list)
	}
	if err != nil {
		fmt.Fprintf(stderr, "-models: %v\n", err)
		return 1
	}
	return 0
}

func readModelList(ctx context.Context, claudePath string) (msg.HarnessModelList, error) {
	workDir, err := oneshotWorkingDirectory()
	if err != nil {
		return msg.HarnessModelList{}, err
	}
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return msg.HarnessModelList{}, err
	}
	// As -oneshot does, no settings, hooks or MCP servers of the user's: the
	// list does not depend on them, and starting them takes time.
	cmd := exec.CommandContext(ctx, claudePath, "-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose",
		"--no-session-persistence", "--setting-sources", "", "--strict-mcp-config")
	cmd.Dir = workDir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return msg.HarnessModelList{}, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return msg.HarnessModelList{}, err
	}
	if err := cmd.Start(); err != nil {
		return msg.HarnessModelList{}, fmt.Errorf("start %s: %w", claudePath, err)
	}
	answer, err := askInitialize(stdin, stdout)
	// Closing its input ends Claude Code. How it exits says nothing more once
	// it has answered.
	stdin.Close()
	_, _ = io.Copy(io.Discard, stdout)
	exitErr := cmd.Wait()
	if err != nil {
		if ctx.Err() != nil {
			err = fmt.Errorf("it did not answer within %s", modelListTimeout)
		}
		return msg.HarnessModelList{}, fmt.Errorf("ask %s for its models: %w (exit: %v, stderr: %s)", claudePath, err, exitErr, truncateForError(strings.TrimSpace(stderr.String())))
	}
	return modelListOfInitialize(answer)
}

func askInitialize(stdin io.Writer, stdout io.Reader) (initializeAnswer, error) {
	request := map[string]any{"type": "control_request", "request_id": modelListRequestID, "request": map[string]string{"subtype": "initialize"}}
	if err := json.NewEncoder(stdin).Encode(request); err != nil {
		return initializeAnswer{}, err
	}
	reader := bufio.NewReader(stdout)
	for {
		line, readErr := ndjson.ReadLine(reader, ndjson.MaxLineBytes)
		var answer initializeAnswer
		if json.Unmarshal(line, &answer) == nil && answer.Type == "control_response" && answer.Response.RequestID == modelListRequestID {
			if answer.Response.Subtype != "success" {
				return initializeAnswer{}, fmt.Errorf("initialize answered %s: %s", answer.Response.Subtype, answer.Response.Error)
			}
			return answer, nil
		}
		if readErr != nil {
			return initializeAnswer{}, fmt.Errorf("its output ended before it answered initialize: %w", readErr)
		}
	}
}

// modelListOfInitialize is the picker's models in its order, each once.
func modelListOfInitialize(answer initializeAnswer) (msg.HarnessModelList, error) {
	list := msg.HarnessModelList{Harness: msg.HarnessClaudeCode, ProgramVersion: answer.Response.Response.ClaudeCodeVersion, Models: []msg.HarnessModel{}}
	for _, model := range answer.Response.Response.Models {
		if model.Value == defaultModelAlias {
			continue
		}
		id := msg.ModelID(strings.TrimSuffix(model.ResolvedModel, extendedContextSuffix))
		if id == "" || model.DisplayName == "" {
			return msg.HarnessModelList{}, fmt.Errorf("Claude Code offers a model without an id or a name: %+v", model)
		}
		if _, listed := list.Model(id); listed {
			continue
		}
		offered := msg.HarnessModel{ID: id, Name: model.DisplayName, Description: model.Description, Efforts: []msg.HarnessModelEffort{},
			SupportsPersistent: slices.Contains(model.SupportedEffortLevels, msg.EffortPersistent), ServiceTiers: []msg.HarnessModelServiceTier{}}
		if model.SupportsFastMode {
			offered.ServiceTiers = append(offered.ServiceTiers, fastModeServiceTier(answer.Response.Response.Account.SubscriptionType != ""))
		}
		for _, level := range model.SupportedEffortLevels {
			if level != msg.EffortPersistent {
				offered.Efforts = append(offered.Efforts, msg.HarnessModelEffort{Value: level})
			}
		}
		list.Models = append(list.Models, offered)
	}
	if len(list.Models) == 0 {
		return msg.HarnessModelList{}, errors.New("Claude Code answered initialize without a model")
	}
	return list, nil
}
