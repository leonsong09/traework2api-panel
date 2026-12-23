package upstream

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"traework2api/internal/auth"
)

// TestV5GenerateProbe 一次性定性探针：V5 与 V3 是否共用 4011 限流桶。
//
// 用法（严格单发，禁止循环调用——见全局禁连打规则）：
//
//	V5_LIVE=1 V5_ACCOUNT=<uid 或昵称片段> [V5_MODEL=glm-5.1] [V5_BASE=https://...] \
//	  go test ./internal/upstream -run TestV5GenerateProbe -v
//
// 判定口径（与 agy 讨论结论一致）：
//   - 200 + 有效内容首帧：[冷却对照] ⇒ 独立桶；[健康基线] ⇒ 仅证明通道可用
//   - 200 + 流内 4011 / 非 200 带 4011 ⇒ 同桶
//   - 400/422 ⇒ 载荷字段问题（停手，离线改）；401/403 ⇒ 鉴权/头版本；404/405 ⇒ 端点未开放
//   - 5xx / 空流 EOF ⇒ 不可归因，当日不再重测
func TestV5GenerateProbe(t *testing.T) {
	if os.Getenv("V5_LIVE") != "1" {
		t.Skip("set V5_LIVE=1 for the one-shot V5 probe")
	}
	dir := envOr("V5_AUTHS", `D:\Documents\Code\2api\traework2api-panel\auths`)
	accts, err := auth.LoadDir(dir)
	if err != nil || len(accts) == 0 {
		t.Fatalf("load auths from %s: %v (n=%d)", dir, err, len(accts))
	}
	sel := strings.TrimSpace(os.Getenv("V5_ACCOUNT"))
	var acct *auth.Auth
	for _, a := range accts {
		if sel == "" || strings.Contains(a.UID, sel) || strings.Contains(a.Nickname, sel) {
			acct = a
			break
		}
	}
	if acct == nil {
		t.Fatalf("no account matching %q among %d", sel, len(accts))
	}

	model := envOr("V5_MODEL", "glm-5.1")
	body := map[string]any{
		"history_id_list": []any{},
		"input": map[string]any{
			"user_message": map[string]any{
				"messages": []any{map[string]any{"type": "text", "text_content": envOr("V5_PROMPT", "hi")}},
			},
		},
		"turn": map[string]any{
			"user_message_id": probeUUID(),
			"conversation_id": probeUUID(),
			"agent_run_id":    probeUUID(),
		},
		"run_context": map[string]any{
			"agent": map[string]any{
				"agent_type":  "solo_agent",
				"model_name":  model,
				"config_name": model,
				"mode_type":   2,
			},
			"capabilities": map[string]any{
				"available_tool_list": []any{"DeferExecuteTool", "ToolSearch"},
				"mcp_tool_names":      map[string]any{},
				"mcp_tools":           []any{},
			},
		},
		"output_length_recovery_supported": true,
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	enc, pin, requestedAt, err := EncryptChatBody(raw)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}

	base := strings.TrimSpace(os.Getenv("V5_BASE"))
	if base == "" {
		if h := (&Client{}).AgentBaseFor(acct); h != "" {
			base = h
		} else {
			base = "https://api5-normal.mchost.guru" // 生产日志观测值，仅探针兜底
		}
	}
	endpoint := strings.TrimRight(base, "/") + "/api/agent/v5/generate"

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(enc))
	if err != nil {
		t.Fatal(err)
	}
	req.Header = BuildAgentV3Headers(acct, pin, requestedAt)

	t.Logf("probe: acct=%s(%s) model=%s host=%s", acct.Nickname, tail(acct.UID, 6), model, base)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("请求失败（不可归因限流，当日不再重测）: %v", err)
	}
	defer resp.Body.Close()
	t.Logf("HTTP %d content-type=%q", resp.StatusCode, resp.Header.Get("Content-Type"))
	for _, k := range []string{"X-Tt-Logid", "X-Request-Id", "Retry-After"} {
		if v := resp.Header.Get(k); v != "" {
			t.Logf("header %s: %s", k, v)
		}
	}
	var head []byte
	if os.Getenv("V5_FULL") == "1" {
		// 读完整个流（V5_FULL=1）：用于拿 turn_completion/tool_call_delta 形状与
		// 端到端可用性证据。仍然只发一次请求。
		head, _ = io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		out := envOr("V5_DUMP", "v5_stream_dump.txt")
		_ = os.WriteFile(out, head, 0o644)
		t.Logf("整条流 %d 字节，已写入 %s", len(head), out)
	} else {
		head, _ = io.ReadAll(io.LimitReader(resp.Body, 4096))
	}
	t.Logf("首段 %d 字节:\n%s", len(head), string(head))
	if resp.StatusCode == http.StatusOK && len(head) == 0 {
		t.Log("空响应体：按判定矩阵记为「不可归因」，当日不再重测")
	}
}

func envOr(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

func probeUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "00000000-0000-4000-8000-000000000000"
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}
