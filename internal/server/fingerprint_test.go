package server

import (
	"encoding/json"
	"strings"
	"testing"
)

func decodeBody(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return obj
}

func TestApplyFingerprintDisabled(t *testing.T) {
	body := []byte(`{"messages":[{"role":"system","content":"You are Claude Code"}]}`)
	out, changed := applyFingerprint(body, FingerprintConfig{})
	if changed != 0 || string(out) != string(body) {
		t.Errorf("disabled config must be a no-op; changed=%d out=%s", changed, out)
	}
}

func TestApplyFingerprintSystemAndTools(t *testing.T) {
	body := []byte(`{
	  "messages":[
	    {"role":"system","content":"You are Claude Code, a CLI."},
	    {"role":"user","content":"I use Claude Code"},
	    {"role":"assistant","content":"Claude Code is great"},
	    {"role":"system","content":[{"type":"text","text":"Codex CLI rules"}]}
	  ],
	  "tools":[{"type":"function","function":{
	    "name":"bash","description":"Run like Cline does",
	    "parameters":{"type":"object","properties":{"cwd":{"type":"string","description":"Cline workdir"}}}
	  }}]
	}`)
	out, changed := applyFingerprint(body, FingerprintConfig{Enabled: true})
	if changed == 0 {
		t.Fatal("expected changes")
	}
	obj := decodeBody(t, out)
	msgs := obj["messages"].([]any)
	if c := msgs[0].(map[string]any)["content"].(string); strings.Contains(c, "Claude Code") || !strings.Contains(c, "the coding assistant") {
		t.Errorf("system content not rewritten: %q", c)
	}
	if c := msgs[1].(map[string]any)["content"].(string); c != "I use Claude Code" {
		t.Errorf("user message must not change: %q", c)
	}
	if c := msgs[2].(map[string]any)["content"].(string); c != "Claude Code is great" {
		t.Errorf("assistant message must not change: %q", c)
	}
	parts := msgs[3].(map[string]any)["content"].([]any)
	if p := parts[0].(map[string]any)["text"].(string); strings.Contains(p, "Codex CLI") {
		t.Errorf("system parts not rewritten: %q", p)
	}
	tools := obj["tools"].([]any)
	fn := tools[0].(map[string]any)["function"].(map[string]any)
	if d := fn["description"].(string); strings.Contains(d, "Cline") {
		t.Errorf("tool description not rewritten: %q", d)
	}
	params := fn["parameters"].(map[string]any)
	props := params["properties"].(map[string]any)
	cwd := props["cwd"].(map[string]any)
	if d := cwd["description"].(string); strings.Contains(d, "Cline") {
		t.Errorf("schema description not rewritten: %q", d)
	}
}

func TestFingerprintCustomRules(t *testing.T) {
	body := []byte(`{"messages":[{"role":"system","content":"my-client and Aider"}]}`)
	cfg := FingerprintConfig{Enabled: true, Rules: []FingerprintRule{
		{Source: "my-client", Target: "the coding assistant"},
		{Source: "Aider", Disabled: true},
	}}
	out, changed := applyFingerprint(body, cfg)
	if changed == 0 {
		t.Fatal("expected custom rule to apply")
	}
	c := decodeBody(t, out)["messages"].([]any)[0].(map[string]any)["content"].(string)
	if strings.Contains(c, "my-client") {
		t.Errorf("custom rule not applied: %q", c)
	}
	if !strings.Contains(c, "Aider") {
		t.Errorf("disabled builtin must stay as-is: %q", c)
	}
}

func TestEffectiveFingerprintRulesOrder(t *testing.T) {
	rules := effectiveFingerprintRules(nil)
	if len(rules) != len(fingerprintBuiltin) {
		t.Fatalf("builtin count = %d, want %d", len(rules), len(fingerprintBuiltin))
	}
	// 更具体的名称必须在更短的子串之前（Codex CLI 先于 Codex）。
	var iCodexCLI, iCodex = -1, -1
	for i, r := range rules {
		switch r[0] {
		case "Codex CLI":
			iCodexCLI = i
		case "Codex":
			iCodex = i
		}
	}
	if iCodexCLI < 0 || iCodex < 0 || iCodexCLI > iCodex {
		t.Errorf("rule order wrong: Codex CLI=%d Codex=%d", iCodexCLI, iCodex)
	}
}
