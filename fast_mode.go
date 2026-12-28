package main

import (
	"encoding/json"
	"fmt"

	"github.com/kayushkin/llm-bridge/msg"
)

// Claude Code's fast mode is the one service tier it has. It is a setting,
// fastMode, and not a flag: a new process reads it from --settings, and a
// running one takes it through apply_flag_settings, after which its
// get_settings reports it (measured against Claude Code 2.1.358 on
// 2026-12-28). A model without it runs at standard speed whatever the setting
// says, so a tier such a model is asked for would be lost without a word; the
// server checks the tier against -models first.

// serviceTierFast is the id of fast mode among a model's service tiers.
const serviceTierFast = "fast"

// fastModeServiceTier describes fast mode. A subscription does not cover it:
// every call in it is billed to usage credits at the mode's own prices
// (code.claude.com/docs/en/fast-mode, 2026-12-28).
func fastModeServiceTier(loginHasSubscription bool) msg.HarnessModelServiceTier {
	return msg.HarnessModelServiceTier{ID: serviceTierFast, Name: "Fast", Description: "Up to 2.5x speed, at a higher price per token",
		OutsidePlan: loginHasSubscription}
}

// fastModeOf reads a service tier as the fastMode setting. "" is standard
// speed.
func fastModeOf(serviceTier string) (bool, error) {
	switch serviceTier {
	case "":
		return false, nil
	case serviceTierFast:
		return true, nil
	}
	return false, fmt.Errorf("Claude Code has no service tier %q, only %q", serviceTier, serviceTierFast)
}

// settingsForSpawn is the --settings value of the next Claude Code process:
// the settings the session was given, with fast mode on when the session runs
// at that speed. At standard speed the settings go out as they came.
func settingsForSpawn(settings, serviceTier string) (string, error) {
	fast, err := fastModeOf(serviceTier)
	if err != nil || !fast {
		return settings, err
	}
	merged := map[string]json.RawMessage{}
	if settings != "" {
		if err := json.Unmarshal([]byte(settings), &merged); err != nil {
			return "", fmt.Errorf("turn fast mode on: the session's settings are not inline JSON to add it to: %w", err)
		}
	}
	merged["fastMode"] = json.RawMessage("true")
	encoded, err := json.Marshal(merged)
	return string(encoded), err
}

// handleSetServiceTier changes a running session's speed and records the
// choice, so the next respawn keeps it. The next model call runs at it.
func (h *Harness) handleSetServiceTier(serviceTier string) error {
	fast, err := fastModeOf(serviceTier)
	if err != nil {
		return err
	}
	if err := h.handleControl(ControlParams{
		Subtype: "apply_flag_settings",
		Payload: map[string]any{"settings": map[string]any{"fastMode": fast}},
	}); err != nil {
		return err
	}
	h.serviceTier = serviceTier
	return nil
}
