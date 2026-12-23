package upstream

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"traework2api/internal/auth"
)

// fixture 是 2026-12-23 实测的一次真实 V5 generate 流（账号 用户055957，
// model glm-5.1，prompt "1+1=?"）。它固定了事件名、字段形状与 usage 口径，
// 任何解码器回归都会在这里立刻暴露。
const v5Fixture = "testdata/v5_generate_1plus1.sse"

func collectV5(t *testing.T, r *AgentV5Decoder) (text, reason string, usage map[string]any, sessionID, finish string, errs []*SOLOEvent) {
	t.Helper()
	for {
		ev, err := r.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("Next: %v", err)
		}
		switch ev.Event {
		case "output":
			text += ev.Response
			reason += ev.Reasoning
		case "token_usage":
			usage = ev.Usage
		case "metadata":
			if ev.SessionID != "" {
				sessionID = ev.SessionID
			}
		case "done":
			finish = ev.FinishReason
		case "error":
			errs = append(errs, ev)
		}
	}
	return
}

func TestAgentV5DecoderRealStream(t *testing.T) {
	f, err := os.Open(v5Fixture)
	if err != nil {
		t.Fatalf("open fixture: %v", err)
	}
	defer f.Close()
	text, reason, usage, sid, finish, errs := collectV5(t, NewAgentV5Decoder(f))

	if len(errs) != 0 {
		t.Fatalf("unexpected error events: %+v", errs)
	}
	if text != "2" {
		t.Errorf("text = %q, want %q", text, "2")
	}
	if reason == "" {
		t.Error("reasoning deltas should be surfaced")
	}
	if sid != "cdab736c-825f-416b-ab54-4715adf1001b" {
		t.Errorf("session_id = %q（账单键必须来自 history 帧）", sid)
	}
	if finish != "stop" {
		t.Errorf("finish_reason = %q, want stop", finish)
	}
	if usage == nil {
		t.Fatal("usage missing")
	}
	if got := usage["prompt_tokens"]; got != float64(2574) {
		t.Errorf("prompt_tokens = %v, want 2574", got)
	}
	if got := usage["completion_tokens"]; got != float64(14) {
		t.Errorf("completion_tokens = %v, want 14", got)
	}
	if got := usage["reasoning_tokens"]; got != float64(12) {
		t.Errorf("reasoning_tokens = %v, want 12", got)
	}
}

func TestAgentV5DecoderTruncated(t *testing.T) {
	raw, err := os.ReadFile(v5Fixture)
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	// 砍掉末尾的 request_completion：正文已到但流提前结束 → 必须报截断，
	// 绝不能把半个回答当完整答复（与 V3 的 ErrAgentV3Truncated 同语义）。
	full := string(raw)
	idx := strings.LastIndex(full, "event:request_completion")
	if idx < 0 {
		idx = strings.LastIndex(full, "event: request_completion")
	}
	if idx < 0 {
		t.Fatal("fixture lacks request_completion")
	}
	cut := full[:idx]

	// 截断流：不能出现 done（否则客户端会以为回答完整）。
	r0 := NewAgentV5Decoder(strings.NewReader(cut))
	sawDone := false
	for {
		ev, err := r0.Next()
		if err != nil {
			break
		}
		if ev.Event == "done" {
			sawDone = true
		}
	}
	if sawDone {
		t.Error("truncated stream must not emit done")
	}
	// 再确认终态错误会由 Next 返回
	r := NewAgentV5Decoder(strings.NewReader(cut))
	var lastErr error
	for {
		_, err := r.Next()
		if err != nil {
			lastErr = err
			break
		}
	}
	if !errors.Is(lastErr, ErrAgentV5Truncated) {
		t.Errorf("terminal error = %v, want ErrAgentV5Truncated", lastErr)
	}
}

func TestAgentV5DecoderToolCallRejected(t *testing.T) {
	stream := "event:output_text_delta\ndata:{\"delta\":\"x\"}\n\n" +
		"event:tool_call_start\ndata:{\"name\":\"bash\"}\n\n"
	r := NewAgentV5Decoder(strings.NewReader(stream))
	sawError := false
	for {
		ev, err := r.Next()
		if err != nil {
			break
		}
		if ev.Event == "error" {
			sawError = true
		}
	}
	if !sawError {
		t.Error("tool_call event must be reported as an error, not dropped")
	}
}

func TestBuildAgentV5RequestRejectsTools(t *testing.T) {
	payload := map[string]any{
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		"tools":    []any{map[string]any{"type": "function"}},
	}
	if _, err := BuildAgentV5Request(&auth.Auth{UID: "test"}, payload, AgentV5Options{ModelKey: "glm-5.1"}); err == nil {
		t.Fatal("tools 请求必须被拒绝（V5 一期只跑纯文本）")
	}
}

func TestBuildAgentV5RequestShape(t *testing.T) {
	payload := map[string]any{
		"messages": []any{
			map[string]any{"role": "system", "content": "be brief"},
			map[string]any{"role": "user", "content": "1+1=?"},
		},
	}
	req, err := BuildAgentV5Request(&auth.Auth{UID: "test", DeviceID: "7351901234567890"}, payload, AgentV5Options{ModelKey: "glm-5.1"})
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(req.Body, &body); err != nil {
		t.Fatalf("body is not JSON: %v", err)
	}
	for _, k := range []string{"input", "turn", "run_context", "history_id_list"} {
		if _, ok := body[k]; !ok {
			t.Errorf("body missing %q", k)
		}
	}
	rc, _ := body["run_context"].(map[string]any)
	if _, ok := rc["capabilities"]; !ok {
		t.Error("run_context missing capabilities")
	}
	if _, ok := body["options"]; ok {
		t.Error("options must be omitted when effort is empty")
	}
	if ids, ok := body["history_id_list"].([]any); !ok || len(ids) != 0 {
		t.Errorf("history_id_list must be an empty array on first turn, got %v", body["history_id_list"])
	}
	raw, _ := json.Marshal(body)
	if !strings.Contains(string(raw), "solo_agent") {
		t.Errorf("agent_type solo_agent missing: %s", string(raw)[:300])
	}
	if !strings.Contains(string(raw), "1+1=?") || !strings.Contains(string(raw), "be brief") {
		t.Errorf("system/user text must both be flattened into prompt")
	}
}
