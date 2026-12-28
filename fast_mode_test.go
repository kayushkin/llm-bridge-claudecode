package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/kayushkin/llm-bridge/msg"
)

func TestASpeedChangeReachesTheRunningProcess(t *testing.T) {
	h, stdin := liveHarness("claude-first")
	for _, change := range []struct {
		config string
		want   bool
		kept   string
	}{{`{"service_tier":"fast"}`, true, "fast"}, {`{"service_tier":""}`, false, ""}} {
		if err := h.handleConfig(json.RawMessage(change.config)); err != nil {
			t.Fatalf("%s: %v", change.config, err)
		}
		requests := changeRequests(stdin.requests(t))
		last := requests[len(requests)-1].Request
		settings, _ := last["settings"].(map[string]any)
		if last["subtype"] != "apply_flag_settings" || settings["fastMode"] != change.want {
			t.Fatalf("%s sent %+v, want apply_flag_settings with fastMode %t", change.config, last, change.want)
		}
		if h.serviceTier != change.kept {
			t.Fatalf("%s kept %q for the next spawn, want %q", change.config, h.serviceTier, change.kept)
		}
	}
}

func TestAChangeThatSaysNothingAboutSpeedLeavesIt(t *testing.T) {
	h, stdin := liveHarness("claude-first")
	h.serviceTier = "fast"
	if err := h.handleConfig(json.RawMessage(`{"effort":"high"}`)); err != nil {
		t.Fatal(err)
	}
	for _, request := range stdin.requests(t) {
		if encoded, _ := json.Marshal(request.Request); strings.Contains(string(encoded), "fastMode") {
			t.Fatalf("an effort change sent %s", encoded)
		}
	}
	if h.serviceTier != "fast" {
		t.Fatalf("an effort change moved the speed to %q", h.serviceTier)
	}
}

func TestASpeedClaudeCodeDoesNotHaveIsRefused(t *testing.T) {
	h, stdin := liveHarness("claude-first")
	if err := h.handleConfig(json.RawMessage(`{"service_tier":"priority"}`)); err == nil || !strings.Contains(err.Error(), "priority") {
		t.Fatalf("err = %v, want one naming the tier", err)
	}
	if requests := stdin.requests(t); len(requests) != 0 || h.serviceTier != "" {
		t.Fatalf("a refused speed sent %+v and kept %q", requests, h.serviceTier)
	}
}

// The session's own settings carry its permission hook, which a respawn at
// another speed must not lose.
func TestASpawnAddsFastModeToTheSessionsSettings(t *testing.T) {
	const given = `{"hooks":{"PreToolUse":[{"matcher":""}]}}`
	if settings, err := settingsForSpawn(given, ""); err != nil || settings != given {
		t.Fatalf("standard speed changed the settings to %s, %v", settings, err)
	}
	settings, err := settingsForSpawn(given, serviceTierFast)
	if err != nil {
		t.Fatal(err)
	}
	var merged struct {
		Hooks    map[string]any `json:"hooks"`
		FastMode bool           `json:"fastMode"`
	}
	if err := json.Unmarshal([]byte(settings), &merged); err != nil || !merged.FastMode || merged.Hooks["PreToolUse"] == nil {
		t.Fatalf("settings = %s, %v; want the hook and fast mode", settings, err)
	}
	if settings, err := settingsForSpawn("", serviceTierFast); err != nil || settings != `{"fastMode":true}` {
		t.Fatalf("settings = %s, %v", settings, err)
	}
	if _, err := settingsForSpawn("/etc/settings.json", serviceTierFast); err == nil {
		t.Fatal("settings named by a path cannot take fast mode, and that was not said")
	}
}

func TestFastModeIsOutsideAPlanButNotOutsideATokenLogin(t *testing.T) {
	for _, test := range []struct {
		account     string
		outsidePlan bool
	}{{`{"subscriptionType":"Some Plan"}`, true}, {`{"apiProvider":"firstParty"}`, false}} {
		var answer initializeAnswer
		if err := json.Unmarshal([]byte(`{"response":{"response":{"account":`+test.account+`,"models":[`+
			`{"value":"first","resolvedModel":"claude-first","displayName":"First","supportsFastMode":true},`+
			`{"value":"second","resolvedModel":"claude-second","displayName":"Second"}]}}}`), &answer); err != nil {
			t.Fatal(err)
		}
		list, err := modelListOfInitialize(answer)
		if err != nil {
			t.Fatal(err)
		}
		first, _ := list.Model("claude-first")
		if tier, found := first.ServiceTier(serviceTierFast); !found || tier.Name != "Fast" || tier.OutsidePlan != test.outsidePlan {
			t.Errorf("%s: service tiers %+v; want Fast with outside_plan %t", test.account, first.ServiceTiers, test.outsidePlan)
		}
		if second, _ := list.Model(msg.ModelID("claude-second")); second.ServiceTiers == nil || len(second.ServiceTiers) != 0 {
			t.Errorf("a model without fast mode has service tiers %#v; want none, as an empty list", second.ServiceTiers)
		}
	}
}
