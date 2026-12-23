package upstream

import (
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"traework2api/internal/auth"
)

type v5ErrReader struct{}

func (v5ErrReader) Read([]byte) (int, error) { return 0, errors.New("idle timeout") }

func TestV5DecoderPropagatesReadError(t *testing.T) {
	d := NewAgentV5Decoder(v5ErrReader{})
	_, err := d.Next()
	if err == nil || err == io.EOF || !strings.Contains(err.Error(), "idle timeout") {
		t.Fatalf("read error must propagate, got %v", err)
	}
}

func TestV5DecoderNestedErrorAndBadFinish(t *testing.T) {
	for name, frame := range map[string]string{
		"nested error":  "event: error\ndata: {\"error\":{\"code\":4011,\"message\":\"rate limited\"}}\n\n",
		"no event line": "data: {\"code\":4011,\"message\":\"rate limited\"}\n\n",
		"bad finish":    "event: request_completion\ndata: {\"status\":\"completed\",\"finish_reason\":\"tool_calls\"}\n\n",
	} {
		t.Run(name, func(t *testing.T) {
			d := NewAgentV5Decoder(strings.NewReader(frame))
			var sawErr bool
			for {
				ev, err := d.Next()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if ev.Event == "error" {
					sawErr = true
				}
			}
			if !sawErr {
				t.Fatal("expected error event")
			}
		})
	}
}

func TestV5UsageToleratesBadFieldsAndNested(t *testing.T) {
	u, ok := v5Usage(map[string]any{
		"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "cached_tokens": -1},
	})
	if !ok || u["prompt_tokens"] != float64(10) || u["completion_tokens"] != float64(5) {
		t.Fatalf("usage lost: %v %v", u, ok)
	}
	if _, bad := u["cached_tokens"]; bad {
		t.Fatal("negative sentinel must be ignored")
	}
}

func TestV5DecoderFrameLimit(t *testing.T) {
	// 仅验证上限保护入口存在： Oversized 单行返回明确错误。
	big := "event: context_config\ndata: " + strings.Repeat("x", v5MaxFrameBytes+16) + "\n\n"
	d := NewAgentV5Decoder(strings.NewReader(big))
	_, err := d.Next()
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("expected frame limit error, got %v", err)
	}
}

func TestBuildAgentV5RequestGuards(t *testing.T) {
	acct := &auth.Auth{UID: "u", AccessToken: "t"}
	cases := map[string]map[string]any{
		"functions":  {"messages": []any{map[string]any{"role": "user", "content": "hi"}}, "functions": []any{map[string]any{}}},
		"tool hist":  {"messages": []any{map[string]any{"role": "tool", "content": "x"}}},
		"system top": {"system": "s", "messages": []any{map[string]any{"role": "user", "content": "hi"}}},
		"image":      {"messages": []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,AAA"}}}}}},
	}
	for name, payload := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := BuildAgentV5Request(acct, payload, AgentV5Options{ModelKey: "glm-5.1"}); err == nil {
				t.Fatal("expected rejection")
			}
		})
	}
	raw, _ := json.Marshal(map[string]any{"ok": true})
	_ = raw
}

// TestV5NormalFrameWithZeroCode: 正常帧带 code:0 / error:"" 不能被误判成上游错误。
func TestV5NormalFrameWithZeroCode(t *testing.T) {
	stream := "event: token_usage\ndata: {\"code\":0,\"error\":\"\",\"prompt_tokens\":10,\"completion_tokens\":2}\n\n" +
		"event: request_completion\ndata: {\"code\":0,\"error\":\"\",\"status\":\"completed\",\"finish_reason\":\"stop\"}\n\n"
	dec := NewAgentV5Decoder(strings.NewReader(stream))
	_, _, usage, _, finish, errs := collectV5(t, dec)
	if len(errs) > 0 {
		t.Errorf("code:0 normal frame must not produce errors: %v", errs)
	}
	if usage == nil || finish != "stop" {
		t.Errorf("usage=%v finish=%q", usage, finish)
	}
}
